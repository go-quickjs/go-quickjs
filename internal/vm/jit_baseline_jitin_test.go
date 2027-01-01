//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"strings"
	"testing"
)

// jitInBaselineSetup has a native caller, byNative, call T's run through a
// megamorphic site, emit's o.run(i), once in 30 of its turns. T's run is
// longer than a function inlines in all (ssa.MaxInlineTotal), so that the
// callee rule never compiles it for its callers (jitRegCalledOften), and
// its own budget is not spent in the test: each of its calls is jitIn's.
// mode picks what it does besides its body's arithmetic: 1 a miss of its
// baseline code (a string's length at a site that met numbers), 2 a host
// call (Object.keys), 3 a throw its caller catches, 4 a call of its own
// (helper).
func jitInBaselineSetup() string {
	return `
	var mode = 0;
	class A { run(i) { return 1 } } class B { run(i) { return 2 } } class C { run(i) { return 3 } }
	class D { run(i) { return 4 } } class E { run(i) { return 5 } }
	function helper(i) { return (i & 3) + 1 }
	class T { constructor() { this.v = 7 } run(i) {
		let s = this.v * 3, x = i;` + strings.Repeat(`x=(x*3+1)|0;`, jitLongRepeatsForTest(1350)) + `s = (s + (x & 1)) | 0;
		if (mode === 1 && i % 50 === 0) s += ("" + i).length;
		if (mode === 2 && i % 97 === 0) s += Object.keys(this).length;
		if (mode === 3 && i % 89 === 0) throw new Error("x" + i);
		if (mode === 4) s += helper(i);
		return s } }
	const kinds = [];
	for (let k = 0; k < 29; k++) kinds.push([new A, new B, new C, new D, new E][k % 5]);
	kinds.push(new T);
	function emit(o, i) { return o.run(i) }
	function byNative(n) { let s = 0; for (let i = 0; i < n; i++) { try { s += emit(kinds[i % 30], i) } catch (e) { s += 1000 } } return s }`
}

// jitIn enters a callee's baseline code at its entry word (nativegen's
// jitEnter), with the baseline table the context's, where its template has
// baseline code, and runs it by the feedback dispatcher's table where it
// has none: T's run, called by jitIn, answers as the interpreter's does
// through a miss, a host call, a throw and a call of its own, with its
// baseline code and after it is dropped, idle and marking.
func TestJITInEntersBaselineCode(t *testing.T) {
	t.Parallel()
	if !jitSSABackend || !blArch() {
		t.Skip("no SSA backend or no baseline code on this architecture")
	}
	steps := []string{"byNative(600)", "byNative(600)", "byNative(600)", "byNative(600)"}
	for mode := 1; mode <= 4; mode++ {
		steps = append(steps, fmt.Sprintf("mode = %d; byNative(900)", mode))
	}
	steps = append(steps, "drop", "mode = 4; byNative(900)", "mode = 3; byNative(900)", "mode = 0; byNative(900)")
	answers := func(r *Runtime, onStep func(i int)) []string {
		var out []string
		if _, err := r.Run(compileForTest(t, jitInBaselineSetup())); err != nil {
			t.Fatal(err)
		}
		for i, s := range steps {
			if s == "drop" {
				if onStep != nil {
					onStep(i)
				}
				continue
			}
			v, err := r.Run(compileForTest(t, s))
			if err != nil {
				t.Fatalf("%s: %v", s, err)
			}
			out = append(out, fmt.Sprint(v.Number()))
			if onStep != nil {
				onStep(i)
			}
		}
		return out
	}
	ri := newTestRuntime(t, Config{})
	want := answers(ri, nil)
	ri.Close()
	regBothMarking(t, func(t *testing.T) {
		r := newTestRuntime(t, Config{JIT: true}.withNative(true))
		defer r.Close()
		// With the JIT's own budgets: with QJS_JIT_STRESS's of a few
		// back edges and a collection at every safepoint, a check is due at nearly
		// every call, and the handlers leave a call where one is to Go.
		jitDefaultsForTest(r)
		r.jitState().blFirst = true
		r.jitCallThreshold, r.jitICThreshold = 400, 30
		r.SetJITBackground(false)
		if !r.jitInOn() {
			t.Skip("no calls by the handlers for native code (jitInOn)")
		}
		var tcc *closureCode
		var ins0 uint64
		withBL, dropped := 0, 0
		got := answers(r, func(i int) {
			if tcc == nil {
				v, err := r.Run(compileForTest(t, "kinds[29].run"))
				if err != nil || !v.IsObject() {
					t.Fatalf("T's run: %v, %v", v, err)
				}
				tcc = r.objFn(v.Object()).closure.closureCode
			}
			ins, _, _, _ := r.JITInCounts()
			if steps[i] == "drop" {
				// What a drop of its baseline code leaves its template
				// (jitBLDrop): no entry word, no pc map.
				tcc.jitBL, tcc.jitBLMap, tcc.jitBLEntry, tcc.jitBLOff = nil, 0, 0, 0
				ins0 = ins
				return
			}
			if i >= 4 && ins > ins0 {
				if tcc.jitBLEntry != 0 {
					withBL++
				} else {
					dropped++
				}
			}
			ins0 = ins
		})
		for i := range want {
			if got[i] != want[i] {
				t.Errorf("step %d: %s, want %s", i, got[i], want[i])
			}
		}
		if tcc == nil || withBL < 4 {
			countErrorf(t, "T's run called by jitIn with baseline code in %d steps; want the 4 modes'", withBL)
		}
		if dropped < 2 {
			countErrorf(t, "T's run called by jitIn with its baseline code dropped in %d steps; want 2 or more", dropped)
		}
		if tcc != nil && tcc.jitReg != nil && tcc.jitReg.code != nil {
			t.Errorf("T's run compiled; its calls were to stay jitIn's")
		}
	})
}
