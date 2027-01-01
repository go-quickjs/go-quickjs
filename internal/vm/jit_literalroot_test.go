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
// kept with its pool across its compiles (jitEntry's literals), and its
// site keeps its root while its code lives, though a sweep of the shape
// tree makes the root's first transition weak: the interpreter's next
// object starts from the same root, and the code compiled again plans the
// literal from it, its field's definition along the transition the sweep
// made weak, and runs natively. Where the realm made its roots for
// literals' keys anew past a budget, the site's moved, and code planned
// from the root kept left at the literal at every call -- babylon's
// parseSubscripts, 49,261 host exits at new_object_lit and 10,863 runs
// finished in the interpreter.
func TestJITLiteralRootMovedIsPlannedAnew(t *testing.T) {
	t.Parallel()
	test := func(t *testing.T) {
		rts := regNativeRuntimes(t, literalRootSrc)
		r := rts[0]
		fn, _ := r.GetProp(Obj(r.Global()), r.Intern("lit"))
		cl := r.objFn(fn.Object()).closure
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
		r.jitRegInvalidate(cl, e, "test", jitTierSite{cl, -1, -1})
		call(1)
		if ic.shape != old {
			t.Fatalf("after the sweep the interpreter's object started from root %p, its site's was %p", ic.shape, old)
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

// TestJITLiteralOfNoKeysPlannedAnewInARerun: a literal that names no list
// of keys has a root of its site's own, and a program run again in a realm
// has new sites, while what its functions' code learned, its literals with
// their roots among it, is kept for the next run's. Code compiled again in
// the second run makes its objects from the root the site has now
// (literalRootMoved): planned from the one kept, native code's objects had
// the first run's layout and the interpreter's the second's.
func TestJITLiteralOfNoKeysPlannedAnewInARerun(t *testing.T) {
	t.Parallel()
	for _, c := range []struct{ name, literal string }{
		{"computed", `{[k]: i, y: 1}`},
		{"spread", `{...base, x: i}`},
		{"proto", `{__proto__: base, x: i}`},
	} {
		for _, background := range []bool{false, true} {
			name := c.name
			if background {
				name += "/background"
			}
			t.Run(name, func(t *testing.T) {
				t.Parallel()
				r := regNativeRuntimes(t, ``)[0]
				if background {
					r.jitStress = jitStressConfig{background: true, checks: 1}
				}
				prog := compileForTest(t, `var base = {z: 2}
					function mk(k, n) { var s = 0; for (var i = 0; i < n; i++) s += (`+c.literal+`).x; return s }`)
				// mk is the function of the program's last run, compiled
				// calls it until it has code other than not, and siteRoot is
				// the root its literal's site holds.
				mk := func() (Value, *closure) {
					fn, err := r.GetProp(Obj(r.Global()), r.Intern("mk"))
					if err != nil {
						t.Fatal(err)
					}
					return fn, r.objFn(fn.Object()).closure
				}
				args := []Value{Str(r.newString("x")), Float(100)}
				compiled := func(not *jitRegEntry) *jitRegEntry {
					t.Helper()
					fn, cl := mk()
					for range 5000 {
						if e := cl.closureCode.jitReg; e != nil && e != not && e.code != nil && !e.invalid {
							return e
						}
						v, err := r.Call(fn, Undefined, args)
						if got := regNativeShow(r, v, err); got != "4950" {
							t.Fatalf("mk('x', 100) gave %q, want 4950", got)
						}
					}
					t.Fatal("mk not compiled")
					return nil
				}
				siteRoot := func() *shape {
					t.Helper()
					_, cl := mk()
					for _, w := range cl.reg.rc.Code {
						if w.Op() == bytecode.RNewObject {
							return cl.ic[w.C()].shape
						}
					}
					t.Fatal("no new_object in mk's register code")
					return nil
				}
				if _, err := r.Run(prog); err != nil {
					t.Fatal(err)
				}
				compiled(nil)
				first := siteRoot()
				if _, err := r.Run(prog); err != nil {
					t.Fatal(err)
				}
				_, cl := mk()
				e := compiled(nil)
				r.jitRegInvalidate(cl, e, "test", jitTierSite{cl, -1, -1})
				e = compiled(e)
				now := siteRoot()
				if now == first || now == noShape {
					t.Fatalf("the second run's site has root %p, the first's %p: the test's premise", now, first)
				}
				planned := 0
				for _, l := range e.life.literals {
					if l.fn != cl.fn || l.root == nil {
						continue
					}
					planned++
					if l.root != now {
						t.Errorf("the code compiled in the second run makes its literal from root %p, its site's is %p, the first run's %p", l.root, now, first)
					}
				}
				if planned != 1 {
					t.Errorf("%d literals planned of mk's, want 1", planned)
				}
			})
		}
	}
}
