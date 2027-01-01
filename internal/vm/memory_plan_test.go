package vm

import (
	"fmt"
	"math"
	"math/bits"
	"math/rand/v2"
	"reflect"
	"runtime"
	"slices"
	"sync"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/heap"
)

// mayHoldHeap reports whether a value of a kind can refer to more of the
// heap, and so is worth visiting.
func mayHoldHeap(k reflect.Kind) bool {
	switch k {
	case reflect.Pointer, reflect.Interface, reflect.Struct, reflect.Slice,
		reflect.Array, reflect.Map, reflect.String, reflect.Uint32, reflect.Uint64:
		return true
	}
	return false
}

// TestMeterPlansLeaveNothingOutUnsaid: of the fields of every type that the
// memory limit's walk looks into, none is of a type that says nothing of whose
// it is, which the walk does not look into, but for those said here. The types
// are those of a runtime with one of each kind of object, and what else the
// tests run before have had measured.
func TestMeterPlansLeaveNothingOutUnsaid(t *testing.T) {
	t.Parallel()
	said := map[string]bool{
		"Realm.primAbsent":          true, // what is absent, to find so faster
		"testConfig.exits":          true, // code
		"jitTestConfig.brokenAsked": true, // words that native code writes
		"jitBrokenWord.w":           true,
		"typedArrayData.data":       true, // the buffer's, which counts it
		"regState.regs":             true, // the stack
	}
	for _, c := range meterReachPrograms {
		r := newTestRuntime(t, Config{MemoryLimit: 1 << 30})
		if _, err := r.Run(compileForTest(t, "var keep = [], ns = {}; {"+c.src+"}")); err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		r.meter.walk(r)
	}
	ps, looked := measurePlans(), 0
	look := func(_, value any) bool {
		p := value.(*meterPlan)
		if !p.made {
			t.Errorf("the plan of %v is not made", p.typ)
		}
		if p.op != meterStruct {
			return true
		}
		looked++
		for i := range p.typ.NumField() {
			f := p.typ.Field(i)
			name := p.typ.Name() + "." + f.Name
			if saysNotWhose(f.Type) && !keptForSpeed[name] && !collectorsOwn[name] && !said[name] {
				t.Errorf("%s is not looked into: %v is a type without a name", name, f.Type)
			}
		}
		return true
	}
	for i := range ps.byType {
		ps.byType[i].Range(look)
	}
	if looked < 100 {
		t.Errorf("%d types are looked into, want more", looked)
	}
}

// saysNotWhose reports whether a t may lead to more of the heap by a type
// without a name, or by an address without a type.
func saysNotWhose(t reflect.Type) bool {
	switch t.Kind() {
	case reflect.UnsafePointer:
		return true
	case reflect.Struct:
		return t.Name() == "" && t.Size() != 0
	case reflect.Array, reflect.Slice:
		return saysNotWhose(t.Elem())
	case reflect.Map:
		return saysNotWhose(t.Key()) || saysNotWhose(t.Elem())
	case reflect.Pointer:
		return t.Elem().Name() == ""
	}
	return false
}

// TestMemoryWalkTakesLittle: what a measurement takes for itself is a small part
// of what it measures, however wide or deep that is.
func TestMemoryWalkTakesLittle(t *testing.T) {
	// Serial: counts what Go's heap allocates.
	// Go's alone: a measurement makes nothing in the engine's.
	skipUnlessAllocsOrdinary(t)
	const most = 8 // one byte for as many
	for _, c := range []struct{ name, src string }{
		{"objects", `for (let i = 0; i < 1e5; i++) keep.push({ i })`},
		{"strings", `for (let i = 0; i < 2e5; i++) keep.push("s" + i)`},
		{"strings of two", `for (let i = 0; i < 5e4; i++) keep.push("a long enough text " .repeat(2) + i + " and another one")`},
		{"closures", `for (let i = 0; i < 5e4; i++) keep.push(() => i)`},
		{"a Map", `keep = new Map; for (let i = 0; i < 1e5; i++) keep.set("k" + i, { i })`},
		{"properties", `keep = {}; for (let i = 0; i < 5e4; i++) keep["k" + i] = [i]`},
		{"buffers", `for (let i = 0; i < 3e4; i++) keep.push(new Uint8Array(100))`},
		{"dates", `for (let i = 0; i < 5e4; i++) keep.push(new Date(i))`},
		{"generators", `function* g(i) { yield i } for (let i = 0; i < 2e4; i++) { const x = g(i); x.next(); keep.push(x) }`},
		{"promises", `for (let i = 0; i < 3e4; i++) keep.push(new Promise(() => {}).then(() => i))`},
		{"a list", `for (let i = 0; i < 1e5; i++) keep = { i, next: keep }`},
		{"a tree", `function tree(n) { return n ? [tree(n - 1), tree(n - 1)] : [] } keep = tree(15)`},
	} {
		r := newTestRuntime(t, Config{MemoryLimit: 1 << 40})
		if _, err := r.Run(compileForTest(t, `var keep = []; `+c.src)); err != nil {
			t.Fatal(err)
		}
		m := &memoryMeter{}
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		of := m.walk(r) - r.meter.baseline
		runtime.ReadMemStats(&after)
		took := int64(after.TotalAlloc - before.TotalAlloc)
		t.Logf("%s: %d KB to measure %d KB", c.name, took>>10, of>>10)
		if of < 1<<20 || took > of/most {
			t.Errorf("%s: %d bytes allocated to measure %d", c.name, took, of)
		}
		r.Close()
	}
}

