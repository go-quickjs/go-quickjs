//go:build amd64 || arm64

package vm

import "testing"

// asmAnswers runs testdata/name.js as scriptAnswers does, with typed code
// natively, by the Go table and without typed code, and fails t where the
// function export of the global module object mod, which has typed code, did
// not run it.
func asmAnswers(t *testing.T, name, call, mod, export string) {
	t.Helper()
	for _, c := range []struct {
		name          string
		native, typed bool
	}{{"native", true, true}, {"table", false, true}, {"untyped", true, false}} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			r := newTestRuntime(t, nativeConfig(c.native).withTyped(c.typed))
			defer r.Close()
			scriptAnswers(t, r, name, call, false)
			m, _ := r.GetProp(Obj(r.Global()), r.Intern(mod))
			f, _ := r.GetProp(m, r.Intern(export))
			if !f.IsObject() || r.objFn(f.Object()) == nil {
				t.Fatalf("%s.%s is no function", mod, export)
			}
			if ran := r.objFn(f.Object()).closure.regTyped != nil; ran != c.typed {
				t.Errorf("the module ran typed %v", ran)
			}
		})
	}
}

// TestAsmStoreIntoAddress runs testdata/asm_store.js: x = H[x >> 2] = v
// stores to the address x had, for every view, form of the address, value and
// place of the store. TestAsmJITStoreIntoAddress runs some in the JIT's tiers.
func TestAsmStoreIntoAddress(t *testing.T) {
	t.Parallel()
	asmAnswers(t, "asm_store", "asmStores()", "asmStoreModule", "f0")
}

// TestAsmManyArguments runs testdata/asm_many_args.js: a function whose calls
// pass more arguments than their instruction numbers runs its ordinary code.
// TestAsmJITManyArguments runs it in the JIT's tiers.
func TestAsmManyArguments(t *testing.T) {
	t.Parallel()
	asmAnswers(t, "asm_many_args", "asmManyArgs()", "asmArgsModule", "f")
}
