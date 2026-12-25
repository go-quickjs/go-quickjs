package vm

import (
	"errors"
	"fmt"
	"testing"
	"unsafe"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
	"github.com/go-quickjs/go-quickjs/internal/compiler"
	"github.com/go-quickjs/go-quickjs/internal/parser"
)

func compileForTest(t testing.TB, src string) *bytecode.Function {
	t.Helper()
	return compileTypedForTest(t, src, nil)
}

// compileTypedForTest is compileForTest with the functions typed names
// given typed twins (compiler.Options' TypedProto), or, nil, those
// QJS_TYPEDPROTO names.
func compileTypedForTest(t testing.TB, src string, typed []string) *bytecode.Function {
	t.Helper()
	prog, err := parser.Parse(src, parser.Options{})
	if err != nil {
		t.Fatal(err)
	}
	fn, err := compiler.Compile(prog, compiler.Options{Source: "test", Text: src, TypedProto: typed})
	if err != nil {
		t.Fatal(err)
	}
	return fn
}

// withReleaseCheck is cfg with its runtime's ReleaseClosed failing t
// where the stack it gives back holds anything: read as the pool takes it
// (testConfig's released), cleared to the high water and not yet past it
// (clearLeft), and before a runtime another test makes at the same time may
// take it and write to it. *seen is set once it has been read.
func (cfg Config) withReleaseCheck(t testing.TB, seen *bool) Config {
	tc := cfg.testing()
	tc.released = func(stack []Value) {
		*seen = true
		if i := stackPast(stack, 0); i >= 0 {
			t.Errorf("slot %d of the released stack holds %v", i, stack[i])
		}
	}
	cfg.test = tc
	return cfg
}

// stackPast is the first slot of stack from from on that holds anything but
// the free stack's fill (stackFilled), or -1 for none.
func stackPast(stack []Value, from int) int {
	for from < len(stack) {
		n := min(len(stack)-from, len(emptySlots))
		if b := stack[from : from+n]; string(valueMemory(b)) != string(valueMemory(emptySlots[:n])) {
			for i, v := range b {
				if v != (Value{}) && !stackFilled(v) {
					return from + i
				}
			}
		}
		from += n
	}
	return -1
}

// releaseChecked closes r, made withReleaseCheck, and releases it, failing
// t where the stack was not given back.
func releaseChecked(t testing.TB, r *Runtime, seen *bool) {
	t.Helper()
	r.Close()
	r.ReleaseClosed()
	if r.stack != nil || !*seen {
		t.Fatal("the stack was not released")
	}
}

// TestClearLeft pins that a closed runtime's stack is given back clear
// whatever lies past the high water and wherever: in the first and the last
// slot of a block, in every block, and past the last whole one.
func TestClearLeft(t *testing.T) {
	t.Parallel()
	n := len(emptySlots)
	for _, at := range [][]int{nil, {0}, {n - 1}, {n}, {3*n - 1, 3 * n}, {3*n + 6}, {0, n, 2 * n, 3 * n}} {
		stack := make([]Value, 3*n+7)
		for _, i := range at {
			stack[i] = Int(1)
		}
		clearLeft(stack)
		if i := stackPast(stack, 0); i >= 0 {
			t.Errorf("filled at %v: slot %d still holds %v", at, i, stack[i])
		}
	}
}

// TestReleasedStacksAreClear pins that a stack a closed runtime gives back
// holds nothing of what ran on it -- the frames of functions, generators and
// all -- so that the next runtime to take it keeps nothing of the last one
// alive.
func TestReleasedStacksAreClear(t *testing.T) {
	t.Parallel()
	var seen bool
	r := newTestRuntime(t, Config{}.withReleaseCheck(t, &seen))
	if _, err := r.Run(compileForTest(t, `
		function deep(n, o) { return n ? deep(n - 1, {o}) : o }
		function* g() { let big = [1, 2, 3]; yield big; yield [big, big] }
		var kept = [deep(200, {}), ...g()];
		for (const x of g()) kept.push(x);
		kept.length`)); err != nil {
		t.Fatal(err)
	}
	releaseChecked(t, r, &seen)
}

