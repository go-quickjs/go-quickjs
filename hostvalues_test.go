package quickjs_test

import (
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"runtime/metrics"
	"strings"
	"testing"

	"github.com/go-quickjs/go-quickjs"
	"github.com/go-quickjs/go-quickjs/internal/hostaccess"
)

// TestHostsValuesHaveALimit: a host that is given value after value, by making them or by
// reading what a script has, and lets go of nearly all of them, has Go's cycles and the
// engine's collections as often as what they cost together calls for, be it a cell of 48
// bytes each or what they lead to. Each host is a process with a collector of its own. Where
// none is asked for by what the values cost, the one has some 130 MB at the most and the
// other 100. Values come in more ways than these two, as a string or an element that is read
// or as a callback's argument, and by those the same count goes up: that it does, for each
// way, is TestEveryWayAValueComesIsCounted's.
func TestHostsValuesHaveALimit(t *testing.T) {
	t.Parallel()
	const child = "QUICKJS_TEST_HOST_VALUES"
	if kind := os.Getenv(child); kind != "" {
		t.Logf("has: %s", hostOfValues(t, kind))
		return
	}
	for _, tc := range []struct {
		kind string
		cpus int
		most uint64 // MB of both heaps
	}{
		{"make", 1, 90},
		{"object", 4, 75},
	} {
		t.Run(fmt.Sprintf("%s, %d CPUs", tc.kind, tc.cpus), func(t *testing.T) {
			// Serial: how early a cycle marks is by the CPUs there are for it.
			var peak, cycles, majors uint64
			for try := range 3 { // one that was given none for long has more
				cmd := exec.Command(os.Args[0], "-test.run=^TestHostsValuesHaveALimit$", "-test.count=1", "-test.v")
				cmd.Env = append(os.Environ(), child+"="+tc.kind, fmt.Sprint("GOMAXPROCS=", tc.cpus), "GOGC=100", "GOMEMLIMIT=off",
					"GODEBUG=", "QJS_GC_STRESS=", "QJS_HEAP_POISON=", "QJS_GC_IDLE=", "QJS_GC_STEPS=")
				out, err := cmd.CombinedOutput()
				if err != nil {
					t.Fatalf("%v\n%s", err, out)
				}
				_, line, _ := strings.Cut(string(out), "has: ")
				if _, err := fmt.Sscan(line, &peak, &cycles, &majors); err != nil {
					t.Fatalf("%v\n%s", err, out)
				}
				t.Logf("try %d: %d MB at most, %d cycles of Go's, %d major collections", try, peak, cycles, majors)
				if peak <= tc.most {
					return
				}
			}
			t.Errorf("%d MB at most, want %d", peak, tc.most)
		})
	}
}

// hostOfValues is a host that is given three million values of a kind and keeps one in 32,
// the last 20,000 of them. It returns the most that both heaps had, in MB, how many cycles
// Go's collector made, and how many major collections the engine's.
func hostOfValues(t *testing.T, kind string) string {
	rt := quickjs.New()
	defer rt.Close()
	get := func(v quickjs.Value, err error) quickjs.Value {
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
	next := rt.NewObject
	if kind == "object" { // that a script has
		o := get(rt.Eval(`({ object: { a: 1 } })`))
		next = func() quickjs.Value { return get(o.Get(kind)) }
	}
	figures := []metrics.Sample{{Name: "/memory/classes/total:bytes"}, {Name: "/memory/classes/heap/released:bytes"}, {Name: "/gc/cycles/total:gc-cycles"}}
	heap, peak := hostaccess.VM(rt).Heap(), uint64(0)
	kept := make([]quickjs.Value, 20000)
	for i := range 3000000 {
		if v := next(); i%32 == 0 {
			kept[i/32%len(kept)] = v
		}
		if i%2048 == 0 {
			metrics.Read(figures)
			peak = max(peak, figures[0].Value.Uint64()-figures[1].Value.Uint64()+heap.MemoryStats().CommittedHeapBytes)
		}
	}
	runtime.KeepAlive(kept)
	return fmt.Sprint(peak>>20, figures[2].Value.Uint64(), heap.MemoryStats().MajorGCs)
}
