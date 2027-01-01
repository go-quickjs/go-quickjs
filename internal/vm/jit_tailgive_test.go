//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"runtime"
	"strings"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
	"github.com/go-quickjs/go-quickjs/internal/jit/ssa"
)

// tailGiveSrc has two strict functions call each other in tail position
// far deeper than tailCallDepth, from a loop: past the depth, the frame Go
// entered one's code with is given to the other's at each call, in place.
//
// deep recurses 40 frames in the interpreter -- a with statement, which no
// code is compiled for -- before it calls even, whose frame Go enters its
// code with past tailCallDepth, on every other turn of run's loop; on the
// others even is called shallow in the stack, where the calls are ordinary
// calls, their callees learned.
const tailGiveSrc = `
function even(n) { "use strict"; return n === 0 ? 1 : odd(n - 1) }
function odd(n) { "use strict"; return n === 0 ? 0 : even(n - 1) }
function deep(d, n) { with ({}) { if (d === 0) return even(n) } var v = deep(d - 1, n); return v }
function run(k) { var s = 0; for (var j = 0; j < k; j++) s = (s + deep(j & 2 ? 40 : 0, 1024 + (j & 1))) | 0; return s }
`

// tailGiveHosts runs entry(k) n times on each of rts, checks its answer,
// and returns the host exits the first runtime's native code took at
// calls in tail position meanwhile, and its entries.
func tailGiveHosts(t *testing.T, rts [2]*Runtime, entry string, k, n int, want string) (exits, entries uint64) {
	t.Helper()
	r := rts[0]
	before := r.RegNativeStats()
	for i, rt := range rts {
		fn, _ := rt.GetProp(Obj(rt.Global()), rt.Intern(entry))
		for range n {
			v, err := rt.Call(fn, Undefined, []Value{Float(float64(k))})
			if got := regNativeShow(rt, v, err); got != want {
				t.Fatalf("runtime %d: %s(%d) gave %q, want %s", i, entry, k, got, want)
			}
		}
	}
	after := r.RegNativeStats()
	for op, m := range after.HostOps {
		if strings.HasPrefix(op, "tail_call") {
			exits += m - before.HostOps[op]
		}
	}
	return exits, after.Entries - before.Entries
}

// TestJITTailGivesRunFrame checks that a call in tail position past
// tailCallDepth, in the frame Go entered the code with, of another
// function's code gives the frame to that code natively (jitRegTailTo):
// once both are compiled, two functions calling each other 1,024 deep
// leave native code at no such call. Before, each level left there for
// Go, which gave the frame in place and entered the callee's code again,
// about four instructions later to leave again: 974 such exits a call of
// run, and both functions judged slow for it, the interpreter running
// them from then on.
func TestJITTailGivesRunFrame(t *testing.T) {
	t.Parallel()
	test := func(t *testing.T) {
		rts := regNativeRuntimes(t, tailGiveSrc)
		tailGiveHosts(t, rts, "run", 8, 20, "4")
		exits, _ := tailGiveHosts(t, rts, "run", 8, 10, "4")
		// 40 of the 80 recursions deep, each past tailCallDepth a call in
		// tail position at every level: one in interruptCheckInterval of
		// them leaves, for Go to check the runtime's interrupt.
		if calls := 40 * (1024 - tailCallDepth); exits > uint64(calls/(interruptCheckInterval-1)+2) {
			countErrorf(t, "10 runs of 8 recursions 1,024 deep left native code at %d calls in tail position, want at most one in %d of %d", exits, interruptCheckInterval, calls)
		}
		for _, name := range []string{"even", "odd"} {
			fn, _ := rts[0].GetProp(Obj(rts[0].Global()), rts[0].Intern(name))
			e := rts[0].objFn(fn.Object()).closure.closureCode.jitReg
			if e == nil || e.code == nil || e.life.entrySlow {
				countErrorf(t, "%s not compiled, or judged slow", name)
			}
		}
	}
	t.Run("native", func(t *testing.T) { regBothMarking(t, test) })
	t.Run("nonative", func(t *testing.T) {
		nativeForTest(t, false)
		regBothMarking(t, test)
	})
}

