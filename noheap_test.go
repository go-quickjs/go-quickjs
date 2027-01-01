package quickjs

import (
	"context"
	"errors"
	"math/bits"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"unsafe"

	"github.com/go-quickjs/go-quickjs/internal/heap"
)

// WithNoHeapForTest has the system refuse the runtime its address space with
// err.
func WithNoHeapForTest(err error) Option {
	reserve := func(uint64) ([]byte, error) { return nil, err }
	return func(c *config) { c.heapHooks = &heap.ReserveHooks{Reserve: reserve, MapChunk: reserve} }
}

// readsSource are the methods of a Runtime that return an error and have the
// runtime do nothing: they read source, with or without a heap.
var readsSource = map[string]bool{"CheckSyntax": true, "CheckModuleSyntax": true, "Compile": true}

// TestNoMemoryForARuntime has the system refuse a runtime its address space,
// and then its memory each time it is asked for some until it is made. New returns a Runtime
// all the same: each of its methods is called, none faults, and those that
// return an error return the one New met. Close returns nil, and from then on
// that error is ErrClosed.
func TestNoMemoryForARuntime(t *testing.T) {
	t.Parallel()
	refused := errors.New("the system refuses")
	for name, opts := range map[string][]Option{
		"plain":    nil,
		"JIT":      {WithJIT(), WithMemoryLimit(1 << 20)},
		"debugger": {WithDebugger(), WithSourceMaps(nil), WithNodeQuirks()},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			rt := New(append(opts, WithNoHeapForTest(refused))...)
			noHeapMethods(t, rt, refused, "out of memory: no room for the runtime's heap: the system refuses")
			// A heap that is full before the globals are made was refused nothing: there
			// is no more to say.
			full := false
			for size := uint64(256 << 10); !full; size += 256 << 10 {
				rt := New(append(opts, func(c *config) { c.heapHooks = &heap.ReserveHooks{MaxCageBytes: size} })...)
				_, err := rt.Eval("1")
				if err == nil {
					rt.Close()
					t.Fatalf("a runtime was made in %d KB, and none refused for its globals", size>>10)
				}
				if want := "out of memory: no room for the runtime's globals"; !strings.Contains(err.Error(), "runtime's heap") {
					full = true
					noHeapMethods(t, rt, nil, want)
				}
			}
			// A heap whose addresses have 32 bits, or are Go's, maps each chunk and
			// commits none.
			chunked := bits.UintSize == 32 || runtime.GOARCH == "wasm"
			globals := false
			for allowed := 0; ; allowed++ {
				if allowed > 1000 {
					t.Fatal("no runtime was made with 1,000 pieces of memory")
				}
				asked := 0
				ask := func() error {
					if asked++; asked > allowed {
						return refused
					}
					return nil
				}
				hooks := &heap.ReserveHooks{MaxCageBytes: 64 << 20, Commit: func([]byte) error { return ask() }}
				if chunked {
					given := map[uintptr][]byte{}
					hooks.MapChunk = func(size uint64) ([]byte, error) {
						if err := ask(); err != nil {
							return nil, err
						}
						mem := make([]byte, size)
						given[uintptr(unsafe.Pointer(&mem[0]))] = mem
						return mem, nil
					}
					hooks.Release = func(base uintptr, _ uint64) error {
						if given[base] == nil {
							return errors.New("the system's")
						}
						return nil
					}
				}
				rt := New(append(opts, func(c *config) { c.heapHooks = hooks })...)
				_, err := rt.Eval("1")
				if err == nil {
					rt.Close()
					break
				}
				if want := "out of memory: no room for the runtime's globals: the system refuses"; err.Error() == want {
					globals = true
					noHeapMethods(t, rt, refused, want)
				} else {
					noHeapMethods(t, rt, refused, "out of memory: no room for the runtime's heap: the system refuses")
				}
			}
			if !globals {
				t.Error("no runtime was refused memory for its globals alone")
			}
		})
	}
}

