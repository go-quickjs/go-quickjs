//go:build quickjs_wasm

package wasmjs

import (
	"errors"
	"fmt"
	"strings"
	"testing"

	quickjs "github.com/go-quickjs/go-quickjs"
	"github.com/go-quickjs/go-quickjs/internal/hostaccess"
	"github.com/go-quickjs/go-quickjs/wasm/wat"
)

// lostOnPurpose is a panic a test has a stack's goroutine raise once
// nothing can resume it, which is given the panic's stack.
type lostOnPurpose chan string

// A panic no runtime is left to be told of ends the tests' process, but for
// one a test raised for its own runtime.
func init() {
	hostaccess.Lost = func(p any, stack []byte) {
		if c, ok := p.(lostOnPurpose); ok {
			c <- string(stack)
			return
		}
		panic(fmt.Sprintf("a panic on the goroutine of a stack nothing can resume: %v\n%s", p, stack))
	}
}

// hostAPIOf is the namespace that rt has. The first call for it makes it, so the runtime
// is taken for the call, as it is where a script asks.
func hostAPIOf(rt *quickjs.Runtime) *api {
	r := hostaccess.VM(rt)
	r.BeginUse()
	defer r.EndUse()
	return apiOf(r)
}

// TestLostStackPanicIsTold checks that a panic on the goroutine of a stack
// its runtime's closing gave up, which there is nobody to hand to, does not
// end the process and is told to the module's tests (hostaccess.Lost).
func TestLostStackPanicIsTold(t *testing.T) {
	t.Parallel()
	rt := quickjs.New()
	if err := Install(rt); err != nil {
		t.Fatal(err)
	}
	told := make(lostOnPurpose, 1)
	hostAPIOf(rt).stackPanic = func(over bool) {
		if over {
			panic(told)
		}
	}
	b, err := wat.Compile([]byte(`(module (import "m" "f" (func $f)) (func (export "run") (call $f)))`))
	if err != nil {
		t.Fatal(err)
	}
	if err := rt.Global().Set("bytes", rt.NewArrayBuffer(b, quickjs.CopyMemory)); err != nil {
		t.Fatal(err)
	}
	if _, err := rt.Eval(`const i = new WebAssembly.Instance(new WebAssembly.Module(bytes), { m: { f: new WebAssembly.Suspending(() => new Promise(() => {})) } });
		globalThis.kept = WebAssembly.promising(i.exports.run)()`); err != nil {
		t.Fatal(err)
	}
	if len(told) != 0 {
		t.Fatal("the stack ended before the runtime closed")
	}
	// Close waits for the goroutine's last act.
	rt.Close()
	select {
	case stack := <-told:
		if !strings.Contains(stack, "unwound_internal_test.go") {
			t.Errorf("the stack told does not name the panic's place:\n%s", stack)
		}
	default:
		t.Error("no panic was told")
	}
}

// TestPromisingStackPanicClosesTheRuntime checks that a panic on a
// promising call's own goroutine -- the engine's, which a test's hook
// (stackPanic) stands for -- is the runtime's: its goroutine panics with
// it, the outermost call's error ErrInternal with the panic's value and
// stack, and the runtime closed, rather than the process ending, as it
// did with nothing to recover the panic on that goroutine.
func TestPromisingStackPanicClosesTheRuntime(t *testing.T) {
	t.Parallel()
	rt := quickjs.New()
	t.Cleanup(func() { rt.Close() })
	if err := Install(rt); err != nil {
		t.Fatal(err)
	}
	hostAPIOf(rt).stackPanic = func(bool) { panic("a panic on the stack's goroutine") }
	b, err := wat.Compile([]byte(`(module (func (export "run")))`))
	if err != nil {
		t.Fatal(err)
	}
	if err := rt.Global().Set("bytes", rt.NewArrayBuffer(b, quickjs.CopyMemory)); err != nil {
		t.Fatal(err)
	}
	_, err = rt.Eval(`const i = new WebAssembly.Instance(new WebAssembly.Module(bytes));
		WebAssembly.promising(i.exports.run)();
		globalThis.out = "ran on"`)
	if err == nil {
		err = rt.RunJobs()
	}
	if !errors.Is(err, quickjs.ErrInternal) || !strings.Contains(err.Error(), "a panic on the stack's goroutine") || !strings.Contains(err.Error(), "unwound_internal_test.go") {
		t.Errorf("got %v; want ErrInternal naming the panic and its stack", err)
	}
	if _, err := rt.Eval("1"); !errors.Is(err, quickjs.ErrClosed) {
		t.Errorf("the runtime after: %v; want ErrClosed", err)
	}
}
