package vm

import (
	"errors"
	"fmt"
	"strconv"
	"strings"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/heap"
)

// TestMemoryMeasureIsTheScripts has a script measure the same with the JIT
// on and off, before its functions have run, after they have and after they
// are compiled, and no more once they have run than what they made.
func TestMemoryMeasureIsTheScripts(t *testing.T) {
	t.Parallel()
	// The process's first runtime has the names the later ones share.
	newTestRuntime(t, Config{})
	var small strings.Builder
	for i := range 300 {
		fmt.Fprintf(&small, "function g%d(p) { return p.x + p.y }\nfunction f%d(n) { let s = 0; for (let i = 0; i < n; i++) s += g%d({x: i, y: 1}); return s }\n", i, i, i)
	}
	small.WriteString("function round() { let s = 0;")
	for i := range 300 {
		fmt.Fprintf(&small, " s += f%d(20);", i)
	}
	small.WriteString(" return s }")
	for _, c := range []struct{ name, src string }{
		{"small functions", small.String()},
		{"literals", `var kept = []; function round() { let s = ""; for (let i = 0; i < 200; i++) { let o = {a: i, b: [i, i + 1], c: {d: "k" + i}}; s = o.c.d + o.b.length } return s.length }`},
		{"classes", `class A { constructor(x) { this.x = x } get y() { return this.x } } class B extends A { constructor(x) { super(x); this.z = x } } function round() { let s = 0; for (let i = 0; i < 200; i++) s += new B(i).y; return s }`},
		{"strings", `function round() { let s = 0; for (let i = 0; i < 200; i++) { let t = ("n" + i).toUpperCase(); s += t.split("").length + t.replace(/N/g, "m").length } return s }`},
		{"closures", `function round() { return [1, 2, 3, 4].map(x => x * 2).filter(x => x > 2).reduce((a, b) => a + b, 0) }`},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			var want [3]int64
			for _, jit := range []bool{false, true} {
				if jit && !jitBuilt {
					break
				}
				r := newTestRuntime(t, Config{MemoryLimit: 1 << 30, JIT: jit})
				stressRun(t, r, c.src)
				var got [3]int64
				for i, rounds := range []int{0, 1, 60} {
					stressRun(t, r, fmt.Sprintf("for (let i = 0; i < %d; i++) round(); 0", rounds))
					got[i] = r.meter.walk(r) - r.meter.baseline
				}
				// What a collection keeps to work with is not the script's.
				r.heap.CollectMajor()
				if n := r.meter.walk(r) - r.meter.baseline; n > got[2] {
					t.Errorf("JIT %v: %d bytes after a collection, %d before", jit, n, got[2])
				}
				t.Logf("JIT %v: %d bytes made, %d run, %d run 60 times more", jit, got[0], got[1], got[2])
				if !jit {
					want = got
				} else if got != want {
					t.Errorf("measured %d bytes with the JIT, %d without", got, want)
				}
			}
		})
	}
}

// TestMemoryCompiledPatterns holds that the patterns a runtime keeps compiled
// are measured, and are not what a script meets its limit by: 400 of them,
// of 50 KB each and dropped, pass under 16 MB, and 400 kept do not.
func TestMemoryCompiledPatterns(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{MemoryLimit: 16 << 20})
	at := r.meter.walk(r)
	stressRun(t, r, `new RegExp("x".repeat(1e6)); ""`)
	if n := r.meter.walk(r) - at; n < 1e6 {
		t.Errorf("a cached pattern of 1 MB measures %d bytes", n)
	}
	stressRun(t, r, `for (let i = 0; i < 400; i++) new RegExp("x".repeat(5e4) + i); ""`)
	_, err := r.Run(compileForTest(t, `let kept = []; for (let i = 0; i < 400; i++) kept.push(new RegExp("y".repeat(5e4) + i))`))
	if !errors.Is(err, ErrMemoryLimit) {
		t.Errorf("400 patterns kept: %v, want %v", err, ErrMemoryLimit)
	}
}

