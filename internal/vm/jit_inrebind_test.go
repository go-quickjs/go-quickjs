//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"strings"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/jit/abi"
)

// jitInOtherSetup has levels of several functions' code call T's run by
// jitIn in turn, each in the native context the level before it had: the
// run's own level of other code (dA, dB), a native callee's level of other
// code (emit, emit2, from dC and dE), one two levels down (mid's emit, from
// dD), and a built-in loop's callback (dF's forEach). T's run is longer
// than a function inlines in all, never compiled for its callers, and its
// mode leaves its frames for Go: a host call (2), a throw its caller
// catches (3), a stack trace (5).
func jitInOtherSetup() string {
	return `
	var mode = 0;
	const px = new Proxy({ x: 1 }, {});
	class A { run(i) { return 1 } } class B { run(i) { return 2 } } class C { run(i) { return 3 } }
	class D { run(i) { return 4 } } class E { run(i) { return 5 } }
	class T { constructor() { this.v = 7 } run(i) {
		let s = this.v * 3, x = i;` + strings.Repeat(`x=(x*3+1)|0;`, jitLongRepeatsForTest(1350)) + `s = (s + (x & 1)) | 0;
		if (mode === 2 && i % 7 === 0) s += Object.keys(this).length;
		if (mode === 3 && i % 11 === 0) throw new Error("x" + i);
		if (mode === 5 && i % 13 === 0) s += new Error().stack.split("\n").length;
		if (mode === 6) s += px.x;
		return s } }
	const kinds = [];
	for (let k = 0; k < 29; k++) kinds.push([new A, new B, new C, new D, new E][k % 5]);
	kinds.push(new T);
	function side(i) { with ({}) {} return arguments.length - 1 }
	function emit(o, i) { return o.run(i) + side(i) }
	function emit2(o, i) { const r = o.run(i); return r + side(i) }
	function mid(o, i) { return emit(o, i) + side(i) }
	function dA(n) { let s = 0; for (let i = 0; i < n; i++) { try { s += kinds[i % 30].run(i) + side(i) } catch (e) { s += 1000 } } return s }
	function dB(n) { let s = 1; for (let i = 0; i < n; i++) { try { s += kinds[i % 30].run(i) + side(i) } catch (e) { s += 999 } } return s }
	function dC(n) { let s = 0; for (let i = 0; i < n; i++) { try { s += emit(kinds[i % 30], i) } catch (e) { s += 1000 } } return s }
	function dE(n) { let s = 2; for (let i = 0; i < n; i++) { try { s += emit2(kinds[i % 30], i) } catch (e) { s += 998 } } return s }
	function dD(n) { let s = 0; for (let i = 0; i < n; i++) { try { s += mid(kinds[i % 30], i) } catch (e) { s += 997 } } return s }
	function dF(n) { let s = 0; const a = []; for (let i = 0; i < n; i++) a.push(i);
		a.forEach(i => { try { s += emit(kinds[i % 30], i) } catch (e) { s += 996 } }); return s }
	function all(n) { return [dA(n), dB(n), dC(n), dE(n), dD(n), dF(n), dB(n), dA(n), dE(n), dC(n)].join() }`
}

// jitIn rebinds a native context to a level of other code natively
// (nativegen's jitRebind), writing what Go's attach would (jitInAttach):
// at every region Go runs the callee's frames in after an exit, the
// native context's state is the level's -- its register code, closure,
// frame and window, its Code and Locals -- whether Go attached it or jitIn
// rebound it, and so at each call of Go from a level whose native context
// is current (side's, which keeps its arguments, jitIn's never), idle and
// marking; the answers are the interpreter's.
func TestJITInRebindsOtherCode(t *testing.T) {
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	steps := []string{"all(300)", "all(300)", "all(300)"}
	for _, m := range []int{2, 3, 5, 6, 0} {
		steps = append(steps, fmt.Sprintf("mode = %d; all(600)", m))
	}
	answers := func(r *Runtime) []string {
		if _, err := r.Run(compileForTest(t, jitInOtherSetup())); err != nil {
			t.Fatal(err)
		}
		var out []string
		for _, s := range steps {
			v, err := r.Run(compileForTest(t, s))
			if err != nil {
				t.Fatalf("%s: %v", s, err)
			}
			out = append(out, v.String().Go())
		}
		return out
	}
	ri := newTestRuntime(t, Config{})
	want := answers(ri)
	ri.Close()
	regBothMarking(t, func(t *testing.T) {
		var regions, wrong int
		var first string
		jitTestSwitch(t, func(jc *jitTestConfig) {
			jc.inLevel = func(ctx *abi.Context, nc *nativeCtx, run jitRegRun) {
				regions++
				st := nc.st
				var why string
				switch {
				case st.c != run.c:
					why = "register code"
				case st.cl != run.f.cl:
					why = "closure"
				case st.f != run.f:
					why = "frame"
				case st.wb != run.wb:
					why = "window"
				case nc.jitCode != uintptr(ctx.Code):
					why = "Code"
				case nc.jitLocals != uintptr(ctx.Locals):
					why = "Locals"
				}
				if why != "" {
					if wrong++; first == "" {
						first = why
					}
				}
			}
		})
		r := newTestRuntime(t, Config{JIT: true}.withNative(true))
		defer r.Close()
		r.jitCallThreshold, r.jitICThreshold = 400, 30
		r.SetJITBackground(false)
		if !r.jitInOn() {
			t.Skip("no calls by the handlers for native code (jitInOn)")
		}
		counts := func() (uint64, uint64) {
			if r.jit == nil {
				return 0, 0
			}
			return r.jit.jitInRebinds, r.jit.jitInDepthOff
		}
		rebinds0, off0 := counts()
		got := answers(r)
		rebinds1, off1 := counts()
		for i := range want {
			if got[i] != want[i] {
				t.Errorf("step %d (%s): %s, want %s", i, steps[i], got[i], want[i])
			}
		}
		if wrong != 0 {
			t.Errorf("%d of %d levels' native contexts not the level's, first: %s", wrong, regions, first)
		}
		if n := off1 - off0; n != 0 {
			t.Errorf("%d levels' frames at another depth than jitIn made their callees' past", n)
		}
		rebinds := rebinds1 - rebinds0
		if rebinds == 0 || regions == 0 {
			t.Errorf("%d native rebinds, %d regions: the test makes none", rebinds, regions)
		}
		refused := r.JITInRefusals()
		other := refused["attach: other code, run's level"] + refused["attach: other code, native callee's level"] + refused["missed: stale code"]
		if other > 10 {
			t.Errorf("%d attaches and misses of a level of other code: jitIn did not rebind them", other)
		}
		t.Logf("%d native rebinds, %d levels checked, %d attaches and misses of other code", rebinds, regions, other)
	})
}
