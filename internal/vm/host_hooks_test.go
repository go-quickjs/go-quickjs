package vm_test

import (
	"context"
	"errors"
	"fmt"
	"runtime"
	"strings"
	"sync"
	"testing"

	quickjs "github.com/go-quickjs/go-quickjs"
	"github.com/go-quickjs/go-quickjs/internal/apitest"
	"github.com/go-quickjs/go-quickjs/internal/heap"
	"github.com/go-quickjs/go-quickjs/internal/hostaccess"
	"github.com/go-quickjs/go-quickjs/internal/vm"
)

// An allocation in a runtime that nobody has panics, in the runtimes of this file's
// tests and the others outside the package.
func init() { vm.HeapsShut = true }

// TestAllocationWithoutTheRuntime checks that vm.HeapsShut finds the first allocation
// in a runtime that nobody has, a small one and one with memory of its own, and a
// collection asked for there, or what one goes by changed, and none where a call has it,
// or has had it and the heap is open again. Where a test has the runtime never looked at,
// it may collect.
func TestAllocationWithoutTheRuntime(t *testing.T) {
	t.Parallel()
	rt := quickjs.New()
	defer rt.Close()
	r := hostaccess.VM(rt)
	makes := map[string]func(){
		"an object":     func() { r.NewPlainObject() },
		"a long string": func() { r.NewString(strings.Repeat("a", 1<<20)) },
		"a collection":  func() { r.GC() },
		"a minor one":   func() { r.Heap().CollectMinor() },
		"a major one":   func() { r.Heap().CollectMajor() },
		"a check":       func() { r.Heap().SetChecks(heap.Checks{Poison: true}) },
		"a sweeper":     func() { r.Heap().RegisterWeakSweeper(func(bool, func(heap.Ref) bool) {}) },
	}
	for name, f := range makes {
		tell := func() (p any) {
			defer func() { p = recover() }()
			f()
			return nil
		}
		for range 2 {
			if _, err := rt.Eval("var kept = []; for (let i = 0; i < 100; i++) kept.push({ i })"); err != nil {
				t.Fatal(err)
			}
			if s, _ := tell().(string); !strings.Contains(s, "a runtime that nobody has") {
				t.Errorf("%s in a runtime that nobody has gives %q, want a panic that says so", name, s)
			}
			r.BeginUse()
			p := tell()
			r.EndUse()
			if p != nil {
				t.Errorf("%s between BeginUse and EndUse panics: %v", name, p)
			}
		}
	}
	h := apitest.Heap(rt)
	h.CollectMinor()
	h.CollectMajor()
}

// The reports of a runtime's layouts take it, for a tool that asks once its scripts have
// run: a runtime that nobody has is collected on another goroutine at any time, and two
// collections at once break it.
func TestShapeReportsTakeTheRuntime(t *testing.T) {
	t.Parallel()
	rt := quickjs.New()
	defer rt.Close()
	if _, err := rt.Eval("var kept = [{ a: 1 }, { b: 2 }]"); err != nil {
		t.Fatal(err)
	}
	r := hostaccess.VM(rt)
	if st := r.LiveShapes(); st.Live == 0 {
		t.Errorf("no layout is alive: %v", st)
	}
	if held, layouts := r.ShapeModel(); held == 0 || layouts == 0 {
		t.Errorf("%d layouts held, %d of them different", held, layouts)
	}
}

// hostRuntime makes a runtime and returns it with its VM runtime, which the test
// has until its end (BeginUse): it calls the hooks outside any call of the host's,
// and has values in variables, where a collection of an idle runtime might come.
func hostRuntime(t *testing.T, opts ...quickjs.Option) (*quickjs.Runtime, *vm.Runtime) {
	t.Helper()
	rt := quickjs.New(opts...)
	r := hostaccess.VM(rt)
	r.BeginUse()
	t.Cleanup(func() {
		r.EndUse()
		rt.Close()
	})
	return rt, r
}

