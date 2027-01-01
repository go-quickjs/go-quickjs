package quickjs_test

import (
	"fmt"
	"math"
	"runtime"
	"runtime/metrics"
	"testing"
	"time"

	quickjs "github.com/go-quickjs/go-quickjs"
	"github.com/go-quickjs/go-quickjs/internal/apitest"
)

// TestDroppedValuesDoNotPileUp: a host that evaluates and drops large values, and sets
// no limit, has about as much memory in use as when Go's collector had the script's
// objects, by whose size it was paced. It had 40 times as much: Go's collector alone
// finds a value dropped, which to it is a handle of a few words, and was not asked to.
//
// The bounds, in MB, are far above what is measured, 236 at most here and up to 347 with
// values of 8 MB, since a busy machine's cycles come late: up to 704 with 12 busy
// processes on 8 CPUs and marks in steps. And they are below what the fault made
// of the strings, arrays and closures: 1,176 to 1,600 at once, 856 to 1,600 with pauses,
// 816 to 1,600 with ten held, and of eight runtimes' arrays and closures 817 and 853.
// Typed arrays, whose buffers are Go's, had up to 1,280 on 3 CPUs with three busy threads
// while the host did not wait for them, and have up to 621.
//
// A process that collects at every safepoint (apitest.Forced) pays several times as much for
// each value, and has less of them at once: of 100 values up to 72 MB with 12 busy processes
// on 8 CPUs. Where no cycle of Go's is asked for and the host waits for none it has 208 to
// 256 of the strings and up to 236 of the arrays. Of 400 it came to 712 then, below the bound
// that other processes have.
func TestDroppedValuesDoNotPileUp(t *testing.T) {
	// Serial: goes by when Go's collector runs.
	percent := []metrics.Sample{{Name: "/gc/gogc:percent"}}
	if metrics.Read(percent); percent[0].Value.Uint64() == math.MaxUint64 {
		t.Skip("Go's collector is off")
	}
	const size = 4 << 20
	for _, c := range []struct{ name, src string }{
		{"strings", fmt.Sprintf(`"x".repeat(%d)`, size)},
		{"arrays", fmt.Sprintf(`new Array(%d).fill(1.5)`, size/8)},
		{"typed arrays", fmt.Sprintf(`new Uint8Array(%d)`, size)},
		{"closures", fmt.Sprintf(`(a => () => a)(new Array(%d).fill(1.5))`, size/8)},
		{"objects", `Array.from({length: 1e4}, (_, i) => ({i, a: i + 0.5, b: i, c: i, d: i, e: i, f: i, g: i, h: i, j: i, k: i, l: i, m: i, n: i}))`},
	} {
		for _, use := range []struct {
			name           string
			runtimes, ring int
			pause          time.Duration
			most           uint64 // MB
		}{
			{"at once", 1, 0, 0, 800},
			{"with pauses", 1, 0, time.Millisecond, 400},
			{"ten held", 1, 10, 0, 800},
			{"eight runtimes", 8, 0, 0, 800},
		} {
			t.Run(c.name+"/"+use.name, func(t *testing.T) {
				// Serial: goes by when Go's collector runs.
				if testing.Short() && use.name != "at once" {
					t.Skip("allocates 1.6 GB")
				}
				// What the case before left on Go's heap is alive to its last cycle,
				// and the next is due by it.
				runtime.GC()
				runtime.GC()
				var rts []*quickjs.Runtime
				for range use.runtimes {
					rt := quickjs.New()
					defer rt.Close()
					rts = append(rts, rt)
				}
				values, limit := 400, use.most // 1.6 GB in all
				if c.name != "typed arrays" {
					values, limit = apitest.Fewer(values, 100), uint64(apitest.Fewer(int(limit), 150))
				}
				ring := make([]quickjs.Value, use.ring)
				most := uint64(0)
				for i := range values {
					v, err := rts[i%len(rts)].Eval(c.src)
					if err != nil {
						t.Fatal(err)
					}
					if use.ring != 0 {
						ring[i%len(ring)] = v
					}
					inUse := uint64(0)
					for _, rt := range rts {
						st := apitest.Heap(rt).MemoryStats()
						inUse += st.OccupiedLineBytes + st.SmallAllocatedSinceGC + st.LargeObjectBytes + st.GoExternalBytes
					}
					most = max(most, inUse)
					time.Sleep(use.pause)
				}
				t.Logf("%d MB in use at most", most>>20)
				if most > limit<<20 {
					t.Errorf("%d MB in use, %d at most wanted", most>>20, limit)
				}
			})
		}
	}
}

// TestDroppedValuesBesideALargeGoHeap is TestDroppedValuesDoNotPileUp where the host has
// 256 MB of its own alive on Go's heap, whose next cycle is due by that, and takes long.
// The values may come to as much as that meanwhile, as they did on Go's heap, and the
// host is held up for them some milliseconds at a time.
//
// Major collections that mark in steps, as they do by default, are where this went wrong
// last: another cycle of Go's ran before the mark that a first had been the reason for came
// to its end, and all that was alive then was taken for kept (TestDroppedWhileAMarkIsOpenIsNotKept).
// On 3 CPUs with three busy threads of others it had 503 to 877 MB in use at most, and has
// 373 to 602, as at a stroke (QJS_GC_STEPS=0), 373 to 709.
func TestDroppedValuesBesideALargeGoHeap(t *testing.T) {
	// Serial: goes by when Go's collector runs.
	if testing.Short() {
		t.Skip("takes a gigabyte")
	}
	percent := []metrics.Sample{{Name: "/gc/gogc:percent"}}
	if metrics.Read(percent); percent[0].Value.Uint64() != 100 {
		t.Skip("goes by GOGC=100")
	}
	type node struct{ a, b, c, d *node }
	var tree func(depth int) *node
	tree = func(depth int) *node {
		if depth == 0 {
			return new(node)
		}
		return &node{a: tree(depth - 1), b: tree(depth - 1)}
	}
	own := tree(22)
	runtime.GC()
	rt := quickjs.New()
	defer rt.Close()
	most := uint64(0)
	for range 400 {
		if _, err := rt.Eval(`new Array(1e6).fill(1.5)`); err != nil {
			t.Fatal(err)
		}
		st := apitest.Heap(rt).MemoryStats()
		most = max(most, st.OccupiedLineBytes+st.SmallAllocatedSinceGC+st.LargeObjectBytes)
	}
	runtime.KeepAlive(own)
	st := apitest.Heap(rt).MemoryStats()
	t.Logf("%d MB in use at most, %d waits, the longest %v", most>>20, st.CatchUps, time.Duration(st.WaitedMost))
	if most > 800<<20 {
		t.Errorf("%d MB in use, 800 at most wanted", most>>20)
	}
	if st.CatchUps != 0 && time.Duration(st.WaitedMost) > 500*time.Millisecond {
		t.Errorf("waited %v at a time, 10 ms and what the machine adds wanted", time.Duration(st.WaitedMost))
	}
}
