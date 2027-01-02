//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"runtime"
	"strings"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/amxtest"
)

// The package's tests' runtimes fail their test where the release of the
// JIT of one a panic unwound meets a fault (leaveJIT), which it passes over
// elsewhere. A test that breaks the state on purpose sets its own runtime's
// leaveFailed.
func init() {
	testRuntimeMade = append(testRuntimeMade, func(tb testing.TB, r *Runtime) {
		r.test.leaveFailed = func(p any, stack []byte) {
			tb.Errorf("the release of the JIT of a runtime a panic unwound panicked: %v\n%s", p, stack)
		}
	})
}

// TestJITUnwoundCodeReleased checks that a runtime whose native code a
// panic of a Go function's unwound counts as running until it is released,
// so that nothing lets go of what its frames name meanwhile, and that its
// release then lets go of the JIT's state, a broken one included, which a
// fault of the engine's may leave: its Close does not panic, and the test's
// runtime is told of the fault, with its stack, of that one alone.
func TestJITUnwoundCodeReleased(t *testing.T) {
	t.Parallel()
	for _, broken := range []bool{false, true} {
		if broken {
			amxtest.Skip(t)
		}
		r := newTestRuntime(t, Config{JIT: true})
		armed := false
		if err := r.SetProp(r.globalThis, r.atoms.intern("end"), r.NewFunction("end", 0, func(*Runtime, Value, []Value) (Value, error) {
			if armed {
				panic("the host's")
			}
			return Int(1), nil
		})); err != nil {
			t.Fatal(err)
		}
		if _, err := r.Run(compileForTest(t, `
			function down(n) { return n === 0 ? end() : down(n - 1) + 1 }
			for (var i = 0; i < 4000; i++) down(5)`)); err != nil {
			t.Fatal(err)
		}
		if len(r.jit.regCache) == 0 {
			t.Fatal("nothing was compiled")
		}
		armed = true
		func() {
			defer func() {
				if p := recover(); p != "the host's" {
					t.Errorf("recovered %v, want the host's panic", p)
				}
			}()
			r.Run(compileForTest(t, `down(5)`))
		}()
		if !r.Running() || r.unwound == nil {
			t.Errorf("a runtime a panic left: running %v, recorded %v", r.Running(), r.unwound)
		}
		var told []string
		if broken {
			r.jit.regCache[jitKey{}] = nil
			r.test.leaveFailed = func(p any, stack []byte) {
				_, fault := p.(runtime.Error)
				told = append(told, string(stack))
				if !fault || !strings.Contains(string(stack), "leaveJIT") {
					t.Errorf("told of %v\n%s", p, stack)
				}
			}
		}
		r.ReleaseClosed()
		if len(told) != 0 != broken {
			t.Errorf("broken %v: told of %d faults", broken, len(told))
		}
		if r.jit != nil || r.stack != nil || r.Running() {
			t.Errorf("broken %v: after its release: JIT state %v, stack of %d, running %v", broken, r.jit != nil, len(r.stack), r.Running())
		}
	}
}