// hostEval evaluates src and returns its result as a string.
func hostEval(t *testing.T, rt *quickjs.Runtime, src string) string {
	t.Helper()
	v, err := rt.Eval(src)
	if err != nil {
		t.Fatalf("%s: %v", src, err)
	}
	return v.String()
}

// setGlobal makes v the global name.
func setGlobal(r *vm.Runtime, name string, v vm.Value) {
	vm.HostDefineOwn(r, r.Global(), r.Intern(name), v, true, false, true)
}

func TestHostNodeQuirks(t *testing.T) {
	_, plain := hostRuntime(t)
	_, quirks := hostRuntime(t, quickjs.WithNodeQuirks())
	if vm.HostNodeQuirks(plain) || !vm.HostNodeQuirks(quirks) {
		t.Fatalf("HostNodeQuirks: plain %v, quirks %v", vm.HostNodeQuirks(plain), vm.HostNodeQuirks(quirks))
	}
}

func TestHostCanBlock(t *testing.T) {
	rt, r := hostRuntime(t)
	vm.HostSetCanBlock(r, false)
	for _, tc := range []struct{ source, want string }{
		{`var a = new Int32Array(new SharedArrayBuffer(4));
			try { Atomics.wait(a, 0, 0, 0) } catch (e) { e.constructor.name + ': ' + e.message }`,
			"TypeError: Atomics.wait cannot be called in this context"},
		{`try { Atomics.wait(a, 0, 1, 0) } catch (e) { e.constructor.name }`, "TypeError"},
		{`try { Atomics.wait(new BigInt64Array(new SharedArrayBuffer(8)), 0, 0n, 0) }
			catch (e) { e.constructor.name }`, "TypeError"},
		{`var order = [];
			try { Atomics.wait(a,
				{valueOf() { order.push('index'); return 0; }},
				{valueOf() { order.push('value'); return 0; }},
				{valueOf() { order.push('timeout'); return 0; }}) }
			catch (e) { order.push(e.constructor.name) }
			order.join()`, "index,value,timeout,TypeError"},
		{`try { Atomics.wait(a, 1, 0, 0) } catch (e) { e.constructor.name }`, "RangeError"},
		{`try { Atomics.wait(a, 0, 0, {valueOf() { throw new RangeError('timeout'); }}) }
			catch (e) { e.constructor.name + ': ' + e.message }`, "RangeError: timeout"},
		{`var async = Atomics.waitAsync(a, 0, 0, 0); [async.async, async.value].join()`, "false,timed-out"},
	} {
		if got := hostEval(t, rt, tc.source); got != tc.want {
			t.Errorf("%s = %s, want %s", tc.source, got, tc.want)
		}
	}
	other, _ := hostRuntime(t)
	if got := hostEval(t, other, `Atomics.wait(new Int32Array(new SharedArrayBuffer(4)), 0, 0, 0)`); got != "timed-out" {
		t.Errorf("other runtime's wait = %s", got)
	}
	vm.HostSetCanBlock(r, true)
	if got := hostEval(t, rt, `Atomics.wait(a, 0, 0, 0)`); got != "timed-out" {
		t.Errorf("enabled wait = %s", got)
	}
}

func TestHostErrorClass(t *testing.T) {
	rt, r := hostRuntime(t)
	ctor, proto := vm.HostErrorClass(r, "OddError")
	setGlobal(r, "OddError", vm.Obj(ctor))
	got := hostEval(t, rt, `
		const e = new OddError("hi", {cause: 7});
		const f = OddError("called");
		class Sub extends OddError {}
		const s = new Sub("sub");
		[Object.getPrototypeOf(OddError) === Error, OddError.length, OddError.name,
		 Object.getPrototypeOf(OddError.prototype) === Error.prototype,
		 OddError.prototype.name, JSON.stringify(OddError.prototype.message),
		 Object.prototype.toString.call(e), String(e), e.cause, e instanceof OddError,
		 f.message, f instanceof OddError, s instanceof Sub, String(s),
		 Object.getOwnPropertyDescriptor(OddError, "prototype").writable,
		 typeof e.stack].join()`)
	want := `true,1,OddError,true,OddError,"",[object Error],OddError: hi,7,true,called,true,true,OddError: sub,false,string`
	if got != want {
		t.Fatalf("got  %s\nwant %s", got, want)
	}
	e := vm.HostNewError(r, proto, "made in Go")
	setGlobal(r, "made", vm.Obj(e))
	if got := hostEval(t, rt, `[made instanceof OddError, made.message, String(made)].join()`); got != "true,made in Go,OddError: made in Go" {
		t.Fatalf("HostNewError: %s", got)
	}
}

