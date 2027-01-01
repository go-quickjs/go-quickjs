package vm

import (
	"errors"
	"fmt"
	"runtime"
	"strings"
	"testing"
	"unsafe"

	"github.com/go-quickjs/go-quickjs/internal/heap"
)

// stackCallers are recursions whose frames, FAT's variables in each, take more than
// the stack a runtime is made with, by each kind of caller that asks for more of it.
// At the deepest they collect.
var stackCallers = []struct{ name, setup, call, want string }{
	{"call", `function f(n) { FAT; return n ? f(n - 1) + 1 + ZERO : (collect(), 0) }`, `f(DEPTH)`, "3000"},
	{"method", `var o = { m(n) { FAT; return n ? this.m(n - 1) + 1 + ZERO : (collect(), 0) } }; function f(n) { return o.m(n) }`, `f(DEPTH)`, "3000"},
	{"construct", `function F(n) { FAT; this.v = n ? new F(n - 1).v + 1 + ZERO : (collect(), 0) } function f(n) { return new F(n).v }`, `f(DEPTH)`, "3000"},
	{"super", `class A { constructor(n) { FAT; this.v = n ? new B(n - 1).v + 1 + ZERO : (collect(), 0) } } class B extends A {} function f(n) { return new B(n).v }`, `f(DEPTH)`, "3000"},
	{"generator", `function* g(n) { FAT; if (n) { for (const v of g(n - 1)) yield v + 1 + ZERO } else { collect(); yield 0 } } function f(n) { for (const v of g(n)) return v }`, `f(DEPTH)`, "3000"},
	{"callback", `function f(n) { FAT; return n ? [n].map(() => f(n - 1))[0] + 1 + ZERO : (collect(), 0) }`, `f(DEPTH / 2)`, "1500"},
	{"apply", `function f(n) { FAT; return n ? f.apply(null, [n - 1]) + 1 + ZERO : (collect(), 0) }`, `f(DEPTH)`, "3000"},
	{"spread", `function f(n) { FAT; return n ? f(...[n - 1]) + 1 + ZERO : (collect(), 0) }`, `f(DEPTH)`, "3000"},
	{"bound", `function b(n) { FAT; return n ? f(n - 1) + 1 + ZERO : (collect(), 0) } var f = b.bind(null)`, `f(DEPTH)`, "3000"},
	{"getter", `var at = 0, o = { get x() { FAT; return at-- ? this.x + 1 + ZERO : (collect(), 0) } }; function f(n) { at = n; return o.x }`, `f(DEPTH)`, "3000"},
	{"async", `async function a(n) { FAT; if (!n) { collect(); return 0 } const p = a(n - 1); return ZERO + (p instanceof Promise ? 1 : 0) }
		function f(n) { a(n); return n }`, `f(DEPTH)`, "3000"},
}

// stackSource is src with its marks filled in: forty variables, which each frame has
// a register for and the JIT's code a slot, and what reads them after the call.
func stackSource(src string) string {
	var fat strings.Builder
	var sum []string
	fat.WriteString("var v0 = 7 + (glob & 1)")
	for i := 1; i < 40; i++ {
		fmt.Fprintf(&fat, ", v%d = v%d * 3 %% 1001", i, i-1)
		sum = append(sum, fmt.Sprintf("v%d", i))
	}
	return strings.NewReplacer("FAT", fat.String(), "ZERO", "("+strings.Join(sum, " + ")+") * 0", "DEPTH", "3000").Replace(src)
}

// stackRuntime is a runtime that asks the system for its stack by way of ask, which
// may refuse it.
func stackRuntime(t *testing.T, cfg Config, ask func() error) *Runtime {
	var r *Runtime
	cfg.HeapHooks = &heap.ReserveHooks{Commit: func(mem []byte) error {
		if r != nil && r.heapStack != nil {
			at := uintptr(unsafe.Pointer(unsafe.SliceData(mem))) - uintptr(r.heapStack.BasePtr())
			if at < uintptr(r.stackMax)*heap.ValueSize {
				return ask()
			}
		}
		return nil
	}}
	r = newTestRuntime(t, cfg)
	if cfg.JIT {
		jitDefaultsForTest(r)
	}
	r.defMethod(r.global, "collect", 0, func(rt *Runtime, _ Value, _ []Value) (Value, error) {
		rt.heap.RequestMajorGC()
		return Undefined, nil
	})
	return r
}

func stackConfigs() map[string]Config {
	cfgs := map[string]Config{"go": Config{}.withNative(false)}
	if regNativeBuilt {
		cfgs["native"] = Config{}.withNative(true)
	}
	if jitBuilt {
		cfgs["jit"] = Config{JIT: true}.withNative(true)
	}
	return cfgs
}

