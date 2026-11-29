//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"strings"
	"testing"
)

// A loop whose call of h, g at every turn but turn k (at) or every turn
// from k on (from), where it is g2, leaves its code there: the code calls
// g natively, checking its function, and Go makes the call of any other,
// going on after it, where the code has no entry until Go has gone on
// there (ssa.Func's Unresumed). g and g2 have loops of their own, which
// jitNoLoopInlineForTest keeps from being inlined.
const osrStaySetup = `
	function g(x) { let s = 0; for (let i = 0; i < 3; i++) s += x; return s }
	function g2(x) { let s = 1; for (let i = 0; i < 2; i++) s += x; return s }
	function at(n, k) {
		let t = 0
		for (let i = 0; i < n; i++) {
			const h = i === k ? g2 : g
			t = (t + h(i)) | 0
			t = (t ^ i) | 0
		}
		return t
	}
	function from(n, k) {
		let t = 0
		for (let i = 0; i < n; i++) {
			const h = i >= k ? g2 : g
			t = (t + h(i)) | 0
			t = (t ^ i) | 0
		}
		return t
	}
`

// osrStayCompiles runs call alone in a runtime of its own, on the native
// handlers or the Go table and with the collector idle or marking, the
// answer the interpreter's, and returns the runtime and the tier trace's
// compiles of the function named name.
func osrStayCompiles(t *testing.T, native, marking bool, name, call string) (*Runtime, []JITTierEvent) {
	t.Helper()
	jitNoLoopInlineForTest(t)
	nativeForTest(t, native)
	if marking {
		jitMarkingForTest(t)
	}
	events := jitTierTraceForTest(t)
	r := jitAgreesForTestWith(t, jitStressConfig{}, osrStaySetup, call)
	var compiles []JITTierEvent
	for _, e := range *events {
		if !e.Deopt && e.Func.Name == name {
			compiles = append(compiles, e)
		}
	}
	return r, compiles
}

// A function called once whose loop runs long is compiled once, for its
// frame at the loop (on-stack replacement). A turn that leaves that code
// after a call Go made, where it has no entry, having taught the code what
// it is to be compiled again for -- here the call's g2 -- has that code
// compiled again with the entry, as code for the frame at the loop, and
// goes on in it: compiled again as the function's code, which nothing
// enters at its start, the frame had gone on in code no call used.
func TestJITLoopLeftCompilesTheLoopsCode(t *testing.T) {
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	for _, call := range []string{`at(200000, 199990)`, `from(200000, 150000)`} {
		name := call[:strings.IndexByte(call, '(')]
		for _, native := range []bool{true, false} {
			for _, marking := range jitMarkingModes() {
				t.Run(fmt.Sprintf("%s/native=%v/marking=%v", name, native, marking), func(t *testing.T) {
					r, compiles := osrStayCompiles(t, native, marking, name, call)
					life, re := jitNamedForTest(r, name)
					if len(compiles) != 2 || re == nil || re.code == nil || re.invalid || !re.frameOnly || re.code.HasEntry(0) {
						t.Fatalf("%s compiled %d times, want twice, each for its frame at the loop:\n%s", name, len(compiles), jitTierLines(compiles))
					}
					for k, want := range []string{"first+osr", "learned+osr"} {
						if compiles[k].Reason != want {
							t.Fatalf("%s's compile %d for %s, want %s:\n%s", name, k, compiles[k].Reason, want, jitTierLines(compiles))
						}
					}
					if len(life.resumed) != 1 || !re.code.HasEntry(re.ipc(int(life.resumed[0]))) {
						t.Fatalf("%s's code has no entry after the call: learned %v", name, life.resumed)
					}
					// Gone on in the code compiled again from the call on,
					// not in the interpreter.
					if life.goOns != 0 {
						t.Fatalf("the interpreter went on with %s %d times, want none", name, life.goOns)
					}
				})
			}
		}
	}
}

// A function called once whose loop runs long is compiled once, for its
// frame at the loop (on-stack replacement). A turn that leaves that code at
// its call of g2, where Go makes the call and the code has no entry after
// it, and teaches the code nothing (jitTestConfig's callUnlearned) goes on
// in the interpreter to the loop's back edge, which enters the same code
// again at its header, as V8's frame left inside a loop enters the code
// cached for the loop at its next JumpLoop; the entry is learned for the
// code's next compile. No compile for it: compiled again with the entry at
// once, as the function's code, it had been a compile no call entered
// (Octane's Richards' schedule, its exit a check of its contexts).
func TestJITLoopLeftReentersItsCode(t *testing.T) {
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	for _, native := range []bool{true, false} {
		for _, marking := range jitMarkingModes() {
			t.Run(fmt.Sprintf("native=%v/marking=%v", native, marking), func(t *testing.T) {
				exits := 0
				jitTestSwitch(t, func(jc *jitTestConfig) {
					jc.callUnlearned = func() bool {
						exits++
						return true
					}
				})
				r, compiles := osrStayCompiles(t, native, marking, "at", `at(200000, 150000)`)
				life, re := jitNamedForTest(r, "at")
				if exits != 1 {
					t.Fatalf("at's code left at %d calls, want one", exits)
				}
				if len(compiles) != 1 || compiles[0].Reason != "first+osr" || re == nil || re.code == nil || re.invalid || !re.frameOnly {
					t.Fatalf("at, called once, compiled %d times, want once, for its frame at the loop:\n%s", len(compiles), jitTierLines(compiles))
				}
				// The turn that left: the interpreter went on with the frame
				// once, the entry after the call learned, not compiled.
				if life.goOns != 1 || len(life.resumed) != 1 || re.code.HasEntry(re.ipc(int(life.resumed[0]))) {
					t.Fatalf("the interpreter went on with at %d times, entries learned %v; want once, one, which the code does not have", life.goOns, life.resumed)
				}
				// Entered again at its header by the check made due at once
				// for the frame that left.
				if r.jit.wentOn != 1 {
					t.Fatalf("the frame went on in the loop's code %d times after it left, want once", r.jit.wentOn)
				}
			})
		}
	}
}
