package quickjs_test

import (
	"fmt"
	"runtime"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/go-quickjs/go-quickjs"
	"github.com/go-quickjs/go-quickjs/internal/hostaccess"
)

// graphHost is a host that keeps 10,000 answers, one of which leads to 20 MB.
type graphHost struct {
	rt     *quickjs.Runtime
	answer quickjs.Value // makes one,
	graph  quickjs.Value // and the one of so many MB
	kept   []quickjs.Value
	looks  chan func() // at the runtime, whether it is left alone
}

const graphSize = 20 << 20

func newGraphHost(t *testing.T, opts ...quickjs.Option) *graphHost {
	t.Helper()
	h := &graphHost{rt: quickjs.New(opts...), looks: make(chan func(), 100)}
	t.Cleanup(func() { h.rt.Close() })
	hostaccess.VM(h.rt).IdleClock(func(_ time.Duration, f func()) { h.looks <- f }, false)
	h.answer = evalIn(t, h.rt, `(i => ({ i, text: "answer " + i, items: [i] }))`)
	// The graph hangs on one array. On a 32-bit system there is one for each MB: a number on
	// the stack that is how far an object lies in the heap keeps that, for as long as it is
	// there, and by the one would keep all.
	arrays := 1
	if strconv.IntSize == 32 {
		arrays = graphSize >> 20
	}
	h.graph = evalIn(t, h.rt, fmt.Sprintf(`(mb => ({ graph: Array.from({ length: %[1]d }, () =>
		Array.from({ length: (mb << 10) / %[1]d }, (_, i) => new Array(128).fill(i))) }))`, arrays))
	for i := range 10000 {
		f, arg := h.answer, i
		if i == 5000 {
			f, arg = h.graph, graphSize>>20
		}
		v, err := f.Call(arg)
		if err != nil {
			t.Fatal(err)
		}
		h.kept = append(h.kept, v)
	}
	for range 2 { // and is known to keep each
		runtime.GC()
		h.rt.GC()
	}
	return h
}

// inUse is what the engine's heap has in use. No call of the host's is under way.
func (h *graphHost) inUse() uint64 {
	r := hostaccess.VM(h.rt)
	r.BeginUse()
	defer r.EndUse()
	s := r.Heap().MemoryStats()
	return s.OccupiedLineBytes + s.LargeObjectBytes
}

// TestHostCollectsADroppedGraph: a host that has Go collect, and then the runtime, has back
// what one dropped value of many led to, be it a small part of the heap: one given long ago,
// and one given just before, beside others that are kept; also where the calls are made in
// a function of the host's that a script waits for.
func TestHostCollectsADroppedGraph(t *testing.T) {
	// Serial: Go's collections
	for _, c := range []struct {
		name        string
		old, nested bool
		times       int // that are enough, but for a word of the stack that names it still
	}{
		{"given long ago", true, false, 1},
		{"given just before", false, false, 3},
		{"within a call, given long ago", true, true, 1},
		{"within a call, given just before", false, true, 3},
	} {
		t.Run(c.name, func(t *testing.T) {
			// Serial: Go's collections
			h := newGraphHost(t)
			if _, err := h.rt.Eval(`globalThis.own = Array.from({ length: 60 << 10 }, (_, i) => new Array(128).fill(i))`); err != nil {
				t.Fatal(err)
			}
			at := 5000
			if !c.old {
				h.kept[at] = quickjs.Value{}
				for range 2 {
					runtime.GC()
					h.rt.GC()
				}
				at = len(h.kept) + 20
				for i := range 40 {
					f, arg := h.answer, i
					if i == 20 {
						f, arg = h.graph, graphSize>>20
					}
					v, err := f.Call(arg)
					if err != nil {
						t.Fatal(err)
					}
					h.kept = append(h.kept, v)
				}
			}
			h.rt.GC()
			was := h.inUse()
			h.kept[at] = quickjs.Value{}
			collect := func() {
				runtime.GC()
				h.rt.GC()
			}
			if c.nested {
				if err := h.rt.Set("collect", collect); err != nil {
					t.Fatal(err)
				}
				collect = func() { evalIn(t, h.rt, `collect()`) }
			}
			for n := 1; ; n++ {
				collect()
				if left := h.inUse(); left <= was-graphSize*3/4 {
					t.Logf("gone after %d times, %d MB of %d are left", n, left>>20, was>>20)
					break
				} else if n > c.times {
					t.Fatalf("%d MB are in use after %d times, %d before", left>>20, n, was>>20)
				}
			}
			runtime.KeepAlive(h.kept)
		})
	}
}

// TestHostCollectsNothingItHas: Runtime.GC lets go of no value that the host still has,
// wherever that is and whenever it was given or copied, though Go marks all the while and
// other goroutines have it run cycles at the same moments. Beside each value that is kept
// others are dropped, so that what has one weak pointer is broken up and found in parts.
func TestHostCollectsNothingItHas(t *testing.T) {
	// Serial: Go's collections
	rt := quickjs.New()
	defer rt.Close()
	number := evalIn(t, rt, `(i => ({ i }))`)
	stop, cycles := make(chan struct{}), sync.WaitGroup{}
	for range 2 {
		cycles.Go(func() {
			for {
				select {
				case <-stop:
					return
				default:
					runtime.GC()
				}
			}
		})
	}
	type item struct {
		i int
		v quickjs.Value
	}
	var (
		kept   []item
		named  = map[int]quickjs.Value{}
		queued = make(chan item, 10000)
		lent   = make(chan item)
		back   = make(chan []item)
	)
	go func() { // has values in its own frame and list alone
		var own []item
		for it := range lent {
			own = append(own, it)
		}
		back <- own
	}()
	check := func(where string, i int, v quickjs.Value) {
		t.Helper()
		if n, err := v.Get("i"); err != nil || n.Int() != i {
			t.Fatalf("the value %d %s is %v, %v", i, where, n, err)
		}
	}
	n := 0
	give := func() item {
		n++
		v, err := number.Call(n)
		if err != nil {
			t.Fatal(err)
		}
		return item{n, v}
	}
	var last item
	for round := range 100 {
		for range 20 {
			kept = append(kept, give())
			give() // dropped
			it := give()
			named[it.i] = it.v
			queued <- give()
			give()
			lent <- give()
		}
		if round != 0 { // the only copy left is one made since the last call
			again := last.v
			last.v = quickjs.Value{}
			kept = append(kept, item{last.i, again})
		}
		last = give()
		if round%2 == 0 {
			runtime.GC()
		}
		rt.GC()
		check("given just before the call", last.i, last.v)
		check("of the first", kept[0].i, kept[0].v)
	}
	close(stop)
	cycles.Wait()
	for range 3 {
		runtime.GC()
		rt.GC()
	}
	close(lent)
	close(queued)
	for _, it := range <-back {
		check("of another goroutine's", it.i, it.v)
	}
	for it := range queued {
		check("in a channel", it.i, it.v)
	}
	for i, v := range named {
		check("in a map", i, v)
	}
	for _, it := range kept {
		check("in a list", it.i, it.v)
	}
	if left := hostaccess.VM(rt).Heap().HostRootsLiveCount(); left > len(kept)+len(named)+4000+100 {
		t.Errorf("%d values are held: what was dropped beside them is not gone", left)
	}
}
