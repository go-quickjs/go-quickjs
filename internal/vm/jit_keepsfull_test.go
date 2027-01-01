//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"strings"
	"testing"
)

// A value read from a property, used past a store over that property, is
// the value read, in a function with more such values than ssa keeps
// copies of (KeepLimit): the word a return to Go, an exit's description
// and its records have is the value, whatever the property holds by then.
// Each had read the property again, which gave what the store put there. A
// call past the store has no cell left for the value and leaves native
// code, for Go to make it, with the value, which nothing else holds, alive
// after a collection in it.
func TestJITValuesPastTheKeeps(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	// Each statement's t is a value kept, until there are no cells left.
	const statements = 8
	var b strings.Builder
	b.WriteString("function past(o, u, v, x, c) {\nvar t, s; for (var k = 0; k < 9; k++) s = k * k | 0;\n")
	for range statements {
		b.WriteString("t = o.p; o.p = u.p; u.p = t;\n")
	}
	b.WriteString(`t = o.p; o.p = v; s = x + 1; if (s === 0) return s; if (c) collect(); return t }
function name(n) { return { toString() { return n } } }
function pair(x, c) { return [{ p: name("first") }, { p: name("second") }, name("other"), x, c] }
past(...pair(1, false)); past(...pair(1, true));`)
	src := b.String()
	for _, tables := range []testSwitch{switchOn, switchOff} {
		t.Run(fmt.Sprintf("tables=%v", tables == switchOn), func(t *testing.T) {
			t.Parallel()
			jitTestSwitch(t, func(jc *jitTestConfig) { jc.tableExits, jc.keepLimit = tables, statements })
			rts := regNativeRuntimesWith(t, src, func(r *Runtime) {
				if err := r.SetProp(Obj(r.Global()), r.Intern("collect"), r.NewFunction("collect", 0, func(r *Runtime, _ Value, _ []Value) (Value, error) {
					collectBelow(r, r.heap.CollectMajor)
					return Undefined, nil
				})); err != nil {
					t.Fatal(err)
				}
			})
			for i, args := range []string{"1, false", "1, true", "'q', false", "'q', true", "1, false"} {
				var got [2]string
				for k, r := range rts {
					list, err := r.Run(compileForTest(t, "pair("+args+")"))
					if err != nil {
						t.Fatal(err)
					}
					vals := make([]Value, 5)
					for j := range vals {
						if vals[j], err = r.GetProp(list, r.Intern(fmt.Sprint(j))); err != nil {
							t.Fatal(err)
						}
					}
					fn, err := r.GetProp(Obj(r.Global()), r.Intern("past"))
					if err != nil {
						t.Fatal(err)
					}
					if k == 1 {
						v, err := r.Call(fn, Undefined, vals)
						got[k] = regNativeShow(r, v, err)
						continue
					}
					res := r.RegNativeCall(fn, vals, false)
					if res.Skipped != "" || res.Entered < 0 {
						t.Fatalf("call %d: not native: %q", i, res.Skipped)
					}
					got[k] = regNativeShow(r, res.Value, res.Err)
				}
				t.Logf("past(%s): %q", args, got[0])
				if got[0] != got[1] || got[1] != "first" {
					t.Errorf("past(%s): natively %q, called %q, want \"first\"", args, got[0], got[1])
				}
			}
		})
	}
}