// TestStackGrows has a recursion of each kind of caller come past the stack a runtime
// is made with, which then has more of it; where the system refuses that, the
// recursion ends by the RangeError of any that is too deep, and the runtime works on.
func TestStackGrows(t *testing.T) {
	t.Parallel()
	for name, cfg := range stackConfigs() {
		for _, c := range stackCallers {
			t.Run(name+"/"+c.name, func(t *testing.T) {
				t.Parallel()
				refuse, asked := false, 0
				r := stackRuntime(t, cfg, func() error {
					asked++
					if refuse {
						return errors.New("no more memory")
					}
					return nil
				})
				run := func(src string) string {
					v, err := r.Run(compileForTest(t, stackSource(src)))
					if err != nil {
						t.Fatal(err)
					}
					s, err := r.toString(v)
					if err != nil {
						t.Fatal(err)
					}
					return r.strGo(s)
				}
				run("var glob = 1; " + c.setup + "; for (var i = 0; i < 3000; i++) f(4)")
				if len(r.stack) != stackFirst || asked != 0 {
					t.Fatalf("the stack has %d slots before, asked for %d times, want %d", len(r.stack), asked, stackFirst)
				}
				refuse = true
				if got := run("try { " + c.call + " } catch (e) { e.name + ': ' + e.message }"); c.name != "async" && got != "RangeError: maximum call stack size exceeded" {
					t.Errorf("refused: %s", got)
				}
				if asked == 0 || len(r.stack) != stackFirst {
					t.Errorf("refused %d times, the stack has %d slots, want %d", asked, len(r.stack), stackFirst)
				}
				if got := run("f(4)"); got == "" {
					t.Error("nothing runs after it")
				}
				refuse, asked = false, 0
				for range 2 {
					if got := run(c.call); got != c.want {
						t.Errorf("%s, want %s", got, c.want)
					}
				}
				if n := len(r.stack); n <= stackFirst || n > r.stackMax || asked == 0 || asked > 4 {
					t.Errorf("the stack has %d slots of %d, asked for %d times", n, r.stackMax, asked)
				}
				// At rest it is given back, and had again.
				if len(r.stack) <= stackFirst {
					return
				}
				for n := 0; n < 1000 && r.collectIdle() != 0; n++ {
				}
				if len(r.stack) != stackFirst {
					t.Errorf("at rest the stack has %d slots, want %d", len(r.stack), stackFirst)
				}
				r.heap.CollectMajor()
				if got := run(c.call); got != c.want {
					t.Errorf("after the rest: %s, want %s", got, c.want)
				}
			})
		}
	}
}

// A list of arguments may be as long as the whole stack, whatever a runtime has of it.
func TestLongArgumentsOnAFirstStack(t *testing.T) {
	t.Parallel()
	for name, cfg := range stackConfigs() {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := stackRuntime(t, cfg, func() error { return nil })
			v, err := r.Run(compileForTest(t, strings.ReplaceAll(`
				function k() { return arguments.length + arguments[arguments.length - 1] }
				function rest(...a) { return a.length + a[a.length - 1] }
				function K() { this.n = arguments.length }
				class L extends K { constructor(...a) { super(...a) } }
				var long = Array(100000).fill(1), out;
				for (var i = 0; i < 50; i++) { k.apply(null, [1]); k(...[1]); rest(...[1]); new K(...[1]); new L(1); Reflect.apply(k, null, [1]) }
				out = [k.apply(null, long), k(...long), rest(...long), rest.apply(null, long), new K(...long).n, new L(...long).n, Reflect.apply(k, null, long),
					Reflect.construct(K, long).n, Math.max.apply(null, long), Math.max(...long), String.fromCharCode.apply(null, long).length];
				for (const n of [LIMIT - 1000, LIMIT + 1])
					try { out.push(k.apply(null, Array(n).fill(1)) - n) } catch (e) { out.push(e.name + ": " + e.message) }
				out.join()`, "LIMIT", fmt.Sprint(r.stackMax))))
			if err != nil {
				t.Fatal(err)
			}
			const want = "100001,100001,100001,100001,100000,100000,100001,100000,1,1,100000,1,RangeError: maximum call stack size exceeded"
			if got := r.strGo(v.String()); got != want {
				t.Errorf("%s, want %s", got, want)
			}
		})
	}
}

// TestDefaultStackAddresses: the stack a runtime reserves where its host gives no size
// is as long as each frame of the depth limit may need with the JIT, and much shorter
// where an address has 32 bits: all runtimes of a process share 2 to 4 GB there.
func TestDefaultStackAddresses(t *testing.T) {
	t.Parallel()
	want := 128 * defaultCallDepthLimit
	if chunkedHeap {
		want = 36 * defaultCallDepthLimit
	}
	r := newTestRuntime(t, Config{})
	if n := r.heapStack.Cap(); r.stackMax != want || int(n) < want || int(n) > want+want/64 {
		t.Errorf("a stack of %d slots in %d, want %d", r.stackMax, n, want)
	}
}

// TestSmallRuntimeAddresses: a runtime with the globals and a small script takes less
// than 3 MB of addresses where they have 32 bits, so that a process has room for some
// hundreds of them. It took 6 MB with chunks of 2 MB and a stack of 4.
func TestSmallRuntimeAddresses(t *testing.T) {
	t.Parallel()
	if !chunkedHeap || runtime.GOARCH == "wasm" {
		t.Skip("a cage reserves its addresses at once, and Go's memory has none of its own")
	}
	taken := uint64(0)
	r := newTestRuntime(t, Config{HeapHooks: &heap.ReserveHooks{OnRelease: func(_ uintptr, size uint64) { taken += size }}})
	if _, err := entryRun(t, r, `var a = []; for (let i = 0; i < 100; i++) a.push({ i, s: "x" + i }); a.length`); err != nil {
		t.Fatal(err)
	}
	r.BeginClose()
	r.Close()
	r.ReleaseClosed()
	r.EndUse()
	if taken < 2<<20 || taken > 3<<20 {
		t.Errorf("the runtime had %d KB of addresses, want 2 to 3 MB", taken>>10)
	}
}