// TestReleasedStacksClearPastWindows pins that what is written past the
// stack's top for a frame not yet made -- the windows the native handlers
// have Go write for super(), apply and Reflect.construct (nativeWindow),
// and a window whose frame's entry is refused at the depth limit or by an
// interrupt (regEnterRefused) -- leaves nothing past the stack's high
// water, which is all ReleaseClosed and endTurn clear: a window of more
// arguments than its callee has registers, whose last ones no frame
// covers, and one no frame was made over at all. They had been left there,
// a closed runtime's stack going back to the pool with them, the next
// runtime to take it keeping the objects alive and finding them past its
// own clear.
func TestReleasedStacksClearPastWindows(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, src, want string
		stopped         bool
	}{
		{name: "super", src: `
			class P { constructor() { this.k = 1 } }
			class D extends P { constructor(a, b) { super(a, b, {a}, {b}, [a, b]) } }
			let s = 0
			for (let i = 0; i < 50; i++) s += new D(i, 2).k
			String(s)`, want: "50"},
		{name: "apply", src: `
			function f(a) { return a }
			function g() { return f.apply(this, arguments) }
			let s = 0
			for (let i = 0; i < 50; i++) s += g(i, {}, [i], {i}, {})
			String(s)`, want: "1225"},
		{name: "reflect", src: `
			function F(a) { let t = 0; for (let j = 0; j <= a; j++) t += j; this.a = t - a * (a - 1) / 2 }
			let s = 0
			for (let i = 0; i < 50; i++) s += Reflect.construct(F, [i, {}, [i], {i}, {}, {}, {}, {}, {}, {}, {}, {}]).a
			String(s)`, want: "1225"},
		{name: "super at the depth limit", src: `
			class A { constructor(n) { this.n = {n} } }
			class B extends A { constructor(n) { super(n); this.b = new B(n + 1) } }
			let r = "none"
			try { new B(0) } catch (e) { r = e.name }
			r`, want: "RangeError"},
		{name: "stopped", src: `"ran"`, stopped: true},
	} {
		for _, native := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/native=%v", tc.name, native), func(t *testing.T) {
				t.Parallel()
				var seen bool
				r := newTestRuntime(t, nativeConfig(native).withReleaseCheck(t, &seen))
				if tc.stopped {
					// Stopped before it runs: the script's frame refused at
					// its entry.
					r.Stop(errors.New("stopped"))
				}
				v, err := r.Run(compileForTest(t, tc.src))
				switch {
				case tc.stopped:
					if err == nil || err.Error() != "stopped" {
						t.Fatalf("got %v, %v; want the run stopped", v, err)
					}
				case err != nil:
					t.Fatal(err)
				default:
					if got := v.String(); got == nil || got.Go() != tc.want {
						t.Fatalf("got %v; want %s", v, tc.want)
					}
				}
				releaseChecked(t, r, &seen)
			})
		}
	}
}

// TestReleasedRuntimeHoldsNoStack pins that a closed runtime, once
// released, keeps no pointer into the stack it gave back: the states and
// callbacks it kept for its next frames had their windows there, so that
// a runtime something still held -- a finished parallel test's cleanup,
// which the testing package keeps until the package's tests end -- held
// its stack too, pooled or not: some 1,600 stacks, 9.6 GB, in this
// package's tests under the JIT's stress.
func TestReleasedRuntimeHoldsNoStack(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{})
	if _, err := r.Run(compileForTest(t, `
		function f(n) { return n ? f(n - 1) + 1 : 0 }
		[1, 2, 3].map(x => f(x)).reduce((a, b) => a + b)`)); err != nil {
		t.Fatal(err)
	}
	if r.regFree == nil {
		t.Fatal("the script left no frame state to keep")
	}
	lo := uintptr(unsafe.Pointer(unsafe.SliceData(r.stack)))
	hi := lo + uintptr(cap(r.stack))*unsafe.Sizeof(Value{})
	in := func(p unsafe.Pointer) bool { return lo <= uintptr(p) && uintptr(p) < hi }
	r.Close()
	r.ReleaseClosed()
	for _, list := range []*regState{r.regFree, r.regFreeTyped} {
		for st := list; st != nil; st = st.next {
			if in(unsafe.Pointer(st.regs)) {
				t.Fatal("a kept frame state's window is in the released stack")
			}
		}
	}
	for cb := r.cbFree; cb != nil; cb = cb.next {
		if cb.st != nil && in(unsafe.Pointer(cb.st.regs)) {
			t.Fatal("a kept callback's window is in the released stack")
		}
	}
}

