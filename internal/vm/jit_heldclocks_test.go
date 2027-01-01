//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"runtime"
	"testing"
	"time"
)

// Two runtimes with their JIT's clocks held run one program and compile
// the same, wherever the collector runs: the first collects between the
// program's first phase and its second, the second after its end. The
// first phase leaves patterns with native code to the collector, past the
// regexp cache's 256, and the second fills the JIT's cache past its
// budget, which lets code and lives go to make room by what the JIT holds
// (makeRoom). Counted out as the collector took it, at each pattern's
// cleanup, the patterns' code had given the first runtime room the second
// had not, and the two let other code go, at other points.
func TestJITHeldClocksCompileAlikeWhereverCollected(t *testing.T) {
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	const patterns = `
		function pattern(i) {
			const re = new RegExp("q" + i + "(a|b)+c")
			return re.test("q" + i + "abac") && re.test("q" + i + "bbc") && !re.test("q" + i + "c")
		}
		let matched = 0
		for (let i = 0; i < 320; i++) matched += pattern(i) ? 1 : 0
		matched`
	traces := make([][]JITTierEvent, 2)
	var events []JITTierEvent
	jitTestSwitch(t, func(c *jitTestConfig) {
		c.tierHook = func(e JITTierEvent) { events = append(events, e) }
	})
	holdCollector(t)
	collect := func(r *Runtime) {
		host := r.jit.regexpHost
		for i := 0; i < 200 && host.Held() == host.Placed(); i++ {
			if r.heap != nil {
				r.heap.CollectMajor()
			}
			runtime.GC()
			time.Sleep(time.Millisecond)
		}
	}
	for k := range traces {
		r := jitRuntimeForTest(t, Config{JIT: true})
		r.jitCallThreshold, r.jitICThreshold = 8, 8
		r.jitStress = jitStressConfig{}
		if v, err := r.Run(compileForTest(t, patterns)); err != nil || v.Number() != 320 {
			t.Fatalf("patterns: %v, %v", v, err)
		}
		if r.jit == nil || r.jit.regexpHost == nil || r.jit.regexpHost.Placed() == 0 {
			t.Fatal("no pattern has native code: the test tests nothing")
		}
		// The second phase's room: what the first left and a little more.
		r.jitMemoryLimit = int64(r.jit.held() + 96<<10)
		events = nil
		if k == 0 {
			if collect(r); r.jit.regexpHost.Held() == r.jit.regexpHost.Placed() {
				t.Fatalf("patterns' code %d of %d placed after collections: the test tests nothing",
					r.jit.regexpHost.Held(), r.jit.regexpHost.Placed())
			}
		}
		if _, err := r.Run(compileForTest(t, jitChurnSource(6, 120))); err != nil {
			t.Fatal(err)
		}
		for i := range 6 {
			if _, err := r.Run(compileForTest(t, fmt.Sprintf("round(2, %d)", 20+i))); err != nil {
				t.Fatal(err)
			}
		}
		traces[k] = events
		if k == 1 {
			collect(r)
		}
	}
	if len(traces[0]) == 0 {
		t.Fatal("nothing compiled: the test tests nothing")
	}
	jitSameTraces(t, traces)
}
