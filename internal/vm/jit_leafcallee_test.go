//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"testing"
)

// A function of host operations whose calls are of leaves -- methods of
// classes that override each other, each a body that calls nothing -- is
// worth its code (jitRegCallsNatively): a native call of a leaf with no
// code compiles it at its native callers' first ask, whatever its runs
// warmed (jitRegNativeCalleeN). The Go table makes a polymorphic site's
// calls of a leaf with a frame, which warms it, where the native handlers
// make them without one; judged by that warming, visible's calls were not
// native under the Go table (QJS_NONATIVE), its compile was refused as host
// operations alone, and TestJITSSASeedsPolymorphicMethodCalls found it
// with no code there once a loop that calls it inlined it.
func TestJITCallsOfWarmingLeavesNative(t *testing.T) {
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	const setup = `
		class Sym { isType() { return false } }
		class TypeSym extends Sym { isType() { return true } }
		var objs = [new Sym(), new TypeSym()]
		function visible(s) { return s.isType() ? 1 : 0 }
		var n = 0
		for (let i = 0; i < 600; i++) n += visible(objs[i & 1])
		n`
	for _, native := range []bool{false, true} {
		t.Run(fmt.Sprint("native=", native), func(t *testing.T) {
			r := jitRuntimeForTest(t, Config{JIT: true}.withNative(native))
			// Nothing compiled meanwhile: the judgment is visible's
			// before its first compile, at the runs its budget counts.
			r.SetJITWarmUp(1<<15, 1<<15)
			v, err := r.Run(compileForTest(t, setup))
			if err != nil {
				t.Fatal(err)
			}
			if v.Number() != 300 {
				t.Fatalf("n is %v, want 300", v)
			}
			cl := jitGlobalClosureForTest(r, "visible")
			if jitPortHas(r, cl) {
				t.Fatalf("visible was compiled during its warm-up")
			}
			if !native {
				// The case: the Go table's frames warmed the leaves.
				warming := 0
				for _, name := range []string{"Sym", "TypeSym"} {
					m, err := r.Run(compileForTest(t, name+`.prototype.isType`))
					if err != nil {
						t.Fatal(err)
					}
					callee := r.objFn(m.Object()).closure
					if callee.reg == nil || callee.reg.leaf == regLeafNone {
						t.Fatalf("%s's isType is not a leaf", name)
					}
					if l := r.jit.regLearned[r.jitRegKeyOf(callee)]; l != nil && l.warming {
						warming++
					}
				}
				if warming == 0 {
					t.Fatalf("no isType warmed under the Go table")
				}
			}
			if !r.jitRegCallsNatively(cl, cl.reg) {
				t.Errorf("visible's calls of isType are not judged native")
			}
		})
	}
}