// tailGiveCasesSrc are calls in tail position past tailCallDepth that give
// a frame Go entered to another function's code, each behind a recursion
// of the interpreter's (a with statement's), as in tailGiveSrc.
const tailGiveCasesSrc = tailGiveSrc + `
function boom() { "use strict"; throw new Error("boom") }
function sEven(n) { "use strict"; if (n === 0) return boom(); return sOdd(n - 1) }
function sOdd(n) { "use strict"; if (n === 0) { var e = new Error("odd"); return e.stack } return sEven(n - 1) }
function deepS(d, n) { with ({}) { if (d === 0) { try { return sEven(n) } catch (e) { return e.stack } } } var v = deepS(d - 1, n); return v }
function tEven(n) { "use strict"; if (n <= 3) throw new RangeError("at " + n); return tOdd(n - 1) }
function tOdd(n) { "use strict"; return tEven(n - 1) }
function deepT(d, n) { with ({}) { if (d === 0) { try { return tEven(n) } catch (e) { return e.name + ":" + e.message } } } var v = deepT(d - 1, n); return v }
var obj = { k: 7, ev(n) { "use strict"; return n === 0 ? this.k : this.od(n - 1) }, od(n) { "use strict"; return n === 0 ? -this.k : this.ev(n - 1) } };
function deepM(d, n) { with ({}) { if (d === 0) return obj.ev(n) } var v = deepM(d - 1, n); return v }
function aOne(n) { "use strict"; return n === 0 ? 0 : aTwo(n - 1) }
function aTwo(n, x) { "use strict"; return x !== undefined ? -1 : n === 0 ? 1 : aOne(n - 1, 5, 6) }
function deepA(d, n) { with ({}) { if (d === 0) return aOne(n) } var v = deepA(d - 1, n); return v }
function dA(n, o) { "use strict"; return n === 0 ? o.v : dB(n - 1, o) }
function dB(n, o) { "use strict"; return n === 0 ? o.v + 1 : dA(n - 1, o) }
function deepD(d, n, o) { with ({}) { if (d === 0) return dA(n, o) } var v = deepD(d - 1, n, o); return v }
function nA(n) { "use strict"; if (n === 0) { var x = Reflect.apply(deep, undefined, [40, 1024]); return x + 10 } return nB(n - 1) }
function nB(n) { "use strict"; if (n === 0) { var x = Reflect.apply(deep, undefined, [40, 1025]); return x + 20 } return nA(n - 1) }
function deepN(d, n) { with ({}) { if (d === 0) return nA(n) } var v = deepN(d - 1, n); return v }
function lA(n) { "use strict"; var s = 0; for (var i = 0; i < 40; i++) s += i; return n === 0 ? s : lB(n - 1) }
function lB(n) { "use strict"; return n === 0 ? -1 : lA(n - 1) }
function deepL(d, n) { with ({}) { if (d === 0) return lA(n) } var v = deepL(d - 1, n); return v }
function rA(n) { "use strict"; return n === 0 ? 0 : rB(n - 1) }
function rB(n) { return n === 0 ? 1 : rA(n - 1) }
function deepR(d, n) { with ({}) { if (d === 0) return rA(n) } var v = deepR(d - 1, n); return v }
function aaA(n) { "use strict"; return n === 0 ? 0 : aaB(n - 1) }
function aaB(n) { "use strict"; return arguments.length !== 1 ? -1 : n === 0 ? 1 : aaA(n - 1) }
function deepAA(d, n) { with ({}) { if (d === 0) return aaA(n) } var v = deepAA(d - 1, n); return v }
function oA(n, k) { "use strict"; var s = 0; for (var i = 0; i < k; i++) s += i; return n === 0 ? s : oB(n - 1, k) }
function oB(n, k) { "use strict"; return n === 0 ? -1 : oA(n - 1, 0) }
function warmO(k) { var s = 0; for (var j = 0; j < k; j++) s += oB(0, 0); return s }
function deepO(d, n, k) { with ({}) { if (d === 0) return oA(n, k) } var v = deepO(d - 1, n, k); return v }
function gOne(n, k, h) { "use strict"; return n === 0 ? 0 : gTwo(n - 1, k, h) }
function gTwo(n, k, h) { "use strict"; var v = n % 64 === 9 ? h(k) : 0; return n === 0 ? v + k : gOne(n - 1, k, h) }
function gH(k) { var s = 0; for (var i = 0; i < k; i++) s += i; return s }
function gH2(k) { var a = [1]; for (var i = 0; i < k; i++) a.push(i); return a.length }
function deepG(d, n, k, h) { with ({}) { if (d === 0) return gOne(n, k, h) } var v = deepG(d - 1, n, k, h); return v }
function shallowG(k) { var s = ""; for (var j = 0; j < k; j++) s += deepG(0, 200 + (j & 1), 1, gH) + ";"; return s }
function bothG(k, c, two) { var s = ""; for (var j = 0; j < k; j++) s += deepG(j & 2 ? 40 : 0, 200 + (j & 1), c, two ? gH2 : gH) + ";"; return s }
function deepAG(d, n) { with ({}) { if (d === 0) return Reflect.apply(aOne, undefined, [n]) } var v = deepAG(d - 1, n); return v }
function deepRG(d, n) { with ({}) { if (d === 0) return Reflect.apply(rA, undefined, [n]) } var v = deepRG(d - 1, n); return v }
function deepAAG(d, n) { with ({}) { if (d === 0) return Reflect.apply(aaA, undefined, [n]) } var v = deepAAG(d - 1, n); return v }
function shallow(name, k) { var f = globalThis[name], s = ""; for (var j = 0; j < k; j++) s += f(0, 200 + (j & 1)) + ";"; return s }
function both(name, k) { var f = globalThis[name], s = ""; for (var j = 0; j < k; j++) s += f(j & 2 ? 40 : 0, 200 + (j & 1)) + ";"; return s }
function shallowD(k) { var o = { v: 1 }, s = ""; for (var j = 0; j < k; j++) s += deepD(0, 200 + (j & 1), o) + ";"; return s }
function bothD(k, w) { var o = w ? { w: 0, v: 2 } : { v: 1 }, s = ""; for (var j = 0; j < k; j++) s += deepD(j & 2 ? 40 : 0, 200 + (j & 1), o) + ";"; return s }
`

// tailGiveRun calls src's global entry with args on both of rts and checks
// that the runtime with the JIT answers as the one without, returning the
// answer and the frames the first gave natively meanwhile (TailsGiven).
func tailGiveRun(t *testing.T, rts [2]*Runtime, entry string, args ...any) (string, uint64) {
	t.Helper()
	before := rts[0].RegNativeStats().TailsGiven
	var got [2]string
	for i, rt := range rts {
		fn, _ := rt.GetProp(Obj(rt.Global()), rt.Intern(entry))
		rargs := make([]Value, len(args))
		for j, a := range args {
			switch x := a.(type) {
			case Value:
				rargs[j] = x
			case string:
				rargs[j] = Str(rt.newString(x))
			default:
				panic("unexpected arg type")
			}
		}
		v, err := rt.Call(fn, Undefined, rargs)
		got[i] = regNativeShow(rt, v, err)
	}
	if got[0] != got[1] {
		t.Fatalf("%s: with the JIT %q, without %q", entry, got[0], got[1])
	}
	return got[0], rts[0].RegNativeStats().TailsGiven - before
}

// tailGoEntries is how many times Go entered optimized code in r, of any
// kind (JITGoEntries): what a test of the frame Go entered a function's
// code with asserts its run made, so that it fails where its premise is
// gone rather than pass on frames native code made.
func tailGoEntries(r *Runtime) uint64 {
	n := uint64(0)
	for _, k := range r.JITGoEntries() {
		n += k
	}
	return n
}

