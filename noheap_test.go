package quickjs

import (
	"context"
	"errors"
	"fmt"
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

// memoryAsked has ask called for each piece of memory that a heap of 64 MB at the most asks
// the system for, which gives none where that has an error.
func memoryAsked(ask func() error) *heap.ReserveHooks {
	hooks := &heap.ReserveHooks{MaxCageBytes: 64 << 20, Commit: func([]byte) error { return ask() }}
	// A heap whose addresses have 32 bits, or are Go's, maps each chunk and commits none. All
	// it has is Go's memory here, its first range too: what Release did not take back would
	// wait for good, and hold the hooks.
	if bits.UintSize == 32 || runtime.GOARCH == "wasm" {
		given := map[uintptr][]byte{}
		hooks.Reserve = func(size uint64) ([]byte, error) {
			mem := make([]byte, size)
			given[uintptr(unsafe.Pointer(&mem[0]))] = mem
			return mem, nil
		}
		hooks.MapChunk = func(size uint64) ([]byte, error) {
			if err := ask(); err != nil {
				return nil, err
			}
			return hooks.Reserve(size)
		}
		hooks.Release = func(base uintptr, _ uint64) error {
			if given[base] == nil {
				return errors.New("the system's")
			}
			delete(given, base)
			return nil
		}
	}
	return hooks
}

// TestNoMoreMemoryForAScript: a script whose heap can grow no more ends with an error that
// is ErrMemoryLimit to errors.Is. It says what the system said where that gives no more, and
// where the heap is full how much it may have: no limit was set that it could be over.
func TestNoMoreMemoryForAScript(t *testing.T) {
	t.Parallel()
	refused := errors.New("the system refuses")
	for name, script := range map[string]string{
		"objects":      `for (const all = [];;) all.push({ a: all.length, b: [1, 2, 3] })`,
		"large arrays": `for (const all = [];;) all.push(new Array(20000).fill(1))`,
		"a long array": `for (const all = [];;) all.push(.5)`,
		"a string that is added to and read": `
			for (let s = "", p = "\u4e00".repeat(1 << 18);; s.charCodeAt(s.length >> 1)) s += p`,
		"a string repeated": `for (let s, n = 0;;) s = "\u4e00".repeat(n += 1 << 18)`,
	} {
		for _, system := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s, the system refuses %v", name, system), func(t *testing.T) {
				t.Parallel()
				full := false
				hooks := memoryAsked(func() error {
					if full {
						return refused
					}
					return nil
				})
				rt := New(func(c *config) { c.heapHooks = hooks })
				defer rt.Close()
				if _, err := rt.Eval("1"); err != nil {
					t.Fatal(err)
				}
				full = system
				_, err := rt.Eval(script)
				want := "out of memory: no room for the runtime's heap to grow: it has 64 MiB at most"
				if system {
					want = "out of memory: no room for the runtime's heap to grow: the system refuses"
				}
				if !errors.Is(err, ErrMemoryLimit) || errors.Is(err, refused) != system || err.Error() != want {
					t.Errorf("the script ends with %v, want %s", err, want)
				}
				if full = false; !errors.Is(err, ErrMemoryLimit) {
					return
				}
				if v, err := rt.Eval("1 + 1"); err != nil && !errors.Is(err, ErrClosed) || err == nil && v.String() != "2" {
					t.Errorf("the next gives %v, %v", v, err)
				}
			})
		}
	}
}

// TestMapWithNoRoomToGrow: a Map or a Set whose index the system has no room for, where that
// is of Go's memory and as large as Go asks the system for, stops the script and is as it was
// before: each entry there, in its order, none half in. Others go on, and so does it
// once there is room, or as it comes to need less.
func TestMapWithNoRoomToGrow(t *testing.T) {
	t.Parallel()
	refused := errors.New("no such piece")
	const full = 1 << 18 // the entries that an index of 4 MB holds
	const kinds = `
		var m = new %s, at = i => i %% 3 ? i : "k" + i;
		function whole(from, to) {
			const map = m instanceof Map;
			if (m.size !== to - from) return "size " + m.size;
			let i = from;
			for (const e of m) {
				const k = map ? e[0] : e;
				if (k !== at(i) || map && e[1] !== i * 2) return "entry " + i + " is " + e;
				i++;
			}
			for (i = 0; i < to + 5; i++) {
				const has = i >= from && i < to;
				if (m.has(at(i)) !== has || map && m.get(at(i)) !== (has ? i * 2 : undefined)) return i + " is " + (has ? "gone" : "there");
			}
			return "whole";
		}`
	for kind, put := range map[string]string{"Map": "m.set(at(n), n * 2)", "Set": "m.add(at(n))"} {
		t.Run(kind, func(t *testing.T) {
			t.Parallel()
			asked, from := 0, 1<<30
			rt := New(func(c *config) {
				c.heapHooks = &heap.ReserveHooks{RoomForGo: func(size uint64) error {
					if size < 4<<20 {
						return nil // out of the room that Go is left
					}
					if asked++; asked >= from {
						return refused
					}
					return nil
				}}
			})
			defer rt.Close()
			eval := func(src, want string) {
				t.Helper()
				if v, err := rt.Eval(src); err != nil || v.String() != want {
					t.Fatalf("%s: %v, %v, want %s", src, v, err, want)
				}
			}
			eval(fmt.Sprintf(kinds+"; for (var n = 0; n < %d; n++) %s; whole(0, n)", kind, full, put), "whole")
			for nth := 1; nth <= 2; nth++ { // the index, or the entries' numbers beside it
				asked, from = 0, nth
				_, err := rt.Eval(put)
				if !errors.Is(err, ErrMemoryLimit) || !errors.Is(err, refused) || asked < nth {
					t.Fatalf("refused at %d: %v after %d looks, want %v and %v", nth, err, asked, ErrMemoryLimit, refused)
				}
				eval("whole(0, n)", "whole")
				eval("new Map([[1, 2]]).set(3, 4).size + new Set([1]).add(2).size", "4")
			}
			from = 1 << 30
			eval(put+"; n++; whole(0, n)", "whole")
			from = 0
			asked = 0
			eval(fmt.Sprintf("for (var d = 0; d < %d; d++) m.delete(at(d)); whole(d, n)", full/2+100), "whole")
			if asked == 0 || asked > 5 {
				t.Errorf("the system was asked %d times for a smaller index, want once or twice", asked)
			}
			if kind != "Map" {
				return
			}
			// One of four times as many whose index stays as most are deleted, and whose
			// entries do not fill it as they come again: it is for their numbers alone
			// that there is no room.
			from = 1 << 30
			eval(fmt.Sprintf("m = new Map; for (n = 0; n <= %d; n++) m.set(n, n); m.size - n", 2*full), "0")
			from = 0
			_, err := rt.Eval("for (d = 0; m.size >= " + fmt.Sprint(full/2) + "; d++) m.delete(d); for (;; n++) m.set(n, n)")
			if !errors.Is(err, refused) {
				t.Errorf("with no room for more numbers: %v, want %v", err, refused)
			}
			eval(fmt.Sprintf(`
				let i = d;
				for (const [k, v] of m) { if (k !== i || v !== i) break; i++ }
				i === n && m.size === n - d && m.size > %d && m.size < %d && !m.has(n) && m.get(n - 1) === n - 1`, full, 4*full), "true")
		})
	}
}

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
				hooks := memoryAsked(ask)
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
