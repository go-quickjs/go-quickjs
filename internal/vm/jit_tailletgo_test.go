//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"testing"
)

// tailLetGoSetup's finish and plain end in a call in tail position of at,
// through Function.prototype.call and plainly, which run makes with the
// stack deep past the depth where a call in tail position ends its frame.
const tailLetGoSetup = `"use strict";
	function at(n, t, e) { n.type = t; n.end = e; if (this !== undefined && this.locs) n.loc = e; return n; }
	function finish(n, t) { return at.call(this, n, t, this.last); }
	function plain(n, t) { return at(n, t, 5); }
	const p = { last: 3, locs: false, finish, plain };
	function run(k, m) { let s = 0; for (let i = 0; i < m; i++) s += p[k]({ type: 0, end: 0 }, i).end; return s; }
	function deep(d, k, m) { return d === 0 ? run(k, m) : deep(d - 1, k, m) + 0; }
	function drive(k, m) { let s = 0; for (let i = 0; i < m; i++) s += deep(40, k, 50) + 0; return s; }`

// TestJITTailCalleeLetGo has the cache let go of the code of a function
// called in tail position deep in the stack alone, and checks that it is
// compiled again at those calls: the template keeps the code let go of
// until something asks for it (jitRegLetGoOf), and a call in tail position
// asked nothing of a function that seemed to have code (jitRegTailAsks).
// Where the code had been judged slow at its entries, which has Go's calls
// decline it before they see that it was let go of, nothing else asked, and
// each such call left native code.
func TestJITTailCalleeLetGo(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	for _, name := range []string{"finish", "plain"} {
		for _, slow := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s,slow=%v", name, slow), func(t *testing.T) {
				t.Parallel()
				drive := fmt.Sprintf("drive(%q, 20)", name)
				r := jitAgreesForTest(t, tailLetGoSetup, drive, drive, drive, drive, drive, drive, drive, drive)
				at := jitGlobalClosureForTest(r, "at")
				key := r.jitRegKeyOf(at)
				e := r.jit.regCache[key]
				if e == nil || e.code == nil || e.invalid {
					t.Fatalf("at has no code after 8,000 calls: %+v", e)
				}
				r.jit.regLetGo(key, e)
				if slow {
					e.life.entrySlow, e.life.slowFrom = true, e.life.slowCalls
				}
				exits := func() uint64 {
					h := r.RegNativeStats().HostOps
					return h["tail_call_w"] + h["tail_call_method_w"]
				}
				before := exits()
				jitRunRoundsLikeInterpForTest(t, r, tailLetGoSetup, drive, drive, drive, drive)
				n := exits() - before
				ne := r.jit.regCache[key]
				t.Logf("%d exits at the call in tail position; compiled again %v", n, ne != nil && ne.code != nil)
				if ne == nil || ne.code == nil {
					t.Errorf("at, let go of, not compiled again by 4,000 calls")
				}
				if n > 400 {
					t.Errorf("%d exits at the call in tail position over 4,000 calls, want few", n)
				}
			})
		}
	}
}
