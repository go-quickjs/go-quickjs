//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64)) && !quickjs_nativelayout

package vm

import (
	"os"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
)

// TestAsmJITStoreIntoAddress is TestAsmStoreIntoAddress in the JIT's tiers,
// for two views and two addresses: what the same functions give without typed
// code or the JIT.
func TestAsmJITStoreIntoAddress(t *testing.T) {
	t.Parallel()
	src, err := os.ReadFile("testdata/asm_store.js")
	if err != nil {
		t.Fatal(err)
	}
	run := func(t *testing.T, r *Runtime) string {
		r.SetEvaluator(func(source string, _ EvalRequest) (*bytecode.Function, error) {
			return compileForTest(t, source), nil
		})
		v, err := r.Run(compileForTest(t, string(src)+"\nasmStoreAddresses.length = 2; asmStores([asmStoreViews[4], asmStoreViews[7]])"))
		if err != nil {
			t.Fatal(err)
		}
		return r.strGo(v.String())
	}
	plain := newTestRuntime(t, nativeConfig(true).withTyped(false))
	defer plain.Close()
	want := run(t, plain)
	for _, c := range []struct {
		name     string
		baseline bool
		stress   jitStressConfig
	}{
		{name: "baseline", baseline: true},
		{name: "optimizing", stress: jitStressConfig{threshold: true}},
		{name: "deopt", stress: jitStressConfig{threshold: true, budget: 3, deopt: 7}},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			r := jitRuntimeForTest(t, Config{JIT: true}.withNative(true))
			r.jitStress = c.stress
			r.SetJITBaselineFirst(c.baseline)
			if got := run(t, r); got != want {
				t.Errorf("got\n%s\nwant\n%s", got, want)
			}
			if s := r.JITStats(); s.Entries+s.Baseline == 0 {
				t.Error("nothing ran native code")
			}
		})
	}
}

// TestAsmJITManyArguments is TestAsmManyArguments in the JIT's tiers.
func TestAsmJITManyArguments(t *testing.T) {
	t.Parallel()
	jitScriptAnswers(t, "asm_many_args", "asmManyArgs()")
}
