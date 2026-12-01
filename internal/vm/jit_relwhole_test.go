//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"slices"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
	"github.com/go-quickjs/go-quickjs/internal/jit/ir"
)

// relWholeSetup is a query's callback of the kind Octane's Box2D's pair
// search passes its tree: it compares objects relationally -- with a
// captured binding (jnlt_upval), with a register (jnge), with an
// immediate (jngt_imm) -- each operand's conversion a call of valueOf,
// which counts its calls; and under, which compares a number with a
// captured object, a branch whose register operand is no object.
const relWholeSetup = `
	var calls = 0;
	function N(i) { this.i = i }
	N.prototype.valueOf = function () { calls++; return this.i };
	var nodes = [];
	for (var i = 0; i < 16; i++) nodes.push(new N(i));
	function each(a, cb) { for (var i = 0; i < a.length; i++) if (!cb(a[i])) return }
	var pairs = (function () {
		var n, s, m;
		function pair(t) {
			if (t == m) return true;
			var lo = t < m ? t : m;
			var hi = t >= m ? t : m;
			if (t > 7) n++;
			s = (s + lo.i * 16 + hi.i) | 0;
			return true;
		}
		return function () {
			n = 0, s = 0;
			for (var f = 0; f < 4; f++) {
				m = nodes[f];
				each(nodes, pair);
			}
			return s * 1000 + n + calls;
		};
	})();
	var under;
	(function () {
		var m = new N(5);
		under = function (a) { var x = a[0].i; if (x < m) return 1; return 2 };
	})();`

// A relational comparison's branch that met an object, whose operands'
// conversion may run script, is compared whole by Go from native code once
// learned (Hints' WholeOps), as a loose equality's is, native code going on
// at the branch's target or after it: of two registers, of a register and
// its immediate, of a register and a captured binding. Left to an exit,
// the callback above left native code at each run, the interpreter
// finishing it: Box2D's callback ended about a hundred runs a run in the
// interpreter so. Whether such code pays for its calls of Go is the
// stretches' judgment's (jitRegStretchWork). Each answer, valueOf's calls
// among it, is the interpreter's.
func TestJITRelationalComparedWhole(t *testing.T) {
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	for _, native := range []bool{true, false} {
		t.Run(fmt.Sprint("native=", native), func(t *testing.T) {
			nativeForTest(t, native)
			regBothMarking(t, func(t *testing.T) {
				both := jitBothForTest(t, relWholeSetup)
				both.jit.SetJITReport(true)
				for range 30 {
					both.agree(t, `pairs()`)
				}
				before := both.jit.RegNativeStats()
				for range 10 {
					both.agree(t, `pairs()`)
				}
				after := both.jit.RegNativeStats()
				for _, op := range []string{"jnlt_upval", "jnge", "jngt_imm"} {
					if n := after.HostOps[op] - before.HostOps[op]; n != 0 {
						t.Errorf("%s left native code %d times once learned", op, n)
					}
				}
				// pair's code compares the three whole.
				whole := 0
				for k, e := range both.jit.jit.regCache {
					if fn := k.Value(); fn == nil || fn.Name != "pair" || e.invalid || e.p == nil {
						continue
					}
					for _, in := range e.p.Code {
						if in.Op == ir.Branch && in.Whole {
							whole++
						}
					}
				}
				if whole != 3 {
					t.Errorf("pair's code compares %d branches whole, want 3", whole)
				}
				var ended uint64
				for why, n := range after.Ended {
					ended += n - before.Ended[why]
				}
				if ended != 0 {
					t.Errorf("runs ended in the interpreter %d times once learned: %v", ended, after.Ended)
				}
			})
		})
	}
}

// A branch Go makes whole at a host exit -- under's x < m, of a number and
// an object, which is not learned as compared whole, its register operand
// no object -- goes on at its target or after it, where the code had no
// entry and never got one: the run ended in the interpreter at each. The
// code has no entry there until Go has gone on there, as after anything
// else Go makes whole (ssa.Func's Unresumed); then it is compiled again
// with it. Each answer is the interpreter's.
func TestJITBranchLeftWholeResumes(t *testing.T) {
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	defer holdCollectorNow(t)()
	both := jitBothForTest(t, relWholeSetup)
	for range 30 {
		both.agree(t, `under([nodes[2]]) + under([nodes[9]]) * 10`)
	}
	cl := jitGlobalClosureForTest(both.jit, "under")
	rpc := -1
	for pc, w := range cl.reg.rc.Code {
		if op := w.Op(); op == bytecode.RJLtU || op == bytecode.RJNLtU {
			rpc = pc
		}
	}
	if rpc < 0 {
		t.Fatal("under's comparison is no jlt_upval or jnlt_upval")
	}
	cv, ok := jitViewForTest(both.jit, cl)
	if !ok {
		t.Fatal("under has no native code")
	}
	w := cl.reg.rc.Code[rpc]
	for _, pc := range []int{rpc + 1, rpc + 1 + int(w.SC())} {
		if !cv.hasEntry(pc) || slices.Contains(cv.unresumed(), pc) {
			t.Errorf("under's code has no entry at %d, where Go went on after its branch at %d: unresumed %v", pc, rpc, cv.unresumed())
		}
	}
}