// TestJITTailGivenFrames checks what a frame Go entered and native code
// gave to another function's code (jitRegTailTo) is, against the
// interpreter: the stack an Error made after the frame was given shows,
// its throw unwinding to the caller of the frame's first function, the
// receiver of a method's call, the parameters past the arguments, a guard
// that fails in the code the frame was given to, a call of Go from it
// whose own frames are given at a deeper level, and a function whose loop
// a run may begin at. Each runs native and with the Go table, the
// collector idle and marking.
func TestJITTailGivenFrames(t *testing.T) {
	t.Parallel()
	cases := []struct{ name, entry string }{
		{"stack", "deepS"}, {"throw", "deepT"}, {"this", "deepM"}, {"args", "deepA"}, {"nested", "deepN"}, {"loop", "deepL"},
	}
	test := func(t *testing.T) {
		// Calls not inlined: an inlined call in tail position leaves for
		// the interpreter deep in the stack (ssa.OpTailRoom), giving no
		// frame natively.
		regNoInline(t)
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				rts := regNativeRuntimes(t, tailGiveCasesSrc)
				// Both functions compiled first, called shallow in the
				// stack: one compiled before the other has code, its
				// calls of it leaving at each, may be judged slow for
				// them before then.
				for range 10 {
					tailGiveRun(t, rts, "shallow", tc.entry, Float(8))
				}
				var given uint64
				for range 30 {
					_, g := tailGiveRun(t, rts, "both", tc.entry, Float(8))
					given += g
				}
				got, _ := tailGiveRun(t, rts, "both", tc.entry, Float(8))
				if given == 0 {
					t.Errorf("no frame given natively (%s)", got)
				}
				if tc.name == "stack" && (!strings.Contains(got, "at boom") || !strings.Contains(got, "at sOdd")) {
					t.Errorf("%q names no boom or no sOdd", got)
				}
			})
		}
		t.Run("deopt", func(t *testing.T) {
			rts := regNativeRuntimes(t, tailGiveCasesSrc)
			// A guard that fails in the code the frame was given to: its
			// exit is that code's, written to the frame as it is now.
			for range 10 {
				tailGiveRun(t, rts, "shallowD", Float(8))
			}
			var given uint64
			for range 30 {
				_, g := tailGiveRun(t, rts, "bothD", Float(8), Bool(false))
				given += g
			}
			guards := rts[0].RegNativeStats().Guards
			tailGiveRun(t, rts, "bothD", Float(8), Bool(true))
			if given == 0 || rts[0].RegNativeStats().Guards == guards {
				t.Errorf("%d frames given natively, and no guard failed for another shape", given)
			}
		})
	}
	t.Run("native", func(t *testing.T) { regBothMarking(t, test) })
	t.Run("nonative", func(t *testing.T) {
		nativeForTest(t, false)
		regBothMarking(t, test)
	})
}

// TestJITTailGiveRefused checks that where Go would not enter the
// callee's code at once, or the interpreter would not give the frame in
// place, native code does not give the frame Go entered either: the call
// leaves at its exit for Go to make, as before (jitRegTailTo's refusals,
// and the room the jump checks first). Each kind once: a sloppy callee,
// one that keeps its arguments, one whose code was invalidated, a run
// begun at a loop's header, no room on the stack. A callee judged slow
// is no refusal (TestJITTailGivesToSlowCode). The frames are Go's: the
// pair is entered through Reflect.apply, and each case asserts Go entered
// optimized code meanwhile -- a call from the handlers enters the pair by
// the bridge, a native callee's frame (TestJITTailGivesBridged). Once Go's
// calls enter code through the entry word (JSEntry, docs/jit-design.md's
// stage 6), Go makes no such frame, and these cases are to be revisited.
func TestJITTailGiveRefused(t *testing.T) {
	t.Parallel()
	closureOf := func(r *Runtime, name string) *closure {
		fn, _ := r.GetProp(Obj(r.Global()), r.Intern(name))
		return r.objFn(fn.Object()).closure
	}
	cases := []struct {
		name, entry string
		// set makes the refusal, once both functions are warm, and
		// returns the code it invalidated, if any.
		set func(t *testing.T, r *Runtime) *jitRegEntry
	}{
		{"sloppy", "deepRG", nil},
		{"arguments", "deepAAG", nil},
		{"invalid", "deepAG", func(t *testing.T, r *Runtime) *jitRegEntry {
			cl := closureOf(r, "aTwo")
			e := cl.closureCode.jitReg
			if e == nil {
				t.Fatal("aTwo has no code to make invalid")
			}
			r.jitRegInvalidate(cl, e, "test", jitTierSite{})
			return e
		}},
		{"room", "deepAG", func(_ *testing.T, r *Runtime) *jitRegEntry { r.jit.regRoom = uint64(len(r.stack)); return nil }},
	}
	test := func(t *testing.T) {
		regNoInline(t)
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				rts := regNativeRuntimes(t, tailGiveCasesSrc)
				r := rts[0]
				for range 10 {
					tailGiveRun(t, rts, "shallow", tc.entry, Float(8))
				}
				for range 30 {
					tailGiveRun(t, rts, "both", tc.entry, Float(8))
				}
				var invalid *jitRegEntry
				if tc.set != nil {
					invalid = tc.set(t, r)
				}
				before, entries := r.RegNativeStats().HostOps, tailGoEntries(r)
				_, given := tailGiveRun(t, rts, "both", tc.entry, Float(8))
				if n := tailGoEntries(r) - entries; n < 4 {
					t.Errorf("Go entered optimized code %d times, want 4 at least: the frames are not Go's", n)
				}
				exits := uint64(0)
				for op, n := range r.RegNativeStats().HostOps {
					if strings.HasPrefix(op, "tail_call") {
						exits += n - before[op]
					}
				}
				t.Logf("%d calls in tail position left native code", exits)
				if e := invalid; e != nil {
					// Compiled again meanwhile, whose code the frames are
					// given to: never to the code invalidated.
					if e.runs != 0 || exits == 0 {
						t.Errorf("invalidated code held by %d runs; %d calls in tail position left", e.runs, exits)
					}
				} else if given != 0 || exits == 0 {
					t.Errorf("%d frames given natively, %d calls in tail position left: want none given, the calls left", given, exits)
				}
			})
		}
		t.Run("loop", func(t *testing.T) {
			// The run of oA's second call begins at its loop's header, by
			// on-stack replacement, its callee warm, and the call to it
			// seen by its first.
			rts := regNativeRuntimes(t, tailGiveCasesSrc)
			for range 30 {
				tailGiveRun(t, rts, "warmO", Float(100))
			}
			tailGiveRun(t, rts, "deepO", Float(0), Float(1), Float(10))
			if _, given := tailGiveRun(t, rts, "deepO", Float(40), Float(1), Float(200000)); given != 0 {
				t.Errorf("a run begun at a loop's header gave %d frames natively", given)
			}
		})
	}
	t.Run("native", func(t *testing.T) { regBothMarking(t, test) })
	t.Run("nonative", func(t *testing.T) {
		nativeForTest(t, false)
		regBothMarking(t, test)
	})
}

