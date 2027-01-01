//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"runtime"
	"slices"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
	"github.com/go-quickjs/go-quickjs/internal/heap"
	"github.com/go-quickjs/go-quickjs/internal/jit/abi"
)

// jitWaitDrainForTest drains any background JIT jobs in flight on r so
// background tests stay deterministic under race, checkptr, or gccheckmark.
func jitWaitDrainForTest(r *Runtime) {
	if r.jit == nil {
		return
	}
	for r.jit.inFlight() || len(r.jit.regBuilds) != 0 {
		r.jitDrain()
		runtime.Gosched()
	}
}

// TestJITCallFeedbackFromHandlers verifies that what the interpreter handlers
// observe at a call site (polymorphic targets, megamorphic >4 targets, and
// mixed script + built-in targets) is stored in the template's shared call
// feedback vector (closureCode.jitCallFB) and read on the very first compile,
// both on the spot and in background snapshots, idle and while marking.
func TestJITCallFeedbackFromHandlers(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	const setup = `
		function f1(x) { return x + 1 }
		function f2(x) { return x * 2 }
		function f3(x) { return (x ^ 3) | 0 }
		function f4(x) { return x - 4 }
		function f5(x) { return (x + 5) | 0 }
		var poly3 = [f1, f2, f3]
		var mega5 = [f1, f2, f3, f4, f5]
		var mixed = [f1, Math.abs]
		function runPoly(n) {
			let s = 0
			for (let i = 0; i < n; i++) s = (s + poly3[i % 3](i)) | 0
			return s
		}
		function runMega(n) {
			let s = 0
			for (let i = 0; i < n; i++) s = (s + mega5[i % 5](i)) | 0
			return s
		}
		function runMixed(n) {
			let s = 0
			for (let i = 0; i < n; i++) s = (s + mixed[(i & 31) === 0 ? 1 : 0](i - 50)) | 0
			return s
		}
	`
	want := jitInWantForTest(t, setup, "[runPoly(300), runMega(300), runMixed(300)].join(',')")
	for _, bg := range []bool{false, true} {
		for _, marking := range []bool{false, true} {
			t.Run(fmt.Sprintf("bg=%v/marking=%v", bg, marking), func(t *testing.T) {
				t.Parallel()
				nativeMarking(t, marking)
				r := newTestRuntime(t, Config{JIT: true}.withNative(true))
				defer r.Close()
				r.SetJITBackground(bg)
				if _, err := r.Run(compileForTest(t, setup)); err != nil {
					t.Fatal(err)
				}
				// Warm all three in the interpreter before compiling, then run
				// enough rounds to compile and settle (including background).
				for range 30 {
					v, err := r.Run(compileForTest(t, "[runPoly(300), runMega(300), runMixed(300)].join(',')"))
					if err != nil {
						t.Fatal(err)
					}
					if got := r.strGo(v.String()); got != want {
						t.Fatalf("got %s, want %s", got, want)
					}
					jitWaitDrainForTest(r)
				}
				if r.jitStress == (jitStressConfig{}) {
					// runPoly must have inlined all three targets from handler
					// feedback, with zero deoptimizations and zero host exits.
					runPolyReg := jitRegEntryNamedForTest(r, "runPoly")
					if runPolyReg == nil {
						t.Fatalf("runPoly has no reg entry")
					}
					for _, fn := range []string{"f1", "f2", "f3"} {
						if !slices.Contains(runPolyReg.keep.inlined, jitGlobalClosureForTest(r, fn)) {
							t.Errorf("runPoly did not inline %s from handler feedback", fn)
						}
					}
					for _, name := range []string{"runPoly", "runMega", "runMixed"} {
						e := jitCodeForTest(r, name)
						if e == nil {
							t.Fatalf("%s was not compiled", name)
						}
						beforeHosts, beforeDeopts := e.ssaStats.hosts, e.deopts
						v, err := r.Run(compileForTest(t, "[runPoly(300), runMega(300), runMixed(300)].join(',')"))
						if err != nil {
							t.Fatal(err)
						}
						if got := r.strGo(v.String()); got != want {
							t.Fatalf("steady %s: got %s, want %s", name, got, want)
						}
						if e.ssaStats.hosts != beforeHosts || e.deopts != beforeDeopts {
							t.Errorf("%s steady: hosts +%d, deopts +%d; want 0, 0",
								name, e.ssaStats.hosts-beforeHosts, e.deopts-beforeDeopts)
						}
					}
				}
			})
		}
	}
}

