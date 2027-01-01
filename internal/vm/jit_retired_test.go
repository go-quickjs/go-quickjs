//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"strings"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/jit/abi"
)

// Code let go of while one long run of native code goes on, which has it
// pinned (jitRegPinLevel), is not looked at again at the end of every call
// the run makes: jitRegCloseRetired's looks grow with the entries let go
// of, not with their number times the calls'. Every one is closed once the
// run has ended.
func TestJITRetiredLooks(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	looks := func(n int) (retired, looks uint64) {
		most := 0
		r, run := jitTierRuntimeWithForTest(t, 100, retiredSetup(n), func(rt *Runtime) {
			rt.objSetOwnRaw(rt.global, rt.atoms.intern("held"), rt.NewFunction("held", 0, func(rt *Runtime, _ Value, _ []Value) (Value, error) {
				if rt.jit != nil {
					most = max(most, len(rt.jit.regRetired))
				}
				return Undefined, nil
			}), propDefault)
		})
		run(fmt.Sprintf("all(%d)", n))
		s := r.jit
		if len(s.regRetired) != 0 || len(s.regDue) != 0 || len(s.regUsed) != 0 || len(s.goPinned) != 0 {
			t.Errorf("%d functions: %d left retired, %d due, %d used, %d pinned", n, len(s.regRetired), len(s.regDue), len(s.regUsed), len(s.goPinned))
		}
		if st := r.JITStats(); st.Retired != 0 || st.RetiredHeld != 0 || st.RetiredMost < int64(most)<<10 {
			t.Errorf("%d functions: the counts say %d retired, %d bytes, %d at most, of %d codes at once", n, st.Retired, st.RetiredHeld, st.RetiredMost, most)
		}
		return uint64(most), s.regRetiredLooks
	}
	few, fewLooks := looks(50)
	many, manyLooks := looks(400)
	t.Logf("50 functions: %d retired at once, %d looks; 400: %d, %d", few, fewLooks, many, manyLooks)
	if many < 200 {
		t.Fatalf("%d codes retired at once, of 400 functions: the test no longer has a run hold them", many)
	}
	if manyLooks > 8*many+100 {
		t.Errorf("%d looks at %d retired codes", manyLooks, many)
	}
}

// retiredSetup's all calls each of n functions with numbers, then strings
// and the rest, so that each is compiled, fails and is compiled again, in
// one loop, and each calls Go from its own level, which pins its code to
// the loop's run.
func retiredSetup(n int) string {
	var b strings.Builder
	b.WriteString("const fs = [], id = x => x, kinds = [1, 2.5, 'a', null, undefined, true];\n")
	for i := range n {
		fmt.Fprintf(&b, "fs.push(function (x) { let r = x + 1; r = JSON.stringify(x) + id(r); return r + %d });\n", i)
	}
	b.WriteString(`function call(f, a) { return f(a).length }
function all(n) { let s = 0; for (let i = 0; i < n; i++) { for (const k of kinds) for (let j = 0; j < 150; j++) s += call(fs[i], k); held() } return s }`)
	return b.String()
}

