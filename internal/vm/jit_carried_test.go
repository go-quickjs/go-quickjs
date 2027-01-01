//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"testing"
)

// regCarriedExitSrc is osrSetup's loops, for register code: a loop a call
// leaves native code in at turn k, at a write of a number's property with
// no entry after it (jitStressConfig's primLeave), the way a frame comes
// to a loop whose entry the function's code does not have, its object s
// carried unmade.
const regCarriedExitSrc = `
function P(v) { this.v = v }
P.prototype.add = function (o) { return new P(this.v + o.v) }
var obj = {a: 1}
function early(n, k) {
	const one = new P(1)
	let s = new P(0)
	for (let i = 0; i < n; i++) {
		const o = i === k ? 1 : obj
		o.a = 1
		s = s.add(one)
	}
	return s.v
}
function calls(c, n, k) {
	let t = 0
	for (let j = 0; j < c; j++) t += early(n, k)
	return t
}
function mixed(c) {
	let t = 0
	for (let j = 0; j < c; j++) t += early(100, j % 2 === 0 ? 5 : -1)
	return t
}
`

// regCarriedCall calls name with args in both runtimes, the first the
// JIT's, and fails unless they agree on want.
func regCarriedCall(t *testing.T, rts [2]*Runtime, want string, name string, args ...float64) {
	t.Helper()
	var got [2]string
	for i, r := range rts {
		fn, _ := r.GetProp(Obj(r.Global()), r.Intern(name))
		vs := make([]Value, len(args))
		for k, a := range args {
			vs[k] = Float(a)
		}
		v, err := r.Call(fn, Undefined, vs)
		got[i] = regNativeShow(r, v, err)
	}
	if got[0] != got[1] || got[0] != want {
		t.Fatalf("%s%v: with the JIT %q, without %q, want %q", name, args, got[0], got[1], want)
	}
}

// regCodeNamed is the register code the cache holds for the global
// function name.
func regCodeNamed(t *testing.T, r *Runtime, name string) *jitRegEntry {
	t.Helper()
	fn, _ := r.GetProp(Obj(r.Global()), r.Intern(name))
	cl := r.objFn(fn.Object()).closure
	return r.jit.regCache[r.jitKeyOf(cl.fn)]
}

// TestJITRegCarriedExitsGoOn has every call of a loop leave native code
// early, with no entry after the exit, its object carried unmade: the
// frames go on natively at the loop's next back edge, in the code kept for
// the loop (jitRegLoopCode), not in the interpreter to the loop's end --
// whatever entries the function's code has. Asked only of code with a loop
// entry (jitRegLeaveTo), it had every call finish in the interpreter.
func TestJITRegCarriedExitsGoOn(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	for _, marking := range []bool{false, true} {
		t.Run(fmt.Sprintf("marking=%v", marking), func(t *testing.T) {
			if marking {
				jitMarkingForTest(t)
			}
			rts := regNativeRuntimes(t, regCarriedExitSrc)
			rts[0].jitStress = jitStressConfig{primLeave: true}
			for range 2 {
				regCarriedCall(t, rts, "600000", "mixed", 6000)
			}
			r := rts[0]
			e := regCodeNamed(t, r, "early")
			if e == nil || e.code == nil {
				t.Fatalf("early has no register code: %+v", e)
			}
			t.Logf("early: loops %v unentered %v osr %v went on %d", e.loops, e.unentered, osrOne(e) != nil, r.jit.wentOn)
			if len(e.unentered) == 0 {
				t.Fatalf("the function's code does not keep the loop's objects unmade: loops %v", e.loops)
			}
			o := osrOne(e)
			if o == nil || o.code == nil {
				t.Fatalf("no code kept for the loop, after %d frames left native code", e.life.goOns)
			}
			if r.jit.wentOn < 2000 {
				t.Errorf("%d frames went on natively at the loop, of %d that left", r.jit.wentOn, e.life.goOns)
			}
		})
	}
}

// TestJITRegCarriedFramesLeave has every call leave a loop whose object
// the function's code keeps unmade: the frames go on in the code kept for
// the loop (on-stack replacement), and the function's code keeps no entry
// at the loop, which would merge there what comes round it with what the
// entry loads.
func TestJITRegCarriedFramesLeave(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	for _, marking := range []bool{false, true} {
		t.Run(fmt.Sprintf("marking=%v", marking), func(t *testing.T) {
			if marking {
				jitMarkingForTest(t)
			}
			rts := regNativeRuntimes(t, regCarriedExitSrc)
			rts[0].jitStress = jitStressConfig{primLeave: true}
			for range 2 {
				regCarriedCall(t, rts, "300000", "calls", 3000, 100, 5)
			}
			r := rts[0]
			e := regCodeNamed(t, r, "early")
			if e == nil || e.code == nil {
				t.Fatalf("early has no register code: %+v", e)
			}
			t.Logf("early: loops %v unentered %v osr %v went on %d resumed %v", e.loops, e.unentered, osrOne(e) != nil, r.jit.wentOn, e.life.resumed)
			if len(e.unentered) == 0 || len(e.loops) != 0 {
				t.Fatalf("the function's code has an entry at its loop: loops %v, unentered %v", e.loops, e.unentered)
			}
			if o := osrOne(e); o == nil || o.code == nil || !o.isLoop(e.unentered[0]) {
				t.Fatalf("the frames that left did not go on in code kept for the loop: %+v", o)
			}
		})
	}
}