// TestJITCallFeedbackWeakRetention verifies that closures observed by
// jitCallFB during a turn are held weakly and collected once no longer
// reachable from the script.
func TestJITCallFeedbackWeakRetention(t *testing.T) {
	// Serial: forces collections (runtime.GC).
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	r := newTestRuntime(t, Config{JIT: true}.withNative(true))
	defer r.Close()
	r.jitStress = jitStressConfig{}
	r.SetJITWarmUp(100, 100)
	const setup = `
		function call2(a, b) { return a(1) + b(2) }
		function invoke(f, x) { return f(x) }
	`
	if _, err := r.Run(compileForTest(t, setup)); err != nil {
		t.Fatal(err)
	}
	var wp *heapWeakObj
	func() {
		v, err := r.Run(compileForTest(t, `
			(function() {
				var big = { k: 42 }
				var a = function(x) { return x + big.k }
				var b = function(x) { return x * big.k }
				invoke(a, 1)
				invoke(b, 2)
				return a
			})()
		`))
		if err != nil {
			t.Fatal(err)
		}
		wp = watchObject(r, v.Object())
	}()
	cl := jitGlobalClosureForTest(r, "invoke")
	if len(cl.jitCallFB) == 0 {
		t.Fatalf("invoke did not populate jitCallFB for polymorphic call")
	}
	for range 5 {
		r.heap.CollectMajor()
		if !wp.alive() {
			return
		}
	}
	t.Errorf("closure observed in jitCallFB was retained after becoming unreachable")
}