// TestMeterLeavesNoPointer: what a measurement has yet to visit is a list of pointers into the
// engine's heap, whose memory may be Go's own next. None is left in it as the measurement
// ends, though by a panic, nor in what it had outgrown or was too large to keep.
func TestMeterLeavesNoPointer(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{})
	const deep = 6000
	if _, err := r.Run(compileForTest(t, fmt.Sprintf(`var deep = null; for (let i = 0; i < %d; i++) deep = new Array(20).fill(deep)`, deep))); err != nil {
		t.Fatal(err)
	}
	for _, stop := range []int{100, deep - 1000, math.MaxInt} {
		m, lists := &memoryMeter{}, map[*meterPart][]meterPart{}
		m.visit = func(Object) {
			if list := m.parts[:cap(m.parts)]; len(list) != 0 {
				lists[&list[0]] = list
			}
			if len(m.parts) >= stop {
				panic("stopped")
			}
		}
		func() {
			defer func() { recover() }()
			m.walk(r)
		}()
		longest := 0
		for _, list := range lists {
			longest = max(longest, len(list))
			for i, p := range list {
				if p != (meterPart{}) {
					t.Fatalf("stopped with %d listed: %+v is left at %d of a list with room for %d", stop, p, i, len(list))
				}
			}
		}
		if len(lists) < 3 || longest < min(stop, deep) || len(m.parts) != 0 {
			t.Errorf("stopped with %d listed: %d lists with room for %d at most, and %d parts after them", stop, len(lists), longest, len(m.parts))
		}
	}
}

// TestMeterPlansMadeAtOnce has goroutines ask for the plans of the same types
// as the first of each is made: each is made once, and whole.
func TestMeterPlansMadeAtOnce(t *testing.T) {
	t.Parallel()
	ps := newMeterPlans(false)
	types := []reflect.Type{
		reflect.TypeFor[map[string]*Realm](), reflect.TypeFor[*weakRefData](), reflect.TypeFor[[]*jsMap](),
		reflect.TypeFor[*finalizationData](), reflect.TypeFor[map[Object][]Value](), reflect.TypeFor[[3]*symbolBox](),
	}
	var got [8][]*meterPlan
	var wg sync.WaitGroup
	for i := range got {
		wg.Go(func() {
			for _, typ := range types {
				p := ps.of(typ)
				if !p.made || p.elem != nil && !p.elem.made || p.op == meterNone {
					t.Errorf("the plan of %v is not made", typ)
				}
				got[i] = append(got[i], p)
			}
		})
	}
	wg.Wait()
	for _, plans := range got {
		for j, p := range plans {
			if p != got[0][j] {
				t.Errorf("two plans of %v", types[j])
			}
		}
	}
}

// refs is the refs in s, in order.
func (s *refSet) refs() (refs []heap.Ref) {
	for i, d := range s.dirs {
		for j := 0; d != nil && j < len(d); j++ {
			for k := 0; d[j] != nil && k < len(d[j]); k++ {
				for w := d[j][k]; w != 0; w &= w - 1 {
					refs = append(refs, heap.Ref((i<<refDirBits|j)<<refPageBits|k*64+bits.TrailingZeros64(w))<<refIdle)
				}
			}
		}
	}
	return refs
}

// TestMeterRefSet compares the set of refs with a map.
func TestMeterRefSet(t *testing.T) {
	t.Parallel()
	var s refSet
	for _, n := range []int{50, 20000, 300} {
		rnd := rand.New(rand.NewPCG(2, uint64(n)))
		want := map[heap.Ref]bool{}
		for range n {
			ref := heap.Ref(1<<26+rnd.IntN(4*n)) << refIdle
			if rnd.IntN(8) == 0 {
				ref = heap.Ref(rnd.Uint32()) &^ (1<<refIdle - 1)
			}
			if had := s.has(ref); had != want[ref] || s.add(ref) == had {
				t.Fatalf("%#x: had %v among %d, want %v", ref, had, len(want), want[ref])
			}
			want[ref] = true
		}
		if got := s.refs(); len(got) != len(want) || !slices.IsSorted(got) {
			t.Fatalf("%d refs of %d", len(got), len(want))
		}
		s.clear()
		if got := s.refs(); len(got) != 0 {
			t.Fatalf("%d refs once emptied", len(got))
		}
	}
}

// TestMeterAddressSet compares the set of addresses with a map.
func TestMeterAddressSet(t *testing.T) {
	t.Parallel()
	var s addrSet
	for _, n := range []int{50, 20000, 300} {
		rnd := rand.New(rand.NewPCG(1, uint64(n)))
		want := map[uintptr]bool{}
		for range n {
			p := uintptr(1<<20) + uintptr(rnd.IntN(4*n))*8
			switch rnd.IntN(8) {
			case 0:
				p = ^p &^ 7
			case 1:
				p++
			}
			if s.add(p) == want[p] {
				t.Fatalf("add(%#x) = %v among %d", p, want[p], len(want))
			}
			want[p] = true
		}
		s.clear()
	}
}
