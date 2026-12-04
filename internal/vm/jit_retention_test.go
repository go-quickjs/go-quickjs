//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"runtime"
	"testing"
	"time"

	"github.com/go-quickjs/go-quickjs/internal/memstat"
)

// retentionSrc has one site, new Node(i), make objects of which some are
// kept for good and the rest dropped, each dropped one holding a graph of
// its own, an array of g objects, registered with a FinalizationRegistry
// that counts the graphs collected (freed). An object made in an
// allocation of its own keeps nothing but itself: every dropped one's graph
// is collected. One made in an allocation shared with others is not freed
// while any of them lives, nor is what it points to: the graphs a kept
// object's dead neighbours hold are what retention keeps.
const retentionSrc = `
function Node(i) { this.i = i; this.graph = null; }
function Leaf(k) { this.k = k; }
function graph(g) { var a = new Array(); for (var k = 0; k < g; k++) a.push(new Leaf(k)); return a; }
var kept = [], freed = 0, made = 0;
var reg = new FinalizationRegistry(function () { freed++; });
function run(total, every, at, g) {
	for (var i = 0; i < total; i++) {
		var o = new Node(i);
		if (every === 1 || i % every === at) { kept.push(o); continue; }
		var gr = graph(g); o.graph = gr; reg.register(gr, 0); made++;
	}
}
`

// TestJITRetention runs retentionSrc's site in native code with one
// object of every 16 kept (sparse) and one of every 4 (dense) -- the kept
// one the last of its 16 or 4, never the first of a group its neighbours
// were made with -- each dropped one holding a graph of 1,000 objects; and
// with every object kept and none dropped (all, as Splay's nodes live).
// Every graph of a dropped object is collected, but for the few the
// collector has not run since; the logs are what the run took of the
// collector and the heap it left, the figures a change to where native
// code's objects are made is compared by (memstat).
func TestJITRetention(t *testing.T) {
	if testing.Short() {
		t.Skip("allocates some hundreds of megabytes")
	}
	heavyAlone(t)
	memstat.StartMarked()
	cases := []struct {
		name             string
		total, every, at int
		graph            int
	}{
		{"sparse", 4096, 16, 15, 1000},
		{"dense", 4096, 4, 3, 1000},
		{"all", 40000, 1, 0, 0},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			r := newTestRuntime(t, Config{JIT: true}.withNative(true))
			defer r.Close()
			jitDefaultsForTest(r)
			if _, err := r.Run(compileForTest(t, retentionSrc)); err != nil {
				t.Fatal(err)
			}
			runtime.GC()
			var m0 runtime.MemStats
			runtime.ReadMemStats(&m0)
			g0 := memstat.ReadGC()
			if _, err := r.Run(compileForTest(t, fmt.Sprintf("run(%d, %d, %d, %d)", c.total, c.every, c.at, c.graph))); err != nil {
				t.Fatal(err)
			}
			// The run's collections: a settling one, so that the run's last
			// cycle's marked bytes are counted (memstat.Marked).
			runtime.GC()
			time.Sleep(10 * time.Millisecond)
			gc := memstat.ReadGC().Sub(g0)
			var m1 runtime.MemStats
			runtime.ReadMemStats(&m1)
			fn, _ := r.GetProp(Obj(r.Global()), r.Intern("run"))
			if cl := fn.Object().fn().closure; !r.jitRegHas(cl) {
				t.Fatal("run has no native code: its site's objects were not native code's")
			}
			made := retentionNumber(t, r, "made")
			// The graphs' cleanups queued by the collections that find
			// them gone, and run by the runtime's next turns.
			freed := 0
			for i := 0; i < 50; i++ {
				if err := r.DrainJobs(); err != nil {
					t.Fatal(err)
				}
				if freed = retentionNumber(t, r, "freed"); freed >= made {
					break
				}
				runtime.GC()
				time.Sleep(time.Millisecond)
			}
			t.Logf("%d kept, %d graphs dropped, %d collected; live %+.1f MB after a collection; the run's gc: %v; peak RSS %.1f MB",
				c.total-made, made, freed, (float64(m1.HeapAlloc)-float64(m0.HeapAlloc))/(1<<20), gc, float64(memstat.PeakRSS())/(1<<20))
			if freed < made*9/10 {
				t.Errorf("%d of %d dropped objects' graphs collected: their neighbours keep them", freed, made)
			}
		})
	}
}

// retentionNumber is the number the global name holds.
func retentionNumber(t *testing.T, r *Runtime, name string) int {
	t.Helper()
	v, err := r.GetProp(Obj(r.Global()), r.Intern(name))
	if err != nil {
		t.Fatal(err)
	}
	return int(v.Number())
}
