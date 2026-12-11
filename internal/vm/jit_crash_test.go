//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"errors"
	"strings"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/jit/crash"
)

// The package's tests' runtimes panic where a compile crashes (crash.Error,
// jitTestConfig's crashPanics), so that a test fails on a crash a refusal
// would have passed it by.
func init() {
	testDefaults = append(testDefaults, func(c *testConfig) { c.jit.crashPanics = true })
}

// TestJITNoteCrash: a compile's error that is a crash is counted and
// described, once for its function, tier and message, a refusal's is not; and in a runtime with crashPanics the
// crash panics with the function and the panic's stack.
func TestJITNoteCrash(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	jitTestSwitch(t, func(jc *jitTestConfig) { jc.crashPanics = false })
	r := jitRuntimeForTest(t, Config{JIT: true})
	if _, err := r.Run(compileForTest(t, "function f(n) { return n + 1 }")); err != nil {
		t.Fatal(err)
	}
	fn := jitGlobalClosureForTest(r, "f").fn
	crashed := func() (err error) {
		defer func() {
			if v := recover(); v != nil {
				err = crash.Of(v)
			}
		}()
		var p *jitRegEntry
		return errors.New(p.refusal)
	}()
	r.jitNoteCrash("optimizing", fn, errors.New("a refusal"))
	if n, _ := r.JITCrashes(); n != 0 {
		t.Fatalf("a refusal counted as a crash: %d", n)
	}
	if got := r.jitRefusalOf(fn, crashed); !strings.Contains(got, "nil pointer dereference") {
		t.Errorf("refusal %q", got)
	}
	// Each function's, tier's and message's crash once, counted.
	r.jitRefusalOf(fn, crashed)
	n, list := r.JITCrashes()
	if n != 2 || len(list) != 1 || list[0].Count != 2 || list[0].Name != "f" || list[0].Line != 1 || !strings.Contains(list[0].Stack, "TestJITNoteCrash") {
		t.Fatalf("crashes %d, %+v", n, list)
	}
	r.jitTest.crashPanics = true
	defer func() {
		v := recover()
		if s, ok := v.(string); !ok || !strings.Contains(s, "crashed compiling f") || !strings.Contains(s, "TestJITNoteCrash") {
			t.Errorf("panicked with %v", v)
		}
	}()
	r.jitNoteCrash("optimizing", fn, crashed)
	t.Error("a crash did not panic")
}
