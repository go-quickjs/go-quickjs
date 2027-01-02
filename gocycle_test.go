package quickjs_test

import (
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"runtime/metrics"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/go-quickjs/go-quickjs"
	"github.com/go-quickjs/go-quickjs/internal/apitest"
	"github.com/go-quickjs/go-quickjs/internal/gopace"
	"github.com/go-quickjs/go-quickjs/internal/hostaccess"
)

// TestGoCyclesForWhatDied has runtimes make functions of a text and let go of them, each
// in a process with a collector of its own. The functions' code and syntax trees lie on
// Go's heap, which would grow to twice what the dead ones keep there: Go's cycles find
// about as much alive as one program is, by one runtime as by six, on one CPU as on
// all. Most of them Go begins by itself, the process allocating there as it goes; those
// that are asked for alone are where a limit alone has it run (TestGoIsToldWhatDied has a
// process that allocates nothing on Go's heap). No cycle runs where the collector is off,
// and no collection is made in a runtime that is idle.
//
// It is about what major collections let go of: each cycle marks with the world stopped.
// What dies while Go marks beside it is TestDroppedWhileMarkingIsCollected's and
// TestDueWhileGoMarks's, in internal/gopace.
func TestGoCyclesForWhatDied(t *testing.T) {
	t.Parallel()
	const child = "QUICKJS_TEST_GO_CYCLES"
	if n := os.Getenv(child); n != "" {
		var busy, rounds int
		if _, err := fmt.Sscan(n, &busy, &rounds); err != nil {
			t.Fatal(err)
		}
		cyclesForWhatDied(t, busy, rounds)
		return
	}
	for _, tc := range []struct {
		name         string
		busy, rounds int
		env          []string
		most         float64 // MB that a cycle finds alive
		none         bool
		unforced     bool // only where no collections are forced: its process has none forced in any case
	}{
		{name: "one runtime", busy: 1, rounds: 600, most: 110, unforced: true},
		{name: "six runtimes", busy: 6, rounds: 100, most: 110},
		{name: "one CPU", busy: 1, rounds: 600, env: []string{"GOMAXPROCS=1"}, most: 110},
		{name: "six on one CPU", busy: 6, rounds: 200, env: []string{"GOMAXPROCS=1"}, most: 110, unforced: true},
		{name: "Go's collector off", busy: 1, rounds: 40, env: []string{"GOGC=off"}, none: true},
		{name: "a limit alone", busy: 1, rounds: 200, env: []string{"GOGC=off", "GOMEMLIMIT=200MiB"}, most: 200},
	} {
		if tc.unforced && apitest.Forced() {
			continue
		}
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if strconv.IntSize == 32 && !tc.none {
				tc.rounds *= 2 // what dies is half as large there
			}
			cmd := exec.Command(os.Args[0], "-test.run=^TestGoCyclesForWhatDied$", "-test.count=1", "-test.v")
			cmd.Env = append(os.Environ(), fmt.Sprintf("%s=%d %d", child, tc.busy, tc.rounds), "GOGC=100", "GOMEMLIMIT=off")
			// What is made during a mark of Go's counts as alive, and where others have the
			// CPUs a mark ends late: the figure would be the machine's. With the world
			// stopped it is what is alive. So it is with a limit, whose bound is on the
			// same figure; with the collector off there is no mark.
			cmd.Env = append(cmd.Env, "GODEBUG=gcstoptheworld=1")
			// It is about when collections are due: none are made to be, and
			// no heap lists its objects, on Go's. Each marks at a stroke: a mark in
			// steps, which are of so much time, keeps what the script makes until its
			// end, and that is by how fast the machine marks (TestOutrunMarksSettle).
			cmd.Env = append(cmd.Env, "QJS_GC_STRESS=", "QJS_HEAP_POISON=", "QJS_GC_IDLE=", "QJS_GC_STEPS=0")
			cmd.Env = append(cmd.Env, tc.env...)
			out, err := cmd.CombinedOutput()
			if err != nil {
				t.Fatalf("%v\n%s", err, out)
			}
			_, line, ok := strings.Cut(string(out), "for Go: ")
			var majors, cycles, asked, idle uint64
			var alive float64
			if _, err := fmt.Sscan(line, &majors, &cycles, &asked, &idle, &alive); err != nil || !ok {
				t.Fatalf("%v\n%s", err, out)
			}
			t.Logf("%d major collections, %d cycles of Go's, %d of them asked for; %.0f MB alive at most", majors, cycles, asked, alive)
			if idle != 0 {
				t.Errorf("an idle runtime made %d collections", idle)
			}
			if tc.none && cycles != 0 { // where another case has one for each ten functions at the most
				t.Errorf("%d cycles ran and %d were asked for, want none", cycles, asked)
			}
			if !tc.none && (cycles == 0 || alive > tc.most) {
				t.Errorf("%d cycles ran, and one found %.0f MB alive, want some, and at most %.0f", cycles, alive, tc.most)
			}
		})
	}
}