// TestReleaseStackWhileRunning pins that a runtime closed from inside its own
// script keeps its stack, which the script is still running on.
func TestReleaseStackWhileRunning(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{})
	released := false
	r.global.setOwnRaw(r.atoms.intern("closeNow"), Obj(r.newNativeFunc("closeNow", 0,
		func(rt *Runtime, this Value, args []Value) (Value, error) {
			rt.Close()
			rt.ReleaseClosed()
			released = rt.stack == nil
			return Undefined, nil
		})), propDefault)
	v, err := r.Run(compileForTest(t, `function f(x) { closeNow(); return x + 1 } f(41)`))
	if err != nil || v.Number() != 42 {
		t.Fatalf("f = %v, %v", v, err)
	}
	if released {
		t.Error("the stack was released while a script ran on it")
	}
}

// TestStackEndInsideAllocation pins that a stack's allocation, a new one's
// and a reused one's, has a slot past its length, which a frame taking
// the stack to its end has its operands' address at: one past the
// allocation, the collector found it pointing into whatever came next
// ("found bad pointer in Go heap", TestJITRegCallRoom's recursion to the
// stack's end in register code with scratch slots and nothing past them).
func TestStackEndInsideAllocation(t *testing.T) {
	t.Parallel()
	const size = 4096 + 17
	for i := range 2 {
		r := newTestRuntime(t, Config{StackSize: size})
		if len(r.stack) != size || cap(r.stack) != size+1 {
			t.Fatalf("runtime %d: stack of length %d, capacity %d; want %d, %d", i, len(r.stack), cap(r.stack), size, size+1)
		}
		r.Close()
		r.ReleaseClosed()
	}
}

// TestSweepLeavesTheHighWater pins that a sweep of the stale slots
// (sweepStaleSlots), made while frames run, clears past the running
// frame's top but leaves the stack's high water: a caller's registers past
// its callee's frame -- a window of more arguments than the callee has
// parameters, the callee's frame starting at the window -- are written
// again once the callee returns and the caller's top is put back, with no
// raise of the high water, and the turn's end must clear them. A sweep had
// lowered the high water to the callee's top, below them, and what they
// held then stayed past what endTurn and ReleaseClosed clear:
// TestJITManySlots' 40-argument call left six arguments so, in a few runs
// in a hundred.
func TestSweepLeavesTheHighWater(t *testing.T) {
	t.Parallel()
	var seen bool
	r := newTestRuntime(t, Config{}.withReleaseCheck(t, &seen))
	// A caller's frame to 60, its callee's to 40, which runs: a slot of the
	// caller's past the callee's top holds what its window held.
	r.stackTop, r.stackHigh = 40, 60
	r.stack[50] = Obj(r.newArrayFrom([]Value{Int(1)}))
	r.sweptEpoch = gcEpoch.Load() - 1
	r.sweepStaleSlots(r.stackTop)
	if r.stack[50] != (Value{}) {
		t.Fatalf("the sweep left slot 50 past the top: %v", r.stack[50])
	}
	if r.stackHigh != 60 {
		t.Fatalf("the sweep moved the high water to %d, below the caller's frame", r.stackHigh)
	}
	// The callee returns: the caller's top put back, its window written
	// again for its next call, and the turn ends.
	r.stackTop = 60
	r.stack[50] = Obj(r.newArrayFrom([]Value{Int(1)}))
	r.stackTop = 0
	r.endTurn()
	if r.stack[50] != (Value{}) {
		t.Fatalf("the turn's end left slot 50, past the high water %d", r.stackHigh)
	}
	releaseChecked(t, r, &seen)
}

// TestReleasedStacksAreClearPastTheFrameLimit pins it for calls refused at
// the frame limit whose callee's window a built-in or a bound function had
// written: past the stack's high water, it had kept what it held.
func TestReleasedStacksAreClearPastTheFrameLimit(t *testing.T) {
	t.Parallel()
	for _, src := range []string{
		"var over = function (a, b) { 'use strict'; const r = bound(b + 1); return r + 1 }, bound = over.bind({}, 1); function again() { try { return bound(0) } catch (e) { return e.name } }",
		"var over = function (a, b) { 'use strict'; const r = over.apply({}, [a, b + 1]); return r + 1 }; function again() { try { return over({}, 0) } catch (e) { return e.name } }",
		"var over = (a, b) => { const r = [a].map(over)[0]; return r + 1 }; function again() { try { return over({}, 0) } catch (e) { return e.name } }",
	} {
		var seen bool
		r := newTestRuntime(t, Config{}.withReleaseCheck(t, &seen))
		v, err := r.Run(compileForTest(t, src+"; again() + again()"))
		if err != nil {
			t.Fatal(err)
		}
		if got := v.String().Go(); got != "RangeErrorRangeError" {
			t.Errorf("%s: %s, want two RangeErrors", src, got)
		}
		releaseChecked(t, r, &seen)
	}
}
