//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
)

// literalRootSrc is babylon's parseSubscripts' shape: an object literal of
// one key, written and read in the function that makes it.
const literalRootSrc = `
function lit(n) { var state = {stop: false}; var k = 0; do { k++; if (k >= n) state.stop = true } while (!state.stop); return k }
`

// TestJITLiteralRootMovedIsPlannedAnew: a function's object literal is
// kept with its pool across its compiles (jitEntry's literals), but a
// sweep of the shape tree makes its root's first transition weak, and
// where the realm's roots for literals' keys have been made anew past
// their budget, the interpreter's next object starts from a new root for
// its keys (regLiteralKeyedRoot). Compiled again, the code plans the
// literal from the root its site holds now, its field's definition along
// that root's transition, and runs natively: planned from the root kept,
// whose transition the sweep had taken, the field was Go's, and the code
// left at the literal at every call -- babylon's parseSubscripts, 49,261
// host exits at new_object_lit and 10,863 runs finished in the
// interpreter.
func TestJITLiteralRootMovedIsPlannedAnew(t *testing.T) {
	t.Parallel()
	test := func(t *testing.T) {
		rts := regNativeRuntimes(t, literalRootSrc)
		r := rts[0]
		fn, _ := r.GetProp(Obj(r.Global()), r.Intern("lit"))
		cl := fn.Object().fn().closure
		call := func(n int) {
			t.Helper()
			for range n {
				v, err := r.Call(fn, Undefined, []Value{Float(3)})
				if got := regNativeShow(r, v, err); got != "3" {
					t.Fatalf("lit(3) gave %q, want 3", got)
				}
			}
		}
		compiled := func(not *jitRegEntry) *jitRegEntry {
			t.Helper()
			for range 20000 {
				if e := cl.closureCode.jitReg; e != nil && e != not && e.code != nil && !e.invalid {
					return e
				}
				call(1)
			}
			t.Fatal("lit not compiled")
			return nil
		}
		e := compiled(nil)
		site := -1
		for _, w := range cl.reg.rc.Code {
			if w.Op() == bytecode.RNewObjectLit {
				site = int(w.C())
			}
		}
		if site < 0 {
			t.Fatal("no new_object_lit in lit's register code")
		}
		ic := &cl.ic[site]
		old := ic.shape
		if old == nil || old == noShape || old.next == nil {
			t.Fatalf("lit's literal has no root with its transition (%p): the test's premise", old)
		}
		sweepShapes[struct{}](r.shapes)
		if old.next != nil {
			t.Fatal("the sweep left the literal's root its transition: the test's premise")
		}
		// The realm's roots for literals' keys past their budget, as a
		// program that made up enough keys leaves them (rootOfKeys): the
		// interpreter's next object starts from a new root for the
		// literal's keys.
		ps := sideOf[struct{}](r.proto.object.ownLayout()).programs
		if ps == nil || ps.roots == nil {
			t.Fatal("no realm roots for literals' keys: the test's premise")
		}
		ps.roots.budget.n = literalShapes
		r.jitRegInvalidate(cl, e, "test", jitTierSite{cl, -1, -1})
		call(1)
		if ic.shape == old {
			t.Fatal("the interpreter's object kept the swept root: the test's premise")
		}
		e = compiled(e)
		for _, l := range e.life.literals {
			if l.fn == cl.fn && l.root != nil && l.root != ic.shape {
				t.Errorf("the code compiled again plans its literal from root %p, its site's is %p", l.root, ic.shape)
			}
		}
		before := r.RegNativeStats()
		call(200)
		after := r.RegNativeStats()
		if n := after.HostOps["new_object_lit"] - before.HostOps["new_object_lit"]; n != 0 {
			t.Errorf("200 calls left native code at the literal %d times, want none", n)
		}
		if n := after.Interpreted - before.Interpreted; n != 0 {
			t.Errorf("200 calls finished %d runs in the interpreter, want none", n)
		}
	}
	t.Run("native", func(t *testing.T) {
		t.Parallel()
		regBothMarkingParallel(t, test)
	})
	t.Run("nonative", func(t *testing.T) {
		t.Parallel()
		nativeForTest(t, false)
		regBothMarkingParallel(t, test)
	})
}