// TestGoIsToldWhatDied: Go's collector sets its goal by what it found alive, and what a
// major collection has let go of there since is told it, so that a cycle comes for that
// once the process has allocated as much on both heaps as lives on them, though all of it
// is the engine's: Go's own would never come. One that allocates nothing more has it when
// it is still (TestStillProcessLetsGoOfTheDead). A process of many runtimes had up to
// twice the memory at its peak where nobody told.
func TestGoIsToldWhatDied(t *testing.T) {
	// Serial: forces collections, in a process of its own.
	const child = "QUICKJS_TEST_GO_TOLD"
	if os.Getenv(child) == "" {
		cmd := exec.Command(os.Args[0], "-test.run=^TestGoIsToldWhatDied$", "-test.count=1", "-test.v")
		// Where Go stops a goroutine between two calls, to mark, it takes each word of
		// the frame there for a pointer. On 32 bits the dead layouts are 19 MB of the
		// 4 GB that a number may name, one in 224, and they lead to one another: such
		// a number keeps them all for that cycle. So here Go stops none there.
		cmd.Env = append(os.Environ(), child+"=1", "GOGC=100", "GOMEMLIMIT=off", "GODEBUG=asyncpreemptoff=1", "QJS_GC_STRESS=", "QJS_HEAP_POISON=", "QJS_GC_IDLE=", "QJS_GC_STEPS=0")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("%v\n%s", err, out)
		}
		return
	}
	rt := quickjs.New()
	defer rt.Close()
	// In arrays of a thousand: a word of the goroutine's stack that by chance names a
	// place among an array's elements, as a time may on 32 bits, keeps those
	// (docs/engine-heap-design.md, "The goroutine's stack", Chance), and not all.
	if _, err := rt.Eval(`var kept = [], more; for (let i = 0; i < 100000; i++) { if (i % 1000 === 0) kept.unshift([]); kept[0].push({["a" + i]: 1, ["b" + i]: 2}) }`); err != nil {
		t.Fatal(err)
	}
	runtime.GC()
	for gopace.Collecting() { // one asked for before is not one of those counted below
		time.Sleep(time.Millisecond)
		runtime.GC()
	}
	// Go's alone: what its own collector finds alive is what it is told of.
	figures := []metrics.Sample{{Name: "/gc/heap/live:bytes"}}
	metrics.Read(figures)
	live, begun := figures[0].Value.Uint64(), gopace.Begun()
	if _, err := rt.Eval(`kept = null`); err != nil {
		t.Fatal(err)
	}
	// Once the call is over, and on a stack with none of the words that it, or another
	// goroutine, has left there: any may name the arrays (the same section).
	collected := make(chan struct{})
	go func() {
		defer close(collected)
		clearWords()
		r := hostaccess.VM(rt)
		r.BeginUse()
		defer r.EndUse()
		apitest.Heap(rt).CollectMajor()
	}()
	<-collected
	// It lies on the engine heap alone, 100,000 objects of 24 bytes a turn, and the heap looks
	// at Go's figures each time it has allocated 4 MB.
	const turn, look = 2400 << 10, 4 << 20
	lives := live + hostaccess.VM(rt).HeapStats().OccupiedLineBytes
	for made := uint64(0); ; made += turn {
		// A cycle runs on a goroutine of its own, which waits for a CPU as others do. One
		// that began before that collection finds no less than the last.
		for gopace.Collecting() {
			time.Sleep(time.Millisecond)
		}
		if metrics.Read(figures); figures[0].Value.Uint64() <= live/2 {
			t.Logf("a cycle after %d MB, where %d lived on both heaps, has found %d MB alive on Go's, and the one before %d",
				made>>20, lives>>20, figures[0].Value.Uint64()>>20, live>>20)
			break
		}
		if made > lives+2*look {
			t.Fatalf("after most of the %d MB on Go's heap was let go of and %d MB were allocated, where %d lived on both heaps, Go has last found %d MB alive, and %d cycles were asked for",
				live>>20, made>>20, lives>>20, figures[0].Value.Uint64()>>20, gopace.Begun()-begun)
		}
		if _, err := rt.Eval(`for (let i = 0; i < 100000; i++) more = {i}`); err != nil {
			t.Fatal(err)
		}
	}
	if gopace.Begun() == begun {
		t.Error("the cycle was Go's own: none was asked for")
	}
}