// TestMemoryLimitRegisteredSymbols has a script register symbols with keys of
// 1 MB until its limit stops it. Nothing else keeps a key, on Go's heap or the
// engine's, and all that is kept has to be within the limit.
func TestMemoryLimitRegisteredSymbols(t *testing.T) {
	// Serial: measures Go's heap.
	const limit = 32 << 20
	r := newTestRuntime(t, Config{MemoryLimit: limit})
	at := liveBytes(r)
	_, err := r.Run(compileForTest(t, `for (let i = 0; i < 200; i++) Symbol.for("k".repeat(1e6) + i)`))
	if !errors.Is(err, ErrMemoryLimit) {
		t.Fatalf("200 MB of registered symbols' keys: %v, want %v", err, ErrMemoryLimit)
	}
	if held := int64(liveBytes(r)) - int64(at); held > limit+limit/16 {
		t.Errorf("the runtime holds %d bytes where a limit of %d stopped it", held, limit)
	}
}

// TestMemoryMeasureCountsNoneOfItsOwn: what a measurement allocates for itself
// is not taken for the script's, which would bring the next one about and have
// the heap walked again at every check. Here it lists the arrays it is in, each
// the first element of the next, some megabytes.
func TestMemoryMeasureCountsNoneOfItsOwn(t *testing.T) {
	// Serial: counts the process's allocations.
	holdCollector(t)
	// No mark in steps, before which the lists have grown already.
	r := newTestRuntime(t, Config{MemoryLimit: 64 << 20,
		test: &testConfig{heapChecks: &heap.Checks{Poison: true}, heapSteps: &heap.StepMode{}}})
	if _, err := r.Run(compileForTest(t, `var kept = []; for (let i = 0; i < 4e4; i++) { const a = new Array(20).fill(i); a[0] = kept; kept = a }`)); err != nil {
		t.Fatal(err)
	}
	before := r.meter.allocated(r)
	if err := r.measureMemory(0); err != nil {
		t.Fatal(err)
	}
	after := r.meter.allocated(r)
	if after-before < 1<<20 {
		t.Fatalf("the measurement allocated %d bytes: the test shows nothing", after-before)
	}
	if n := after - r.meter.allocsAt; n > 64<<10 {
		t.Errorf("of the %d bytes a measurement allocated %d count as the script's", after-before, n)
	}
}

// TestMemoryLimitWorkBound holds what a script that lives just under its
// limit costs (memoryMeter's worn): one that keeps 99% of it and allocates is
// stopped once four measurements in a row found less than a 32nd free, though
// what it asks for would fit; one that keeps 90% goes on through many times
// its limit; and one that comes to 98% ten times, and lets go of it between,
// goes on.
func TestMemoryLimitWorkBound(t *testing.T) {
	t.Parallel()
	const limit = 32 << 20
	run := func(t *testing.T, r *Runtime, src string) error {
		t.Helper()
		r.ClearStop()
		_, err := r.Run(compileForTest(t, src))
		return err
	}
	kept := func(part float64) string {
		return fmt.Sprintf("var kept = new Uint8Array(%d);", int(part*limit))
	}
	t.Run("99%", func(t *testing.T) {
		t.Parallel()
		r := newTestRuntime(t, Config{MemoryLimit: limit})
		if err := run(t, r, kept(0.985)+"var n = 0"); err != nil {
			t.Fatal(err)
		}
		if err := run(t, r, `for (; n < 1e5; n++) new Uint8Array(4096)`); !errors.Is(err, ErrMemoryLimit) {
			t.Fatalf("400 MB in pieces of 4 KB with 99%% kept: %v, want %v", err, ErrMemoryLimit)
		}
		if r.meter.fruitless != meterFruitless || r.meter.limit-r.meter.live < 4096 {
			t.Errorf("stopped after %d measurements with %d bytes free: want %d, and room for what was asked", r.meter.fruitless, r.meter.limit-r.meter.live, meterFruitless)
		}
		// Each further try costs one, until what is kept goes.
		if err := run(t, r, `for (let i = 0; i < 1e5; i++) new Uint8Array(4096)`); !errors.Is(err, ErrMemoryLimit) {
			t.Errorf("again: %v, want %v", err, ErrMemoryLimit)
		}
		if r.meter.fruitless != meterFruitless+1 {
			t.Errorf("the second try took %d measurements, want 1", r.meter.fruitless-meterFruitless)
		}
		if err := run(t, r, `kept = null; for (let i = 0; i < 1e5; i++) new Uint8Array(4096)`); err != nil {
			t.Errorf("with nothing kept: %v", err)
		}
	})
	t.Run("90%", func(t *testing.T) {
		t.Parallel()
		r := newTestRuntime(t, Config{MemoryLimit: limit})
		if err := run(t, r, kept(0.9)+`for (let i = 0; i < 1e5; i++) new Uint8Array(4096)`); err != nil {
			t.Error(err)
		}
	})
	t.Run("98% ten times", func(t *testing.T) {
		t.Parallel()
		r := newTestRuntime(t, Config{MemoryLimit: limit})
		if err := run(t, r, `for (let i = 0; i < 10; i++) {`+kept(0.98)+`
			for (let j = 0; j < 200; j++) new Uint8Array(4096);
			kept = null;
			for (let j = 0; j < 1e4; j++) new Uint8Array(4096);
		}`); err != nil {
			t.Error(err)
		}
	})
}

