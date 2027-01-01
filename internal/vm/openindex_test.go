package vm

import (
	"fmt"
	"math/rand/v2"
	"strings"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/heap"
)

// TestOpenIndex holds the index of a frame's open upvalues to the list, as
// upvalues are opened, closed and taken out at any place, two lists ask by
// turns and collections come between.
func TestOpenIndex(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{})
	defer r.Close()
	r.heap.EnterNoGC()
	defer r.heap.LeaveNoGC()
	rnd := rand.New(rand.NewPCG(1, 2))
	const slots = 300
	var x openIndex
	lists := [2][]upvalue{}
	if !r.stackRoom(1000 + 2*slots) {
		t.Fatal("no room on the stack")
	}
	at := func(l, i int) heap.Ref { return r.heapStack.SlotRef(uint32(1000 + l*slots + i)) }
	hits, none, others := 0, 0, 0
	for range 200_000 {
		l := 0
		if rnd.IntN(200) == 0 {
			l = 1
		}
		list := lists[l]
		slot := uint32(at(l, rnd.IntN(slots)))
		if len(list) != 0 {
			want := openIn(r.heap, list, slot)
			got, ok := x.find(r.heap, list, slot)
			switch {
			case !ok:
				others++
			case got != want:
				t.Fatalf("the index has %d open on %d, the list %d", got, slot, want)
			case got == 0:
				none++
			default:
				hits++
			}
		}
		switch n := rnd.IntN(1000); {
		case n < 400:
			if openIn(r.heap, list, slot) == 0 {
				c, err := r.heap.AllocOpenCell(heap.Ref(slot))
				if err != nil {
					t.Fatal(err)
				}
				list = append(list, upvalue(c))
			}
		case n < 410 && len(list) != 0:
			// A scope's end: some registers' closed and taken out.
			lo := rnd.IntN(len(list))
			hi := min(len(list), lo+rnd.IntN(40))
			for _, u := range list[lo:hi] {
				r.heap.CloseCell(heap.Ref(u))
			}
			list = append(list[:lo], list[hi:]...)
		case n < 411:
			for _, u := range list {
				r.heap.CloseCell(heap.Ref(u))
			}
			list = list[:0]
		case n < 412:
			x.reset(n&1 == 0)
		}
		lists[l] = list
	}
	if hits < 1000 || none < 1000 || others == 0 {
		t.Errorf("%d found, %d not there, %d asked of another list", hits, none, others)
	}
}

// TestManyOpenUpvalues has frames with many captured locals make closures of
// them, in loops that close some, in a heap that compares the index with the
// list each time it is asked.
func TestManyOpenUpvalues(t *testing.T) {
	t.Parallel()
	cfg := Config{}
	cfg.test = cfg.testing()
	cfg.test.heapChecks = &heap.Checks{Poison: true, Stress: heap.StressMinor, Every: 100}
	r := newTestRuntime(t, cfg)
	defer r.Close()
	var src strings.Builder
	src.WriteString("function me(n) {")
	for i := range 60 {
		fmt.Fprintf(&src, "let v%d = %d;", i, i)
	}
	src.WriteString("var fs = [")
	for i := range 60 {
		fmt.Fprintf(&src, "() => v%d++,", i)
	}
	src.WriteString(`], out = 0;
		for (let j = 0; j < 5; j++) { let k = j, m = j * 2; fs.push(() => k++ + m + v7, () => m += k); if (n > 0) out += me(n - 1); }
		for (const f of fs) out += f(); for (const f of fs) out += f(); return out; }
		me(2)`)
	v, err := r.Run(compileForTest(t, src.String()))
	if err != nil {
		t.Fatal(err)
	}
	if want := 119505.0; v.Number() != want {
		t.Errorf("%v, want %v", v.Number(), want)
	}
	// Collections begin the index anew: whether it is used at all, a runtime
	// without them says.
	plain := newTestRuntime(t, Config{})
	defer plain.Close()
	if _, err := plain.Run(compileForTest(t, src.String())); err != nil {
		t.Fatal(err)
	}
	if plain.openIndex.slots == nil {
		countErrorf(t, "no frame's list was indexed")
	}
}