// TestJITPolyInlineMissGeneric verifies that an inlined polymorphic call's
// miss (both at root and inside an inlined frame) executes as a generic call
// (native through the callee's link, via jitIn, or via Go for built-ins and
// throws/stack traces) without deoptimizing or leaving native code.
func TestJITPolyInlineMissGeneric(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	const setup = `
		function f1(x) { return x + 1 }
		function f2(x) { return x * 2 }
		function f3(x) { return (x ^ 3) | 0 }
		function f4(x) { return x - 4 }
		function f5(x) { with ({}) { return x + 11 } }
		function fThrow(x) { if (x === 7) throw new RangeError("miss" + x); return x + 100 }
		function fStack(x) { return x === 5 ? new Error("st").stack.split("\n").slice(1, 4).map(l => l.trim().split(" ")[1]).join("/") : x }
		function warmF4(n) { let s = 0; for (let i = 0; i < n; i++) s = (s + f4(i)) | 0; return s }
		function rootPoly(fs, n) {
			let s = 0
			for (let i = 0; i < n; i++) s = (s + fs[i % fs.length](i)) | 0
			return s
		}
		function innerPoly(fs, i) { return fs[i % fs.length](i) }
		function wrapPoly(fs, n) {
			let s = 0
			for (let i = 0; i < n; i++) s = (s + innerPoly(fs, i)) | 0
			return s
		}
		function tryPoly(fs, n) {
			let s = 0
			for (let i = 0; i < n; i++) {
				try { s = (s + innerPoly(fs, i)) | 0 } catch (e) { s = (s + e.message.length) | 0 }
			}
			return s
		}
		function stackPoly(fs) {
			let out = ""
			for (let i = 0; i < 10; i++) out += innerPoly(fs, i) + ";"
			return out
		}
		var three = [f1, f2, f3]
		var withF4 = [f1, f2, f3, f4]
		var withF5 = [f1, f2, f3, f5]
		var withBuiltin = [f1, f2, f3, Math.abs]
		var withThrow = [f1, f2, f3, fThrow]
		var withStack = [f1, f2, f3, fStack]
	`
	queries := []string{
		`'' + rootPoly(withF4, 200)`,
		`'' + rootPoly(withF5, 200)`,
		`'' + rootPoly(withBuiltin, 200)`,
		`'' + wrapPoly(withF4, 200)`,
		`'' + wrapPoly(withF5, 200)`,
		`'' + wrapPoly(withBuiltin, 200)`,
		`'' + tryPoly(withThrow, 40)`,
		`'' + stackPoly(withStack)`,
	}
	wants := make([]string, len(queries))
	for i, q := range queries {
		wants[i] = jitInWantForTest(t, setup, q)
	}
	for _, bg := range []bool{false, true} {
		for _, marking := range []bool{false, true} {
			t.Run(fmt.Sprintf("bg=%v/marking=%v", bg, marking), func(t *testing.T) {
				t.Parallel()
				nativeMarking(t, marking)
				r := newTestRuntime(t, Config{JIT: true}.withNative(true))
				defer r.Close()
				r.SetJITBackground(bg)
				if _, err := r.Run(compileForTest(t, setup)); err != nil {
					t.Fatal(err)
				}
				jitClosureOfForTest(t, r, "f5").closureCode.jitRegRefused = true
				// Warm f4 so it already has native code, warm rootPoly /
				// wrapPoly / tryPoly / stackPoly on the 3 inlined targets,
				// then trigger one generic miss (f5) so both root and inlined
				// polymorphic sites transition to polyThrough's generic Call
				// while keeping f1, f2, f3 inlined.
				for range 30 {
					for _, s := range []string{
						`warmF4(300)`,
						`rootPoly(three, 200)`,
						`wrapPoly(three, 200)`,
						`tryPoly(three, 40)`,
						`stackPoly(three)`,
					} {
						if _, err := r.Run(compileForTest(t, s)); err != nil {
							t.Fatal(err)
						}
					}
					jitWaitDrainForTest(r)
				}
				for range 10 {
					for _, s := range []string{
						`rootPoly(withF5, 200)`,
						`wrapPoly(withF5, 200)`,
						`tryPoly(withF5, 40)`,
						`stackPoly(withF5)`,
					} {
						if _, err := r.Run(compileForTest(t, s)); err != nil {
							t.Fatal(err)
						}
					}
					jitWaitDrainForTest(r)
				}
				var rootE, wrapE *jitEntry
				var rootDeopts, wrapDeopts uint16
				var rootHosts, wrapHosts uint64
				var f4Cl *closure
				var f4Links uint64
				if r.jitStress == (jitStressConfig{}) {
					rootReg := jitRegEntryNamedForTest(r, "rootPoly")
					wrapReg := jitRegEntryNamedForTest(r, "wrapPoly")
					if rootReg == nil || wrapReg == nil {
						countSkipf(t, "rootPoly=%v wrapPoly=%v have no reg entry", rootReg, wrapReg)
					}
					for _, fn := range []string{"f1", "f2", "f3"} {
						cl := jitGlobalClosureForTest(r, fn)
						if !slices.Contains(rootReg.keep.inlined, cl) {
							countErrorf(t, "rootPoly did not inline %s", fn)
						}
						if !slices.Contains(wrapReg.keep.inlined, cl) {
							countErrorf(t, "wrapPoly did not inline %s", fn)
						}
					}
					rootE = jitCodeForTest(r, "rootPoly")
					wrapE = jitCodeForTest(r, "wrapPoly")
					if rootE == nil || wrapE == nil {
						countSkipf(t, "rootPoly=%v wrapPoly=%v not compiled", rootE, wrapE)
					}
					f4Cl = jitGlobalClosureForTest(r, "f4")
					rootDeopts, rootHosts = rootE.deopts, rootE.ssaStats.hosts
					wrapDeopts, wrapHosts = wrapE.deopts, wrapE.ssaStats.hosts
					f4Links = jitPortLinkIn(r, f4Cl)
				}
				for i, q := range queries {
					v, err := r.Run(compileForTest(t, q))
					if err != nil {
						t.Fatalf("%s: %v", q, err)
					}
					if got := r.strGo(v.String()); got != wants[i] {
						t.Errorf("%s: got %q, want %q", q, got, wants[i])
					}
				}
				if r.jitStress == (jitStressConfig{}) {
					if rootE.deopts != rootDeopts || rootE.ssaStats.hosts != rootHosts {
						countErrorf(t, "rootPoly missed with deopts +%d, hosts +%d; want 0, 0",
							rootE.deopts-rootDeopts, rootE.ssaStats.hosts-rootHosts)
					}
					if wrapE.deopts != wrapDeopts || wrapE.ssaStats.hosts != wrapHosts {
						countErrorf(t, "wrapPoly missed with deopts +%d, hosts +%d; want 0, 0",
							wrapE.deopts-wrapDeopts, wrapE.ssaStats.hosts-wrapHosts)
					}
					if got := jitPortLinkIn(r, f4Cl) - f4Links; got < 100 {
						countErrorf(t, "f4 called natively through link %d times across rootPoly+wrapPoly misses, want >= 100", got)
					}
				}
			})
		}
	}
}