// TestMemoryLimitDroppedHostValues has a host read and drop a string of
// 100 KB 2,000 times under a limit of 32 MB, Go's collector never running of
// its own: what the host dropped is let go of before a measurement with little
// of the limit free counts against the script.
func TestMemoryLimitDroppedHostValues(t *testing.T) {
	t.Parallel()
	holdCollector(t)
	r := newTestRuntime(t, Config{MemoryLimit: 32 << 20})
	fn := compileForTest(t, `"y".repeat(100000) + Math.random()`)
	for i := range 2000 {
		v, err := r.Run(fn)
		if err != nil {
			t.Fatalf("value %d: %v", i, err)
		}
		r.NewHostRoot(v)
	}
}

// TestDeadRegistersOfARecord has functions that wait for one another, each done
// with an array it went through, let go of it where it lies in the registers
// that a call's record takes, which Go's handlers do not write.
func TestDeadRegistersOfARecord(t *testing.T) {
	t.Parallel()
	for _, native := range []bool{true, false} {
		r := newTestRuntime(t, Config{}.withNative(native))
		left := -1
		r.objSetOwnRaw(r.global, r.atoms.intern("letGo"), Obj(r.newNativeFunc("letGo", 0,
			func(r *Runtime, _ Value, _ []Value) (Value, error) {
				r.letGoOfDeadRegisters()
				left = 0
				for _, v := range r.stack[:r.stackTop] {
					if v.IsObject() && r.objClass(v.Object()) == ClassTypedArray {
						left++
					}
				}
				return Undefined, nil
			})), propDefault)
		v, err := r.Run(compileForTest(t, `function f(n) { let k = 0; for (const b of [new Uint8Array(8)]) k += b.length; return n ? k + f(n - 1) : (letGo(), k) } f(20)`))
		if err != nil || v.Number() != 21*8 {
			t.Fatalf("native %v: %v, %v", native, v, err)
		}
		if left != 0 {
			t.Errorf("native %v: %d typed arrays are in the registers of functions done with them", native, left)
		}
	}
}

