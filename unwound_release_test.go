package quickjs_test

import (
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"testing"

	quickjs "github.com/go-quickjs/go-quickjs"
	"github.com/go-quickjs/go-quickjs/internal/hostaccess"
	"github.com/go-quickjs/go-quickjs/internal/jit"
)

// unwoundReleaseChild marks TestUnwoundRuntimeGivesItsMemoryBack's process.
const unwoundReleaseChild = "QUICKJS_TEST_UNWOUND_RELEASE"

// TestUnwoundRuntimeGivesItsMemoryBack checks that a runtime whose script a
// panic or a goroutine's exit unwound, deep in calls native code made, gives
// back its stack, its frames and its compiled code when it is closed, as one
// whose script ended normally does, though the host keeps a function of it,
// and with it closures over variables of the frames unwound; and that one
// closed by a deferred Close of the function that panicked does so as the
// call ends. A process of its own runs it, which counts its executable
// memory and its heap.
func TestUnwoundRuntimeGivesItsMemoryBack(t *testing.T) {
	// Serial: it forces collections and measures the heap, in the process it
	// starts.
	if os.Getenv(unwoundReleaseChild) == "" {
		cmd := exec.Command(os.Args[0], "-test.run=^TestUnwoundRuntimeGivesItsMemoryBack$", "-test.v")
		cmd.Env = append(os.Environ(), unwoundReleaseChild+"=1")
		out, err := cmd.CombinedOutput()
		if err != nil || !strings.Contains(string(out), "--- PASS: TestUnwoundRuntimeGivesItsMemoryBack") {
			t.Fatalf("%v\n%s", err, out)
		}
		t.Logf("%s", out)
		return
	}
	const runtimes = 16
	measure := func() (mapped, heap int64) {
		var m runtime.MemStats
		for range 4 {
			runtime.GC()
		}
		runtime.ReadMemStats(&m) // Go's alone: the engine's heaps are asked for below
		return jit.MappedBytes(), int64(m.HeapAlloc)
	}
	// run has a runtime's script end under down's levels as end says, and
	// closes it, keeping a function that captured a variable of each level.
	run := func(jitted bool, end string) quickjs.Value {
		opts := []quickjs.Option{}
		turns := 100
		if jitted {
			turns = 3000 // it is compiled by then
			opts = append(opts, quickjs.WithJIT(), quickjs.WithJITBackground(false))
		}
		rt := quickjs.New(opts...)
		armed := false
		rt.Set("end", func(r *quickjs.Runtime) int {
			if !armed {
				return 0
			}
			switch end {
			case "panic":
				panic("the host's")
			case "exit":
				runtime.Goexit()
			case "close":
				defer r.Close()
				panic("the host's")
			}
			return 0
		})
		if _, err := rt.Eval(fmt.Sprintf(`
			var kept = [];
			function leaf(n) { return end() + n }
			function down(n, a) { return n === 0 ? leaf(a) : down(n - 1, a) + 1 }
			function level(n, a) {
				let mine = a + n;
				kept.push(() => mine += n);
				if (kept.length > 100) kept.length = 0;
				const r = n === 0 ? down(20, a) : level(n - 1, a);
				return r + mine;
			}
			function run() { return level(20, 1) }
			for (var i = 0; i < %d; i++) run()`, turns)); err != nil {
			t.Fatal(err)
		}
		if st := hostaccess.VM(rt).JITStats(); jitted && st.Budget != 0 && st.Entries == 0 {
			t.Errorf("no native code ran: %+v", st)
		}
		fn, err := rt.Get("run")
		if err != nil {
			t.Fatal(err)
		}
		armed = true
		done := make(chan struct{})
		go func() {
			defer close(done)
			defer func() { recover() }()
			fn.Call()
		}()
		<-done
		engine := hostaccess.VM(rt)
		rt.Close()
		if engine != nil && !engine.HeapClosed() {
			t.Errorf("jit %v, %s: the engine's heap is kept", jitted, end)
		}
		return fn
	}
	for _, jitted := range []bool{false, true} {
		if jitted && !jit.Supported() {
			continue // the build has no JIT: it would be the first again
		}
		var normal int64
		for _, end := range []string{"normal", "panic", "exit", "close"} {
			mapped0, heap0 := measure()
			var kept []quickjs.Value
			for range runtimes {
				kept = append(kept, run(jitted, end))
			}
			mapped1, heap1 := measure()
			mapped, heap := mapped1-mapped0, (heap1-heap0)/runtimes
			t.Logf("jit %v, %s: %d KB of code mapped, %d KB of heap a runtime", jitted, end, mapped>>10, heap>>10)
			if end == "normal" {
				normal = heap
			} else if heap > normal+256<<10 {
				t.Errorf("jit %v, %s: %d KB of heap a runtime closed, %d KB after a normal end", jitted, end, heap>>10, normal>>10)
			}
			if mapped > 0 {
				t.Errorf("jit %v, %s: %d KB of code stay mapped", jitted, end, mapped>>10)
			}
			for _, fn := range kept {
				if _, err := fn.Call(); err != quickjs.ErrClosed {
					t.Fatalf("a closed runtime's function: %v", err)
				}
			}
			runtime.KeepAlive(kept)
		}
	}
}