// TestJITInSharedAcrossInlinedCopies verifies that a polymorphic call site
// inside a helper function inlined into multiple callers shares one
// JITInSeen table on the helper's template across all inlined and peeled
// copies, so each target is learned at most once across all copies.
func TestJITInSharedAcrossInlinedCopies(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	const setup = `
		function a(x) { let s = x; for (let i = 0; i < 1; i++) s += 1; return s }
		function b(x) { let s = x; for (let i = 0; i < 1; i++) s *= 2; return s }
		function c(x) { let s = x; for (let i = 0; i < 1; i++) s -= 3; return s }
		function d(x) { try { return x + 7 } catch (e) { return 0 } }
		var fs = [d, a, b, c]
		function helper(k, x) { const f = fs[k]; return f(x) + 1 }
		function caller1(n) {
			let s = 0
			for (let i = 0; i < n; i++) s += helper(i & 3, i)
			return s
		}
		function caller2(n) {
			let s = 0
			for (let i = 0; i < n; i++) s += helper((i + 1) & 3, i)
			return s
		}
		function prewarm() {
			let s = 0
			for (let i = 0; i < 8; i++) s += helper(i & 3, i)
			return s
		}
	`
	want1 := jitInWantForTest(t, setup, "'' + caller1(300)")
	want2 := jitInWantForTest(t, setup, "'' + caller2(300)")
	for _, bg := range []bool{false, true} {
		for _, marking := range []bool{false, true} {
			t.Run(fmt.Sprintf("bg=%v/marking=%v", bg, marking), func(t *testing.T) {
				t.Parallel()
				nativeMarking(t, marking)
				r := newTestRuntime(t, Config{JIT: true}.withNative(true))
				defer r.Close()
				r.SetJITBackground(bg)
				r.SetJITWarmUp(4, 10)
				if _, err := r.Run(compileForTest(t, setup)); err != nil {
					t.Fatal(err)
				}
				for _, name := range []string{"a", "b", "c", "prewarm"} {
					cc := jitClosureOfForTest(t, r, name).closureCode
					cc.jitRegRefused = true
					cc.jitInKnown = true
				}
				if _, err := r.Run(compileForTest(t, "prewarm()")); err != nil {
					t.Fatal(err)
				}
				for range 20 {
					v, err := r.Run(compileForTest(t, "'' + caller1(300)"))
					if err != nil {
						t.Fatal(err)
					}
					if got := r.strGo(v.String()); got != want1 {
						t.Fatalf("caller1: got %s, want %s", got, want1)
					}
					jitWaitDrainForTest(r)
				}
				learnAfter1 := r.JITInRefusals()["left: learning"]
				for range 20 {
					v, err := r.Run(compileForTest(t, "'' + caller2(300)"))
					if err != nil {
						t.Fatal(err)
					}
					if got := r.strGo(v.String()); got != want2 {
						t.Fatalf("caller2: got %s, want %s", got, want2)
					}
					jitWaitDrainForTest(r)
				}
				learnAfter2 := r.JITInRefusals()["left: learning"]
				if r.jitStress == (jitStressConfig{}) && (runtime.GOARCH == "amd64" || runtime.GOARCH == "arm64") {
					if learnAfter1 > 3 {
						t.Errorf("caller1 left: learning = %d, want <= 3", learnAfter1)
					}
					if learnAfter2 != learnAfter1 {
						t.Errorf("caller2 added %d left: learning calls (from %d to %d); want 0 since helper's JITInSeen is shared",
							learnAfter2-learnAfter1, learnAfter1, learnAfter2)
					}
					// Verify caller1 and caller2 both inlined helper and share the exact same JITInSeen pointer.
					var shared *abi.JITInSeen
					copies := 0
					for _, name := range []string{"caller1", "caller2"} {
						e := jitRegEntryNamedForTest(r, name)
						if e == nil || e.code == nil {
							t.Fatalf("%s has no code", name)
						}
						if e.inlined == 0 {
							t.Errorf("%s did not inline helper", name)
						}
						for _, st := range e.code.GoCallStates() {
							if st.JITInSeen == nil || st.Inline == 0 {
								continue
							}
							if shared == nil {
								shared = st.JITInSeen
							} else if st.JITInSeen != shared {
								t.Errorf("%s GoCallState has distinct JITInSeen %p != %p", name, st.JITInSeen, shared)
							}
							copies++
						}
					}
					if copies < 2 {
						t.Errorf("found %d inlined GoCallStates sharing helper's JITInSeen, want >= 2", copies)
					}
				}
			})
		}
	}
}