// tailGiveOtherSrc changes the code a run of Go's runs in other ways than
// a call in tail position: a guard that fails (gDeopt), a loop's code
// compiled again while the frame is in it (gLoop), the function entered
// again through Go while its run is under way (gReenter), and a call of Go
// whose own run gives its frame natively (gNested, tailGiveSrc's deep).
const tailGiveOtherSrc = tailGiveSrc + `
function gDeopt(o) { "use strict"; return o.v + 1 }
function gLoop(n) { "use strict"; var s = 0, o = { v: 1 }; for (var i = 0; i < n; i++) { if (i === 5000) o = { w: 0, v: 2 }; s += o.v } return s }
function gReenter(d) { "use strict"; if (d === 0) return 1; var v = Reflect.apply(gReenter, undefined, [d - 1]); return v + d }
function gNested(n) { "use strict"; var v = Reflect.apply(deep, undefined, [40, n]); return v + 1 }
function drive(name, k, a) { var f = globalThis[name], s = 0; for (var j = 0; j < k; j++) s += f(a); return s }
function driveD(k) { var s = 0; for (var j = 0; j < k; j++) s += gDeopt(j < k - 1 ? { v: j } : { w: 0, v: j }); return s }
`

// TestJITTailGivesToSlowCode checks that native code gives the frame Go
// entered to a callee whose code is judged slow at its entries
// (entrySlow): the judgment prices Go's entering code from the
// interpreter, which a jump in place does not do. Two functions calling
// each other in tail position, judged slow in the window where one had
// code and the other none -- each entry of the first leaving at its call
// of the second -- had the frame refused at every call to the other, so
// that each run of Go's left native code at every call in tail position
// past tailCallDepth (943 exits in a round of the micro-benchmark
// tail_mutual), and no stretch was ever long enough to clear the
// judgment. The frames are Go's, entered through Reflect.apply, which the
// test asserts as TestJITTailGiveRefused does, and is to be revisited with
// it.
func TestJITTailGivesToSlowCode(t *testing.T) {
	t.Parallel()
	test := func(t *testing.T) {
		regNoInline(t)
		rts := regNativeRuntimes(t, tailGiveCasesSrc)
		r := rts[0]
		for range 10 {
			tailGiveRun(t, rts, "shallow", "deepAG", Float(8))
		}
		for range 30 {
			tailGiveRun(t, rts, "both", "deepAG", Float(8))
		}
		// The callee judged slow, the function Go enters not: each frame
		// Go enters aOne's code with is given to aTwo's at its call.
		fn, _ := r.GetProp(Obj(r.Global()), r.Intern("aTwo"))
		e := r.objFn(fn.Object()).closure.closureCode.jitReg
		if e == nil || e.code == nil || e.life == nil {
			countSkipf(t, "aTwo not compiled")
		}
		e.life.entrySlow = true
		r.jitBridgeWordsForTest()
		before, entries := r.RegNativeStats().HostOps, tailGoEntries(r)
		_, given := tailGiveRun(t, rts, "both", "deepAG", Float(8))
		if n := tailGoEntries(r) - entries; n < 4 {
			countErrorf(t, "Go entered optimized code %d times, want 4 at least: the frames are not Go's", n)
		}
		exits := uint64(0)
		for op, n := range r.RegNativeStats().HostOps {
			if strings.HasPrefix(op, "tail_call") {
				exits += n - before[op]
			}
		}
		// 4 of the 8 calls 40 deep in the interpreter, past tailCallDepth
		// at every level: one in interruptCheckInterval of their calls in
		// tail position leaves, for Go to check the interrupt.
		if calls := 4 * (200 - tailCallDepth); given == 0 || exits > uint64(calls/(interruptCheckInterval-1)+2) {
			countErrorf(t, "%d frames given natively, %d calls in tail position left native code: want frames given, at most %d left", given, exits, calls/(interruptCheckInterval-1)+2)
		}
	}
	t.Run("native", func(t *testing.T) { regBothMarking(t, test) })
	t.Run("nonative", func(t *testing.T) {
		nativeForTest(t, false)
		regBothMarking(t, test)
	})
}

// TestJITTailGivesBridged is TestJITTailGivesToSlowCode's and
// TestJITTailGiveRefused's sloppy case for levels the handlers' bridge
// entered, native callees' frames: the pair called from the handlers (a
// with), each deep call in tail position past tailCallDepth gives the
// frame to the callee's code natively -- to code judged slow at its
// entries too -- or, to a sloppy callee, makes an ordinary call, as the
// interpreter does; none leaves for Go but for the interrupt's checks.
// The interpreter's answers, the stack trace where a frame was not
// given (a sloppy callee's Error), the calls entered by the bridge.
func TestJITTailGivesBridged(t *testing.T) {
	t.Parallel()
	test := func(t *testing.T) {
		regNoInline(t)
		for _, entry := range []string{"deepA", "deepR"} {
			t.Run(entry, func(t *testing.T) {
				t.Parallel()
				rts := regNativeRuntimes(t, tailGiveCasesSrc+`
function rStack(n) { "use strict"; return n === 0 ? new Error("r").stack : rSloppy(n - 1) }
function rSloppy(n) { return rStack(n - 1) }
function deepRS(d, n) { with ({}) { if (d === 0) return rStack(n) } var v = deepRS(d - 1, n); return v }
`)
				r := rts[0]
				for range 10 {
					tailGiveRun(t, rts, "shallow", entry, Float(8))
				}
				for range 30 {
					tailGiveRun(t, rts, "both", entry, Float(8))
				}
				if entry == "deepA" {
					fn, _ := r.GetProp(Obj(r.Global()), r.Intern("aTwo"))
					if e := r.objFn(fn.Object()).closure.closureCode.jitReg; e != nil && e.life != nil {
						e.life.entrySlow = true
						r.jitBridgeWordsForTest()
					}
				}
				before := r.RegNativeStats().HostOps
				bridged, _, _ := r.JITBridgeCounts()
				tailGiveRun(t, rts, "both", entry, Float(8))
				exits := uint64(0)
				for op, n := range r.RegNativeStats().HostOps {
					if strings.HasPrefix(op, "tail_call") {
						exits += n - before[op]
					}
				}
				if b, _, _ := r.JITBridgeCounts(); b-bridged < 4 {
					countErrorf(t, "%d calls entered by the bridge, want 4 at least", b-bridged)
				}
				if calls := 4 * (200 - tailCallDepth); exits > uint64(calls/(interruptCheckInterval-1)+2) {
					countErrorf(t, "%d calls in tail position left native code, want at most %d", exits, calls/(interruptCheckInterval-1)+2)
				}
				// A sloppy callee's frame kept, as the interpreter keeps it:
				// the same stack trace (tailGiveRun compares the answers).
				for range 2 {
					tailGiveRun(t, rts, "both", "deepRS", Float(8))
				}
			})
		}
	}
	// The bridge is the native handlers': the Go table has none.
	nativeForTest(t, true)
	regBothMarking(t, test)
}

