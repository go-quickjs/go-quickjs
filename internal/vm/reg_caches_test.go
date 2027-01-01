package vm

import (
	"fmt"
	"math"
	"strings"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/heap"
	"github.com/go-quickjs/go-quickjs/internal/v8bench"
)

// TestRegNativeCaches runs the micro-benchmarks, a little of each test's
// work, as register code by the native handlers and by the Go table's
// alone, and checks that the inline caches the JIT reads -- the property
// sites, the global sites' epochs, the call sites' kinds and callees --
// end up the same (RegCacheDigest): the native fast paths and the Go
// handlers they leave to fill them alike. Where the build has no native
// handlers both runs are the Go table's.
//
// The collector is held off for both runs: the layout tree's sweeps
// (sweepShapes) count the layouts whose weak transitions a collection has
// not cleared, and sweep again only once one has run, so where collections
// land decides whether dict_past_cap_inline's objects, made once the tree
// is full, find room in it -- shared layouts, a site of one entry -- or are
// given layouts of their own. A run beside other test processes, as CI's
// native boundary runs it under checkptr, had one run's collections land
// before that test and the other's not. The engine heap's major collections,
// which the records of what the program makes bring on, are held off too:
// they clear the caches of what has died, and the two runs, which allocate a
// few hundred bytes apart, had one land five layouts apart. So are its minor
// ones, which empty a site whose objects died young and leave one whose
// objects had lived through the collection before: native code takes room
// ahead for the strings it builds, so that they come at other tests in the
// two runs. What the heap counts for the records is the same in both.
func TestRegNativeCaches(t *testing.T) {
	// Serial: holds the collector (holdCollector).
	if testing.Short() {
		t.Skip("runs the micro-benchmarks twice")
	}
	holdCollector(t)
	tests, work, err := v8bench.Corpus("micro", "")
	if err != nil {
		t.Fatal(err)
	}
	var prog strings.Builder
	prog.WriteString(`if (typeof console === "undefined") globalThis.console = { log: function () {} };
if (typeof performance === "undefined") globalThis.performance = { now: function () { return 0 } };
var global_res;
`)
	prog.WriteString(tests)
	for _, w := range work {
		fmt.Fprintf(&prog, "\n;try { %s(%d) } catch (e) {}", w.Name, max(w.N/4096, 1))
	}
	text := prog.String()
	var records [2]uint64
	digest := func(native bool) string {
		cfg := nativeConfig(native)
		cfg.test.heapSteps = &heap.StepMode{Nursery: 1 << 20} // in KB
		r := newTestRuntime(t, cfg)
		defer r.Close()
		r.heap.SetMajorMinBytes(1 << 30)
		// No poll comes at a call: the native handler counts none for a
		// constructor that calls nothing, which a frame of Go's does, so that
		// the runs' polls would come at other calls, and a Set seeded where
		// one is due makes an iterator, of a layout more. That a loop of such
		// constructions stops all the same is TestConstructorLoopStops's.
		r.interruptCounter = math.MaxInt32
		if _, err := r.Run(compileForTest(t, text)); err != nil {
			t.Fatal(err)
		}
		st := r.heap.MemoryStats()
		if st.MinorGCs != 0 || st.MajorGCs != 0 {
			countFatalf(t, "native %v: %d minor and %d major collections ran", native, st.MinorGCs, st.MajorGCs)
		}
		if records[0] == 0 {
			records[0] = st.RecordBytes
		} else {
			records[1] = st.RecordBytes
		}
		return RegCacheDigest(r)
	}
	goTable, native := digest(false), digest(true)
	if records[0] != records[1] {
		countErrorf(t, "records keep %d bytes by the Go table, %d natively", records[0], records[1])
	}
	if n := strings.Count(goTable, "\n"); n < 1000 {
		countSkipf(t, "%d lines of caches: too few to tell", n)
	}
	if native != goTable {
		a, b := strings.Split(goTable, "\n"), strings.Split(native, "\n")
		for i := 0; i < len(a) && i < len(b); i++ {
			if a[i] != b[i] {
				countFatalf(t, "caches differ at line %d: the Go table's %q, native %q", i, a[i], b[i])
			}
		}
		countFatalf(t, "caches differ: %d lines by the Go table, %d natively", len(a), len(b))
	}
}