// TestJITCallFeedbackOwnClosures: a function that calls a closure it makes
// at each of its runs, at a site that calls another function too, keeps
// at that call's feedback one of those closures as one target, not one
// target more for each run's: those had made the site megamorphic within
// a few runs, before the collector found the first dead, and the call was
// never inlined after.
func TestJITCallFeedbackOwnClosures(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	both := jitBothForTest(t, `
		function other(x) { return x * 3 }
		function outer(i) { const g = x => x + i; return (i & 1 ? g : other)(1) }
		function drive(n) { let s = 0; for (let i = 0; i < n; i++) s = (s + outer(i)) | 0; return s }
	`)
	for range 6 {
		both.agree(t, `drive(300)`, `outer(7)`)
	}
	cl := jitGlobalClosureForTest(both.jit, "outer")
	if cl == nil {
		t.Fatal("no outer")
	}
	for site := range cl.jitCallFB {
		if v := cl.jitCallFB[site].view(); v.flags&jitFeedMega != 0 || v.n > 2 {
			t.Errorf("outer's call site %d: flags %#x, %d targets; want other and its closure", site, v.flags, v.n)
		}
	}
}

// TestJITCallFeedbackOwnClosureKept: the feedback of a call of a closure
// its caller makes at each of its runs keeps the closure it holds while
// that one lives, rather than a weak pointer to each run's, and a function
// of other code the call meets beside it. The native handlers' call notes
// the callees it meets (jitNoteCallMet); the Go table's notes none.
func TestJITCallFeedbackOwnClosureKept(t *testing.T) {
	// Serial: it holds the collector off, whose cycles free the closure.
	holdCollector(t)
	// A minor collection of the runtime's own does too: none is asked for.
	r := newTestRuntime(t, Config{JIT: true, test: &testConfig{heapChecks: &heap.Checks{}}}.withNative(true))
	r.jitCallThreshold, r.jitICThreshold = 1<<15, 1<<15
	r.jitStress = jitStressConfig{}
	blRun(t, r, `
		function other() { return 0 }
		function outer(i, h) { const g = () => i; i = i + 1; return (h || g)() } ""`)
	if got := blRun(t, r, `String([outer(1), outer(2), outer(3)])`); got != "2,3,4" {
		t.Fatalf("outer's answers are %s, want 2,3,4", got)
	}
	cl := jitGlobalClosureForTest(r, "outer")
	if cl == nil || len(cl.jitCallFB) == 0 {
		t.Fatal("outer has no call feedback")
	}
	held := func() (at Object, n int) {
		for i := range cl.jitCallFB {
			for _, target := range cl.jitCallFB[i].targets {
				at, n = target.obj.obj, n+1
			}
		}
		return at, n
	}
	at, n := held()
	if n != 1 {
		t.Fatalf("outer's feedback holds %d targets, want 1", n)
	}
	if got := blRun(t, r, `var s = 0; for (var i = 0; i < 50; i++) s += outer(i); String(s)`); got != "1275" {
		t.Fatalf("the loop's sum is %s, want 1275", got)
	}
	if now, n := held(); n != 1 || now != at {
		t.Errorf("after 50 calls outer's feedback holds %d targets, the last another closure (%t); want the one it held", n, now != at)
	}
	if got := blRun(t, r, `String([outer(1, other), outer(2), outer(3, other)])`); got != "0,3,0" {
		t.Fatalf("outer's answers are %s, want 0,3,0", got)
	}
	if _, n := held(); n != 2 {
		t.Errorf("outer's feedback holds %d targets, want 2: its closure and the other function", n)
	}
}

