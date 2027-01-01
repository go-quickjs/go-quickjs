//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
)

// TestJITCallbackEntersCode checks that a function a built-in calls back
// from Go (regCallback: sort's comparator, replace's function) is compiled
// once its runs have spent its budget and its code entered at those calls,
// as an ordinary call's (regEnterW, jitRegEnter): map's, filter's, sort's
// comparator and forEach's, of bodies no leaf's frameless run takes
// (regLeafRun),
// called from an interpreted caller. The callback's call never looked at
// whether its function had code: armed to enter it, it was run by the
// interpreter at every call, never compiled -- ssr's Render 6,332 such
// calls a run.
func TestJITCallbackEntersCode(t *testing.T) {
	t.Parallel()
	const src = `
var data = []; for (var i = 0; i < 64; i++) data.push(i);
function twice(x, k) { var s = 0; for (var j = 0; j < 3; j++) s += x * j + k; return s }
function mapped(n) { var s = 0; for (var j = 0; j < n; j++) s += data.map(twice).length; return s }
function keep(x) { var s = 0; for (var j = 0; j < 3; j++) s += x & j; return s !== 1 }
function filtered(n) { var s = 0; for (var j = 0; j < n; j++) s += data.filter(keep).length; return s }
function cmp(a, b) { var s = 0; for (var j = 0; j < 3; j++) s += a * j; return a - b }
function sorted(n) { var s = 0; for (var j = 0; j < n; j++) s += data.slice().reverse().sort(cmp)[3]; return s }
var acc = 0;
function each(x) { var s = 0; for (var j = 0; j < 3; j++) s += x * j; acc += s }
function eached(n) { for (var j = 0; j < n; j++) data.forEach(each); return acc }
`
	test := func(t *testing.T) {
		for _, tc := range []struct{ entry, cb string }{{"mapped", "twice"}, {"filtered", "keep"}, {"sorted", "cmp"}, {"eached", "each"}} {
			t.Run(tc.cb, func(t *testing.T) {
				rts := regNativeRuntimes(t, src)
				r := rts[0]
				// The caller kept in the interpreter, whose built-in's call
				// calls the callback from Go (regCallback), as ssr's
				// components' map calls do.
				fwdClosure(r, tc.entry).closureCode.jitRegRefused = true
				for range 20 {
					tailGiveRun(t, rts, tc.entry, Float(20))
				}
				before := r.RegNativeStats().Entries
				tailGiveRun(t, rts, tc.entry, Float(20))
				e := fwdClosure(r, tc.cb).closureCode.jitReg
				if e == nil || e.code == nil {
					t.Fatalf("the callback %s never compiled", tc.cb)
				}
				if r.RegNativeStats().Entries == before {
					t.Errorf("the callback's code never entered")
				}
			})
		}
	}
	t.Run("native", func(t *testing.T) { regBothMarking(t, test) })
	t.Run("nonative", func(t *testing.T) {
		nativeForTest(t, false)
		regBothMarking(t, test)
	})
}

// A numeric leaf runs in the kept window until it needs a frame. A
// conversion in that frame may itself call a built-in or throw.
func TestJITCallbackLeafWindow(t *testing.T) {
	t.Parallel()
	r := jitRuntimeForTest(t, Config{JIT: true})
	const src = `
		var sub = (a, b) => a - b, calls = 0
		var x = {valueOf() { calls++; return [1, 2].reduce(sub, 8) }}
		var bad = {valueOf() { calls++; throw 17 }}
		var a = [12, 2, x, 1].reduce(sub)
		var caught
		try { [2, bad].reduce(sub) } catch (e) { caught = e }
		[a, caught, calls, [8, 3].reduce(sub)].join()
	`
	v, err := r.Run(compileForTest(t, src))
	if err != nil || r.strGo(v.String()) != "4,17,2,5" {
		t.Fatalf("got %v, %v", v, err)
	}
	if !r.runNative {
		return
	}
	cb := r.regCallbackOf(regGlobalFn(t, r, "sub"), Undefined)
	if cb == nil {
		t.Fatal("numeric leaf has no kept window")
	}
	defer cb.end()
	if cb.c.leaf != regLeafCode {
		t.Fatalf("got leaf %d, want regLeafCode", cb.c.leaf)
	}
}