// TestJITTailGivenLeavesAfterGo checks a frame native code gave to
// another function's code (jitRegTailTo), gTwo's, whose code then leaves
// for Go at a call of a function it was not compiled for, gH2, and has no
// entry after it: Go makes the call, entering gH2's code (a run of its
// own), and the interpreter goes on with the frame after the call, in
// gTwo's code. The code had been taken from a global each run wrote after
// its stretches, which the run Go made for the call had left nil: the
// interpreter went on with the code the frame began with, gOne's, on
// gTwo's closure, which threw "undefined is not a function" -- Acorn's
// parseIfStatement run as parseStatement in the Web Tooling Benchmark's
// espree ("value is not a function"), React's aa as ob in the fresh
// suite's ProgramBundle. gH2's body makes an array, so that Go enters its
// code rather than evaluating it without a frame (pureCall).
func TestJITTailGivenLeavesAfterGo(t *testing.T) {
	t.Parallel()
	test := func(t *testing.T) {
		regNoInline(t)
		// Once armed, the code is not compiled again with an entry after
		// the call (jitRegResumeSeen): the run leaves the frame to the
		// interpreter there, as where that compile is in the background,
		// not yet installed.
		armed := false
		jitTestSwitch(t, func(jc *jitTestConfig) { jc.noResumeCompile = func() bool { return armed } })
		rts := regNativeRuntimes(t, tailGiveCasesSrc)
		// gH2 compiled, whose code Go enters; gOne and gTwo compiled
		// shallow in the stack, gTwo's call of h compiled for gH, then
		// given each other's frames deep in it.
		for range 500 {
			tailGiveRun(t, rts, "gH2", Float(3))
		}
		for range 150 {
			tailGiveRun(t, rts, "shallowG", Float(8))
		}
		for range 60 {
			tailGiveRun(t, rts, "bothG", Float(8), Float(1), Bool(false))
		}
		armed = true
		got, given := tailGiveRun(t, rts, "bothG", Float(8), Float(5), Bool(true))
		if want := "0;5;0;5;0;5;0;5;"; got != want {
			t.Errorf("bothG(8, 5, gH2) = %q, want %q", got, want)
		}
		if given == 0 {
			t.Error("no frame given natively")
		}
	}
	regFourParallel(t, test)
}

// TestJITTailGivenOnlyByTheJump checks that a run's code changed any other
// way than by native code giving its frame to another function's code
// (jitRegRun's given) is not taken for that: each answers as the
// interpreter does, and no frame of theirs is given natively.
func TestJITTailGivenOnlyByTheJump(t *testing.T) {
	t.Parallel()
	test := func(t *testing.T) {
		rts := regNativeRuntimes(t, tailGiveOtherSrc)
		for i := range 20 {
			tailGiveRun(t, rts, "driveD", Float(float64(20+i)))
			if _, given := tailGiveRun(t, rts, "drive", "gLoop", Float(2), Float(20000)); given != 0 {
				t.Errorf("gLoop: %d frames given", given)
			}
			if _, given := tailGiveRun(t, rts, "drive", "gReenter", Float(4), Float(20)); given != 0 {
				t.Errorf("gReenter: %d frames given", given)
			}
			tailGiveRun(t, rts, "drive", "gNested", Float(2), Float(1024+float64(i&1)))
		}
	}
	t.Run("native", func(t *testing.T) { regBothMarking(t, test) })
	t.Run("nonative", func(t *testing.T) {
		nativeForTest(t, false)
		regBothMarking(t, test)
	})
}

// TestJITTailGivenBack checks a run whose frame native code gives to
// another function's code and back to its own, each entry polling and
// leaving at once (a stress budget of one back edge) and some of those
// polls finishing the invocation in the interpreter (stress
// deoptimizations): the interpreter goes on in the code the frame has
// then. The frame's code had been kept as given at the first jump and not
// taken back at the second, the interpreter running the other function's
// code on the frame: even(40) answered 59 of 60.
func TestJITTailGivenBack(t *testing.T) {
	t.Parallel()
	const src = `
"use strict";
function even(n, acc) { if (n === 0) return acc; return odd(n - 1, acc + 1) }
function odd(n, acc) { if (n === 0) return -acc; return even(n - 1, acc + 2) }
function warm(n) { var s = 0; for (var i = 0; i < n; i++) s += even(40 + (i & 7), 0); return s }
function probe(n) { var s = ""; for (var i = 0; i < n; i++) s += even(40 + (i & 7), 0) + ","; return s }
`
	test := func(t *testing.T) {
		rts := regNativeRuntimes(t, src)
		regStressForTest(rts[0], jitStressConfig{budget: 1, deopt: 2})
		tailGiveRun(t, rts, "warm", Float(1))
		if _, given := tailGiveRun(t, rts, "probe", Float(64)); given == 0 {
			t.Errorf("no frame given natively")
		}
	}
	t.Run("native", func(t *testing.T) { regBothMarking(t, test) })
	t.Run("nonative", func(t *testing.T) {
		nativeForTest(t, false)
		regBothMarking(t, test)
	})
}