// TestJITCallFeedbackOwnClosureOneTarget: a compile takes the closure the
// feedback of a call holds (TestJITCallFeedbackOwnClosureKept) and the one
// the site's cache does, of the same code, for one target: the call learns
// one function, inlined where its closure is made, however many of its
// closures live.
func TestJITCallFeedbackOwnClosureOneTarget(t *testing.T) {
	// Serial: it holds the collector off, whose cycles free the closures.
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	holdCollector(t)
	r := newTestRuntime(t, Config{JIT: true})
	r.jitCallThreshold, r.jitICThreshold = 1<<15, 1<<15
	r.jitStress = jitStressConfig{}
	blRun(t, r, `
		function outer(i) { const g = () => i; i = i + 1; return g() }
		function drive(n) { let s = 0; for (let i = 0; i < n; i++) s += outer(i); return String(s) } ""`)
	want := blRun(t, r, `drive(40)`)
	r.jitCallThreshold, r.jitICThreshold = 1, 1
	// Six runs: drive's code, compiled first, calls outer some times before
	// outer has its own, where the Go table runs the interpreter's part.
	for range 8 {
		if got := blRun(t, r, `drive(40)`); got != want {
			t.Fatalf("drive(40) is %s with the JIT, want %s", got, want)
		}
	}
	life := jitRegLifeForTest(r, "outer")
	if life == nil {
		t.Fatal("outer has no optimized code")
	}
	if n := len(life.nativeCalls); n != 1 {
		t.Errorf("outer's call learned %d functions, want 1", n)
	}
	if e := jitGlobalClosureForTest(r, "outer").jitReg; e == nil || e.code == nil || e.inlined == 0 {
		t.Error("outer's code inlined nothing at the call")
	}
}

// jitCallFeedMegaForTest reports whether cl's call at register pc rpc has
// met more functions than its feedback holds (jitFeedMega).
func jitCallFeedMegaForTest(cl *closure, rpc int32) bool {
	w := cl.reg.rc.Code[rpc]
	return jitCallFeedOf(cl, int(w.C())).flags&jitFeedMega != 0
}

// TestJITCallFeedbackGenericMet: the native call handler's miss notes a
// built-in and a bound function a site meets, which Go's call makes
// without the site's cache taking them as targets, as generic
// (jitFeedGeneric) beside the site's script functions -- noted as the miss
// meets them (jitNoteCallMet), not in Go's call path. Met after the site's
// slot has targets, no later note of a script function has them in the
// cache before it.
func TestJITCallFeedbackGenericMet(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	r := newTestRuntime(t, Config{JIT: true}.withNative(true))
	defer r.Close()
	r.SetJITWarmUp(1<<20, 1<<20)
	const setup = `
		function f1(x) { return x + 1 }
		function f2(x) { return x * 2 }
		var fs = [f1, f2, Math.abs, f1.bind(null)]
		function run(n) { let s = 0; for (let i = 0; i < n; i++) s = (s + fs[i & 3](i - 50)) | 0; return s }
	`
	if _, err := r.Run(compileForTest(t, setup)); err != nil {
		t.Fatal(err)
	}
	v, err := r.Run(compileForTest(t, `String(run(200))`))
	if err != nil {
		t.Fatal(err)
	}
	if got := r.strGo(v.String()); got != "13074" {
		t.Fatalf("run(200) = %s, want 13074", got)
	}
	cl := jitGlobalClosureForTest(r, "run")
	var call int32 = -1
	for pc, w := range cl.reg.rc.Code {
		if jitRegCallOp(w.Op()) == bytecode.RCallMW {
			call = int32(pc)
		}
	}
	if call < 0 {
		t.Fatal("run has no call")
	}
	fb := jitCallFeedOf(cl, int(cl.reg.rc.Code[call].C()))
	if fb.flags != jitFeedGeneric || fb.n != 2 || !jitFeedOfPair(r, fb, "f1", "f2") {
		t.Errorf("run's call: flags %#x, %d targets; want generic, f1 and f2", fb.flags, fb.n)
	}
}

// jitFeedOfPair reports whether the first two targets of fb are the functions of
// the names a and b, in either order: a site's first callee is noted where the
// next one takes its place in the site's cache, so that a collection between the
// two, which lets go of the cache, has it noted at its second call.
func jitFeedOfPair(r *Runtime, fb jitCallFeedView, a, b string) bool {
	x, y := jitGlobalClosureForTest(r, a), jitGlobalClosureForTest(r, b)
	return fb.entries[0].cl == x && fb.entries[1].cl == y || fb.entries[0].cl == y && fb.entries[1].cl == x
}