// A kept callback's return counts one run, just as a call from a script
// does. The native return handler already counts it in the feedback table,
// as the run's work, its return's position plus one: the budget's work
// spent is one run's of the return it took.
func TestJITCallbackCountsOnce(t *testing.T) {
	t.Parallel()
	regBothMarking(t, func(t *testing.T) {
		for _, baseline := range []bool{false, true} {
			r := jitRuntimeForTest(t, Config{JIT: true}.withNative(true))
			r.jitCallThreshold, r.jitICThreshold = 60000, 60000
			r.jitState().blFirst = baseline
			if _, err := r.Run(compileForTest(t, `
			  var sign = (x) => x < 0 ? -1 : x > 0 ? 1 : 0
			  sign(1)
			`)); err != nil {
				t.Fatal(err)
			}
			cb := r.regCallbackOf(regGlobalFn(t, r, "sign"), Undefined)
			if cb == nil {
				t.Fatal("sign has no kept callback")
			}
			if _, err := cb.call([]Value{Float(2)}); err != nil {
				t.Fatal(err)
			}
			cc := cb.cl.closureCode
			if baseline && blArch() && cc.jitBL == nil {
				t.Fatal("sign did not enter the baseline tier")
			}
			before, left := cc.jitRegTick, cc.blLeft
			// A negative argument takes the first return. Its work ends
			// there, even though the other arms have code after it.
			var work int64
			for _, ins := range cb.c.rc.Code {
				work++
				if ins.Op() == bytecode.RRet {
					break
				}
			}
			v, err := cb.call([]Value{Float(-2)})
			cb.end()
			if err != nil || v.Number() != -1 {
				t.Fatalf("sign(-2) = %v, %v", v, err)
			}
			if spent := before - cc.jitRegTick; spent%work != 0 || spent/work != 1 {
				t.Errorf("baseline %v: counted %d of the budget for one callback, its run's work %d", baseline, spent, work)
			}
			if got := cc.blLeft - left; got != work {
				t.Errorf("baseline %v: charged %d units of work, want %d", baseline, got, work)
			}
		}
	})
}

// A kept callback bypasses the optimizing tier's checks once that tier
// has judged its entry slow. Its polls must still advance a waiting
// baseline batch and start using the code in the same callback window.
func TestJITCallbackBaselinePoll(t *testing.T) {
	t.Parallel()
	regBothMarking(t, func(t *testing.T) {
		setTestSwitch(t, func(c *testConfig) { c.jit.baselineTier = true })
		r := jitRuntimeForTest(t, Config{JIT: true}.withNative(true))
		r.SetJITBackground(false)
		r.jitCallThreshold, r.jitICThreshold = 60000, 60000
		if _, err := r.Run(compileForTest(t, `
			var sign = (x) => x < 0 ? -1 : x > 0 ? 1 : 0
			sign(1)
		`)); err != nil {
			t.Fatal(err)
		}
		cb := r.regCallbackOf(regGlobalFn(t, r, "sign"), Undefined)
		if cb == nil || cb.st == nil {
			t.Fatal("no native callback")
		}
		defer cb.end()
		cc := cb.cl.closureCode
		cc.jitReg = &jitRegEntry{life: &jitEntry{entrySlow: true}}
		cc.jitEnters = true
		cc.blLeft = -100
		r.jitTest.blBatch = r.jit.blQueued + 2*len(cb.c.rc.Code)
		r.blDueOf(cc)
		r.interruptCounter = 2
		for _, x := range []int{1, -1} {
			v, err := cb.call([]Value{Int(x)})
			if err != nil || !v.IsNumber() || v.Number() != float64(x) {
				t.Fatalf("sign(%d) = %v, %v", x, v, err)
			}
			if x == 1 && (cb.set == nil || cc.jitBL != nil) {
				t.Fatal("first call did not leave a kept frame waiting for baseline code")
			}
		}
		if cc.jitBL == nil || cb.ctx.table != nativeBaselineTable {
			t.Fatal("callback did not enter its baseline code after the poll")
		}
	})
}
