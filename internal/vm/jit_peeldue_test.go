//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"slices"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/jit/ssa"
)

// peelDueSrc's rep replaces by a RegExp at each turn of its loop and, at
// its last turns, reads RegExp's legacy statics, getters Go answers for
// native code: what those reads learn makes a compile of rep due while
// its loop runs, and the read native code makes next leaves for it.
const peelDueSrc = `var R = { g: /(a)(b)?/g, n: /(a)(b)?/, y: /a/y }
function rep(ss, re, t, n) { var len = 0, last = []; for (var i = 0; i < n; i++) { var s = ss[i % ss.length]; var v = s.replace(re, t); len += v.length; if (i >= n - ss.length) last.push(v + '|' + re.lastIndex + '|' + RegExp.lastMatch + '|' + RegExp.leftContext.length) } return len + ' ' + last.join(' ') }
`

// A call of Go that leaves native code only because a compile is due,
// inside a loop the code peeled, has Go go on in the interpreter to the
// loop's back edge, learning no entry there (jitDriveStepBegin): an entry
// inside the loop would leave its copy unmade in every compile after
// (ssa's peelGuard). rep's code, at each case's last compile, is peeled
// -- its replace's leaf call in the loop and in its peeled iteration --
// and answers as the interpreter does, with the collector idle and while
// it marks.
func TestJITPeelKeptPastALeaveForACompile(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	for _, marking := range jitMarkingModes() {
		t.Run(fmt.Sprintf("marking=%v", marking), func(t *testing.T) {
			t.Parallel()
			if marking {
				jitMarkingForTest(t)
			}
			for _, call := range []string{
				"rep(['xabab', 'zab', 'q', ''], R.g, '', 50)",
				"rep(['xabab', 'zab', 'q'], R.n, '-', 50)",
				"(R.y.lastIndex = 0, rep(['aaa', 'baa', 'a'], R.y, 'Y', 50))",
			} {
				r := jitAgreesForTest(t, peelDueSrc, call, call, call, call, call, call)
				v := jitNativeCodeForTest(t, r, "rep")
				leaves := 0
				for _, st := range v.code.GoCallStates() {
					if ssa.GoOp(st.Op&0xff) == ssa.GoLeaf && st.Leaf == uintptr(r.strReplaceFn) {
						leaves++
					}
				}
				if len(v.reg.peeled) != 1 || leaves != 2 {
					t.Errorf("%s: rep's code peels the loops at %v, its replace a leaf's call %d times; want its loop peeled, twice", call, v.reg.peeled, leaves)
				}
			}
		})
	}
}

// peelLevelSrc's each functions are peelDueSrc's rep reading the statics at
// their last k turns alone, each with a call of Go of another kind at every
// turn, and out calls one m times, natively once both have code. nest calls
// itself, by a callback of a replace Go makes, at its last turns, before it
// reads the statics.
const peelLevelSrc = peelDueSrc + `
function plain(ss, re, t, n, k) { var len = 0, last = ''; for (var i = 0; i < n; i++) { var s = ss[i % ss.length]; var v = s.replace(re, t); len += v.length; if (i >= n - k) last += v + '|' + RegExp.lastMatch + '|' + RegExp.leftContext.length } return len + ' ' + last }
function keys(ss, re, t, n, k) { var len = 0, last = ''; for (var i = 0; i < n; i++) { var s = ss[i % ss.length]; len += Object.keys(ss).length; var v = s.replace(re, t); len += v.length; if (i >= n - k) last += v + '|' + RegExp.lastMatch + '|' + RegExp.leftContext.length } return len + ' ' + last }
function fwd(ss, re, t, n, k) { var len = 0, last = ''; for (var i = 0; i < n; i++) { var s = ss[i % ss.length]; len += Array.of.apply(null, arguments).length; var v = s.replace(re, t); len += v.length; if (i >= n - k) last += v + '|' + RegExp.lastMatch + '|' + RegExp.leftContext.length } return len + ' ' + last }
function nest(ss, re, t, n, d) { var len = 0, last = []; for (var i = 0; i < n; i++) { var s = ss[i % ss.length]; var v = s.replace(re, t); len += v.length; if (i >= n - ss.length) { if (d > 0) last.push('x'.replace('x', function () { return nest(ss, re, t, n, d - 1) })); last.push(v + '|' + re.lastIndex + '|' + RegExp.lastMatch + '|' + RegExp.leftContext.length) } } return len + ' ' + last.join(' ') }
function out(f, ss, re, t, n, k, m) { var r = ''; for (var j = 0; j < m; j++) r = f(ss, re, t, n, k); return r }
`

