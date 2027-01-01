//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"os"
	"strings"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/heap"
	"github.com/go-quickjs/go-quickjs/internal/jit/abi"
)

// jitYoungFunctions is a runtime that has n functions compiled, f0 to fn-1,
// each with a callee, a literal's pool and a construction's.
func jitYoungFunctions(t *testing.T, n int) *Runtime {
	t.Helper()
	r := jitRuntimeForTest(t, Config{JIT: true})
	r.jitStress = jitStressConfig{threshold: true}
	var b strings.Builder
	b.WriteString("function P(v) { this.v = v }\n")
	for i := range n {
		fmt.Fprintf(&b, "function g%d(o) { return o.x + %d }\nfunction f%d(x) { return new P(g%d({ x: x })).v }\n", i, i, i, i)
	}
	if _, err := r.Run(compileForTest(t, b.String())); err != nil {
		t.Fatal(err)
	}
	for i := range n {
		f := r.objGetOwn(r.global, r.atoms.intern(fmt.Sprintf("f%d", i))).value()
		for j := range 40 {
			if res := r.RegNativeCall(f, []Value{Int(j)}, false); res.Err != nil {
				t.Fatal(res.Err)
			}
		}
		if e := r.jit.regCache[r.jitRegKeyOf(r.objFn(f.Object()).closure)]; e == nil || e.code == nil || e.life == nil || len(e.keep.pools) == 0 {
			t.Fatalf("f%d has no code that takes from a pool", i)
		}
	}
	return r
}

// A minor collection looks at the code and the learning that took something
// since the last, however many functions have code: none where none did, and
// where one function ran, its own.
func TestJITMinorLooksAtYoungAlone(t *testing.T) {
	t.Parallel()
	if os.Getenv("QJS_GC_VERIFY_MINOR") != "" {
		t.Skip("the check of each minor collection walks all there is, which is counted here")
	}
	looked := map[int][2]uint64{}
	for _, n := range []int{8, 64} {
		r := jitYoungFunctions(t, n)
		r.heap.CollectMajor()
		minor := func() uint64 {
			was := r.jit.young.looked
			r.heap.CollectMinor()
			return r.jit.young.looked - was
		}
		idle := minor()
		if _, err := r.Run(compileForTest(t, `for (var i = 0; i < 200; i++) f3(i)`)); err != nil {
			t.Fatal(err)
		}
		looked[n] = [2]uint64{idle, minor()}
	}
	if got := looked[64]; got[0] != 0 || got[1] == 0 || got[1] > looked[8][1]+4 {
		countErrorf(t, "a minor looked at %d of the JIT's with nothing run since the last and %d with one function run, of 64; with 8 functions %d and %d: want none, and as many of 64 as of 8", got[0], got[1], looked[8][0], looked[8][1])
	}
}

// What the code names that a deep recursion's levels run is looked at by a
// minor collection as any code's is, where it took something since the last,
// and once by a major: not once more for each level.
func TestJITCollectionLooksAtRunningCodeOnce(t *testing.T) {
	t.Parallel()
	if os.Getenv("QJS_GC_VERIFY_MINOR") != "" {
		t.Skip("the check of each minor collection walks all there is, which is counted here")
	}
	looked := map[int][2]uint64{}
	for _, depth := range []int{4, 400} {
		r := jitYoungFunctions(t, 4)
		levels := 0
		if err := r.SetProp(Obj(r.Global()), r.Intern("collect"), r.NewFunction("collect", 0, func(r *Runtime, _ Value, _ []Value) (Value, error) {
			r.jitScanLevels(func(jitScanLevel) bool { levels++; return true })
			collectBelow(r, r.heap.CollectMinor)
			was := r.jit.young.looked
			collectBelow(r, r.heap.CollectMinor)
			minor := r.jit.young.looked - was
			was = r.jit.young.looked
			collectBelow(r, r.heap.CollectMajor)
			looked[depth] = [2]uint64{minor, r.jit.young.looked - was}
			return Undefined, nil
		})); err != nil {
			t.Fatal(err)
		}
		if _, err := r.Run(compileForTest(t, `
			function P(n) { this.n = n }
			function down(n) { var p = new P(n); return n === 0 ? 0 : down(n - 1) + p.n - n }
			for (var i = 0; i < 60; i++) down(20)
			function deep(n) { var p = new P(n); if (n === 0) { if (go) collect(); return 0 } return deep(n - 1) + p.n - n }
			var go = false; for (var i = 0; i < 60; i++) deep(20);
			go = true`)); err != nil {
			t.Fatal(err)
		}
		if v, err := r.Run(compileForTest(t, fmt.Sprintf(`deep(%d)`, depth))); err != nil || v != Int(0) {
			t.Fatal(v, err)
		}
		if levels < depth/2 {
			t.Fatalf("%d levels of native code ran at a recursion of %d", levels, depth)
		}
	}
	if s, d := looked[4], looked[400]; d[0] > s[0]+4 || d[1] > s[1]+4 {
		// The walk that verifies a minor collection looks at each level's.
		countErrorf(t, "at 400 levels a minor collection looked at %d of the JIT's and a major at %d; at 4 levels %d and %d: want as many", d[0], d[1], s[0], s[1])
	}
}