// noHeapMethods calls every method of rt, which has no heap: want is the text
// of its error, and cause what that wraps, if it is not nil.
func noHeapMethods(t *testing.T, rt *Runtime, cause error, want string) {
	t.Helper()
	noHeap := func(name string, err error) {
		t.Helper()
		if err == nil || err.Error() != want {
			t.Errorf("%s: %v, want %s", name, err, want)
		}
		if !errors.Is(err, ErrMemoryLimit) || errors.Is(err, ErrClosed) || errors.Is(err, ErrInternal) {
			t.Errorf("%s: %v is ErrMemoryLimit: %v, ErrClosed: %v, ErrInternal: %v; want the first alone",
				name, err, errors.Is(err, ErrMemoryLimit), errors.Is(err, ErrClosed), errors.Is(err, ErrInternal))
		}
		if cause != nil && !errors.Is(err, cause) {
			t.Errorf("%s: %v does not wrap the system's error", name, err)
		}
	}
	callMethods(t, rt, noHeap)
	_, err := NewTypedArray(rt, []byte{1}, CopyMemory)
	noHeap("NewTypedArray", err)
	for range 2 {
		if err := rt.Close(); err != nil {
			t.Errorf("Close: %v", err)
		}
	}
	callMethods(t, rt, func(name string, err error) {
		t.Helper()
		if !errors.Is(err, ErrClosed) {
			t.Errorf("%s once closed: %v, want ErrClosed", name, err)
		}
	})
}

// callMethods calls every method of rt but Close, with arguments of no
// meaning, and gives check each error of those that return one.
func callMethods(t *testing.T, rt *Runtime, check func(name string, err error)) {
	t.Helper()
	m := reflect.ValueOf(rt)
	asked := 0
	for i := range m.NumMethod() {
		fn, name := m.Method(i), m.Type().Method(i).Name
		if name == "Close" {
			continue
		}
		var args []reflect.Value
		for k := range fn.Type().NumIn() {
			if k == fn.Type().NumIn()-1 && fn.Type().IsVariadic() {
				break
			}
			args = append(args, anArgument(fn.Type().In(k)))
		}
		func() {
			defer func() {
				if p := recover(); p != nil {
					t.Errorf("%s panics: %v", name, p)
				}
			}()
			out := fn.Call(args)
			for _, o := range out {
				if v, ok := o.Interface().(Value); ok && v != (Value{}) {
					t.Errorf("%s returns a value, want the zero Value", name)
				}
			}
			if n := len(out); n != 0 && out[n-1].Type() == reflect.TypeFor[error]() {
				err, _ := out[n-1].Interface().(error)
				if readsSource[name] {
					if err != nil {
						t.Errorf("%s: %v, want what its source gives", name, err)
					}
					return
				}
				asked++
				check(name, err)
			}
		}()
	}
	if asked < 30 {
		t.Errorf("%d methods return an error, want 30 and more", asked)
	}
}

// anArgument is a value of type t to call a method with: a function returns
// zeros where t is a function's.
func anArgument(t reflect.Type) reflect.Value {
	switch {
	case t == reflect.TypeFor[context.Context]():
		return reflect.ValueOf(context.Background())
	case t.Kind() == reflect.Func:
		return reflect.MakeFunc(t, func([]reflect.Value) []reflect.Value {
			var out []reflect.Value
			for i := range t.NumOut() {
				out = append(out, reflect.Zero(t.Out(i)))
			}
			return out
		})
	case t.Kind() == reflect.String:
		return reflect.ValueOf("a").Convert(t)
	case t.Kind() == reflect.Pointer && t.Elem().Kind() == reflect.Struct:
		return reflect.New(t.Elem())
	}
	return reflect.Zero(t)
}

// TestLowMemoryLimitMakesARuntime: a limit under what the globals take is on
// what a script holds beyond them, and New does not fail for it.
func TestLowMemoryLimitMakesARuntime(t *testing.T) {
	// Serial: the process's allocations, other tests' too, say when a script is
	// measured, and what 1 + 1 has compiled is over the limit.
	rt := New(WithMemoryLimit(1))
	defer rt.Close()
	if v, err := rt.Eval("1 + 1"); err != nil || v.String() != "2" {
		t.Errorf("1 + 1 under a limit of one byte: %v, %v; want 2", v, err)
	}
	if _, err := rt.Eval("new Array(1e5).fill(0)"); err != ErrMemoryLimit {
		t.Errorf("an array of 100,000 under it: %v, want ErrMemoryLimit", err)
	}
}
