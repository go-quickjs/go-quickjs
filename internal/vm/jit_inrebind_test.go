//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"strings"
	"testing"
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

// Levels of several functions' code call T's run by jitIn in turn on their
// loops' native contexts -- the run's own level of other code, a native
// callee's of other code, one two levels down, a built-in loop's callback
// -- its frames leaving for Go (a host call, a throw its caller catches, a
// stack trace): the answers, stack traces' lengths among them, are the
// interpreter's and the Go table's, idle and marking; the callees' frames
// are made past their levels at the depths Go makes the levels' (no depth
// off); jitIn makes the calls, with no level given a native context of
// its own.
func TestJITInLevelsOfOtherCode(t *testing.T) {
	t.Parallel()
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
			out = append(out, r.strGo(v.String()))
		}
		return out
	}
	ri := newTestRuntime(t, Config{})
	want := answers(ri)
	ri.Close()
	rg := newTestRuntime(t, Config{JIT: true}.withNative(false))
	if got := answers(rg); strings.Join(got, "|") != strings.Join(want, "|") {
		t.Errorf("the Go table: %v, want %v", got, want)
	}
	rg.Close()
	regBothMarking(t, func(t *testing.T) {
		r := newTestRuntime(t, Config{JIT: true}.withNative(true))
		defer r.Close()
		r.jitCallThreshold, r.jitICThreshold = 400, 30
		r.SetJITBackground(false)
		if !r.jitInOn() {
			t.Skip("no calls by the handlers for native code (jitInOn)")
		}
		got := answers(r)
		for i := range want {
			if got[i] != want[i] {
				t.Errorf("step %d (%s): %s, want %s", i, steps[i], got[i], want[i])
			}
		}
		ins, fall, att, ends := r.JITInCounts()
		if r.jit.jitInDepthOff != 0 {
			t.Errorf("%d levels' frames at another depth than jitIn made their callees' past", r.jit.jitInDepthOff)
		}
		if ins == 0 {
			countErrorf(t, "no call by the handlers")
		}
		if att != 0 {
			t.Errorf("%d native contexts given, want none", att)
		}
		t.Logf("%d calls by the handlers, %d left to Go, %d ended by Go, refused %v", ins, fall, ends, r.JITInRefusals())
	})
}