func TestHostSlot(t *testing.T) {
	rt, r := hostRuntime(t)
	o := r.NewPlainObject()
	type data struct{ n int }
	vm.HostSetSlot(r, o, &data{n: 3})
	setGlobal(r, "o", vm.Obj(o))
	if d, ok := vm.HostSlot(r, vm.Obj(o)).(*data); !ok || d.n != 3 {
		t.Fatalf("HostSlot = %v", vm.HostSlot(r, vm.Obj(o)))
	}
	if vm.HostSlot(r, vm.Obj(r.NewPlainObject())) != nil || vm.HostSlot(r, vm.Float(1)) != nil {
		t.Fatal("HostSlot of an object without a slot is not nil")
	}
	// The slot is invisible to script, and survives freezing.
	got := hostEval(t, rt, `Object.freeze(o); [Reflect.ownKeys(o).length, Object.getOwnPropertySymbols(o).length, JSON.stringify(o)].join()`)
	if got != "0,0,{}" {
		t.Fatalf("the slot shows: %s", got)
	}
	if _, ok := vm.HostSlot(r, vm.Obj(o)).(*data); !ok {
		t.Fatal("freezing lost the slot")
	}
}

func TestHostDefineOwnAndAccessor(t *testing.T) {
	rt, r := hostRuntime(t)
	o := r.NewPlainObject()
	vm.HostDefineOwn(r, o, r.Intern("ro"), vm.Float(1), false, true, false)
	vm.HostDefineOwn(r, o, vm.HostToStringTag(r), vm.Str(r.NewString("Tagged")), false, false, true)
	g := r.NewFunc("get x", 0, func(rt *vm.Runtime, this vm.Value, args []vm.Value) (vm.Value, error) {
		return vm.Float(42), nil
	})
	vm.HostDefineAccessor(r, o, r.Intern("x"), g, 0, true, true)
	setGlobal(r, "o", vm.Obj(o))
	got := hostEval(t, rt, `
		const d = Object.getOwnPropertyDescriptor(o, "ro");
		const a = Object.getOwnPropertyDescriptor(o, "x");
		[d.writable, d.enumerable, d.configurable, o.x, a.enumerable, a.configurable, a.set,
		 Object.prototype.toString.call(o), Object.keys(o).join("+")].join()`)
	if got != "false,true,false,42,true,true,,[object Tagged],ro+x" {
		t.Fatalf("got %s", got)
	}
}

func TestHostPreventExtensionsAndPrototype(t *testing.T) {
	rt, r := hostRuntime(t)
	o := vm.HostObject(r, 0, nil)
	vm.HostPreventExtensions(r, o)
	p := r.NewPlainObject()
	q := r.NewPlainObject()
	vm.HostSetPrototype(r, q, p)
	setGlobal(r, "o", vm.Obj(o))
	setGlobal(r, "p", vm.Obj(p))
	setGlobal(r, "q", vm.Obj(q))
	got := hostEval(t, rt, `[Object.isExtensible(o), Object.getPrototypeOf(o), Object.getPrototypeOf(q) === p].join()`)
	if got != "false,,true" {
		t.Fatalf("got %s", got)
	}
}

