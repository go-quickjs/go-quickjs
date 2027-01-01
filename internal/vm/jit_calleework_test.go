//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"strings"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
)

// calleeWorkSrc's calls is a native callee of each entry, making a call of
// Go at each call; spin runs its turns in the interpreter, no code compiled
// for it (its with statement), and turn natively. An entry has n turns run
// where they are no work of the native code between two of Go's crossings:
// before the stretch calls runs in begins, in a call of Go the entry's own
// code makes, in one another native callee makes, in a generator's steps,
// and in the code that gave the frame to calls' caller by a call in tail
// position.
const calleeWorkSrc = `
var o = {a: 1, b: 2}, none = [0], hook = null;
function spin(n) { with ({}) {} var s = 0; for (var i = 0; i < n; i++) s = (s + i) | 0; return s }
function calls(x) { var s = 0; for (var i = 0; i < 4; i++) s += x.a; return s + Object.keys(x).length }
function enter(x) { var s = 0; for (var i = 0; i < 2; i++) s += i; return s + calls(x) }

function before(c, n) { with ({}) {} var s = 0; for (var j = 0; j < c; j++) { s = (s + spin(n)) | 0; s = (s + enter(o)) | 0 } return s }

function ownCall(n) { return Reflect.apply(spin, undefined, [n]) + calls(o) }
function own(c, n) { with ({}) {} var s = 0; for (var j = 0; j < c; j++) s = (s + ownCall(n)) | 0; return s }

function back(n) { return Reflect.apply(spin, undefined, [n]) }
function callee(c, n) { var s = 0; for (var j = 0; j < c; j++) s = (s + back(n) + calls(o)) | 0; return s }

function owns(c, n) { var s = 0; for (var j = 0; j < c; j++) s = (s + Reflect.apply(spin, undefined, [n]) + calls(o)) | 0; return s }

function direct(n) { var t = 0; for (var k = 0; k < 2; k++) t += k; return spin(n) + t }
function nested(c, n) { var s = 0; for (var j = 0; j < c; j++) s = (s + direct(n) + calls(o)) | 0; return s }

function* steps(n) { for (var k = 0; k < 2; k++) yield spin(n) }
function resumes(c, n) { var s = 0; for (var j = 0; j < c; j++) { for (var v of steps(n)) s = (s + v) | 0; s = (s + calls(o)) | 0 } return s }

function gives(n) { "use strict"; var s = 0; for (var i = 0; i < n; i++) s = (s + i) | 0; return given(s) }
function given(s) { "use strict"; var v = calls(o); return (v + s) | 0 }
function deep(k, n) { with ({}) { if (k === 0) return gives(n) } var v = deep(k - 1, n); return v }
function tail(c, n) { with ({}) {} var s = 0; for (var j = 0; j < c; j++) s = (s + deep(40, n)) | 0; return s }

function applied(c, n) { var s = 0; for (var j = 0; j < c; j++) s = (s + Reflect.apply(spin, undefined, [n]) + Object.keys(o).length) | 0; return s }
function loop(c, n) { var s = 0; for (var j = 0; j < c; j++) s = (s + spin(n) + Object.keys(o).length) | 0; return s }
`

// TestJITCalleeWorkSinceLastCrossing checks what a native callee's calls of
// Go are judged against (jitRegCalleeProfit's calleeWork): what ran since
// the run's native code last went on from Go. The turns each entry of
// calleeWorkSrc has run elsewhere count nothing: a call with a hundred
// times the turns credits calls the same work.
func TestJITCalleeWorkSinceLastCrossing(t *testing.T) {
	t.Parallel()
	// Counts the calls of Go that native callees make.
	collectWhenDue(t)
	for _, tc := range []struct {
		entry string
		// table and native say the entry is run with the Go table's
		// handlers and with the native ones: not own's in the table, whose
		// interpreted loop has Go make its calls; nor nested's and tail's
		// with the native ones, which run spin for the native code (jitIn),
		// and which it gives the frame, with no crossing to Go.
		table, native bool
	}{{"before", true, true}, {"own", false, true}, {"owns", true, true}, {"callee", true, true},
		{"nested", true, false}, {"resumes", true, true}, {"tail", true, false}} {
		for _, native := range []bool{true, false} {
			entry := tc.entry
			if native && !tc.native || !native && !tc.table {
				continue
			}
			t.Run(fmt.Sprintf("%s/native=%v", entry, native), func(t *testing.T) {
				t.Parallel()
				regBothMarkingParallel(t, func(t *testing.T) {
					jitTestSwitch(t, func(jc *jitTestConfig) {
						jc.noInline = func(fn *bytecode.Function) bool { return true }
					})
					r := newTestRuntime(t, Config{JIT: true}.withNative(native))
					defer r.Close()
					jitDefaultsForTest(r)
					r.SetJITWarmUp(1, 1)
					if tc.entry == "callee" && !native {
						// Each level's frame made as Go finds it, the way of
						// the calls whose levels have views.
						r.jitTest.levelFound = func(*Runtime, int, *jitRegEntry) {}
					}
					if _, err := r.Run(compileForTest(t, calleeWorkSrc)); err != nil {
						t.Fatal(err)
					}
					const c = 400
					run := func(n int) (calls, work uint64) {
						e := jitGlobalClosureForTest(r, "calls").closureCode.jitReg
						var before jitSSAStats
						if e != nil {
							before = e.life.ssaStats
						}
						fn, _ := r.GetProp(Obj(r.Global()), r.Intern(entry))
						if _, err := r.Call(fn, Undefined, []Value{Float(c), Float(float64(n))}); err != nil {
							t.Fatal(err)
						}
						e = jitGlobalClosureForTest(r, "calls").closureCode.jitReg
						if e == nil {
							return 0, 0
						}
						after := e.life.ssaStats
						return after.calleeGoCalls - before.calleeGoCalls, after.calleeWork - before.calleeWork
					}
					for range 6 {
						run(10)
					}
					fewCalls, few := run(10)
					manyCalls, many := run(1000)
					t.Logf("%d calls of Go, work %d with 10 turns; %d, %d with 1000", fewCalls, few, manyCalls, many)
					if fewCalls < c/2 || manyCalls < c/2 {
						t.Fatalf("calls made %d and %d calls of Go as a native callee, want most of %d", fewCalls, manyCalls, c)
					}
					// Four turns of calls' loop, of at most a dozen
					// instructions, and one of its caller's.
					if few*manyCalls != many*fewCalls || few == 0 || few > fewCalls*100 {
						t.Errorf("credited work %d for %d calls of Go and %d for %d, want what the native code did, the same a call, under 100", few, fewCalls, many, manyCalls)
					}
				})
			})
		}
	}
}

