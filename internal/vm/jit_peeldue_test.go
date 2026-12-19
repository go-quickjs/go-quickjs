//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"testing"
	"unsafe"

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
					if ssa.GoOp(st.Op&0xff) == ssa.GoLeaf && st.Leaf == uintptr(unsafe.Pointer(r.strReplaceFn)) {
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
