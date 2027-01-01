//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"unsafe"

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

// relWholeApart has each call more callbacks than its call's feedback
// holds, so that it inlines none: pair, called by its link, has code of its
// own.
const relWholeApart = `
	[t => true, t => t, t => 1, t => !0, t => "t", t => [t]].forEach(function (cb) { each(nodes, cb) });`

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
		for _, apart := range []bool{false, true} {
			t.Run(fmt.Sprintf("native=%t/apart=%t", native, apart), func(t *testing.T) {
				t.Parallel()
				nativeForTest(t, native)
				regBothMarking(t, func(t *testing.T) { relComparedWhole(t, apart) })
			})
		}
	}
}

// relComparedWhole is TestJITRelationalComparedWhole of one mode: pair
// inlined in each, or, apart, in code of its own.
func relComparedWhole(t *testing.T, apart bool) {
	src := relWholeSetup
	if apart {
		src += relWholeApart
	}
	both := jitBothForTest(t, src)
	both.jit.SetJITReport(true)
	const run = `pairs() * 100 + under([nodes[2]]) + under([nodes[9]]) * 10`
	for range 30 {
		both.agree(t, run)
	}
	before := both.jit.RegNativeStats()
	made, _, _ := both.jit.JITCompareCounts()
	for range 10 {
		both.agree(t, run)
	}
	after := both.jit.RegNativeStats()
	now, _, _ := both.jit.JITCompareCounts()
	for _, op := range []string{"jnlt_upval", "jnge", "jngt_imm"} {
		if n := after.HostOps[op] - before.HostOps[op]; n != 0 {
			countErrorf(t, "%s left native code %d times once learned", op, n)
		}
	}
	// under's code compares its one branch whole, and pair's its three,
	// where it has code of its own.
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
	pair := 0
	if apart {
		pair = 3
	}
	if whole["pair"] != pair || whole["under"] != 1 {
		countErrorf(t, "code compares branches whole %v, want pair %d and under 1", whole, pair)
	}
	// Inlined, pair's three are each's code's, made out of line by the native
	// routine or a call of Go at 15 of the 16 nodes of each of a run's four
	// turns (t == m ends the other). Its own code may be judged slow, for the
	// calls of Go its conversions make, and some of its runs interpreted.
	if n := now - made + after.GoCalls - before.GoCalls; !apart && n < 10*4*15*3 {
		countErrorf(t, "ten runs made %d comparisons out of line, want pair's %d", n, 10*4*15*3)
	}
	var ended uint64
	for why, n := range after.Ended {
		ended += n - before.Ended[why]
	}
	if ended != 0 {
		countErrorf(t, "runs ended in the interpreter %d times once learned: %v", ended, after.Ended)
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

// A sweep of the stack's stale slots (sweepStaleSlots), which a back
// edge's check makes once the collector has run, clears the slots past the
// registers the loop's head has live: on a frame native code runs, they are
// its level's own -- scratch slots, values, what its code keeps in its
// frame -- and no sweep may clear them while the level runs. None does,
// because Go runs no jump for native code: a branch whose comparison Go
// makes whole is compared by Go (jitRegCompareMade, abi.GoCallCompare) and
// taken by native code on the boolean Go gives back, so no back edge's
// check runs on a native level's frame; the sweeps made while native code
// runs are those of the interpreted frames it calls. f's loop compares
// objects at its bottom, its comparisons hinted whole from its first
// compile (jitTestConfig's wholeBranches), valueOf cueing a sweep at
// times as a collection would, without one (sweepCue); thirty doubles,
// an object and an array live across the loop and
// read after it. Every sweep made while a level runs natively clears none
// of its operands, and the answers are the interpreter's, idle and while
// the collector marks.
func TestJITWholeBranchSweepsNoFrame(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	var b strings.Builder
	b.WriteString(`var tick = 0
function f(n, x) {
	var a = { v: 0, valueOf() { if (++tick % 400 == 0) cue(); return this.v } }
	var lim = { valueOf() { return n } }
	var p = { q: x, r: x + 1 }, arr = [x, x * 2, x * 3]
`)
	for i := range 30 {
		fmt.Fprintf(&b, "\tvar d%d = x * %d + 0.5\n", i, i+1)
	}
	b.WriteString("\tvar s = 0\n\tdo { a.v++; s += a.v & 3 } while (a < lim)\n\tvar t = 0\n")
	for i := range 30 {
		fmt.Fprintf(&b, "\tt = t * 0.5 + d%d\n", i)
	}
	b.WriteString("\treturn s + ':' + p.q + ':' + p.r + ':' + arr.join('-') + ':' + t\n}\n")
	b.WriteString("function main() { var out = []; for (var i = 0; i < 30; i++) out.push(f(2500, i)); return out.join(',') }\n")
	src := b.String()
	regBothMarking(t, func(t *testing.T) {
		var swept, below int
		var bad string
		note := func(r *Runtime, sp int) {
			s := r.jit
			if s == nil || s.ctxTop == 0 || sp >= r.stackTop {
				return
			}
			swept++
			// The levels running natively: none's operands, from its
			// context's Stack on, among the slots the sweep clears.
			lo := uintptr(unsafe.Pointer(&r.stack[sp]))
			hi := uintptr(unsafe.Pointer(&r.stack[0])) + uintptr(r.stackTop)*unsafe.Sizeof(Value(0))
			for i := range s.ctxTop {
				if c := s.ssaCtxs[i]; c.Live != 0 && c.Stack != nil && uintptr(c.Stack) >= lo && uintptr(c.Stack) < hi {
					below++
					if bad == "" {
						bad = fmt.Sprintf("a sweep from slot %d to %d, over level %d's operands at slot %d", sp, r.stackTop, i, (uintptr(c.Stack)-uintptr(unsafe.Pointer(&r.stack[0])))/unsafe.Sizeof(Value(0)))
					}
				}
			}
		}
		jitTestSwitch(t, func(jc *jitTestConfig) {
			jc.wholeBranches = func(fn *bytecode.Function) bool { return fn.Name == "f" }
			jc.sweepNote = note
		})
		rts := regNativeRuntimes(t, src)
		for _, r := range rts {
			sweepCue(r)
		}
		rts[0].SetJITWarmUp(1, 1)
		rts[0].SetJITReport(true)
		var got [2]string
		for i, r := range rts {
			fn, _ := r.GetProp(Obj(r.Global()), r.Intern("main"))
			v, err := r.Call(fn, Undefined, nil)
			got[i] = regNativeShow(r, v, err)
		}
		if got[0] != got[1] {
			t.Errorf("with the JIT %.200q, without %.200q", got[0], got[1])
		}
		if swept == 0 {
			t.Fatal("no sweep while native code ran: the branch was not made whole")
		}
		t.Logf("%d sweeps while native code ran", swept)
		if below != 0 {
			t.Errorf("%d of %d sweeps while native code ran cleared its frame: %s", below, swept, bad)
		}
		if rts[0].RegNativeStats().Entries == 0 {
			t.Fatal("no native code entered")
		}
		compared := false
		for _, fn := range rts[0].JITReport() {
			if strings.HasPrefix(fn.Name, "f ") && fn.Native != 0 && fn.GoCalls != 0 {
				compared = true
			}
		}
		if !compared {
			t.Fatalf("f made no call of Go natively: %+v", rts[0].JITReport())
		}
	})
}

// sweepCue gives r's scripts cue(), which has r's next back edge's check
// sweep the stack's stale slots (sweepStaleSlots) as a collection would
// have it do, with no collection: r alone is told that the collector has
// run since it last swept. A collection the script forced was a cycle over
// the whole process's heap, which beside the package's parallel tests had
// held them all up for each of hundreds.
func sweepCue(r *Runtime) {
	r.objSetOwnRaw(r.global, r.atoms.intern("cue"), Obj(r.newNativeFunc("cue", 0,
		func(r *Runtime, _ Value, _ []Value) (Value, error) {
			r.sweptEpoch = gcEpoch.Load() - 1
			return Undefined, nil
		})), propDefault)
}
