//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"slices"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
)

// TestJITUnseenBranchResumes compiles, at the JIT's own thresholds,
// functions whose code past an early return has never run when they are
// compiled, then runs that path 800 times with operands of every kind.
//
// What Go makes at a host exit goes on after it or, for a branch, at its
// target: an arithmetic operator or a relational comparison whose operands
// have met nothing yet (build's unseen), and a loose equality that meets
// an object compared with a primitive, before it is learned as one Go
// compares whole (jitRegCompareSeen). Those places are listed where the
// code has no entry until Go goes on there (ssa.Func's Unresumed); once Go
// does, the code is compiled again with the entry, and the path's later
// runs stay native: 1 or 2 of its first 400 runs finished in the
// interpreter. With none of them listed, every run that took the path
// ended in the interpreter until the code was compiled again for what its
// exits had taught it: 41 to 53 of the first 400, none after.
//
// A comparison whose boolean is a value is lowered as the comparison, the
// loads of its boolean doing nothing natively (the compile package's
// boolBranch): Go, having made it, goes on at one of the loads, where the
// code can have no entry, which would skip the load. That place is listed
// until Go first goes on there, which compiles the code again for what the
// exit taught, and never made an entry.
//
// An addition whose result is made an int32 is lowered to two
// instructions; Go makes the whole register instruction at the exit and
// goes on at the next one, which is the place listed.
//
// A truth test and a test for null native code makes whatever it meets:
// the runs that ended in the interpreter in those cases ended at the
// unseen additions after the branches, never at a branch.
//
// The Go table makes no operand lattice, so none of its sites is unseen;
// its runs are held to the same counts.
func TestJITUnseenBranchResumes(t *testing.T) {
	// Serial: holds the collector off (holdCollectorNow).
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	for _, tc := range []struct {
		name string
		// body is f(a, b, x, y)'s past its early return, which assigns s.
		body string
		// ops are the register branches f has, at least one of them.
		ops []bytecode.ROp
		// listed: the branches' ways on must be entries or listed; where
		// lattice, only with the operand lattice, which makes them unseen.
		listed, lattice bool
		// folded: the branches are a boolean's comparisons, whose loads
		// may never be entries.
		folded bool
		// straight: ops are no branches, whose way on is the next
		// instruction.
		straight bool
	}{
		{
			name:    "relational",
			body:    `var u = b / 3, v = a / 3; if (u <= v && ((u <= 1 && 1 <= v) || (u <= 0 && 0 <= v))) s = 10; else s = 20;`,
			ops:     []bytecode.ROp{bytecode.RJLe, bytecode.RJNLe},
			listed:  true,
			lattice: true,
		},
		{
			name:   "folded",
			body:   `var c = p <= q, e = !(q < p); s = c ? 10 : 20; s += e ? 3 : 4;`,
			ops:    []bytecode.ROp{bytecode.RJLe, bytecode.RJNLe, bytecode.RJLt, bytecode.RJNLt},
			folded: true,
		},
		{
			// Each addition is lowered to the addition and its ToInt32:
			// Go makes the whole register instruction at the exit, and
			// goes on after it, not after the addition alone.
			name:     "int32",
			body:     `s = (x + 5) | 0; s += (y + q) | 0;`,
			ops:      []bytecode.ROp{bytecode.RAddII32, bytecode.RAddI32},
			listed:   true,
			lattice:  true,
			straight: true,
		},
		{
			name: "truth",
			body: `if (x) s = 10; else s = 20; if (!y) s += 3;`,
			ops:  []bytecode.ROp{bytecode.RJmpT, bytecode.RJmpF, bytecode.RJBool},
		},
		{
			name: "null",
			body: `if (x == null) s = 10; else s = 20; if (y != null) s += 3;`,
			ops:  []bytecode.ROp{bytecode.RJNull, bytecode.RJNotNull},
		},
		{
			name:   "loose",
			body:   `if (x == y) s = 10; else s = 20; if (x != 3) s += 3;`,
			ops:    []bytecode.ROp{bytecode.RJEq, bytecode.RJNe, bytecode.RJEqI, bytecode.RJNeI},
			listed: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			defer holdCollectorNow(t)()
			// The loop before the early return makes f's code worth
			// entering from the interpreter's calls of it; without it
			// the code is judged slow, and hit's calls are the
			// interpreter's.
			both := jitBothForTest(t, `
				var vals = [0, 1, 'a', '', null, undefined, {}, 3, '3', true, { valueOf() { return 3 } }];
				function g(a, b) { return a - b }
				function f(a, b, x, y) {
					var d = 0, s = 0, p = a / 3, q = b / 3;
					for (var k = 0; k < 16; k++) d += g(a, b);
					if (d < 0) return 0;
					`+tc.body+`
					return s + 1;
				}
				function warm(n) { var t = 0; for (var i = 0; i < n; i++) t += f(i, i + 1, i, i); return t }
				function hit(n) { var t = 0; for (var i = 0; i < n; i++) t += f(i % 7 + 7, i % 5, vals[i % 11], vals[(i * 3) % 11]); return t }`)
			jitDefaultsForTest(both.jit)
			for range 40 {
				both.agree(t, `warm(200)`)
			}
			cv, ok := jitViewNamedForTest(both.jit, "f")
			if !ok {
				t.Fatal("f has no native code")
			}
			cl := jitGlobalClosureForTest(both.jit, "f")
			has, listed := false, false
			for pc, w := range cl.reg.rc.Code {
				if !slices.Contains(tc.ops, w.Op()) {
					continue
				}
				has = true
				ways := []int{pc + 1, pc + 1 + int(w.SC())}
				if tc.straight {
					ways = ways[:1]
				}
				for _, at := range ways {
					listed = listed || cv.hasEntry(at) || slices.Contains(cv.unresumed(), at)
				}
			}
			if !has {
				t.Fatalf("f has none of the branches %v", tc.ops)
			}
			if tc.listed && (!tc.lattice || cl.jitRegOps != nil) && !listed {
				t.Errorf("f's branches' ways on are neither entries nor listed: %v", cv.unresumed())
			}
			st := both.jit.JITStats()
			for range 10 {
				both.agree(t, `hit(40)`)
			}
			mid := both.jit.JITStats()
			if n := mid.Interpreted - st.Interpreted; n > 8 {
				t.Errorf("%d of the path's first 400 runs finished in the interpreter", n)
			}
			for range 10 {
				both.agree(t, `hit(40)`)
			}
			if n := both.jit.JITStats().Interpreted - mid.Interpreted; n != 0 {
				t.Errorf("%d of the path's next 400 runs finished in the interpreter", n)
			}
			if !tc.folded {
				return
			}
			cv, ok = jitViewNamedForTest(both.jit, "f")
			if !ok {
				t.Fatal("f has no native code after its runs")
			}
			for pc, w := range cl.reg.rc.Code {
				if slices.Contains(tc.ops, w.Op()) && pc+3 < len(cl.reg.rc.Code) && (cv.hasEntry(pc+1) || cv.hasEntry(pc+3)) {
					t.Errorf("f's code has an entry at a load of the boolean of its comparison at %d", pc)
				}
			}
		})
	}
}