// tailGiveCapturesSrc is Babel's NodePath.get and _getKey reduced: get,
// which captures nothing, calls _getKey in tail position deep in the
// stack, and _getKey, whose callback captures container, makes the
// callback and calls container.map with it in tail position. Given the
// frame natively (jitRegTailTo), _getKey's code opens the callback's cell
// on the frame's register; its call of map leaves for Go, which gives
// the frame up to the built-in's call.
const tailGiveCapturesSrc = `"use strict";
function NodePath(node) { this.node = node }
NodePath.make = function (o) { return new NodePath(o.container[o.key]) };
NodePath.prototype.get = function (key) { return this._getKey(key) };
NodePath.prototype._getKey = function (key) {
	var node = this.node; var container = node[key];
	if (Array.isArray(container)) {
		return container.map(function (_, i) { return NodePath.make({ container: container, key: i }) });
	}
	return NodePath.make({ container: node, key: key });
};
function tree(d) { return d === 0 ? { type: "Leaf", v: 1 } : { type: "Block", body: [tree(d - 1), tree(d - 1)] } }
function walk(path) {
	var node = path.node;
	if (node.type === "Leaf") return node.v;
	var s = 0, kids = path.get("body");
	for (var i = 0; i < kids.length; i++) s += walk(kids[i]);
	return s;
}
function deep(d, f) { if (d === 0) return f(); var v = deep(d - 1, f); return v }
function run(n) { var t = tree(3), s = 0; for (var k = 0; k < n; k++) s += deep(33, function () { return walk(new NodePath(t)) }); return s }
`

// TestJITTailGivenCapturesClosed checks that a frame native code gave to
// code that captures (jitRegTailTo) closes that code's cells as it ends:
// its caller closes the frame's captures only where the code it entered
// the frame with captures any (the call handlers' rc.ncap), which get's
// does not. Left open on the frame's register, the callback's cell for
// container read what the frames after took the register for -- the
// callback itself -- and walk read the type of undefined, as the Web
// Tooling Benchmark's Babel threw "cannot read property of undefined".
// Every function compiled at
// its first call (QJS_JIT_STRESS's threshold), native and with the Go
// table, the collector idle and marking: 8, the interpreter's answer.
func TestJITTailGivenCapturesClosed(t *testing.T) {
	t.Parallel()
	test := func(t *testing.T) {
		rts := regNativeRuntimes(t, tailGiveCapturesSrc)
		regStressForTest(rts[0], jitStressConfig{})
		for i, rt := range rts {
			fn, _ := rt.GetProp(Obj(rt.Global()), rt.Intern("run"))
			for range 3 {
				v, err := rt.Call(fn, Undefined, []Value{Float(4)})
				if got := regNativeShow(rt, v, err); got != "32" {
					t.Fatalf("runtime %d: run(4) gave %s, want 32", i, got)
				}
			}
		}
		if rts[0].RegNativeStats().TailsGiven == 0 {
			t.Error("no frame given natively")
		}
	}
	regFourParallel(t, test)
}

// TestJITTailGiveKeepsCallee gives frames Go entered to other functions'
// code at calls in tail position past tailCallDepth (jitRegTailTo). Go
// lays the callee's frame there, its operands' first (the context's
// Stack) the callee's, before the caller's native code writes the
// callee's window and jumps to it; that code had read the callee it
// writes to the window's register 0 from the caller's header (CallCallee)
// at the callee's operands -- a keep cell of an earlier call of the
// callee, whose object's tag word Web Tooling's Babel then took for the
// function's pointer and faulted on. The callees keep objects across
// calls of Go, in keep cells where such a read finds them, and make an
// arrow that reads their function object; the package's walk check
// finds a given frame's register 0 other than its function
// (jitWalkCheck).
func TestJITTailGiveKeepsCallee(t *testing.T) {
	t.Parallel()
	var src strings.Builder
	src.WriteString("function deep(d, f, n) { with ({}) { if (d === 0) return f(n) } var v = deep(d - 1, f, n); return v }\n")
	var calls []string
	// The callers keep values across calls of Go too.
	var kept strings.Builder
	for i := range 8 {
		fmt.Fprintf(&kept, "var o%d = {a: n + %d}; probe(o%d); ", i, i, i)
	}
	sum := "o0.a + o1.a + o2.a + o3.a + o4.a + o5.a + o6.a + o7.a"
	for k := range 12 {
		// Each callee keeps objects across its own calls of Go, in keep
		// cells past its operands, where a read of the caller's header
		// word at the callee's operands' first would find them.
		var locals strings.Builder
		for i := range k + 40 {
			fmt.Fprintf(&locals, "var q%d = {a: x + %d}; probe(q%d); ", i, i, i)
		}
		fmt.Fprintf(&locals, "x = 0; ")
		for i := range k + 40 {
			fmt.Fprintf(&locals, "x = (x + q%d.a) | 0; ", i)
		}
		fmt.Fprintf(&src, "function leaf%d(x) { \"use strict\"; %svar g = () => new.target; return g() === undefined ? x : -1 }\n", k, locals.String())
		fmt.Fprintf(&src, "function via%d(n) { \"use strict\"; %sreturn leaf%d(%s) }\n", k, kept.String(), k, sum)
		calls = append(calls, fmt.Sprintf("deep(j & 2 ? 40 : 0, via%d, j)", k))
	}
	fmt.Fprintf(&src, "function run(m) { var s = 0; for (var j = 0; j < m; j++) { s = (s + %s) | 0 } return s }\n", strings.Join(calls, " + "))
	test := func(t *testing.T) {
		// The callees called, not inlined: their own code, whose frame
		// Go lays as it gives the frame.
		jitTestSwitch(t, func(jc *jitTestConfig) {
			jc.noInline = func(fn *bytecode.Function) bool { return strings.HasPrefix(fn.Name, "leaf") }
		})
		rts := regNativeRuntimes(t, src.String())
		for _, rt := range rts {
			probe := rt.NewFunction("probe", 1, func(_ *Runtime, _ Value, args []Value) (Value, error) { return args[0], nil })
			if err := rt.SetProp(Obj(rt.Global()), rt.Intern("probe"), probe); err != nil {
				t.Fatal(err)
			}
		}
		for round := range 30 {
			var got [2]string
			for i, rt := range rts {
				fn, _ := rt.GetProp(Obj(rt.Global()), rt.Intern("run"))
				v, err := rt.Call(fn, Undefined, []Value{Int(40)})
				got[i] = regNativeShow(rt, v, err)
			}
			if got[0] != got[1] {
				t.Fatalf("round %d: run(40) gave %s with the JIT, %s without", round, got[0], got[1])
			}
		}
		if rts[0].jit.tailsGiven == 0 {
			countFatalf(t, "no frame given to the callee's code: the test makes no call it is about")
		}
	}
	t.Run("native", func(t *testing.T) {
		t.Parallel()
		regBothMarkingParallel(t, test)
	})
}