// clearWords clears the 4 KB of the goroutine's stack below its caller.
//
//go:noinline
func clearWords() {
	var words [512]uint64
	runtime.KeepAlive(&words)
}

// cyclesForWhatDied has busy runtimes by turns make rounds functions each, beside one
// that is idle, and prints what came of it.
func cyclesForWhatDied(t *testing.T, busy, rounds int) {
	text := `
		var body = "";
		for (var i = 0; i < 400; i++) body += "function f" + i + "(a, b) { var c = a + b, d = c * a; return g" + i + "(c, d, a, b) + d + c; function g" + i + "(x, y, z, w) { return x + y + z + w + c + d; } }\n";
		body += "return f7(n, 2);";
		var held = [];
		function hold(n) { for (var i = 0; i < n; i++) held.push({ i: i, a: [i] }); }
		function run(n) { little(5000); return new Function("n", body)(n); }
		function little(n) { var o = []; for (var i = 0; i < n; i++) o.push({ i: i }); return o.length; }`
	open := func() *quickjs.Runtime {
		rt := quickjs.New()
		if _, err := rt.Eval(text); err != nil {
			t.Fatal(err)
		}
		return rt
	}
	// The idle one comes first, before the process has allocated as much as Go's first cycle
	// waits for: where one ends between its making and its call, it is collected as it is
	// left alone, once.
	idle := open()
	was := hostaccess.VM(idle).HeapStats().MajorGCs
	// Go's alone: how often its collector runs, and what that finds alive, is
	// what the majors are for.
	figures := []metrics.Sample{{Name: "/gc/cycles/total:gc-cycles"}, {Name: "/gc/heap/live:bytes"}}
	metrics.Read(figures)
	start := figures[0].Value.Uint64()
	var rts []*quickjs.Runtime
	for range busy {
		// What it holds has its own growth call for few major collections.
		rt := open()
		if _, err := rt.Eval(fmt.Sprintf("hold(%d)", 200_000/(1+busy/2))); err != nil {
			t.Fatal(err)
		}
		rts = append(rts, rt)
	}
	peak := uint64(0)
	for i := range rounds {
		for _, rt := range rts {
			if _, err := rt.Eval(fmt.Sprintf("run(%d)", i)); err != nil {
				t.Fatal(err)
			}
		}
		metrics.Read(figures)
		peak = max(peak, figures[1].Value.Uint64())
	}
	metrics.Read(figures)
	majors := uint64(0)
	for _, rt := range rts {
		majors += hostaccess.VM(rt).HeapStats().MajorGCs
	}
	fmt.Println("for Go:", majors, figures[0].Value.Uint64()-start, gopace.Begun(), hostaccess.VM(idle).HeapStats().MajorGCs-was, float64(peak)/(1<<20))
	for _, rt := range append(rts, idle) {
		rt.Close()
	}
}