// TestJITCallFeedbackThrough: a call through Function.prototype.call notes
// the functions it calls, with the call's via mark, from what its cache
// took (jitNoteCallThrough), and a built-in called so as generic.
func TestJITCallFeedbackThrough(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	r := newTestRuntime(t, Config{JIT: true}.withNative(true))
	defer r.Close()
	// Whatever QJS_JIT_STRESS says: a function compiled at its first call, with
	// a check at each back edge, runs its loop natively before the call handler
	// has met the built-in, which it is to note.
	jitDefaultsForTest(r)
	r.SetJITWarmUp(1<<20, 1<<20)
	const setup = `
		function f1(x) { return this.k + x }
		function f2(x) { return this.k * x }
		var fs = [f1, f2, f1, Math.max], o = { k: 3 }
		function run(n) { let s = 0; for (let i = 0; i < n; i++) s = (s + fs[i & 3].call(o, i)) | 0; return s }
	`
	if _, err := r.Run(compileForTest(t, setup)); err != nil {
		t.Fatal(err)
	}
	v, err := r.Run(compileForTest(t, `String(run(200))`))
	if err != nil {
		t.Fatal(err)
	}
	if got := r.strGo(v.String()); got != "30100" {
		t.Fatalf("run(200) = %s, want 30100", got)
	}
	cl := jitGlobalClosureForTest(r, "run")
	var call int32 = -1
	for pc, w := range cl.reg.rc.Code {
		if jitRegCallOp(w.Op()) == bytecode.RCallMW {
			call = int32(pc)
		}
	}
	if call < 0 {
		t.Fatal("run has no call")
	}
	fb := jitCallFeedOf(cl, int(cl.reg.rc.Code[call].C()))
	if fb.flags != jitFeedGeneric || fb.n != 2 || !fb.entries[0].via || !fb.entries[1].via || !jitFeedOfPair(r, fb, "f1", "f2") {
		t.Errorf("run's call: flags %#x, %d targets %+v; want generic, f1 and f2 through call", fb.flags, fb.n, fb.entries[:fb.n])
	}
}

// TestJITTailCallGenericFirstJumps: a call in tail position deep in the
// stack whose functions the compile knew from the site's feedback, more
// than it holds -- megamorphic, its first site Generic, that first the
// function the site met first and calls most -- jumps to that function's
// code as to the others' (mir's tail jump, windowTailJump): left out,
// every such call of it left native code to Go, never learned, as buble's
// findScope's did. Each answer is the interpreter's.
func TestJITTailCallGenericFirstJumps(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	both := jitBothForTest(t, `
		"use strict"
		function mk(f) { var C = function (k) { this.k = k }; C.prototype.step = f; return C }
		var A = mk(function stepA(x, d) { return walk(x + this.k, d) })
		var B = mk(function stepB(x, d) { return walk(x * this.k, d) })
		var C = mk(function stepC(x, d) { return walk(x - this.k, d) })
		var D = mk(function stepD(x, d) { return walk(x ^ this.k, d) })
		var E = mk(function stepE(x, d) { return walk((x | this.k) + 1, d) })
		var F = mk(function stepF(x, d) { return walk((x & this.k) + 2, d) })
		var kinds = [A, A, A, B, A, A, C, A, D, A, E, A, A, F, A, A]
		var objs = []
		for (var s = 0; s < 64; s++) objs.push(new (kinds[s & 15])(s & 7))
		function walk(x, d) { if (d === 0) return x | 0; return objs[(x + d) & 63].step(x & 1023, d - 1) }
		function run(n) { var t = 0; for (var i = 0; i < n; i++) t = (t + walk(i, 48)) | 0; return t }
	`)
	for range 12 {
		both.agree(t, `run(64)`)
	}
	hosts := both.jit.RegNativeStats().HostOps["tail_call_method_w"]
	both.agree(t, `run(64)`)
	if n := both.jit.RegNativeStats().HostOps["tail_call_method_w"] - hosts; n > 8 {
		t.Errorf("%d exits at the call in tail position in a run of 64 walks of 48 calls; want its functions' calls made natively, the first's (stepA's) too", n)
	}
}