// A major collection sweeps what each function learned once, though its
// template, its code and the list of what was learned each lead to it; and
// each of them again at the next.
func TestJITMajorSweepsLearnedOnce(t *testing.T) {
	t.Parallel()
	const n = 8
	r := jitYoungFunctions(t, n)
	learned := map[*jitLearned]bool{}
	for _, l := range r.jit.regLearned {
		learned[l.jitLearned] = true
	}
	for _, e := range r.jit.regCache {
		if e.life != nil {
			learned[e.life.jitLearned] = true
		}
	}
	if len(learned) < n {
		t.Fatalf("%d functions learned something, of %d", len(learned), n)
	}
	for range 2 {
		was := r.jit.young.swept
		r.heap.CollectMajor()
		if got := r.jit.young.swept - was; got != uint64(len(learned)) {
			countErrorf(t, "a major swept what was learned %d times, of %d functions", got, len(learned))
		}
	}
}

// The check a heap that poisons makes before a minor collection
// (checkJITListed), and the verifier's walk (heap's VerifyMinor), each find a
// young object the JIT's state took without a store that lists it, wherever
// it is.
func TestJITUnlistedIsFound(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name string
		weak bool
		take func(r *Runtime, e *jitRegEntry, o Object)
	}{
		{"what the code's keep holds", false, func(_ *Runtime, e *jitRegEntry, o Object) { e.keep.holders = append(e.keep.holders, o) }},
		{"a pool", false, func(r *Runtime, e *jitRegEntry, o Object) {
			pool := e.keep.pools[0]
			pool.Refs[0], pool.Count = uint32(o), 1
		}},
		{"a pool's source", false, func(r *Runtime, e *jitRegEntry, o Object) {
			(*jitPoolSource)(e.keep.pools[0].Source).sample = o
		}},
		{"a pool learned", false, func(r *Runtime, e *jitRegEntry, o Object) {
			pool := &abi.ObjectPool{Count: 1}
			pool.Refs[0] = uint32(o)
			e.life.creates = append(e.life.creates, jitCreate{pc: 1 << 20, pool: pool})
		}},
		{"a call's target", true, func(_ *Runtime, e *jitRegEntry, o Object) {
			e.life.nativeCalls = append(e.life.nativeCalls, jitInline{pc: 1 << 20, obj: jitWeakObjOf(o)})
		}},
		{"a property's case", true, func(r *Runtime, e *jitRegEntry, o Object) {
			e.life.poly = append(e.life.poly, jitPolySite{pc: 1 << 20, cases: []propCache{{shape: r.objShape(o), p1: o}}})
		}},
		{"the code's targets", true, func(_ *Runtime, e *jitRegEntry, o Object) {
			e.targets = append(e.targets, jitTarget{pc: 1 << 20, obj: jitWeakObjOf(o)})
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			r := jitYoungFunctions(t, 8)
			r.heap.CollectMinor()
			if l := r.jitUnlisted(); len(l) != 0 {
				t.Fatalf("after a collection, unlisted: %v", l)
			}
			cl := r.objFn(r.objGetOwn(r.global, r.atoms.intern("f3")).value().Object()).closure
			e := r.jit.regCache[r.jitRegKeyOf(cl)]
			o := r.NewObject()
			c.take(r, e, o)
			if l := r.jitUnlisted(); len(l) == 0 {
				t.Error("the check before a minor finds nothing")
			}
			// The object is dead to the minor, which the lists tell nothing of
			// it, and the verifier's walk finds what still names it.
			// So does the check of the pools after it, of a pool the lists were told
			// of before.
			var missing []heap.Ref
			r.heap.OnBeforeMinor = nil
			if found := panicsForTest(func() { r.jit.young.checkPools(false) }); found != (c.name == "a pool") {
				t.Errorf("the check of the pools finds it: %v", found)
			}
			r.jit.young.all = nil
			r.heap.OnMinorVerify = func(refs []heap.Ref) { missing = refs }
			r.heap.SetChecks(heap.Checks{VerifyMinor: true})
			r.heap.CollectMinor()
			if found := len(missing) != 0; found == c.weak {
				t.Errorf("the verifier found %d objects the minor missed; the reference is weak: %v", len(missing), c.weak)
			}
		})
	}
}