func TestHostHasProperty(t *testing.T) {
	rt, r := hostRuntime(t)
	v, err := rt.Eval(`new Proxy({}, {has(t, k) { if (k === "boom") throw new RangeError("no"); return k === "yes" }})`)
	if err != nil {
		t.Fatal(err)
	}
	p := hostaccess.Unwrap(v).Object()
	if ok, err := vm.HostHasProperty(r, p, r.Intern("yes")); !ok || err != nil {
		t.Fatalf("yes: %v %v", ok, err)
	}
	if ok, err := vm.HostHasProperty(r, p, r.Intern("no")); ok || err != nil {
		t.Fatalf("no: %v %v", ok, err)
	}
	if _, err := vm.HostHasProperty(r, p, r.Intern("boom")); err == nil || !strings.Contains(err.Error(), "RangeError") {
		t.Fatalf("boom: %v", err)
	}
	runtime.KeepAlive(v)
}

func TestHostBufferSource(t *testing.T) {
	rt, r := hostRuntime(t)
	for _, c := range []struct {
		src  string
		want string
		ok   bool
	}{
		{`new Uint8Array([1, 2, 3]).buffer`, "\x01\x02\x03", true},
		{`new Uint8Array([1, 2, 3, 4]).subarray(1, 3)`, "\x02\x03", true},
		{`new Uint16Array(new SharedArrayBuffer(2))`, "\x00\x00", true},
		{`(() => { const b = new ArrayBuffer(2); b.transfer(); return b })()`, "", true},
		{`new SharedArrayBuffer(2)`, "", false},
		{`new DataView(new ArrayBuffer(2))`, "", false},
		{`[1, 2]`, "", false},
	} {
		v, err := rt.Eval(c.src)
		if err != nil {
			t.Fatal(err)
		}
		b, ok := vm.HostBufferSource(r, hostaccess.Unwrap(v))
		if ok != c.ok || string(b) != c.want {
			t.Errorf("%s: %q %v, want %q %v", c.src, b, ok, c.want, c.ok)
		}
	}
	_ = r
}

func TestHostCaptureStack(t *testing.T) {
	rt, r := hostRuntime(t)
	setGlobal(r, "capture", r.NewFunction("capture", 0, func(rt *vm.Runtime, this vm.Value, args []vm.Value) (vm.Value, error) {
		o := rt.NewPlainObject()
		vm.HostCaptureStack(rt, o)
		return vm.Obj(o), nil
	}))
	got := hostEval(t, rt, `function where() { return capture() } typeof where().stack + " " + where().stack.includes("where")`)
	if got != "string true" {
		t.Fatalf("got %s", got)
	}
}