// TestMemoryLimitDeadRegisters has functions that wait for one another, each
// done with 8 MB it had in a variable, an argument or a temporary, end under a
// limit of 64 MB, one at a time being all that is needed, in every tier; and
// stops them where each reads its own again, if only where the call throws.
//
// Each makes 168 MB of Go's memory. Where an address has 32 bits they run one after
// another, and beside no other heavy test: eight at once took 1.1 to 1.3 GB of the 2 GB
// that a process may have.
func TestMemoryLimitDeadRegisters(t *testing.T) {
	t.Parallel()
	inTurn := strconv.IntSize == 32
	if inTurn {
		heavy(t)
	}
	const sum = 21 * 8 << 20
	for _, c := range []struct {
		name, src string
		fits      bool
	}{
		{"a variable", `function f(n) { const b = new Uint8Array(8 << 20); const k = b.length; return n ? k + f(n - 1) : k } f(20)`, true},
		{"an argument", `function f(n, b) { const k = b.length; return n ? k + f(n - 1, new Uint8Array(8 << 20)) : k } f(20, new Uint8Array(8 << 20))`, true},
		{"a method's", `const o = {f(n) { let k = 0; { let b = new Uint8Array(8 << 20); k = b.length } return n ? k + this.f(n - 1) : k }}; o.f(20)`, true},
		{"a loop's", `function f(n) { let k = 0; for (const b of [new Uint8Array(8 << 20)]) k += b.length; return n ? k + f(n - 1) : k } f(20)`, true},
		{"a callback's", `function f(n) { const b = new Uint8Array(8 << 20); const k = b.length; return n ? [n - 1].map(f)[0] + k : k } f(20)`, true},
		{"a handler's own", `function f(n) { let b = new Uint8Array(8 << 20); const k = b.length; try { return n ? k + f(n - 1) : k } catch (e) { throw e } } f(20)`, true},
		{"a generator's", `function* g() { const b = new Uint8Array(8 << 20); const k = b.length; yield k; yield 0 } const gs = []; let s = 0; for (let i = 0; i < 21; i++) { const x = g(); s += x.next().value; gs.push(x) } s`, true},
		{"an async function's", `let s = 0, never = new Promise(() => {}); async function f() { const b = new Uint8Array(8 << 20); s += b.length; await never } for (let i = 0; i < 21; i++) f(); s`, true},
		{"a generator's read after", `function* g() { const b = new Uint8Array(8 << 20); yield 0; yield b.length } const gs = []; for (let i = 0; i < 21; i++) { const x = g(); x.next(); gs.push(x) } gs.length`, false},
		{"read after", `function f(n) { const b = new Uint8Array(8 << 20); const k = n ? f(n - 1) : 0; return k + b.length } f(20)`, false},
		{"read by a handler", `function f(n) { const b = new Uint8Array(8 << 20); const k = b.length; try { return n ? k + f(n - 1) : k } catch (e) { return b.length } } f(20)`, false},
		{"captured", `function f(n) { const b = new Uint8Array(8 << 20); const g = () => b.length; const k = n ? f(n - 1) : 0; return k + g() } f(20)`, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			if !inTurn {
				t.Parallel()
			}
			for _, tier := range []string{"the interpreter", "the JIT", "the JIT, warm"} {
				if tier != "the interpreter" && !jitBuilt {
					break
				}
				r := newTestRuntime(t, Config{MemoryLimit: 64 << 20, JIT: tier != "the interpreter"})
				if c.name == "a loop's" {
					// QJS_JIT_STRESS's budget has native code entered in the
					// middle of the loop, and what was live there stays in the
					// frame's own slots until the code leaves: Go clears dead
					// registers only as it enters native code
					// (jitRegClearDead), one set of them a frame.
					jitDefaultsForTest(r)
				}
				src := c.src
				if tier == "the JIT, warm" && !strings.Contains(src, "f(n") {
					continue
				}
				if tier == "the JIT, warm" {
					// The same function run with nothing large first.
					call := strings.LastIndex(src, " ")
					if i := strings.Index(src, "} f("); i >= 0 {
						call = i + 1
					}
					src = "var size = 8;" + strings.ReplaceAll(src[:call], "8 << 20", "size") + `;
						for (let i = 0; i < 3000; i++) ` + strings.ReplaceAll(src[call:], "8 << 20", "size") + `;
						size = 8 << 20;` + strings.ReplaceAll(src[call:], "8 << 20", "size")
				}
				v, err := r.Run(compileForTest(t, src))
				switch {
				case !c.fits:
					if !errors.Is(err, ErrMemoryLimit) {
						t.Errorf("%s: %v, %v, want %v", tier, v, err, ErrMemoryLimit)
					}
				case err != nil:
					t.Errorf("%s: %v", tier, err)
				case v.Number() != sum:
					t.Errorf("%s: %v, want %d", tier, v.Number(), sum)
				}
			}
		})
	}
}