// panicsForTest reports whether f panics.
func panicsForTest(f func()) (did bool) {
	defer func() { did = recover() != nil }()
	f()
	return false
}

// Native code marks the card of the property it stores into: a young object
// stored high in an old object's table of many cards, at a site of one layout
// and at one of two, whose slot's index a register has, outlives a minor
// collection.
func TestJITPropertyCards(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	r := jitRuntimeForTest(t, Config{JIT: true})
	r.SetJITWarmUp(1, 1)
	if _, err := r.Run(compileForTest(t, `
		function wide(first) {
			var o = {};
			o[first] = 0;
			for (var i = 0; i < 700; i++) o["p" + i] = i;
			return o;
		}
		var a = wide("a"), b = wide("b");
		function one(o, i) { o.p600 = {v: i}; o.p2 = {v: i + 1} }
		function two(o, i) { o.p500 = {v: i}; o.p3 = {v: i + 1} }
		function run(i) {
			for (var k = 0; k < 40; k++) { one(a, i); two(a, i); two(b, i) }
		}
		for (var j = 0; j < 20; j++) run(j)`)); err != nil {
		t.Fatal(err)
	}
	a := r.objGetOwn(r.global, r.atoms.intern("a")).value().Object()
	oh := r.heap.ObjectHeader(heap.Ref(a))
	if store := oh.Vals - heap.Ref(heap.ValueArrayHdrSize/8); oh.Valn != 255 || !r.heap.Header(store).IsCarded() {
		t.Fatal("the object's table has no cards: the test tests nothing")
	}
	jitNativeForTest(t, r, "run")
	r.heap.CollectMajor()
	for i := range 20 {
		if _, err := r.Run(compileForTest(t, fmt.Sprintf("run(%d)", i))); err != nil {
			t.Fatal(err)
		}
		r.heap.CollectMinor()
		want := fmt.Sprintf("%d,%d,%d,%d,%d,%d", i, i+1, i, i+1, i, i+1)
		if got := stressRun(t, r, "[a.p600.v, a.p2.v, a.p500.v, a.p3.v, b.p500.v, b.p3.v].join()"); got != want {
			t.Fatalf("round %d: %s, want %s", i, got, want)
		}
	}
}

// TestJITElementCards has native code store young objects in an old array long
// enough for cards, at the ends of cards and of the bytes that hold them: the
// first store after a collection tells it of the array, which the later ones
// mark a card of alone (elemBarrierRoutine).
func TestJITElementCards(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	r := jitRuntimeForTest(t, Config{JIT: true})
	r.SetJITWarmUp(1, 1)
	if _, err := r.Run(compileForTest(t, `
		var a = [], at = [0, 63, 64, 511, 512, 513, 1023, 1024, 1700, 1999];
		for (var i = 0; i < 2000; i++) a[i] = {v: -1};
		function put(a, i, v) { a[i] = {v: v} }
		function run(n) { for (var k = 0; k < at.length; k++) put(a, at[k], n + k) }
		function read() { var s = ""; for (var k = 0; k < at.length; k++) s += a[at[k]].v + " "; return s }
		for (var j = 0; j < 400; j++) run(j)`)); err != nil {
		t.Fatal(err)
	}
	a := r.objGetOwn(r.global, r.atoms.intern("a")).value().Object()
	if store := r.heap.ObjElemsStore(heap.Ref(a)); !r.heap.Header(store).IsCarded() {
		t.Fatal("the array's elements have no cards: the test tests nothing")
	}
	jitNativeForTest(t, r, "run")
	r.heap.CollectMajor()
	for n := range 20 {
		if _, err := r.Run(compileForTest(t, fmt.Sprintf("run(%d)", n))); err != nil {
			t.Fatal(err)
		}
		r.heap.CollectMinor()
		want := ""
		for k := range 10 {
			want += fmt.Sprint(n+k, " ")
		}
		if got := stressRun(t, r, "read()"); got != want {
			t.Fatalf("round %d: %s, want %s", n, got, want)
		}
	}
}