// TestJITCalleeWorkPastHandledStretch checks that a stretch of another
// run's native code leaves the clock a native callee's work is counted from
// as it found it (jitRunMark): entry's code has the handlers run handled
// for it (jitIn), whose turns count as the run's, and handled then calls
// inner, whose code makes a call of Go in a stretch of its own -- entered
// by Go for Reflect.apply, or by the bridge and taken over -- or quiet,
// whose code makes none, which Go enters with no native loop, before calls
// makes the next call of Go of entry's run. A clock left at that stretch's
// would credit calls what ran after it alone.
func TestJITCalleeWorkPastHandledStretch(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ name, call string }{
		{"go", "Reflect.apply(inner, undefined, [o])"}, {"unlooped", "Reflect.apply(quiet, undefined, [o])"}, {"bridge", "inner(o)"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			regBothMarkingParallel(t, func(t *testing.T) {
				jitTestSwitch(t, func(jc *jitTestConfig) {
					jc.noInline = func(fn *bytecode.Function) bool { return true }
				})
				r := newTestRuntime(t, Config{JIT: true}.withNative(true))
				defer r.Close()
				jitDefaultsForTest(r)
				r.SetJITWarmUp(1, 1)
				if _, err := r.Run(compileForTest(t, calleeWorkSrc+`
function inner(x) { var s = 0; for (var i = 0; i < 4; i++) s += x.b; return s + Object.keys(x).length }
function quiet(x) { var s = 0; for (var i = 0; i < 4; i++) s += x.b; return s }
function handled(n) { with ({}) {} var s = 0; for (var i = 0; i < n; i++) s = (s + i) | 0; return s + `+tc.call+` }
function entry(c, n) { var s = 0; for (var j = 0; j < c; j++) s = (s + handled(n) + calls(o)) | 0; return s }`)); err != nil {
					t.Fatal(err)
				}
				const c = 400
				run := func(n int) (calls, work uint64, mean int) {
					e := jitGlobalClosureForTest(r, "calls").closureCode.jitReg
					var before jitSSAStats
					if e != nil {
						before = e.life.ssaStats
					}
					fn, _ := r.GetProp(Obj(r.Global()), r.Intern("entry"))
					if _, err := r.Call(fn, Undefined, []Value{Float(c), Float(float64(n))}); err != nil {
						t.Fatal(err)
					}
					e = jitGlobalClosureForTest(r, "calls").closureCode.jitReg
					if e == nil {
						return 0, 0, 0
					}
					after := e.life.ssaStats
					return after.calleeGoCalls - before.calleeGoCalls, after.calleeWork - before.calleeWork, int(e.loopMean)
				}
				for range 6 {
					run(10)
				}
				fewCalls, few, _ := run(10)
				manyCalls, many, mean := run(1000)
				t.Logf("%d calls of Go, work %d with 10 turns; %d, %d with 1000; a turn's length %d", fewCalls, few, manyCalls, many, mean)
				if fewCalls < c/2 || manyCalls != fewCalls {
					t.Fatalf("calls made %d and %d calls of Go as a native callee, want most of %d, as many", fewCalls, manyCalls, c)
				}
				if tc.name == "unlooped" && r.JITLoopUnneeded() < c {
					t.Errorf("Go entered %d runs with no native loop, want quiet's %d a call", r.JITLoopUnneeded(), c)
				}
				if want := manyCalls * 990 * uint64(mean); many-few != want {
					countErrorf(t, "credited %d more for 990 more turns before each of %d calls of Go, want %d", many-few, manyCalls, want)
				}
			})
		})
	}
}

