package vm

import (
	"fmt"
	"testing"
	"unsafe"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
	"github.com/go-quickjs/go-quickjs/internal/heap"
)

// checkPayloadCharges fails t where an object is charged for other than what
// its payload holds, and returns what all are charged for.
func checkPayloadCharges(t *testing.T, r *Runtime, at string) uint64 {
	t.Helper()
	var sum uint64
	r.heap.EachExtern(func(owner heap.Ref, d any, bytes uint64) {
		if want := payloadSize(d); bytes != want {
			t.Errorf("%s: object %#x is charged %d bytes for a %T of %d", at, owner, bytes, d, want)
		}
		sum += bytes
	})
	if got := r.heap.MemoryStats().GoExternalBytes; got != sum {
		t.Errorf("%s: %d bytes are charged in all, the payloads' come to %d", at, got, sum)
	}
	return sum
}

// TestPayloadCharged has every object charged for its payload as the payload
// is made, grows, shrinks, moves to another object and goes.
func TestPayloadCharged(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name, src string
		grows     uint64 // the least the step adds
	}{
		{"buffer", `keep = new ArrayBuffer(100000)`, 100000},
		{"resized", `keep = new ArrayBuffer(10, {maxByteLength: 200000}); keep.resize(200000)`, 200000},
		{"shrunk", `keep = new ArrayBuffer(200000, {maxByteLength: 200000}); keep.resize(10)`, 0},
		{"transferred", `var from = new ArrayBuffer(100000); keep = from.transfer(50000)`, 50000},
		{"shared", `keep = new SharedArrayBuffer(10, {maxByteLength: 100000}); keep.grow(100000)`, 100000},
		{"view", `keep = new Float64Array(10000)`, 80000},
		{"map", `keep = new Map(); for (let i = 0; i < 5000; i++) keep.set(i, i)`, 5000 * 8},
		{"map cleared", `keep = new Map(); for (let i = 0; i < 5000; i++) keep.set(i, i); keep.clear()`, 0},
		{"map emptied", `keep = new Map(); for (let i = 0; i < 5000; i++) keep.set("k" + i, i); for (let i = 0; i < 5000; i++) keep.delete("k" + i)`, 0},
		{"set", `keep = new Set(Array.from({length: 5000}, (_, i) => i))`, 5000 * 8},
		{"weak map", `keep = [new WeakMap()]; for (let i = 0; i < 500; i++) { let o = {}; keep.push(o); keep[0].set(o, i) }`, 0},
		{"record", `keep = {}; for (let i = 0; i < 5000; i++) keep[i * 2] = i`, 5000 * 8},
		{"sparse record", `keep = {}; for (let i = 0; i < 5000; i++) keep[i * 5000] = i`, 5000 * 16},
		// The template's, which they share, and the data of each of its own.
		{"closures", `keep = []; for (let i = 0; i < 1000; i++) keep.push(() => i)`, 100},
		// A closure's own data is ten words or more, and 20 bytes.
		{"closures with a prototype", `keep = []; for (let i = 0; i < 1000; i++) { keep.push(function () { return i }); keep[i].prototype }`, 1000 * (20 + 10*uint64(unsafe.Sizeof(uintptr(0))))},
		{"others", `keep = [new Date(), /a/g, Promise.resolve(1), new Proxy({}, {}), (function () {}).bind(1), (function* () {})(), [][Symbol.iterator]()]`, 0},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			r := newTestRuntime(t, Config{})
			stressRun(t, r, `var keep`)
			before := checkPayloadCharges(t, r, "before")
			stressRun(t, r, c.src)
			after := checkPayloadCharges(t, r, "made")
			if after < before+c.grows {
				t.Errorf("the objects are charged %d bytes, want %d or more", after-before, c.grows)
			}
			r.heap.CollectMinor()
			checkPayloadCharges(t, r, "after a minor collection")
			stressRun(t, r, `keep = from = undefined`)
			r.heap.CollectMajor()
			r.heap.CollectMajor()
			if left := checkPayloadCharges(t, r, "dropped"); left > before+20000 {
				t.Errorf("%d bytes are charged after the objects died, %d before they were made", left, before)
			}
		})
	}
}

// TestPayloadsBringCollections has a loop's dead payloads collected as they
// come to the nursery's size, not once the engine's heap holds that much of
// the small objects they hang on.
func TestPayloadsBringCollections(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name, body string
		n          int
		live       uint64 // the most that may be charged at a time
	}{
		{"buffers", `new Uint8Array(100000)`, 5000, 48 << 20},
		{"closures", `(() => i)`, 300000, 48 << 20},
		{"maps", `new Map([[1, i], [2, i], [3, i]])`, 50000, 48 << 20},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			r := newTestRuntime(t, Config{})
			var peak uint64
			look := r.NewFunction("look", 0, func(r *Runtime, _ Value, _ []Value) (Value, error) {
				peak = max(peak, r.heap.MemoryStats().GoExternalBytes)
				return Undefined, nil
			})
			if err := r.SetProp(Obj(r.Global()), r.Intern("look"), look); err != nil {
				t.Fatal(err)
			}
			stressRun(t, r, fmt.Sprintf(`(function () { let o; for (let i = 0; i < %d; i++) { o = %s; if (i %% 100 === 0) look() } })()`, c.n, c.body))
			if peak == 0 || peak > c.live {
				countErrorf(t, "the payloads came to %d bytes, want some and at most %d", peak, c.live)
			}
		})
	}
}

// TestOldPrivateMethodsKeepYoung adds a private method to a class's list of
// them once the list is old, as a computed key's await before the method makes
// it. The list held the method without a word to the collector, and the next
// minor collection let it go.
func TestOldPrivateMethodsKeepYoung(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{})
	// Each step on a goroutine of its own, whose stack then names nothing.
	apart := func(f func()) {
		done := make(chan struct{})
		go func() { defer close(done); clearStack(); f() }()
		<-done
	}
	var missing []heap.Ref
	r.heap.OnMinorVerify = func(refs []heap.Ref) { missing = refs }
	minor := func() { r.heap.CollectMinor(); r.heap.VerifyMinor() }

	apart(func() { r.objSetOwnRaw(r.global, r.atoms.intern("list"), r.newPrivateMethods(), propDefault) })
	apart(minor)
	apart(func() {
		fn := r.newNativeFunc("m", 0, func(*Runtime, Value, []Value) (Value, error) { return Undefined, nil })
		r.addPrivateMethod(r.objGetOwn(r.global, r.atoms.intern("list")).value(), r.atoms.intern("#m"), Obj(fn), bytecode.OpAddPrivateMethod)
	})
	apart(minor)
	if len(missing) != 0 {
		t.Errorf("a minor collection freed %d objects still held", len(missing))
	}
}
