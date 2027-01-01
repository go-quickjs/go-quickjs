package quickjs_test

import (
	"fmt"
	"os"
	"os/exec"
	"runtime/metrics"
	"strconv"
	"strings"
	"testing"

	"github.com/go-quickjs/go-quickjs"
	"github.com/go-quickjs/go-quickjs/internal/hostaccess"
)

// TestMajorsForGo has runtimes make functions of a text and let go of them,
// each in a process with a collector of its own, and looks at the major
// collections that come before Go's cycles: some do, no more than the cycles
// there are, by whichever runtimes have the most to let go of; none in one that
// is idle or makes little, though there be a hundred, nor where Go's collector is off, with a limit or
// without; and as many on one CPU.
func TestMajorsForGo(t *testing.T) {
	t.Parallel()
	const child = "QUICKJS_TEST_MAJORS_FOR_GO"
	if n := os.Getenv(child); n != "" {
		var busy, rounds int
		if _, err := fmt.Sscan(n, &busy, &rounds); err != nil {
			t.Fatal(err)
		}
		majorsForGo(t, busy, rounds)
		return
	}
	for _, tc := range []struct {
		name         string
		busy, rounds int
		env          []string
		none         bool
	}{
		{name: "one runtime", busy: 1, rounds: 600},
		{name: "many runtimes", busy: 6, rounds: 100},
		{name: "a hundred with little each", busy: 100, rounds: 2, none: true},
		{name: "one CPU", busy: 1, rounds: 600, env: []string{"GOMAXPROCS=1"}},
		{name: "many on one CPU", busy: 6, rounds: 200, env: []string{"GOMAXPROCS=1"}},
		{name: "Go's collector off", busy: 1, rounds: 40, env: []string{"GOGC=off"}, none: true},
		{name: "a limit alone", busy: 1, rounds: 200, env: []string{"GOGC=off", "GOMEMLIMIT=200MiB"}, none: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if strconv.IntSize == 32 && !tc.none {
				tc.rounds *= 2 // what dies is half as large there
			}
			cmd := exec.Command(os.Args[0], "-test.run=^TestMajorsForGo$", "-test.count=1", "-test.v")
			cmd.Env = append(os.Environ(), fmt.Sprintf("%s=%d %d", child, tc.busy, tc.rounds), "GOGC=100", "GOMEMLIMIT=off", "GODEBUG=")
			// It is about when collections are due: none are made to be, and
			// no heap lists its objects, on Go's.
			cmd.Env = append(cmd.Env, "QJS_GC_STRESS=", "QJS_HEAP_POISON=", "QJS_GC_IDLE=")
			if strings.Contains(os.Getenv("QJS_GC_STEPS"), "every=") {
				cmd.Env = append(cmd.Env, "QJS_GC_STEPS=1")
			}
			cmd.Env = append(cmd.Env, tc.env...)
			out, err := cmd.CombinedOutput()
			if err != nil {
				t.Fatalf("%v\n%s", err, out)
			}
			_, line, ok := strings.Cut(string(out), "for Go: ")
			var majors, cycles, least, most, others uint64
			var peak float64
			if _, err := fmt.Sscan(line, &majors, &cycles, &least, &most, &others, &peak); err != nil || !ok {
				t.Fatalf("%v\n%s", err, out)
			}
			t.Logf("%d major collections for %d cycles of Go's, %d to %d a runtime; %.0f MB alive at most", majors, cycles, least, most, peak)
			switch {
			case others != 0:
				t.Errorf("runtimes with little to let go of made %d", others)
			case tc.none && majors != 0:
				t.Errorf("%d, want none", majors)
			case !tc.none && majors == 0 && strconv.IntSize == 64:
				// On a 32-bit machine a run now and then has none.
				t.Error("none")
			case majors > cycles:
				t.Errorf("%d for %d cycles", majors, cycles)
			}
		})
	}
}

// majorsForGo has busy runtimes by turns make rounds functions each, beside one
// that is idle and one that makes little, and prints what came of it.
func majorsForGo(t *testing.T, busy, rounds int) {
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
	idle, small := open(), open()
	peak := uint64(0)
	for i := range rounds {
		for _, rt := range rts {
			if _, err := rt.Eval(fmt.Sprintf("run(%d)", i)); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := small.Eval("little(2000)"); err != nil {
			t.Fatal(err)
		}
		metrics.Read(figures)
		peak = max(peak, figures[1].Value.Uint64())
	}
	made := func(rt *quickjs.Runtime) uint64 { return hostaccess.VM(rt).HeapStats().MajorsForGo }
	sum, least, most := uint64(0), ^uint64(0), uint64(0)
	for _, rt := range rts {
		n := made(rt)
		sum, least, most = sum+n, min(least, n), max(most, n)
	}
	metrics.Read(figures)
	fmt.Println("for Go:", sum, figures[0].Value.Uint64()-start, least, most, made(idle)+made(small), float64(peak)/(1<<20))
	for _, rt := range append(rts, idle, small) {
		rt.Close()
	}
}
