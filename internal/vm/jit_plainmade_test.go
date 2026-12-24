//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
	"github.com/go-quickjs/go-quickjs/internal/jit/abi"
)

// A call Go makes without a frame from a function's own native code
// (jitGoCallPlain) -- a leaf's through Function.prototype.call, a typed
// array's construction -- is one the function has made (jitPlainMade), so
// that code that inlines the function does not leave it to an exit as one
// seldom made (jitRegFeedback's InlineExit). get's own code, held back from
// its compile for the leaf it learned, runs often enough to tell first
// (jitRegCodeRan), called by Go or natively; outer, which calls get at
// twelve sites, is then compiled once and never leaves native code at
// get's call. Unmarked, it left at each site, and was compiled 13 times, at
// each to go on after it. The same where the calls of Go read a view of get's
// level (views), in a context past the run's that no run of Go's had: read
// as a run's, it was past the runs' end.
func TestJITPlainCallsAreMade(t *testing.T) {
	t.Parallel()
	const via = `const has = Object.prototype.hasOwnProperty
		function get(o, k) { return has.call(o, k) ? o[k] : k.length }`
	const construct = `function get(o, k) { return new Uint8Array(o.a).length + k.length }`
	for _, c := range []struct {
		name, get, warm string
		views           bool
	}{
		{"via", via, "get(o, 'a')", false},
		{"native", via, "many(o, 4)", false},
		{"construct", construct, "many(o, 4)", false},
		{"construct/views", construct, "many(o, 4)", true},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			if c.views {
				jitTestSwitch(t, func(jc *jitTestConfig) {
					jc.noForcedViews, jc.topCheck = false, func(*Runtime, *abi.Context) {}
					// Every call of Go by jitHostCall, which makes them.
					jc.goCallWork = func() {}
				})
			}
			events := jitTierTraceForTest(t)
			var sites strings.Builder
			for i := range 12 {
				fmt.Fprintf(&sites, " + get(o, '%c')", 'a'+i%3)
			}
			r, run := jitTierRuntimeForTest(t, 8, c.get+`
				function many(o, n) { let s = 0; for (let i = 0; i < n; i++) s += get(o, 'a'); return s }
				function outer(o) { return 0`+sites.String()+` }
				var o = { a: 1, b: 2 }`)
			r.jitStress = jitStressConfig{}
			jitTestSwitch(t, func(jc *jitTestConfig) {
				jc.noInline = func(fn *bytecode.Function) bool { return fn.Name == "get" }
			})
			get := jitGlobalClosureForTest(r, "get")
			var l *jitEntry
			for range 1000 {
				run(c.warm)
				if l = jitLearnedForTest(r, "get"); l != nil && len(l.ssaHostsLeft) != 0 {
					if r.jitRegCodeRan(get, l) {
						break
					}
					l.learning, l.tierBudget = true, 1<<40
				}
			}
			if l == nil || len(l.ssaHostsLeft) != 1 || !r.jitRegCodeRan(get, l) {
				t.Fatalf("get's own code: %+v; want it run with one call left to Go", l)
			}
			if !jitRegCallMadeIn(l.regCallsMade, int(l.ssaHostsLeft[0])) {
				t.Errorf("get's call at %d is not marked made", l.ssaHostsLeft[0])
			}
			jitTestSwitch(t, func(jc *jitTestConfig) { jc.noInline = nil })
			for range 60 {
				run("outer(o)")
			}
			if e := jitNativeForTest(t, r, "outer"); e.ssaSerial != 1 || e.ssaStats.hosts != 0 {
				t.Errorf("outer was compiled %d times and left native code %d times, want once and never:\n%s", e.ssaSerial, e.ssaStats.hosts, jitTierLines(*events))
			}
		})
	}
}

// A construction get's own code has never made, on a path not yet taken,
// is an exit in outer, which inlines get at twelve sites. The first
// invocation of outer that takes the path at every site leaves at the
// first, which marks it made: outer is compiled once more, get called, not
// once at each site to go on after it, each time with an exit at every
// other. Every answer is the interpreter's.
func TestJITInlinedExitsCallMade(t *testing.T) {
	t.Parallel()
	inlined := jitInlinedForTest(t)
	events := jitTierTraceForTest(t)
	r, run := jitTierRuntimeForTest(t, 8, `
		function get(o, k) { if (o.z) return new Set([1, k]).size; return o[k] ? 1 : 2 }
		function many(o, n) { let s = 0; for (let i = 0; i < n; i++) s += get(o, 'a'); return s }
		function outer(o) { return 0`+strings.Repeat(" + get(o, 'a') + get(o, 'b')", 6)+` }
		var o = { a: 1, b: 2, z: 0 }`)
	r.jitStress = jitStressConfig{}
	jitTestSwitch(t, func(jc *jitTestConfig) {
		jc.noInline = func(fn *bytecode.Function) bool { return fn.Name == "get" }
	})
	for range 60 {
		run("many(o, 4)")
	}
	jitTestSwitch(t, func(jc *jitTestConfig) { jc.noInline = nil })
	for range 60 {
		run("outer(o)")
	}
	if e := jitNativeForTest(t, r, "outer"); e.ssaSerial != 1 || e.ssaStats.hosts != 0 || !slices.Contains(inlined["outer"], jitClosureForTest(t, r, "get")) {
		t.Fatalf("outer was compiled %d times and left native code %d times, or does not inline get; want once and never", e.ssaSerial, e.ssaStats.hosts)
	}
	run("o.z = 1")
	*events = nil
	for range 60 {
		run("outer(o)")
	}
	n := 0
	for _, e := range *events {
		if !e.Deopt && e.Func.Name == "outer" {
			n++
		}
	}
	if n != 1 {
		t.Errorf("outer was compiled %d times for the construction it left at, want once:\n%s", n, jitTierLines(*events))
	}
}