// regCarriedLongSrc's long runs a loop carrying an object, a long first call
// compiling it for the frame waiting at the loop, as microbench's
// carried_long, after short, its carried_short, ran the same loop; longs
// calls it from a loop of its own, natively.
const regCarriedLongSrc = regCarriedExitSrc + `
function V(x, y) { this.x = x; this.y = y }
V.prototype.add = function (o) { return new V(this.x + o.x, this.y + o.y) }
function short(turns) {
	let s = new V(0, 0)
	const d = new V(1, 2)
	for (let i = 0; i < turns; i++) s = s.add(d)
	return s.x + s.y
}
function warm(n) {
	let t = 0
	for (let j = 0; j < n; j++) t += short(100)
	return t
}
function long(turns, k) {
	let s = new V(0, 0)
	const d = new V(1, 2)
	for (let i = 0; i < turns; i++) {
		const o = i === k ? 1 : obj
		o.a = 1
		s = s.add(d)
	}
	return s.x + s.y
}
function longs(n) {
	let t = 0
	for (let j = 0; j < n; j++) t += long(j & 63, -1)
	return t
}
`

// TestJITRegLongFrameApart has a function compiled at its loop, for the
// frame waiting there, then called again and again, from Go and natively:
// the frame goes on in code for the loop, entered there alone, the
// function's code asked for and compiled at its next call, which has no
// entry at the loop, and its object is unmade for every call. Exact
// answers, idle and marking.
func TestJITRegLongFrameApart(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	for _, marking := range []bool{false, true} {
		t.Run(fmt.Sprintf("marking=%v", marking), func(t *testing.T) {
			if marking {
				jitMarkingForTest(t)
			}
			rts := regNativeRuntimes(t, regCarriedLongSrc)
			rts[0].jitStress = jitStressConfig{primLeave: true}
			regCarriedCall(t, rts, "6000000", "warm", 20000)
			regCarriedCall(t, rts, "600000", "long", 200000, -1)
			o := regCodeNamed(t, rts[0], "long")
			if o == nil || o.code == nil || !o.frameOnly || len(o.loops) != 1 || o.code.HasEntry(0) {
				t.Fatalf("the long frame did not go on in code entered at its loop alone: %+v", o)
			}
			regCarriedCall(t, rts, "600000", "long", 200000, -1)
			e := regCodeNamed(t, rts[0], "long")
			if e == nil || e.code == nil || e.frameOnly || len(e.loops) != 0 || len(e.unentered) != 1 {
				t.Fatalf("long's code has an entry at its loop: %+v", e)
			}
			for range 5 {
				regCarriedCall(t, rts, "150", "long", 50, -1)
			}
			regCarriedCall(t, rts, "18900000", "longs", 200000)
			if e = regCodeNamed(t, rts[0], "long"); e == nil || e.code == nil || len(e.loops) != 0 {
				t.Fatalf("called again, long's code has an entry at its loop: %+v", e)
			}
		})
	}
}

// TestJITRegGoOnJudgedAsRun has every call of a short loop leave native
// code at its sixth turn of seven, the call begun at the function's start:
// the turn after it goes on natively at the loop's header, in the code for
// on-stack replacement there, in a run judged as the run that left (jitRegLeaveTo's osr, regGoOnRun), begun at the
// start. Judged as begun at the loop, by on-stack replacement, each
// one-turn stretch had the code found slow for its loop (loopSlow) at once:
// the rest of every call ran in the interpreter.
func TestJITRegGoOnJudgedAsRun(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	for _, marking := range []bool{false, true} {
		t.Run(fmt.Sprintf("marking=%v", marking), func(t *testing.T) {
			if marking {
				jitMarkingForTest(t)
			}
			rts := regNativeRuntimes(t, regCarriedExitSrc)
			rts[0].jitStress = jitStressConfig{primLeave: true}
			for range 3 {
				regCarriedCall(t, rts, "140000", "calls", 20000, 7, 5)
			}
			e := regCodeNamed(t, rts[0], "early")
			if e == nil || e.code == nil {
				t.Fatalf("early has no register code: %+v", e)
			}
			t.Logf("early: loops %v unentered %v loopSlow %v entrySlow %v starts %d entries %d work %d loopMean %d", e.loops, e.unentered,
				e.life.loopSlow, e.life.entrySlow, e.life.starts, e.life.ssaStats.entries, e.life.ssaStats.work, e.loopMean)
			o := osrOne(e)
			if e.life.loopSlow || len(e.unentered) != 1 || o == nil || o.code == nil || !o.isLoop(e.unentered[0]) || o.life.ssaStats.entries == 0 {
				t.Errorf("the frames that leave do not go on natively at the loop: loopSlow %v, unentered %v, its code %+v", e.life.loopSlow, e.unentered, o)
			}
		})
	}
}

// Once escape analysis removes the vector allocation, the loop takes
// add from the prototype alone. Replacing it must still break the code
// that carried the vector between iterations.
func TestJITCarriedMethod(t *testing.T) {
	t.Parallel()
	jitMarkingForTest(t)
	both := jitBothForTest(t, regCarriedExitSrc+`
		function work(n) {
			const d = new P(1)
			let s = new P(0)
			for (let i = 0; i < n; i++) s = s.add(d)
			return s.v
		}
	`)
	both.agree(t, "work(2000)", "work(2000)")
	r := both.jit
	e := jitNativeForTest(t, r, "work")
	jitCallForTest(t, r, "work(100)", 100)
	jitCallForTest(t, r, "P.prototype.add = function (o) { return new P(this.v + 2 * o.v) }; 1", 1)
	if !e.invalid {
		t.Fatal("replacing add left the loop valid")
	}
	jitCallForTest(t, r, "work(100)", 200)
}