// tailJudgeSrc gives the frames Go enters with deep in the stack, as
// tailGiveSrc does, past tailCallDepth at every call: wrap, of a few
// instructions, gives its frame to work's code, which loops, on seven of
// eight calls, and returns at once on the eighth.
const tailJudgeSrc = `
function work(n) { "use strict"; var s = 0; for (var i = 0; i < 40; i++) s = (s + i * n) | 0; return s }
function wrap(n) { "use strict"; return n < 0 ? -1 : work(n) }
function deepW(d, n) { with ({}) { if (d === 0) return wrap(n) } var v = deepW(d - 1, n); return v }
function runW(k) { var s = 0; for (var j = 0; j < k; j++) s = (s + deepW(40, j & 7 ? j : -1)) | 0; return s }
`

// TestJITTailGiveJudgedByItsEntry checks that a stretch native code gave
// the frame of to another function's code by a call in tail position
// (jitRegTailTo) is judged as the stretch of the code whose entry began
// it, by all the work it did: wrap's entries, three instructions in its
// own code and work's loop in the code it gives the frame to, pay, and
// wrap is not judged slow -- judged by its own instructions alone, it
// was, at its first judgment. The work done in work's code is work's
// still, toward its next compile and its own judgment (ssaStats' work).
func TestJITTailGiveJudgedByItsEntry(t *testing.T) {
	t.Parallel()
	life := func(t *testing.T, r *Runtime, name string) *jitEntry {
		t.Helper()
		fn, _ := r.GetProp(Obj(r.Global()), r.Intern(name))
		e := r.objFn(fn.Object()).closure.closureCode.jitReg
		if e == nil || e.code == nil || e.life == nil {
			t.Fatalf("%s not compiled", name)
		}
		return e.life
	}
	test := func(t *testing.T) {
		regNoInline(t)
		rts := regNativeRuntimes(t, tailJudgeSrc)
		var given uint64
		for range 60 {
			_, g := tailGiveRun(t, rts, "runW", Float(16))
			given += g
		}
		if given == 0 {
			countFatalf(t, "no frame given natively: the test makes no call it is about")
		}
		w, k := life(t, rts[0], "wrap"), life(t, rts[0], "work")
		if w.slowJudged != 0 {
			t.Errorf("wrap judged slow %d times; want never: its stretches' work %d over %d entries", w.slowJudged, w.judgedWork(), w.ssaStats.entries)
		}
		if w.gaveWork == 0 || k.gaveWork != 0 || k.ssaStats.work < w.gaveWork {
			t.Errorf("wrap's stretches did %d of work in the code they gave the frame to, work's %d, and work's code %d: want wrap's all done in work's code, counted there too", w.gaveWork, k.gaveWork, k.ssaStats.work)
		}
	}
	t.Run("native", func(t *testing.T) {
		t.Parallel()
		regBothMarkingParallel(t, test)
	})
	t.Run("nonative", func(t *testing.T) {
		t.Parallel()
		nativeForTest(t, false)
		regBothMarkingParallel(t, test)
	})
}

// TestJITTailGiveAfterPoll checks which code a stretch that goes on after a
// poll is counted for (jitSSAStats' resumed) where the frame is given away
// in it: giver, calling itself in tail position, polls at its start, goes
// on, and calls taker in tail position past tailCallDepth, whose code takes
// the frame in place (jitRegTailTo). The entry that went on is giver's:
// its stretches (stretches) are then Go's calls of it, one each -- none
// where the handlers' bridge entered it, which adds no entry -- and taker's
// none, which Go enters only after a poll of its own, and neither is judged
// slow. An entry of giver's counted as taker's going on would take taker's
// stretches below none, in a count without a sign.
func TestJITTailGiveAfterPoll(t *testing.T) {
	t.Parallel()
	const src = `
function giver(n) { "use strict"; return n < 0 ? giver(n + 1) : taker(n) }
function taker(s) { "use strict"; return s + 1 }
function deep(d, n) { with ({}) { if (d === 0) return giver(n) } var v = deep(d - 1, n); return v }
function warm(k) { var s = 0; for (var j = 0; j < k; j++) s = (s + deep(j & 2 ? 40 : 0, -100)) | 0; return s }
function run(k) { var s = 0; for (var j = 0; j < k; j++) s = (s + deep(40, -100)) | 0; return s }
`
	const calls = 200
	test := func(entered int64) func(t *testing.T) {
		return func(t *testing.T) {
			regNoInline(t)
			rts := regNativeRuntimes(t, src)
			r := rts[0]
			regProfitRun(t, rts, "warm", 20, "100", Float(100))
			_, giver := regProfitEntry(t, r, "giver")
			_, taker := regProfitEntry(t, r, "taker")
			r.jitStress = jitStressConfig{budget: 3}
			g, k, given := giver.life.ssaStats, taker.life.ssaStats, r.jit.tailsGiven
			regProfitRun(t, rts, "run", 1, "200", Float(calls))
			g1, k1 := giver.life.ssaStats, taker.life.ssaStats
			if r.jit.tailsGiven == given || g1.entries == g.entries {
				countFatalf(t, "%d frames given away, %d entries of giver, want some of both", r.jit.tailsGiven-given, g1.entries-g.entries)
			}
			if g1.resumed == g.resumed {
				countErrorf(t, "none of giver's %d entries counted as going on after a poll", g1.entries-g.entries)
			}
			if n := int64(g1.stretches() - g.stretches()); n != entered {
				countErrorf(t, "giver's stretches rose by %d, want %d: entries %d, resumed %d", n, entered, g1.entries-g.entries, g1.resumed-g.resumed)
			}
			if n := int64(k1.stretches() - k.stretches()); n != 0 {
				countErrorf(t, "taker's stretches rose by %d, want 0: entries %d, resumed %d", n, k1.entries-k.entries, k1.resumed-k.resumed)
			}
			if k1.resumed > k1.entries {
				t.Errorf("%d of taker's %d entries went on after a poll", k1.resumed, k1.entries)
			}
			if giver.life.entrySlow || taker.life.entrySlow {
				countErrorf(t, "judged slow at the entries: giver %v, taker %v", giver.life.entrySlow, taker.life.entrySlow)
			}
		}
	}
	t.Run("native", func(t *testing.T) {
		t.Parallel()
		nativeForTest(t, true)
		regBothMarkingParallel(t, test(0))
	})
	t.Run("nonative", func(t *testing.T) {
		t.Parallel()
		nativeForTest(t, false)
		regBothMarkingParallel(t, test(calls))
	})
}