func TestHostCheckInterrupt(t *testing.T) {
	_, r := hostRuntime(t)
	if err := vm.HostCheckInterrupt(r); err != nil {
		t.Fatalf("an idle runtime is interrupted: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	r.SetContext(ctx)
	cancel()
	if err := vm.HostCheckInterrupt(r); !errors.Is(err, context.Canceled) {
		t.Fatalf("a cancelled runtime: %v", err)
	}
}

func TestHostStringsAndBigInts(t *testing.T) {
	rt, r := hostRuntime(t)
	s := vm.HostStringFromUnits(r, []uint16{'a', 0xD83D, 0xDE00, 0xD800})
	if r.StrLen(s) != 4 || r.StrCharCodeAt(s, 3) != 0xD800 || r.StrCodePointAt(s, 1) != 0x1F600 {
		t.Fatalf("HostStringFromUnits: %d units", r.StrLen(s))
	}
	for _, c := range []struct {
		v    vm.Value
		n    uint64
		fits bool
	}{
		{vm.HostBigInt64(r, 0), 0, true},
		{vm.HostBigInt64(r, -1), 1<<64 - 1, false},
		{vm.HostBigInt64(r, 1<<62), 1 << 62, true},
		{vm.True, 1, true},
	} {
		n, fits, err := vm.HostToBigUint64(r, c.v)
		if err != nil || n != c.n || fits != c.fits {
			t.Errorf("HostToBigUint64(%v) = %d %v %v, want %d %v", c.v, n, fits, err, c.n, c.fits)
		}
	}
	for _, c := range []struct {
		src  string
		n    uint64
		fits bool
	}{
		{"18446744073709551615n", 1<<64 - 1, true},
		{"18446744073709551616n", 0, false},
		{"-(2n ** 64n) + 5n", 5, false},
	} {
		v, err := rt.Eval(c.src)
		if err != nil {
			t.Fatal(err)
		}
		n, fits, err := vm.HostToBigUint64(r, hostaccess.Unwrap(v))
		if err != nil || n != c.n || fits != c.fits {
			t.Errorf("HostToBigUint64(%s) = %d %v %v, want %d %v", c.src, n, fits, err, c.n, c.fits)
		}
	}
	if _, _, err := vm.HostToBigUint64(r, vm.Float(1)); err == nil {
		t.Error("HostToBigUint64 converted a Number")
	}
}

func TestHostConstructorAndObject(t *testing.T) {
	rt, r := hostRuntime(t)
	type widget struct{ size int }
	proto := r.NewPlainObject()
	ctor := vm.HostConstructor(r, "Widget", 1, proto, func(rt *vm.Runtime, this vm.Value, args []vm.Value) (vm.Value, error) {
		if !rt.Constructing() {
			return vm.Undefined, rt.ThrowTypeError("Widget must be invoked with 'new'")
		}
		p, err := vm.HostProtoFromNewTarget(rt, proto)
		if err != nil {
			return vm.Undefined, err
		}
		return vm.Obj(vm.HostObject(rt, p, &widget{size: 5})), nil
	})
	setGlobal(r, "Widget", vm.Obj(ctor))
	got := hostEval(t, rt, `
		class Big extends Widget {}
		const w = new Widget(), b = new Big();
		let called;
		try { Widget() } catch (e) { called = e.constructor.name }
		[Widget.name, Widget.length, Object.getPrototypeOf(w) === Widget.prototype,
		 Object.getPrototypeOf(b) === Big.prototype, b instanceof Widget, Object.isExtensible(w),
		 Widget.prototype.constructor === Widget, called].join()`)
	if got != "Widget,1,true,true,true,true,true,TypeError" {
		t.Fatalf("got %s", got)
	}
	v, _ := rt.Eval(`w`)
	if d, ok := vm.HostData(r, hostaccess.Unwrap(v)).(*widget); !ok || d.size != 5 {
		t.Fatalf("HostData = %v", vm.HostData(r, hostaccess.Unwrap(v)))
	}
	if vm.HostData(r, vm.Float(1)) != nil {
		t.Fatal("HostData of a number is not nil")
	}
}

func TestHostBigInt64(t *testing.T) {
	rt, r := hostRuntime(t)
	setGlobal(r, "big", vm.HostBigInt64(r, -5))
	if got := hostEval(t, rt, `typeof big + " " + big`); got != "bigint -5" {
		t.Fatalf("got %s", got)
	}
	v, _ := rt.Eval(`2n ** 64n + 3n`)
	if n, err := vm.HostToBigInt64(r, hostaccess.Unwrap(v)); err != nil || n != 3 {
		t.Fatalf("HostToBigInt64 = %d %v", n, err)
	}
	if _, err := vm.HostToBigInt64(r, vm.Float(1)); err == nil {
		t.Fatal("HostToBigInt64 converted a Number")
	}
}

func TestHostArrayBuffers(t *testing.T) {
	rt, r := hostRuntime(t)
	mem := make([]byte, 8, 16)
	mem[0] = 7
	resized := -1
	var buf vm.Value
	buf = vm.HostArrayBuffer(r, mem, nil, true, 16, func(n int) error {
		resized = n
		vm.HostSetArrayBufferBytes(r, buf, mem[:n])
		return nil
	})
	fixed := vm.HostArrayBuffer(r, mem[:4], nil, false, 0, nil)
	setGlobal(r, "buf", buf)
	setGlobal(r, "fixed", fixed)
	got := hostEval(t, rt, `
		const out = [buf.byteLength, buf.resizable, buf.maxByteLength, new Uint8Array(buf)[0]];
		try { buf.transfer() } catch (e) { out.push(e.message) }
		buf.resize(12);
		out.push(buf.byteLength, fixed.resizable, fixed.byteLength);
		globalThis.view = new Uint8Array(fixed);
		out.join()`)
	if got != "8,true,16,7,ArrayBuffer is not detachable and could not be cloned.,12,false,4" || resized != 12 {
		t.Fatalf("got %s (resized %d)", got, resized)
	}
	vm.HostDetachArrayBuffer(r, fixed)
	if got := hostEval(t, rt, `[fixed.detached, fixed.byteLength, view.length].join()`); got != "true,0,0" {
		t.Fatalf("after detaching: %s", got)
	}
	shared := make([]byte, 16)
	sab := r.NewSharedArrayBuffer(vm.HostSharedMemory(shared[:8:8], 8, nil, -1, nil))
	setGlobal(r, "sab", sab)
	if got := hostEval(t, rt, `new Int32Array(sab)[0] = 9; [sab.byteLength, sab.growable, Object.prototype.toString.call(sab)].join()`); got != "8,false,[object SharedArrayBuffer]" || shared[0] != 9 {
		t.Fatalf("shared: %s (%d)", got, shared[0])
	}
	// A growable one grows as the host says, through its grow or otherwise.
	var sm *vm.SharedMemory
	sm = vm.HostSharedMemory(shared, 8, nil, 16, func(r *vm.Runtime, n int) error {
		if n != 12 {
			return r.ThrowRangeError("not %d", n)
		}
		vm.HostSharedMemoryGrown(sm, n)
		return nil
	})
	setGlobal(r, "gsab", r.NewSharedArrayBuffer(sm))
	got = hostEval(t, rt, `
		globalThis.track = new Uint8Array(gsab);
		const gout = [gsab.growable, gsab.maxByteLength, gsab.byteLength, track.length];
		try { gsab.grow(10) } catch (e) { gout.push(e.message) }
		gsab.grow(12);
		gout.push(gsab.byteLength, track.length);
		gout.join()`)
	if got != "true,16,8,8,not 10,12,12" {
		t.Fatalf("growable: %s", got)
	}
	vm.HostSharedMemoryGrown(sm, 16)
	vm.HostSharedMemoryGrown(sm, 14)
	if got := hostEval(t, rt, `[gsab.byteLength, track.length].join()`); got != "16,16" {
		t.Fatalf("grown by the host: %s", got)
	}
}

func TestHostDefineLazyGlobal(t *testing.T) {
	rt, r := hostRuntime(t)
	built := 0
	vm.HostDefineLazyGlobal(r, "Lazy", func(r *vm.Runtime) vm.Object {
		built++
		o := r.NewPlainObject()
		vm.HostDefineOwn(r, o, r.Intern("n"), vm.Float(1), true, true, true)
		return o
	})
	if built != 0 {
		t.Fatal("the global was built before it was read")
	}
	// Its descriptor is the data property's, which builds it.
	if got := hostEval(t, rt, `const d = Object.getOwnPropertyDescriptor(globalThis, "Lazy"); [d.value.n, d.writable, d.enumerable, d.configurable, "get" in d].join()`); got != "1,true,false,true,false" || built != 1 {
		t.Fatalf("descriptor: %s, built %d times", got, built)
	}
	if got := hostEval(t, rt, `[Lazy.n, Lazy === Lazy, Object.getOwnPropertyDescriptor(globalThis, "Lazy").writable].join()`); got != "1,true,true" {
		t.Fatalf("got %s", got)
	}
	if built != 1 {
		t.Fatalf("built %d times", built)
	}
}

// TestHostStackOverflow checks that the RangeError the runtime throws when
// the stack is exhausted carries the HostStackOverflow mark, and that a
// RangeError script makes with the same message does not.
func TestHostStackOverflow(t *testing.T) {
	rt, r := hostRuntime(t)
	for _, tc := range []struct {
		src  string
		want bool
	}{
		{`(() => { const d = () => d(); try { d(); } catch (e) { return e; } })()`, true},
		{`(() => { const d = () => [d()]; try { JSON.stringify(d()); } catch (e) { return e; } })()`, true},
		{`new RangeError("maximum call stack size exceeded")`, false},
		{`new RangeError("Maximum call stack size exceeded")`, false},
	} {
		v, err := rt.Eval(tc.src)
		if err != nil {
			t.Fatalf("%s: %v", tc.src, err)
		}
		e := hostaccess.Unwrap(v)
		_, got := vm.HostSlot(r, e).(vm.HostStackOverflow)
		if got != tc.want {
			t.Errorf("%s: marked %v, want %v", tc.src, got, tc.want)
		}
	}
}

// TestHostKeysAreHidden checks that nothing that lists an object's
// properties shows the key a host's data is under, nor the one the global
// object keeps the host's module compiler under: each object lists what one
// of its kind without the data does, to script, to structured clone and to
// a debugger. And a property of a script's own that is spelled as the key's
// name is prints is another property.
func TestHostKeysAreHidden(t *testing.T) {
	t.Parallel()
	const list = `(o => {
		const show = k => typeof k === "symbol" ? k.toString() : k;
		const seen = [];
		for (const k in o) seen.push(k);
		return JSON.stringify([
			Reflect.ownKeys(o).map(show), Object.getOwnPropertyNames(o), Object.getOwnPropertySymbols(o).map(show),
			Object.keys(o), Object.entries(o).length, Object.values(o).length, seen,
			Reflect.ownKeys(Object.getOwnPropertyDescriptors(o)).map(show),
			Reflect.ownKeys(Object.assign({}, o)).map(show), Reflect.ownKeys({...o}).map(show),
			Reflect.ownKeys((({...rest}) => rest)(o)).map(show), Reflect.ownKeys(new Proxy(o, {})).map(show),
			o === globalThis ? "" : JSON.stringify(o) ?? "none",
			["[[HostSlot]]", "[[HostModuleCompiler]]"].map(k => [k in o, Object.hasOwn(o, k), typeof o[k]]),
		]);
	})`
	const own = `(o => {
		const out = [];
		for (const k of ["[[HostSlot]]", "[[HostModuleCompiler]]"]) {
			o[k] = 1;
			out.push(o[k], Object.keys(o).includes(k), delete o[k], k in o);
		}
		return out.join();
	})`
	rt, r := hostRuntime(t)
	call := func(f string, o vm.Value) string {
		t.Helper()
		setGlobal(r, "subject", o)
		return hostEval(t, rt, f+"(subject)")
	}
	debug := func(o vm.Value) string {
		props, internal := r.DebugProperties(o.Object())
		var b strings.Builder
		for _, p := range props {
			fmt.Fprintf(&b, "%s ", p.Name)
		}
		for _, p := range internal {
			fmt.Fprintf(&b, "%s ", p.Name)
		}
		return b.String()
	}
	const want = "1,true,true,false,1,true,true,false"
	for _, src := range []string{
		`({})`, `({b: 1, a: 2, [Symbol("s")]: 3})`, `[1, 2, 3]`, `new Error("x")`, `new Date(5)`,
		`(function f(a) {})`, `(class C { static x = 1 })`, `new Uint8Array(2)`, `Object("ab")`, `new Map([[1, 2]])`,
	} {
		bare, err := rt.Eval(src)
		if err != nil {
			t.Fatal(err)
		}
		held, err := rt.Eval(src)
		if err != nil {
			t.Fatal(err)
		}
		b, h := hostaccess.Unwrap(bare), hostaccess.Unwrap(held)
		vm.HostSetSlot(r, h.Object(), 7)
		if got, want := call(list, h), call(list, b); got != want {
			t.Errorf("%s with a slot lists\n%s\nwant\n%s", src, got, want)
		}
		if got, want := debug(h), debug(b); got != want {
			t.Errorf("%s with a slot shows a debugger %q, want %q", src, got, want)
		}
		if s, err := r.Serialize(h, nil, nil); err == nil {
			c, err := r.Deserialize(s, nil)
			if err != nil {
				t.Fatal(err)
			}
			root := r.NewHostRoot(c)
			if got, want := call(list, c), call(list, b); !strings.Contains(src, "Symbol") && !strings.Contains(src, "Error") && got != want {
				t.Errorf("%s cloned lists\n%s\nwant\n%s", src, got, want)
			}
			if vm.HostSlot(r, c) != nil {
				t.Errorf("%s cloned has the slot", src)
			}
			runtime.KeepAlive(root)
		}
		if got := call(own, h); got != want {
			t.Errorf("%s: a script's own properties of the names: %s, want %s", src, got, want)
		}
		if vm.HostSlot(r, h) != 7 {
			t.Errorf("%s: the slot holds %v", src, vm.HostSlot(r, h))
		}
		runtime.KeepAlive(bare)
		runtime.KeepAlive(held)
	}
	global := vm.Obj(r.Global())
	setGlobal(r, "subject", global)
	script, debugger := call(list, global), debug(global)
	asked := 0
	vm.HostSetModuleCompiler(r, func(name, source string) (*vm.Module, bool, error) {
		asked++
		return nil, false, nil
	})
	vm.HostSetSlot(r, r.Global(), 7)
	if got := call(list, global); got != script {
		t.Errorf("the global object lists\n%s\nwant\n%s", got, script)
	}
	if got := debug(global); got != debugger {
		t.Errorf("the global object shows a debugger %q, want %q", got, debugger)
	}
	if got := call(own, global); got != want {
		t.Errorf("a script's own globals of the names: %s, want %s", got, want)
	}
	rt.SetModuleLoader(func(specifier, _ string) (string, string, error) { return `export default 1`, specifier, nil })
	if _, err := rt.EvalModule("main", `import "x"`); err != nil || asked == 0 {
		t.Errorf("the module compiler was asked %d times, %v", asked, err)
	}
}

// TestHostKeysInManyRuntimes checks that a host's data is under a key of
// its own in every runtime, whatever names each has met before and however
// many attach their first at once: the names of a runtime's script keep
// their values, and the data is found. Under the race detector it fails if
// runtimes share a key one of them writes, where no test run before it in
// the process has a runtime attach data.
func TestHostKeysInManyRuntimes(t *testing.T) {
	t.Parallel()
	const runtimes = 8
	var wg, ready sync.WaitGroup
	ready.Add(runtimes)
	for k := range runtimes {
		wg.Go(func() {
			rt := quickjs.New()
			defer rt.Close()
			r := hostaccess.VM(rt)
			r.BeginUse() // as in hostRuntime
			defer r.EndUse()
			_, err := rt.Eval(fmt.Sprintf(`for (let i = 0; i < %d; i++) globalThis["own" + i] = i`, 5*k))
			oVal := rt.NewObject()
			o := hostaccess.Unwrap(oVal).Object()
			ready.Done()
			ready.Wait()
			vm.HostSetSlot(r, o, k)
			asked := 0
			vm.HostSetModuleCompiler(r, func(name, source string) (*vm.Module, bool, error) {
				asked++
				return nil, false, nil
			})
			vm.HostSetSlot(r, r.Global(), -k)
			if err != nil {
				t.Error(err)
				return
			}
			v, err := rt.Eval(`Object.entries(globalThis).filter(([k, v]) => k === "own" + v).length`)
			if err != nil || v.String() != fmt.Sprint(5*k) {
				t.Errorf("runtime %d: %v of its script's %d globals are left, %v", k, v, 5*k, err)
			}
			if a, b := vm.HostSlot(r, vm.Obj(o)), vm.HostSlot(r, vm.Obj(r.Global())); a != k || b != -k {
				t.Errorf("runtime %d finds the data %v and %v", k, a, b)
			}
			runtime.KeepAlive(oVal)
			rt.SetModuleLoader(func(specifier, _ string) (string, string, error) { return `export default 1`, specifier, nil })
			if _, err := rt.EvalModule("main", `import "x"`); err != nil || asked == 0 {
				t.Errorf("runtime %d: the module compiler was asked %d times, %v", k, asked, err)
			}
		})
	}
	wg.Wait()
}