// peelModes runs test on the spot and with compiles in the background,
// installed at the first and at the third check after they were handed
// over, with the collector idle and marking.
func peelModes(t *testing.T, test func(t *testing.T, c jitStressConfig)) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	for _, marking := range jitMarkingModes() {
		for _, c := range []jitStressConfig{{}, {background: true, checks: 1}, {background: true, checks: 3}} {
			t.Run(fmt.Sprintf("marking=%v/background=%v/checks=%d", marking, c.background, c.checks), func(t *testing.T) {
				t.Parallel()
				if marking {
					jitMarkingForTest(t)
				}
				test(t, c)
			})
		}
	}
}

// The rule holds however the frame goes on (jitDriveStepBegin): a native
// callee's, unwound as its call of Go left (jitUnwindFinish), for each kind
// of call that leaves for a compile due; and a frame of the function's that
// waits, in a peeled loop, for a call of Go inside which the function is
// compiled again (jitRegReoptimize). Each function's code at its last
// compile is peeled, and no entry in its loop is learned.
func TestJITPeelKeptPastALevelsLeaveForACompile(t *testing.T) {
	peelModes(t, func(t *testing.T, c jitStressConfig) {
		calls := map[string][]string{}
		for _, name := range []string{"plain", "keys", "fwd"} {
			at := func(k, m int) string {
				return fmt.Sprintf("out(%s, ['xabab', 'zab', 'q'], R.n, '-', 30, %d, %d)", name, k, m)
			}
			calls[name] = []string{at(3, 1), at(0, 1), at(0, 40), at(0, 40), at(3, 40), at(3, 40)}
		}
		call := "nest(['xabab', 'zab', 'q'], R.n, '-', 50, 1)"
		calls["nest"] = []string{call, call, call, call, call, call}
		for name, rounds := range calls {
			r := jitAgreesForTestWith(t, c, peelLevelSrc, rounds...)
			life, re := jitNamedForTest(r, name)
			if re == nil || re.code == nil || re.invalid {
				t.Fatalf("%s has no code", name)
			}
			inLoop := slices.ContainsFunc(life.resumed, func(pc uint32) bool { return pc != 0 })
			if len(re.peeled) != 1 || inLoop {
				t.Errorf("%s's code peels the loops at %v, entries learned %v; want its loop peeled, none in it", name, re.peeled, life.resumed)
			}
			if c.background && r.jit.bgSubmitted == 0 {
				t.Errorf("%s: no compile in the background", name)
			}
		}
	})
}

// A frame that leaves a peeled loop's code for what its call needs, not for
// a compile due, still has the entry after the call learned: here a callee
// inlined in the loop whose reads of the statics Go runs at an exit, at
// every turn from n-k on. A call of a hundred thousand such turns goes on
// natively past each, not in the interpreter.
func TestJITEntryLearnedPastALeaveThatStays(t *testing.T) {
	peelModes(t, func(t *testing.T, c jitStressConfig) {
		// The compile in the background is taken at the third check: with one at
		// every call it comes at another turn, and a second entry is learned.
		collectWhenDue(t)
		const src = peelDueSrc + `
function sum(x, k) { return x + (k > 0 ? RegExp.lastMatch.length + RegExp.leftContext.length : 0) }
function calls(ss, re, t, n, k) { var len = 0; for (var i = 0; i < n; i++) { var s = ss[i % ss.length]; var v = s.replace(re, t); len += sum(v.length, i - n + k) } return len }
`
		at := func(n, k int) string { return fmt.Sprintf("calls(['xabab', 'zab', 'q'], R.n, '-', %d, %d)", n, k) }
		r := jitAgreesForTestWith(t, c, src, at(30, 3), at(30, 0), at(30, 0), at(30, 0), at(30, 3), at(30, 3), at(30, 3), at(30, 3), at(30, 3), at(30, 3))
		life, _ := jitNamedForTest(r, "calls")
		if life == nil || len(life.resumed) != 1 {
			t.Fatalf("calls's learning: %+v; want one entry", life)
		}
		before := life.goOns
		if _, err := r.Run(compileForTest(t, at(100000, 100000))); err != nil {
			t.Fatal(err)
		}
		if n := life.goOns - before; n > 2 {
			t.Errorf("the interpreter went on with the long call %d times, want at most 2", n)
		}
		_, re := jitNamedForTest(r, "calls")
		if re == nil || re.code == nil || re.invalid {
			t.Fatal("calls has no code")
		}
		// The code of the function's, or that kept for its loop.
		if !slices.ContainsFunc(append([]*jitRegEntry{re}, re.loopCodes()...), func(e *jitRegEntry) bool {
			return !e.invalid && e.code != nil && e.code.HasEntry(e.ipc(int(life.resumed[0])))
		}) {
			t.Errorf("entry %v learned, which none of calls's code has", life.resumed)
		}
	})
}