// TestJITTailGiveKeepsOperands gives frames Go entered to other functions'
// code (jitRegTailTo) with a collection at every call of Go, whose freed
// memory is filled with other values: the call's function, receiver and
// arguments, each read from a property or an element that is cleared
// before the call, are the callee's all the same. Between Go's giving the
// frame and the jump, the caller's code writes the callee's window from the
// context's operands alone, which hold them, and reads no cell of its own:
// the frame is the callee's by then. The callee is one function, one of
// several, one called through Function.prototype.call, and a method.
func TestJITTailGiveKeepsOperands(t *testing.T) {
	// Serial: forced collections.
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	const src = `
function deep(d, f, n) { with ({}) { if (d === 0) return f(n, box(n), 0) } var v = deep(d - 1, f, n); return v }
function box(n) { return { o: { v: n }, s: "s" + n, e: [{ v: n + 1 }], t: { k: n, m: mB, w: { v: n } } } }
function sum(o, s, e) { return o.v + e.v + s.length }
function oneA(n, h, a) { "use strict"; var o = h.o, s = h.s, e = h.e[0]; h.o = h.s = h.e[0] = null; return n === 0 ? a : oneB(n - 1, o, s, e, a) }
function oneB(n, o, s, e, a) { "use strict"; return n === 0 ? sum(o, s, e) : oneA(n - 1, box(n), (a + sum(o, s, e)) | 0) }
var many = [
	function (n, o, s, e, a) { "use strict"; return n === 0 ? sum(o, s, e) : manyA(n - 1, box(n), (a + sum(o, s, e)) | 0) },
	function (n, o, s, e, a) { "use strict"; return n === 0 ? 1 : manyA(n - 1, box(n), (a + 2 * sum(o, s, e)) | 0) },
	function (n, o, s, e, a) { "use strict"; return n === 0 ? 2 : manyA(n - 1, box(n), (a + 3 * sum(o, s, e)) | 0) },
	function (n, o, s, e, a) { "use strict"; return n === 0 ? 3 : manyA(n - 1, box(n), (a + 4 * sum(o, s, e)) | 0) },
	function (n, o, s, e, a) { "use strict"; return n === 0 ? 4 : manyA(n - 1, box(n), (a + 5 * sum(o, s, e)) | 0) },
	function (n, o, s, e, a) { "use strict"; return n === 0 ? 5 : manyA(n - 1, box(n), (a + 6 * sum(o, s, e)) | 0) },
];
function manyA(n, h, a) { "use strict"; var o = h.o, s = h.s, e = h.e[0]; h.o = h.s = h.e[0] = null; if (n === 0) return a; var f = many[n % 6]; return f(n - 1, o, s, e, a) }
function callA(n, h, a) { "use strict"; var o = h.o, s = h.s, e = h.e[0]; h.o = h.s = h.e[0] = null; return n === 0 ? a : callB.call(o, n - 1, s, e, a) }
function callB(n, s, e, a) { "use strict"; return n === 0 ? sum(this, s, e) : callA(n - 1, box(n), (a + sum(this, s, e)) | 0) }
function mA(n, h, a) { "use strict"; var t = h.t, s = h.s; h.t = h.s = null; return n === 0 ? a : t.m(n - 1, s, a) }
function mB(n, s, a) { "use strict"; return n === 0 ? this.k : mA(n - 1, box(n), (a + this.w.v + this.k + s.length) | 0) }
function run(name, k, n) { var f = globalThis[name], s = ""; for (var j = 0; j < k; j++) s += deep(j & 2 ? 40 : 0, f, n + (j & 1)) + ";"; return s }
`
	for _, marking := range []bool{false, true} {
		mode := "still"
		if marking {
			mode = "marking"
		}
		for _, name := range []string{"oneA", "manyA", "callA", "mA"} {
			t.Run(name+"/"+mode, func(t *testing.T) {
				// Serial: forced collections, the write-barrier flag.
				var held []any
				collecting := false
				var rts [2]*Runtime
				jitTestSwitch(t, func(jc *jitTestConfig) {
					jc.noBaseline = true
					jc.noInline = func(fn *bytecode.Function) bool { return !strings.HasPrefix(fn.Name, "sum") }
					jc.goCallWork = func() {
						if !collecting {
							return
						}
						runtime.GC()
						// The engine's own collector meets no other call of
						// Go with its operands still in the context
						// (jitGoArgsHeld).
						if ssa.GoOp(rts[0].jit.ssaCtx.GoOp&0xff) == ssa.GoCall {
							rts[0].heap.CollectMajor()
						}
						held = held[:0]
						for range 512 {
							held = append(held, make([]Value, 2), make([]Value, 4))
						}
					}
				})
				rts = regNativeRuntimes(t, src)
				entry := []any{name, Int(8), Int(200)}
				for range 12 {
					tailGiveRun(t, rts, "run", entry...)
				}
				if marking {
					jitMarkingForTest(t)
				}
				collecting = true
				entry[1], entry[2] = Int(40), Int(80)
				if _, given := tailGiveRun(t, rts, "run", entry...); given == 0 {
					countFatalf(t, "no frame given to the callee's code: the test makes no call it is about")
				}
				collecting = false
				runtime.KeepAlive(held)
			})
		}
	}
}
