package vm

import (
	"os/exec"
	"strings"
	"testing"
)

// TestCompilerApart pins that package vm imports no package of the
// compiler, directly or through another: the linker would lay it out
// before vm, and what it grew by would move vm against the runtime by
// pages, which no pad of the layout lock takes back (docs/optimizing.md,
// "The layout lock"). What vm needs of the compiler is a variable the
// compiler sets, as bytecode.Refusal is.
func TestCompilerApart(t *testing.T) {
	t.Parallel()
	gotool, err := exec.LookPath("go")
	if err != nil {
		t.Skip("no go command")
	}
	const module = "github.com/go-quickjs/go-quickjs/"
	for _, tags := range []string{"", "quickjs_jit", "quickjs_wasm", "quickjs_jit,quickjs_wasm"} {
		out, err := exec.Command(gotool, "list", "-deps", "-tags", tags, module+"internal/vm").Output()
		if err != nil {
			t.Fatalf("go list -tags %q: %v", tags, err)
		}
		deps := strings.Fields(string(out))
		if len(deps) == 0 || deps[len(deps)-1] != module+"internal/vm" {
			t.Fatalf("go list -tags %q did not list internal/vm last", tags)
		}
		for _, dep := range deps {
			if strings.HasPrefix(dep, module+"internal/compiler") {
				t.Errorf("with tags %q, internal/vm imports %s", tags, dep)
			}
		}
	}
}