// TestJITCalleeWorkPastCalleeGoFinished has leaves compiled for numbers each
// given a string once, which sends it to Go to finish -- a hundred thousand
// turns of spin's -- before its native caller's code goes on (jitResumed)
// and calls calls, whose call of Go is credited none of them.
func TestJITCalleeWorkPastCalleeGoFinished(t *testing.T) {
	t.Parallel()
	const leaves = 16
	var src strings.Builder
	src.WriteString(calleeWorkSrc)
	for i := range leaves {
		fmt.Fprintf(&src, "function S%d(x, n) { var t = x; for (var k = 0; k < 2; k++) t += x; return typeof t === \"string\" ? spin(n) + %d : t }\n", i, i)
	}
	src.WriteString("function all(x, n) { var s = 0;\n")
	for i := range leaves {
		fmt.Fprintf(&src, "s = (s + S%d(x, n) + calls(o)) | 0;\n", i)
	}
	src.WriteString("return s }\nfor (var w = 0; w < 40; w++) all(w, 1)")
	regBothMarkingParallel(t, func(t *testing.T) {
		jitTestSwitch(t, func(jc *jitTestConfig) {
			jc.noInline = func(fn *bytecode.Function) bool { return true }
		})
		r := newTestRuntime(t, Config{JIT: true}.withNative(true))
		defer r.Close()
		jitDefaultsForTest(r)
		r.SetJITWarmUp(1, 1)
		if _, err := r.Run(compileForTest(t, src.String())); err != nil {
			t.Fatal(err)
		}
		st := &jitGlobalClosureForTest(r, "calls").closureCode.jitReg.life.ssaStats
		resumed, calls, work := r.jit.resumed, st.calleeGoCalls, st.calleeWork
		if _, err := r.Run(compileForTest(t, `all("x", 100000)`)); err != nil {
			t.Fatal(err)
		}
		resumed, calls, work = r.jit.resumed-resumed, st.calleeGoCalls-calls, st.calleeWork-work
		t.Logf("%d native calls Go finished, %d calls of Go of calls', work %d", resumed, calls, work)
		if resumed < leaves/2 || calls < leaves/2 {
			t.Fatalf("Go finished %d native calls and calls made %d of Go, want most of %d", resumed, calls, leaves)
		}
		if work > calls*100 {
			t.Errorf("credited work %d for %d calls of Go, want what calls did: under 100 each", work, calls)
		}
	})
}

// TestJITRunWorkSinceLastCrossing checks what the calls of Go of a run begun
// at a loop's header are judged against (jitRegRunGoProfit's runWork): what
// the run did since its code last went on from a call of Go, one judged or
// not. loop's call of spin, which Go makes for good where the handlers are
// the Go table's, is not judged, being a function's; the turns it ran were
// counted as loop's at the next call that is. applied's turns are run by a
// built-in it calls (jitCallBuiltin).
func TestJITRunWorkSinceLastCrossing(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		entry  string
		native bool
	}{{"loop", false}, {"applied", false}, {"applied", true}} {
		t.Run(fmt.Sprintf("%s/native=%v", tc.entry, tc.native), func(t *testing.T) {
			t.Parallel()
			jitRunWorkSinceLastCrossing(t, tc.entry, tc.native)
		})
	}
}

func jitRunWorkSinceLastCrossing(t *testing.T, entry string, native bool) {
	regBothMarkingParallel(t, func(t *testing.T) {
		run := func(n int) (calls, work uint64) {
			r := newTestRuntime(t, Config{JIT: true}.withNative(native))
			defer r.Close()
			jitDefaultsForTest(r)
			if _, err := r.Run(compileForTest(t, calleeWorkSrc)); err != nil {
				t.Fatal(err)
			}
			fn, _ := r.GetProp(Obj(r.Global()), r.Intern(entry))
			if _, err := r.Call(fn, Undefined, []Value{Float(20000), Float(float64(n))}); err != nil {
				t.Fatal(err)
			}
			st := &jitNativeForTest(t, r, entry).ssaStats
			return st.runGoCalls, st.runWork
		}
		fewCalls, few := run(1)
		manyCalls, many := run(100)
		t.Logf("%d calls of Go judged, work %d with a turn; %d, %d with 100", fewCalls, few, manyCalls, many)
		if fewCalls == 0 || manyCalls == 0 {
			t.Fatal("no call of Go of a run begun at the loop judged")
		}
		if few > fewCalls*100 || many > manyCalls*100 {
			t.Errorf("credited work %d for %d calls of Go and %d for %d, want what the loop's code did: under 100 each", few, fewCalls, many, manyCalls)
		}
	})
}
