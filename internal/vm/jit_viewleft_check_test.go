//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"sync"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
	"github.com/go-quickjs/go-quickjs/internal/jit/abi"
)

// jitViewsLeft has what a test does, by the runtime it does it for, where a
// call of Go leaves a view standing (func(*abi.Context), of the run's
// context), in place of the panic every other runtime of the package's
// tests has: what makes a view during a call of Go ends it before the call
// does.
var jitViewsLeft sync.Map

func init() {
	jitViewLeftTest = func(r *Runtime, run *abi.Context) {
		if f, ok := jitViewsLeft.Load(r); ok {
			f.(func(*abi.Context))(run)
			return
		}
		panic(fmt.Sprintf("vm: a call of Go ends with a view of a level of the run in context %d standing", jitLevelOf(run).Index()))
	}
}

// jitInViewForTest calls f with the view of the level that made the call of
// Go under way in run's context, and ends it, the context left as the level
// left it (jitInMakeFrames does so for its own).
func jitInViewForTest(r *Runtime, run *abi.Context, f func(v *abi.Context)) {
	saved, kept := *run, run.Ins().Kept
	v := r.jitTopView(run)
	f(v)
	if v != run {
		jitViewBack(v)
		*run, run.Ins().Kept = saved, kept
	}
}

// TestJITViewLeftStanding holds the package's check of views left standing
// to finding one, whatever the call of Go answers, and to passing a call
// that ends its own.
func TestJITViewLeftStanding(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	for _, call := range []string{"probe(n)", "(() => { try { return probe(-1) } catch (e) { return 3 } })()", "(left < 7 ? 3 : 5)", "left * 2", "accessor.v"} {
		for _, ends := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/ended=%v", call, ends), func(t *testing.T) {
				t.Parallel()
				r := jitRuntimeForTest(t, Config{JIT: true})
				r.jitBackground = jitOnSpot
				views, left := 0, 0
				jitTestSwitch(t, func(jc *jitTestConfig) {
					jc.noInline = func(*bytecode.Function) bool { return true }
				})
				armed := false
				jitViewsLeft.Store(r, func(*abi.Context) { left++ })
				defer jitViewsLeft.Delete(r)
				probe := r.NewFunction("probe", 1, func(r *Runtime, _ Value, args []Value) (Value, error) {
					if run := jitRunUnderWay(r); armed && run != nil {
						if ends {
							jitInViewForTest(r, run, func(v *abi.Context) {
								if v != run {
									views++
								}
							})
						} else if r.jitTopView(run) != run {
							views++
						}
					}
					if args[0].Number() < 0 {
						return Undefined, r.throwTypeError("probe")
					}
					return args[0], nil
				})
				if err := r.SetProp(Obj(r.Global()), r.Intern("probe"), probe); err != nil {
					t.Fatal(err)
				}
				if _, err := r.Run(compileForTest(t, `
					const left = { valueOf() { return probe(3) } }, accessor = { get v() { return probe(5) } };
					function level(n, k) { const c = `+call+`; return n + k + c }
					function top(n) { let s = 0; for (let i = 0; i < 20; i++) s += level(n, i); return s }`)); err != nil {
					t.Fatal(err)
				}
				for i := range 40 {
					armed = i >= 30
					if _, err := r.Run(compileForTest(t, "top(10)")); err != nil {
						t.Fatal(err)
					}
				}
				if views == 0 {
					t.Fatal("no view made: the test tests nothing")
				}
				if ends && left != 0 || !ends && left != views {
					t.Errorf("%d views left standing of %d made", left, views)
				}
			})
		}
	}
}
