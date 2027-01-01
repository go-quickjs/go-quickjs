package vm

import (
	"fmt"
	"strings"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/heap"
)

// TestBuiltinLeavesSomethingHeld: in a heap that is checked, a built-in that comes back
// with a handle or a list more than there was, by a result or by an error, is named there
// and then, from every tier; one that lets go of what it holds is not, nor is one that
// calls a script in between.
func TestBuiltinLeavesSomethingHeld(t *testing.T) {
	t.Parallel()
	pin := func(r *Runtime, v Value) { r.heap.PinRef(heap.Ref(v.Object())) }
	builtins := map[string]NativeFunc{
		"pins": func(r *Runtime, this Value, args []Value) (Value, error) { pin(r, args[0]); return Undefined, nil },
		"holds": func(r *Runtime, this Value, args []Value) (Value, error) {
			kept := r.newHeldList()
			kept.add(args[0])
			return Undefined, nil
		},
		"throws": func(r *Runtime, this Value, args []Value) (Value, error) {
			pin(r, args[0])
			return Undefined, r.throwTypeError("no")
		},
		"lets go": func(r *Runtime, this Value, args []Value) (Value, error) {
			defer r.closeHeld(r.openHeld())
			pin(r, args[0])
			kept := r.newHeldList()
			kept.add(args[0])
			return r.call(args[1], Undefined, args[:1])
		},
	}
	for _, m := range arrayWalkModes {
		if notBuilt(m.cfg) {
			continue
		}
		for name, fn := range builtins {
			t.Run(m.name+"/"+name, func(t *testing.T) {
				t.Parallel()
				cfg, test := m.cfg, testConfig{}
				if cfg.test != nil {
					test = *cfg.test
				}
				test.heapChecks = &heap.Checks{Poison: true}
				cfg.test = &test
				r := newTestRuntime(t, cfg)
				if m.set != nil {
					m.set(r)
				}
				if err := r.SetProp(Obj(r.Global()), r.Intern("f"), Obj(r.newNativeFunc(name, 2, fn))); err != nil {
					t.Fatal(err)
				}
				program := compileForTest(t, `var go = false;
					function turn(o, id) { try { if (go) f(o, id) } catch (e) { } }
					for (var i = 0; i < 200; i++) { go = i > 190; turn({}, x => x) }`)
				var said string
				func() {
					defer func() {
						if p := recover(); p != nil {
							said = fmt.Sprint(p)
							r.unwoundBy(p)
						}
					}()
					if _, err := r.Run(program); err != nil {
						t.Error(err)
					}
				}()
				if want := fmt.Sprintf("the built-in %q came back", name); strings.Contains(said, want) != (name != "lets go") {
					t.Errorf("the run ended with %q", said)
				}
			})
		}
	}
}
