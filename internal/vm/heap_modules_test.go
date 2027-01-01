package vm

import (
	"fmt"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/heap"
)

// TestModulesDuringOpenMark has a realm that an open mark has been through given a
// module in each of the ways there are, which nothing but the realm's registry has
// once it is loaded, and asks the registry for it after the mark's end: in the
// runtime's own realm, in another that is current until then, and in another that
// was left. The heap that checks looks after each step for what the mark was not
// told of; the one that does not shows what becomes of it.
func TestModulesDuringOpenMark(t *testing.T) {
	t.Parallel()
	const name = "m.js"
	for _, way := range []struct {
		name string
		add  func(r *Runtime, value Value) (*Module, error)
	}{
		{"native", func(r *Runtime, v Value) (*Module, error) {
			return r.DefineNativeModule(name, []NativeExport{{Name: "default", Value: v}}), nil
		}},
		{"synthetic", func(r *Runtime, v Value) (*Module, error) {
			r.DefineSyntheticModule(name, []string{"default"}, func() ([]NativeExport, error) {
				return []NativeExport{{Name: "default", Value: v}}, nil
			})
			return r.RequireModule(name, "")
		}},
		{"of a host's kind", func(r *Runtime, v Value) (*Module, error) {
			HostDefineModule(r, HostModule{Name: name, Exports: []string{"default"}, Evaluate: func([]Object) ([]Value, error) {
				return []Value{v}, nil
			}})
			return r.RequireModule(name, "")
		}},
		{"of source", func(r *Runtime, v Value) (*Module, error) {
			m, err := r.LoadModule(name, ModuleShape{Body: compileForTest(t, `0`), Exports: map[string]string{"default": "value"}})
			if err == nil {
				r.objSetOwnRaw(m.env, r.atoms.intern("value"), v, propEnumerable)
				m.state = ModuleEvaluated
			}
			return m, err
		}},
		{"of a type", func(r *Runtime, v Value) (*Module, error) {
			return r.loadTypedModule(name, "json", "")
		}},
	} {
		for _, realm := range []string{"own", "current", "left"} {
			for _, checks := range []*heap.Checks{{Poison: true, VerifyMinor: true, VerifyHeap: true}, {}} {
				t.Run(fmt.Sprintf("%s, realm %s, poison %v", way.name, realm, checks.Poison), func(t *testing.T) {
					t.Parallel()
					r := newTestRuntime(t, Config{test: &testConfig{
						heapSteps:  &heap.StepMode{On: true, Small: true, Every: 1, Objects: 100000, Hold: 1000},
						heapChecks: checks,
					}})
					noGoCycles(t, r) // a major collection between would end the mark
					r.SetModuleLoader(func(specifier, _ string) (string, string, error) { return `{ "id": 42 }`, specifier, nil })
					re := r.Realm
					if realm != "own" {
						re = r.NewRealm()
						defer r.ReleaseHostRoot(r.NewRealmRoot(re))
						prev := r.pushRealm(re)
						defer func() {
							if r.Realm != prev {
								r.popRealm(prev)
							}
						}()
					}
					minor := func() {
						t.Helper()
						r.heap.CollectMinor() // with a step after it, which reaches all there is
						if !r.heap.MarkOpen() {
							t.Error("no mark is open")
						}
					}
					r.heap.CollectMajor()
					for range 4 {
						minor()
					}
					// In a frame of its own, whose words are no roots after it.
					func() {
						sc := r.heap.OpenHandleScope()
						defer r.heap.CloseHandleScope(sc)
						o := r.newObj(r.proto.object, ClassObject)
						r.heap.PinRef(heap.Ref(o))
						r.objSetOwnRaw(o, r.atoms.intern("id"), Int(42), propDefault)
						if _, err := way.add(r, Obj(o)); err != nil {
							t.Fatal(err)
						}
					}()
					minor()
					minor()
					if realm == "left" {
						r.popRealm(r.mainRealm)
						minor()
					}
					r.heap.CollectMajor() // the open mark's last step
					r.heap.CollectMajor()
					if len(re.modules) != 1 {
						t.Fatalf("%d modules in the registry", len(re.modules))
					}
					for _, m := range re.modules {
						if r.heap.GetRecord(heap.RecordModule, m.recordID) == nil {
							t.Fatal("the module's record was freed")
						}
						ns, err := r.ModuleNamespace(m)
						if err != nil {
							t.Fatal(err)
						}
						v, err := r.GetProp(Obj(ns), r.atoms.intern("default"))
						if err == nil && v.IsObject() {
							v, err = r.GetProp(v, r.atoms.intern("id"))
						}
						if err != nil || v != Int(42) {
							t.Errorf("the module's value: %v, %v", v, err)
						}
					}
				})
			}
		}
	}
}