// Code let go of under a run of native code that does not leave is closed
// once no native call is in it, not once the run has left: each flush lets
// go of the code of n functions the loop has not called for a while, which
// calls Go had made from had pinned to the run, and which are compiled again
// at the next round. A round's at the most are held at once.
func TestJITRetiredUnderOneRun(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	const n, rounds = 100, 120
	var epoch uint64
	var most, end, native int
	// A look of the flush's is a compile's: two functions a round are new.
	fresh := "const fresh = [" + strings.Repeat("function (x) { return '' + id(x) },", 2*rounds) + "];"
	r, run := jitTierRuntimeWithForTest(t, 8, retiredSetup(n)+fresh+`
function many(n) { let s = 0; for (let i = 0; i < n; i++) for (const k of kinds) for (let j = 0; j < 5; j++) s += call(fs[i], k); return s }
function idle(f) { let s = 0; for (let i = 0; i < 25; i++) tick(); for (let i = 0; i < 20; i++) s += call(f, i); return s }
function long(n, m) { let s = 0; for (let q = 0; q < m; q++) { s += many(n); s += idle(fresh[2 * q]); s += idle(fresh[2 * q + 1]); held() } return s }`, func(rt *Runtime) {
		rt.objSetOwnRaw(rt.global, rt.atoms.intern("tick"), rt.NewFunction("tick", 0, func(rt *Runtime, _ Value, _ []Value) (Value, error) {
			if rt.jit != nil {
				epoch++
			}
			return Undefined, nil
		}), propDefault)
		rt.objSetOwnRaw(rt.global, rt.atoms.intern("held"), rt.NewFunction("held", 0, func(rt *Runtime, _ Value, _ []Value) (Value, error) {
			if s := rt.jit; s != nil {
				most, end = max(most, len(s.regRetired)), len(s.regRetired)
				if s.ctxTop != 0 {
					native++
				}
			}
			return Undefined, nil
		}), propDefault)
	})
	r.jitTest.clocks = func(*jitState) (uint64, bool) { return epoch, true }
	// The cache looks for what to flush at polls: one at every budget.
	r.jitState().enc.EdgeClock = abi.EdgeClockStopped
	// How often a function's code is let go of goes by where the heap's
	// collections lie, as what they take of its caches has it compiled again.
	// The first is a major one if Go's collector has run by now, for whatever
	// test beside this one: here it always is.
	r.heap.CollectMajor()
	run(fmt.Sprintf("long(%d, %d)", n, rounds))
	t.Logf("%d of %d rounds under native code; at most %d codes retired, %d at the last; %d flushed", native, rounds, most, end, r.jit.flushed)
	if native < rounds/2 || r.jit.flushed < 4*n {
		countFatalf(t, "%d rounds under native code, %d codes flushed: the test no longer lets code go under a run", native, r.jit.flushed)
	}
	if most > n {
		t.Errorf("%d codes retired at once under one run, of %d functions", most, n)
	}
}

// Code let go of while the handlers run a native level's callee, or a call
// of Go has put levels' frames off, is closed at once if no level runs its
// function: it had waited for the end of a run that had pinned code, and
// held its realm until one came.
func TestJITRetiredBelowACall(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	for _, c := range []struct{ name, src string }{
		{"callee", `function call(i) { return drop(i) + 1 } function hot(n) { let s = 0; for (let i = 0; i < n; i++) s += call(i); return s }`},
		{"tail", `function call(i) { return drop(i) } function hot(n) { let s = 0; for (let i = 0; i < n; i++) s += call(i); return s }`},
		{"map", `const a = [1, 2, 3]; function hot(n) { let s = 0; for (let i = 0; i < n; i++) s += a.map(x => drop(x)).length; return s }`},
		{"handlers", `const w = {}; function cold(i) { with (w) { return drop(i) + 1 } } function hot(n) { let s = 0; for (let i = 0; i < n; i++) s += cold(i); return s }`},
		{"getter", `const o = { get p() { return drop(1) } }; function hot(n) { let s = 0; for (let i = 0; i < n; i++) s += o.p; return s }`},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			var on bool
			dropped, open, under := 0, 0, 0
			r, run := jitTierRuntimeWithForTest(t, 8, `const gs = [x => x + 1, x => x * 2, x => x - 3];
function warm() { let s = 0; for (let i = 0; i < 3000; i++) for (const g of gs) s += g(i); return s }
`+c.src, func(rt *Runtime) {
				rt.objSetOwnRaw(rt.global, rt.atoms.intern("drop"), rt.NewFunction("drop", 0, func(rt *Runtime, _ Value, _ []Value) (Value, error) {
					s := rt.jit
					if !on || s == nil || s.ctxTop == 0 {
						return Int(1), nil
					}
					called, hot := s.regCalledFns(), regEntryNamedForTest(rt, "hot")
					for key, e := range s.regCache {
						if e.code != nil && e != hot && !s.regInUseOf(e, called) {
							code := e.code
							s.regLetGo(key, e)
							dropped++
							if code.Size() != 0 {
								open++
							}
							if len(s.lazy) != 0 || s.jitInL != 0 {
								under++
							}
						}
					}
					return Int(1), nil
				}), propDefault)
			})
			run("hot(3000)")
			run("hot(3000)")
			for range 5 {
				run("warm()")
				on = true
				run("hot(5)")
				on = false
			}
			s := r.jit
			t.Logf("%d codes let go of, %d under a call's levels, %d left open", dropped, under, open)
			// Only native handlers run a native level's callee.
			if under == 0 && (c.name != "handlers" || r.jitInOn()) {
				countErrorf(t, "no code let go of under a call's levels: the test tests nothing")
			}
			if open+len(s.regRetired) != 0 {
				t.Errorf("%d codes no level runs left open, %d entries retired at the end", open, len(s.regRetired))
			}
		})
	}
}