// requestsSource declares four functions given an object of a class made for
// the turn, whose method holds 512 KB, and turn, which calls each; refs
// watches what a watched turn's classes hold.
const requestsSource = `
	var keep = new Uint8Array(24 << 20), refs = [], sum = 0;
	function f0(o) { let s = 0; for (let i = 0; i < 50; i++) s += o.m(o.a); return s }
	function f1(o) { let s = 1; for (let i = 0; i < 50; i++) s += o.m(o.a); return s }
	function f2(o) { let s = 2; for (let i = 0; i < 50; i++) s += o.m(o.a); return s }
	function f3(o) { let s = 3; for (let i = 0; i < 50; i++) s += o.m(o.a); return s }
	var fs = [f0, f1, f2, f3];
	function turn(watched) {
		for (const f of fs) {
			const big = new Uint8Array(512 << 10);
			class C { constructor() { this.a = 1 } m(x) { return big.length + x } }
			sum += f(new C());
			if (watched) refs.push(new WeakRef(big));
		}
	}`

// requestsLive is how many of the watched buffers live.
func requestsLive(t *testing.T, r *Runtime) int {
	t.Helper()
	n, err := strconv.Atoi(stressRun(t, r, `"" + refs.filter(x => x.deref()).length`))
	if err != nil {
		t.Fatal(err)
	}
	return n
}

// TestMemoryLimitRequestsLetGo has four functions given, turn after turn, an
// object of a class made for the turn, whose method holds 512 KB, with 24 MB
// of a limit of 32 MB kept: what the functions' sites, their feedback and
// their code remember of the classes, theirs for as long as they run, does
// not count what the classes captured, in any tier, and holds none of it but
// the last class a site met before its function was compiled, which the code
// names for as long as it is kept (TestJITCodeLetsClassesGo).
func TestMemoryLimitRequestsLetGo(t *testing.T) {
	t.Parallel()
	for _, jit := range []bool{false, true} {
		if jit && !jitBuilt {
			break
		}
		r := newTestRuntime(t, Config{MemoryLimit: 32 << 20, JIT: jit})
		// Code compiled at a function's first call, as QJS_JIT_STRESS has it,
		// names the classes of the first turns, and holds them (below).
		jitDefaultsForTest(r)
		stressRun(t, r, requestsSource)
		for i := range 100 {
			if _, err := r.Run(compileForTest(t, `turn(true)`)); err != nil {
				t.Fatalf("JIT %v: turn %d: %v", jit, i, err)
			}
			// A WeakRef keeps what it was made of until its turn ends.
			r.endTurn()
			if heapSteps.On && i%10 == 9 {
				// A mark in steps that is long in ending lets no major
				// collection end while code is made, and the code then holds
				// the sites' last four classes, as below.
				r.heap.CollectMajor()
			}
		}
		stressRun(t, r, `for (let i = 0; i < 100; i++) turn(false)`)
		r.heap.CollectMajor()
		most := 0
		if jit {
			most = 8 // a class for each of the functions' two reads
		}
		if n := requestsLive(t, r); n > most {
			// Not judged under stress: with no major collection between the
			// turns, as under a minor stress, the sites hold their last four
			// classes as the code is made.
			countErrorf(t, "JIT %v: %d of the turns' 400 buffers live after a collection, want at most %d", jit, n, most)
		}
	}
}
