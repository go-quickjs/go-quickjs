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
// which counts its calls; under, which compares a number with a captured
// object, a branch whose register operand is no object; and eqm, a loose
// equality of an object with a captured number.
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
	})();
	var eqm;
	(function () {
		var m = 5;
		eqm = function (a) { var x = a[0]; if (x == m) return 1; return 2 };
	})();`

// A relational comparison's branch that met an object, whose operands'
// conversion may run script, is compared whole by Go from native code once
// learned (Hints' WholeOps), as a loose equality's is, native code going on
// at the branch's target or after it: of two registers, of a register and
// its immediate, of a register and a captured binding -- under's x < m
// among them, of a number and a captured object, the captured binding the
// object (regCompareRight). Left to an exit,
// the callback above left native code at each run, the interpreter
// finishing it: Box2D's callback ended about a hundred runs a run in the
// interpreter so. Whether such code pays for its calls of Go is the
// stretches' judgment's (jitRegStretchWork). Each answer, valueOf's calls
// among it, is the interpreter's.
func TestJITRelationalComparedWhole(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	for _, native := range []bool{true, false} {
		t.Run(fmt.Sprint("native=", native), func(t *testing.T) {
			t.Parallel()
			nativeForTest(t, native)
			regBothMarking(t, func(t *testing.T) {
				both := jitBothForTest(t, relWholeSetup)
				both.jit.SetJITReport(true)
				const run = `pairs() * 100 + under([nodes[2]]) + under([nodes[9]]) * 10`
				for range 30 {
					both.agree(t, run)
				}
				before := both.jit.RegNativeStats()
				for range 10 {
					both.agree(t, run)
				}
				after := both.jit.RegNativeStats()
				for _, op := range []string{"jnlt_upval", "jnge", "jngt_imm"} {
					if n := after.HostOps[op] - before.HostOps[op]; n != 0 {
						t.Errorf("%s left native code %d times once learned", op, n)
					}
				}
				// pair's code compares the three whole, under's its one.
				whole := map[string]int{}
				for k, e := range both.jit.jit.regCache {
					if fn := k.Value(); fn == nil || fn.Name != "pair" && fn.Name != "under" || e.invalid || e.p == nil {
						continue
					}
					for _, in := range e.p.Code {
						if in.Op == ir.Branch && in.Whole {
							whole[k.Value().Name]++
						}
					}
				}
				if whole["pair"] != 3 || whole["under"] != 1 {
					t.Errorf("code compares branches whole %v, want pair 3 and under 1", whole)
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

// A branch Go makes whole at a host exit goes on at its target or after
// it, where the code had no entry (ssa.Func's Unresumed): Go learns that it
// went on there (jitRegResumeSeen), and the code is compiled again with
// the entry, as after anything else Go makes whole. eqm's x == m, a loose
// equality of an object with a captured number, makes it so at its first
// code, built before the comparison is learned: GoEqual refuses an object
// compared with a primitive, the branch leaves at a host exit, and Go,
// having compared it, goes on at its target or after it. The comparison
// is learned there too (jitRegCompareSeen), and the code compiled again
// compares it whole, never leaving there. A relational comparison no
// longer serves: one that meets an object, under's x < m among them, fails
// its first code's guard, a deoptimization, and is compared whole from the
// next code on, which leaves at no branch; and one of primitives Go makes
// from native code. Each answer is the interpreter's.
func TestJITBranchLeftWholeResumes(t *testing.T) {
	// Serial: holds the collector off (holdCollectorNow).
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	defer holdCollectorNow(t)()
	both := jitBothForTest(t, relWholeSetup)
	for range 30 {
		both.agree(t, `eqm([nodes[5]]) + eqm([nodes[9]]) * 10`)
	}
	cl := jitGlobalClosureForTest(both.jit, "eqm")
	rpc := -1
	for pc, w := range cl.reg.rc.Code {
		if op := w.Op(); op == bytecode.RJEq || op == bytecode.RJNe {
			rpc = pc
		}
	}
	if rpc < 0 {
		t.Fatal("eqm's comparison is no jeq or jne")
	}
	l := jitRegLifeForTest(both.jit, "eqm")
	if l == nil {
		t.Fatal("eqm has no native code")
	}
	// Where the exit the first code took went on: after the branch or at
	// its target, by which of eqm's calls first left there.
	w := cl.reg.rc.Code[rpc]
	if !slices.Contains(l.resumed, uint32(rpc+1)) && !slices.Contains(l.resumed, uint32(rpc+1+int(w.SC()))) {
		t.Errorf("eqm's first code: Go went on after its branch at %d, not learned: resumed %v", rpc, l.resumed)
	}
	whole := 0
	for k, e := range both.jit.jit.regCache {
		if fn := k.Value(); fn == nil || fn.Name != "eqm" || e.invalid || e.p == nil {
			continue
		}
		for _, in := range e.p.Code {
			if in.Op == ir.Branch && in.Whole {
				whole++
			}
		}
	}
	if whole != 1 {
		t.Errorf("eqm's code compares %d branches whole, want 1", whole)
	}
}
