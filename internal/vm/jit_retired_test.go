//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"strings"
	"testing"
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
			rt.global.setOwnRaw(rt.atoms.intern("held"), rt.NewFunction("held", 0, func(rt *Runtime, _ Value, _ []Value) (Value, error) {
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
