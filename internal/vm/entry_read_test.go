package vm

import (
	"errors"
	"fmt"
	"reflect"
	"runtime"
	"runtime/debug"
	"slices"
	"strings"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/amxtest"
	"github.com/go-quickjs/go-quickjs/internal/heap"
)

// readNames are what TestReadsAreGuardedOnes reads of every object.
var readNames = []string{
	"", "a", "b", "c", "d", "0", "1", "2", "7", "40", "01", "-0", "1.5", "4294967294", "4294967295", "length", "name",
	"prototype", "__proto__", "constructor", "toString", "size", "lastIndex", "#p", "\xed\xa0\x80", "\xed\xb0\x80", "é", "never seen",
}

// readKinds make pool, an array of objects of every kind that a read tells apart.
const readKinds = `
	const far = []; far[70000] = 1; far.a = 2;
	const holes = [1, , 3]; Object.setPrototypeOf(holes, { 1: 9, a: 4 });
	const deep = Object.create(Object.create(Object.create({ a: 1, length: 5 }), { b: { get() { return 2 } } }), { c: { value: 3 } });
	const records = {}; for (let i = 0; i < 60; i++) records[i] = i;
	const many = {}; for (let i = 0; i < 300; i++) many['k' + i] = i; many.a = 1; delete many.k3;
	const odd = { '\ud800': 1, '\udc00': 2, 'é': 3, '': 4, 1.5: 5, '-0': 6, '01': 7 };
	class P { #p = 1; static #p2 = 2; static a = 3; static get b() { return 4 } get d() { return this.#p } }
	var pool = [{}, { a: 1, b: 1.5, c: true, d: null, 1: 2 }, { a: 'text', b: {}, c: 1n, d: Symbol() }, { a: undefined },
		[1, 2.5, 'x', {}], far, holes, deep, records, many, odd, P, new P, new (class extends Array { a = 1 })(3),
		{ get a() { return 1 }, set b(v) {} }, new Proxy({ a: 1 }, {}), new Proxy(function () {}, {}), Object.create(new Proxy({ a: 1 }, {})),
		Object.freeze({ a: 1 }), Object.freeze([1, 2]), (function (a, b) { a = 9; return arguments })(1, 2), (function () { 'use strict'; return arguments })(1, 2),
		new String('abc'), new Number(1), new Uint8Array([1, 2]), new Float64Array(2), new BigInt64Array(1), new DataView(new ArrayBuffer(1)),
		function f(a) {}, () => 1, async function* g() {}, new Map, new Date(0), /x/g, new Error('m'), Object.create(null), globalThis, Math, Object.prototype, Array.prototype];
	pool;`

// readRandom adds to pool 40 objects that a program of seed %d makes and changes at random.
const readRandom = `
	(() => {
		let s = %d; const rnd = n => (s = (s * 1103515245 + 12345) %% 2147483648, Math.floor(s / 65536) %% n);
		const keys = ['a', 'b', 'c', 'd', '0', '1', '2', '7', '40', 'length', '', '\ud800'];
		const vals = [1, 2.5, -0, NaN, true, null, undefined, 'text', {}, 5n];
		const objs = [];
		for (let i = 0; i < 40; i++) objs.push([() => ({}), () => [], () => ({ a: 1, b: 2 }), () => [1, 2, 3], () => Object.create(objs[rnd(i || 1)] || null), () => new (class { a = 1; c = 2 })][rnd(6)]());
		for (let i = 0; i < 400; i++) {
			const o = objs[rnd(40)], k = keys[rnd(keys.length)], v = vals[rnd(vals.length)];
			try {
				switch (rnd(9)) {
				case 0: delete o[k]; break;
				case 1: Object.defineProperty(o, k, { value: v, writable: rnd(2) > 0, enumerable: rnd(2) > 0, configurable: true }); break;
				case 2: Object.defineProperty(o, k, { get() { return v }, set(x) { this.set = x }, configurable: true }); break;
				case 3: Object.setPrototypeOf(o, objs[rnd(40)]); break;
				case 4: if (rnd(20) === 0) Object.preventExtensions(o); break;
				default: o[k] = v;
				}
			} catch {}
		}
		pool.push(...objs);
	})();
	pool;`

// plainRead is ReadProp, but for a getter, which is left alone, and reports whether the read
// was made.
func plainRead(r *Runtime, v Value, of *heap.RootCell, name string) (Value, *heap.RootCell, bool) {
	got, root, how := r.ReadProp(v, of, name)
	if how == ReadGetter {
		r.LeaveFound()
	}
	return got, root, how == ReadMade
}

// plainReadAt is plainRead of an index.
func plainReadAt(r *Runtime, v Value, of *heap.RootCell, i uint32) (Value, *heap.RootCell, bool) {
	got, root, how := r.ReadIndex(v, of, i)
	if how == ReadGetter {
		r.LeaveFound()
	}
	return got, root, how == ReadMade
}

func entryPool(t *testing.T, r *Runtime, seed int) []Value {
	t.Helper()
	pool, err := entryRun(t, r, readKinds+fmt.Sprintf(readRandom, seed))
	if err != nil {
		t.Fatal(err)
	}
	return append([]Value{}, r.objElems(pool.Object())...)
}

// readRuntime is a runtime that collects for its own reasons alone, not for a check's.
func readRuntime(t *testing.T) *Runtime {
	return newTestRuntime(t, Config{test: &testConfig{heapChecks: &heap.Checks{}, heapSteps: &heap.StepMode{}}})
}

// TestReadsAreGuardedOnes: a read that takes no entry finds what GetProp does, of
// objects of every kind and of some that programs made at random, and none that it is
// not to take: a getter does not run, nor a proxy's trap, and a function's own prototype
// is not made.
func TestReadsAreGuardedOnes(t *testing.T) {
	t.Parallel()
	for seed := range 12 {
		t.Run(fmt.Sprint(seed), func(t *testing.T) {
			t.Parallel()
			r := readRuntime(t)
			pool := entryPool(t, r, seed)
			took, found := 0, 0
			// handedOn looks at what a read gave: where that is a getter it is the one GetProp
			// would call, and the runtime is let go of.
			handedOn := func(v, got Value, how Read, key Atom) {
				if how != ReadGetter {
					return
				}
				found++
				r.LeaveFound()
				if want, how := r.plainProp(v.Object(), key); how != propGetter || got != want {
					t.Errorf("a read hands on %x, GetProp finds %x (%d)", uint64(got), uint64(want), how)
				}
			}
			for at, v := range pool {
				for _, name := range readNames {
					had := r.heap.TotalAllocatedBytes()
					got, root, how := r.ReadProp(v, nil, name)
					handedOn(v, got, how, r.Intern(name))
					ok := how == ReadMade
					if n := r.heap.TotalAllocatedBytes() - had; n != 0 || r.entryDepth != 0 {
						t.Fatalf("object %d: the read of %q made %d bytes, %d entries deep", at, name, n, r.entryDepth)
					}
					if (root != nil) != (ok && got.NeedsHostRoot()) {
						t.Errorf("object %d: ReadProp(%q) is %x, with a root %t", at, name, uint64(got), root != nil)
					}
					want, err := r.GetProp(v, r.Intern(name))
					if ok && (err != nil || !got.sameBits(want)) {
						t.Errorf("object %d: ReadProp(%q) is %x, GetProp %x, %v", at, name, uint64(got), uint64(want), err)
					}
					if ok {
						took++
					}
					if i, isIndex := arrayIndexOf(name); isIndex && i < atomIndexTag {
						if got, _, how := r.ReadIndex(v, nil, i); how != ReadMade {
							handedOn(v, got, how, indexAtomOf(i))
						} else if !got.sameBits(want) {
							t.Errorf("object %d: ReadIndex(%d) is %x, GetProp %x", at, i, uint64(got), uint64(want))
						}
					}
				}
			}
			if all := len(pool) * len(readNames); took < all/3 {
				t.Errorf("%d reads of %d took no entry, want a third at least", took, all)
			}
			if found == 0 {
				t.Error("no read hands on a getter")
			}
		})
	}
}

// TestReadsOfTypedElements: an index of a typed array of numbers is read without an
// entry, and is what a script reads, of each kind of element at the ends of its range and
// where the array is a prototype. What takes more is left to an entry: an element that is
// made as it is read, one of a view that has its buffer's length, one past the end, and
// one of a buffer that was detached or has shrunk. An index past the end asks no
// prototype.
func TestReadsOfTypedElements(t *testing.T) {
	t.Parallel()
	r := readRuntime(t)
	const bits = `new Uint8Array([0, 0, 0, 0, 0, 0, 0xf0, 0x7f, 255, 255, 255, 255, 255, 255, 255, 255, 1, 0, 0, 0, 0, 0, 0, 0x80, 127, 128, 0, 0xc0, 0x7f, 0xff, 0x7f, 0x80]).buffer`
	shrink := func(size string) string {
		return `(() => { const b = new ArrayBuffer(64, { maxByteLength: 64 }), a = new Uint8Array(b, 8, 32).fill(1); a[0]; b.resize(` + size + `); return a })()`
	}
	for _, c := range []struct {
		src  string
		took int
	}{
		{"new Int8Array(" + bits + ")", 32},
		{"new Uint8Array(" + bits + ")", 32},
		{"new Uint8ClampedArray(" + bits + ")", 32},
		{"new Int16Array(" + bits + ")", 16},
		{"new Uint16Array(" + bits + ", 2)", 15},
		{"new Int32Array(" + bits + ")", 8},
		{"new Uint32Array(" + bits + ", 4, 6)", 6},
		{"new Float32Array(" + bits + ")", 8},
		{"new Float64Array(" + bits + ", 8)", 3},
		{"new Uint8Array(new SharedArrayBuffer(4))", 4},
		{"Object.setPrototypeOf({ a: 1 }, new Uint8Array([7, 8, 9, 10]))", 4},
		{"Object.setPrototypeOf([1, , 3], new Uint8Array([7, 8, 9, 10]))", 4},
		{"Object.assign(new (class extends Uint8Array {})(4), { x: 1 })", 4},
		{"(() => { class A extends Uint8Array {} A.prototype[2] = A.prototype[5] = 99; return new A(4) })()", 4},
		{shrink("48"), 32},
		{shrink("40"), 32},
		{shrink("39"), 0},
		{"new Uint8Array(0)", 0},
		{"new Float16Array(" + bits + ")", 0},
		{"new BigInt64Array(" + bits + ")", 0},
		{"new BigUint64Array(" + bits + ")", 0},
		{"new Uint8Array(new ArrayBuffer(4, { maxByteLength: 8 }))", 0},
		{"(() => { const b = new ArrayBuffer(8, { maxByteLength: 8 }), a = new Uint8Array(b).fill(1); a[0]; b.resize(3); return a })()", 0},
		{"(() => { const b = new ArrayBuffer(8, { maxByteLength: 8 }), a = new Uint8Array(b, 4).fill(1); a[0]; b.resize(3); return a })()", 0},
		{"(() => { const a = new Uint8Array(4); a[0]; a.buffer.transfer(); return a })()", 0},
	} {
		both, err := entryRun(t, r, "{ const o = "+c.src+"; [o, Array.from({ length: 70 }, (_, i) => o[i])] }")
		if err != nil {
			t.Fatal(c.src, err)
		}
		pair := r.objElems(both.Object())
		v, script := pair[0], r.objElems(pair[1].Object())
		took := 0
		for i, want := range script {
			got, root, ok := plainReadAt(r, v, nil, uint32(i))
			if ok && (root != nil || !got.sameBits(want)) {
				t.Errorf("%s: ReadIndex(%d) is %x, with a root %t, the script's %x", c.src, i, uint64(got), root != nil, uint64(want))
			}
			if ok && !got.IsUndefined() {
				took++
			}
		}
		if took != c.took {
			t.Errorf("%s: %d elements were read without an entry, want %d", c.src, took, c.took)
		}
	}
}

// TestIndexKey: the key made of a number is the one its spelling has.
func TestIndexKey(t *testing.T) {
	t.Parallel()
	r := readRuntime(t)
	for _, i := range []int64{0, 1, 1<<31 - 1, 1 << 31, 1<<32 - 1, 1 << 32, 1<<63 - 1, -1, -1 << 31, -1 << 63} {
		if int64(int(i)) != i {
			continue
		}
		if got, want := r.IndexKey(int(i)), r.Intern(fmt.Sprint(i)); got != want {
			t.Errorf("the key of %d is %x, want %x", i, got, want)
		}
	}
}

// TestWritesAreGuardedOnes: the same objects, in two runtimes, are the same after one
// had its writes made by WriteProp, where it takes them, and the other by SetProp.
func TestWritesAreGuardedOnes(t *testing.T) {
	t.Parallel()
	const dump = `
		pool.map(o => { try { return Reflect.ownKeys(o).filter(k => typeof k !== 'symbol' && o !== globalThis).map(k => {
			const d = Object.getOwnPropertyDescriptor(o, k);
			return k + (d.get || d.set ? ' accessor' : ' ' + (Object.is(d.value, -0) ? '-0' : typeof d.value + (typeof d.value === 'object' || typeof d.value === 'function' ? '' : String(d.value))) + d.writable + d.enumerable + d.configurable);
		}).join() } catch (e) { return String(e) } }).join('\n')`
	for seed := range 8 {
		t.Run(fmt.Sprint(seed), func(t *testing.T) {
			t.Parallel()
			var dumps [2]string
			took := 0
			for i := range dumps {
				r := readRuntime(t)
				var errs strings.Builder
				pool := entryPool(t, r, seed)
				if _, err := entryRun(t, r, `var shared = [globalThis, Math, Object.prototype, Array.prototype]; pool = pool.filter(o => !shared.includes(o))`); err != nil {
					t.Fatal(err)
				}
				shared, err := entryRun(t, r, `shared`)
				if err != nil {
					t.Fatal(err)
				}
				for at, v := range pool {
					if slices.Contains(r.objElems(shared.Object()), v) {
						continue // what the dump is made with
					}
					for n, name := range readNames {
						val := []Value{Int(at), Float(0.5), Null, True}[n%4]
						if i == 0 && r.WriteProp(v, name, val, false) {
							took++
							errs.WriteString("<nil>\n")
							continue
						}
						fmt.Fprintln(&errs, r.SetProp(v, r.Intern(name), val))
					}
				}
				out, err := entryRun(t, r, dump)
				if err != nil {
					t.Fatal(err)
				}
				dumps[i] = errs.String() + r.strCopyGo(out.String())
			}
			if dumps[0] != dumps[1] {
				a, b := strings.Split(dumps[0], "\n"), strings.Split(dumps[1], "\n")
				for i := range min(len(a), len(b)) {
					if a[i] != b[i] {
						t.Fatalf("line %d of what the writes left:\n%s\nand by SetProp alone:\n%s", i, a[i], b[i])
					}
				}
				t.Fatal("the writes left more, or less, than by SetProp alone")
			}
			if took < 50 {
				t.Errorf("%d writes took no entry, want 50 at least", took)
			}
		})
	}
}

// TestReadLeavesWhatIsDue: with a collection due, or a cycle of Go's to be told of, a
// read has its caller enter, whose end makes it; and an unwound runtime is not read.
func TestReadLeavesWhatIsDue(t *testing.T) {
	t.Parallel()
	r := readRuntime(t)
	o, err := entryRun(t, r, `globalThis.o = {a: 1}`)
	if err != nil {
		t.Fatal(err)
	}
	enter := func() {
		g := r.EnterEntry(false, nil)
		defer g.Exit()
		g.Complete()
	}
	enter() // the first look at a new runtime
	if _, _, ok := plainRead(r, o, nil, "a"); !ok {
		t.Fatal("a read of a runtime at rest has its caller enter")
	}
	had := r.heap.MemoryStats().MajorGCs
	r.heap.RequestMajorGC()
	if _, _, ok := plainRead(r, o, nil, "a"); ok {
		t.Error("a read is made though a collection is due")
	}
	enter()
	if n := r.heap.MemoryStats().MajorGCs - had; n != 1 {
		t.Errorf("%d collections at the end of the entry, want one", n)
	}
	if _, _, ok := plainRead(r, o, nil, "a"); !ok {
		t.Error("a read has its caller enter though the collection has been made")
	}
	r.unwound = &Unwound{Value: "a test"}
	if _, _, ok := plainRead(r, o, nil, "a"); ok {
		t.Error("an unwound runtime is read")
	}
	r.unwound = nil
}

// TestReadsOfAHostThatOnlyReads: the first look at a new runtime is the end of one entry,
// where nothing looks at an idle one too, and a name that nobody had used is one after
// the entry that asked for it.
func TestReadsOfAHostThatOnlyReads(t *testing.T) {
	t.Parallel()
	for _, looked := range []bool{false, true} {
		r := readRuntime(t)
		if looked {
			newIdleTestClock(r)
		}
		o := r.global
		entries := func(name string) (n int) {
			for range 1000 {
				if _, _, ok := plainRead(r, Obj(o), nil, name); ok {
					continue
				}
				n++
				g := r.EnterEntry(false, nil)
				if _, err := r.GetProp(Obj(o), r.Intern(name)); err != nil {
					t.Error(err)
				}
				g.Complete()
				g.Exit()
			}
			return n
		}
		if n := entries("NaN"); n != 1 {
			t.Errorf("looked at %t: %d of 1,000 reads made an entry, want the first alone", looked, n)
		}
		if n := entries("nobody has used this"); n != 1 {
			t.Errorf("looked at %t: %d of 1,000 reads of a missing name made an entry, want the first alone", looked, n)
		}
	}
}

// TestReadsWithinACall: a host function that a script calls reads, and makes objects, without
// an entry though a look at the runtime at rest is wanted, as in the first call after the
// runtime was collected at rest, or very much is to be let go of (cutHeld), for only the end of
// an outermost call does either; but not while a collection waits, which the end of the next
// entry makes, nor in a runtime that is being closed.
func TestReadsWithinACall(t *testing.T) {
	t.Parallel()
	r := readRuntime(t)
	o, err := entryRun(t, r, `globalThis.o = {a: 1}`)
	if err != nil {
		t.Fatal(err)
	}
	entered := func(times int) (n int) {
		for range times {
			if _, _, ok := plainRead(r, o, nil, "a"); ok {
				continue
			}
			n++
			g := r.EnterEntry(true, nil)
			g.Complete()
			g.Exit()
		}
		return n
	}
	called := false
	idleTestFunc(r, "read", func(r *Runtime, this Value, args []Value) (Value, error) {
		called = true
		for _, c := range []struct {
			name string
			ask  func()
			want bool
		}{
			{"a look at the runtime at rest", r.heap.WantIdle, false},
			{"letting go of what is held", func() { r.atEnd |= dueHeld }, false},
			{"a collection", r.heap.RequestMajorGC, true},
		} {
			entered(1) // another test's cycle of Go's may be told of
			c.ask()
			if _, _, ok := plainRead(r, o, nil, "a"); ok == c.want {
				t.Errorf("with %s wanted a read within a call is made without an entry: %t", c.name, ok)
			}
			if n := entered(100); n > 2 || c.want && n == 0 {
				t.Errorf("%d of 100 reads enter for %s", n, c.name)
			}
		}
		r.atEnd |= dueRelease
		if _, _, ok := plainRead(r, o, nil, "a"); ok {
			t.Error("a read within a call is made in a runtime that is being closed")
		}
		r.atEnd &^= dueRelease
		return Undefined, nil
	})
	if _, err := entryRun(t, r, `read()`); err != nil || !called {
		t.Fatal(called, err)
	}
	r.heap.WantIdle()
	if _, _, ok := plainRead(r, o, nil, "a"); ok {
		t.Error("an outermost read is made though a look at the runtime at rest is wanted")
	}
	entered(1) // whose end makes it
	if _, _, ok := plainRead(r, o, nil, "a"); !ok {
		t.Error("an outermost read enters though nothing waits")
	}
	r.atEnd |= dueHeld
	if _, _, ok := plainRead(r, o, nil, "a"); ok {
		t.Error("an outermost read is made though very much is to be let go of")
	}
	if entered(1); r.atEnd != 0 {
		t.Error("the end of the entry has let go of nothing")
	}
}

// TestReadGivesItsRoot: what a read finds lives on, though nothing else has it any more,
// until its root is let go of, and is what a script made, whichever kind of value it is.
func TestReadGivesItsRoot(t *testing.T) {
	t.Parallel()
	r := readRuntime(t)
	same := func(src string) func(v Value) string {
		return func(v Value) string {
			got, err := r.Call(mustFunc(t, r, src), Undefined, []Value{v})
			if err != nil {
				t.Fatal(err)
			}
			return r.strCopyGo(got.String())
		}
	}
	for _, c := range []struct{ name, src, show, want string }{
		{"an object", `({n: [1, 2]})`, `v => JSON.stringify(v)`, `{"n":[1,2]}`},
		{"a flat string", `JSON.parse('"flat text \\ud800"')`, `v => String(v.length) + v.charCodeAt(10)`, "1155296"},
		{"a rope", `['a'.repeat(40), 'b'.repeat(40)].reduce((a, b) => a + b)`, `v => v.length + v[39] + v[40]`, "80ab"},
		{"a symbol", `Symbol('mine')`, `v => v.toString()`, "Symbol(mine)"},
		{"a BigInt", `3n ** 90n`, `v => String(v)`, "8727963568087712425891397479476727340041449"},
	} {
		for _, at := range []string{"own", "inherited", "element"} {
			o, err := entryRun(t, r, map[string]string{
				"own":       `globalThis.o = {a: ` + c.src + `}`,
				"inherited": `globalThis.o = Object.create({a: ` + c.src + `})`,
				"element":   `globalThis.o = [` + c.src + `]`,
			}[at])
			if err != nil {
				t.Fatal(err)
			}
			enterOnce(r)
			had := r.heap.HostRootsLiveCount()
			got, root, ok := plainRead(r, o, nil, "a")
			if at == "element" {
				got, root, ok = plainReadAt(r, o, nil, 0)
			}
			if !ok || root == nil || r.heap.HostRootsLiveCount() != had+1 || r.entryDepth != 0 {
				t.Errorf("%s, %s: read %t, root %v, %d roots more, %d entries deep", c.name, at, ok, root, r.heap.HostRootsLiveCount()-had, r.entryDepth)
				continue
			}
			if _, err := entryRun(t, r, `delete globalThis.o; for (let i = 0; i < 1e4; i++) ({i}); 0`); err != nil {
				t.Fatal(err)
			}
			g := r.EnterEntry(true, nil)
			r.GC()
			if s := same(c.show)(got); s != c.want {
				t.Errorf("%s, %s: it is %s after a collection, want %s", c.name, at, s, c.want)
			}
			g.Complete()
			g.Exit()
			r.heap.ReleaseHostRoot(root)
			if n := r.heap.HostRootsLiveCount() - had; n != 0 {
				t.Errorf("%s, %s: %d roots more once it was let go of", c.name, at, n)
			}
		}
	}
}

// enterOnce makes an entry that does nothing: what waits for the end of one is done.
func enterOnce(r *Runtime) {
	g := r.EnterEntry(true, nil)
	g.Complete()
	g.Exit()
}

// mustFunc is the function that src is.
func mustFunc(t *testing.T, r *Runtime, src string) Value {
	t.Helper()
	f, err := r.Run(compileForTest(t, src))
	if err != nil {
		t.Fatal(err)
	}
	return f
}

// TestReadsPutOffNoMoreThanOneCall: whatever comes to wait for the end of an entry while a
// host only reads values that need roots, the next read enters, and no other: in an
// outermost call and within a script's, which a host function may read in without end.
func TestReadsPutOffNoMoreThanOneCall(t *testing.T) {
	t.Parallel()
	r := readRuntime(t)
	o, err := entryRun(t, r, `globalThis.o = {a: {}}`)
	if err != nil {
		t.Fatal(err)
	}
	enterOnce(r) // the first look at a new runtime
	entered := func(times int) (n int) {
		for range times {
			if _, root, ok := plainRead(r, o, nil, "a"); ok {
				r.heap.ReleaseHostRoot(root)
				continue
			}
			n++
			enterOnce(r)
		}
		return n
	}
	check := func(where string) {
		if n := entered(100); n > 1 { // another test's cycle of Go's may be told of
			t.Errorf("%s: %d of 100 reads enter, though nothing waits", where, n)
		}
		for name, ask := range map[string]func(){
			"a collection":               func() { r.heap.RequestMajorGC() },
			"a cycle of Go's that ended": func() { r.heap.LookSoon() },
			"both":                       func() { r.heap.LookSoon(); r.heap.RequestMajorGC() },
		} {
			ask()
			if _, _, ok := plainRead(r, o, nil, "a"); ok {
				t.Errorf("%s: a read is made though %s waits", where, name)
			}
			if n := entered(100); n < 1 || n > 2 {
				t.Errorf("%s: %d of 100 reads enter for %s, want one", where, n, name)
			}
		}
	}
	check("outermost")
	idleTestFunc(r, "read", func(r *Runtime, this Value, args []Value) (Value, error) {
		check("within a script's call")
		return Undefined, nil
	})
	if _, err := entryRun(t, r, `read()`); err != nil {
		t.Fatal(err)
	}
}

// TestReadsDuringOpenMark: a read within a call in which collections are held off makes a
// root though a mark is open, of a value that the mark may not have come to, or that is
// young. The value lives by that alone once the script has let go of it, and no longer. Where
// collections are not held off such a read enters.
func TestReadsDuringOpenMark(t *testing.T) {
	t.Parallel()
	const n = 400
	const fill = `for (let i = 0; i < 400; i++) o['p' + i] = {i}; o`
	for _, young := range []bool{false, true} {
		for _, minors := range []int{0, 1, 3} { // between the read and the mark's end
			for _, objects := range []int{1, 1 << 20} { // a step: the mark has come to none of them, or to all
				for _, kept := range []bool{true, false} {
					t.Run(fmt.Sprintf("young %t, %d minors, steps of %d, kept %t", young, minors, objects, kept), func(t *testing.T) {
						t.Parallel()
						r := newTestRuntime(t, Config{test: &testConfig{
							heapSteps:  &heap.StepMode{On: true, Small: true, Every: 1, Objects: objects, Hold: 1000},
							heapChecks: &heap.Checks{Poison: true, VerifyMinor: true, VerifyHeap: true},
						}})
						noGoCycles(t, r)
						o, err := entryRun(t, r, `globalThis.o = {}; `+fill)
						if err != nil {
							t.Fatal(err)
						}
						r.heap.CollectMajor()
						g := r.EnterEntry(true, nil)
						r.heap.CollectMinor()
						r.heap.CollectMinor()
						if young {
							if _, err := r.Run(compileForTest(t, fill)); err != nil {
								t.Fatal(err)
							}
						}
						if _, _, ok := plainRead(r, o, nil, "p0"); ok {
							t.Error("a read is made though a mark is open whose steps wait")
						}
						r.EnterNoGC()
						minor := r.heap.MemoryStats().MinorGCs
						var roots [n]*heap.RootCell
						var got [n]Value // turned over, so that the stack names none
						for i := range roots {
							v, root, ok := plainRead(r, o, nil, fmt.Sprint("p", i))
							if !ok || root == nil {
								t.Fatalf("read %d: made %t, root %v", i, ok, root)
							}
							roots[i], got[i] = root, ^v
							if ok, err := r.deleteProp(o.Object(), r.Intern(fmt.Sprint("p", i)), false); !ok || err != nil {
								t.Fatal(ok, err)
							}
						}
						if !kept {
							for _, c := range roots {
								r.heap.ReleaseHostRoot(c)
							}
						}
						r.LeaveNoGC()
						if r.heap.MemoryStats().MinorGCs != minor {
							t.Fatal("a collection came while they were held off")
						}
						for range minors {
							r.heap.CollectMinor()
						}
						if !r.heap.MarkOpen() {
							t.Fatal("no mark is open before its last step")
						}
						r.heap.CollectMajor()
						r.heap.CollectMajor()
						g.Complete()
						g.Exit()
						live := 0
						for i, v := range got {
							// With fences what is dead cannot be read, nor asked about.
							if ref := heap.Ref((^v).Object()); r.heap.Fenced(ref) || !r.heap.IsLive(ref) {
								continue
							}
							live++
							if x, err := r.GetProp(^v, r.Intern("i")); kept && (err != nil || x != Int(i)) {
								t.Errorf("value %d is another: %v, %v", i, x, err)
							}
						}
						if kept && live != n || !kept && live > n/10 {
							t.Errorf("%d of %d values live", live, n)
						}
					})
				}
			}
		}
	}
}

// TestReadsByTheMillion: a host that only reads, and drops all that it is given, holds no
// more values after each of Go's cycles than it has read since the last.
func TestReadsByTheMillion(t *testing.T) {
	// Serial: forces collections.
	r := readRuntime(t)
	o, err := entryRun(t, r, `globalThis.o = {a: {}}`)
	if err != nil {
		t.Fatal(err)
	}
	const step, steps = 50_000, 20
	entries := 0
	read := func() {
		if _, _, ok := plainRead(r, o, nil, "a"); !ok {
			entries++
			g := r.EnterEntry(true, nil)
			r.NewHostRoot(o)
			g.Complete()
			g.Exit()
		}
	}
	for i := range steps {
		for range step {
			read()
		}
		runtime.GC()
		runtime.GC()
		for range 100 {
			read()
		}
		if n := r.heap.HostRootsLiveCount(); n > step/2 {
			t.Fatalf("step %d: %d values are held, all of them dropped", i, n)
		}
	}
	if entries > step*steps/100 {
		t.Errorf("%d of %d reads made an entry", entries, step*steps)
	}
}

// TestReadThatPanics: a fault of the engine's within a read leaves the runtime as one
// within an entry does: unwound, told to its host, nobody's, and the panic goes on.
func TestReadThatPanics(t *testing.T) {
	t.Parallel()
	amxtest.Skip(t)
	for _, read := range []struct {
		name string
		do   func(r *Runtime, o Value)
	}{
		{"ReadProp", func(r *Runtime, o Value) { r.ReadProp(o, nil, "a") }},
		{"ReadIndex", func(r *Runtime, o Value) { r.ReadIndex(o, nil, 3) }},
		{"ReadBytes", func(r *Runtime, o Value) { r.ReadBytes(o, nil) }},
		{"WriteProp", func(r *Runtime, o Value) { r.WriteProp(o, "a", Null, false) }},
		{"MakeObject", func(r *Runtime, o Value) {
			was := r.proto.object
			defer func() { r.proto.object = was }()
			r.proto.object = Object(4096)
			r.MakeObject()
		}},
	} {
		t.Run(read.name, func(t *testing.T) {
			t.Parallel()
			r := readRuntime(t)
			o, err := entryRun(t, r, `globalThis.o = {a: 1}`)
			if err != nil {
				t.Fatal(err)
			}
			g := r.EnterEntry(false, nil)
			g.Complete()
			g.Exit()
			told := 0
			r.OnUnwound = func() { told++ }
			refs := r.refs
			r.refs, o = heap.Refs{}, Obj(4096) // of a heap that begins at address 0, in no page that there is
			var p any
			func() {
				defer debug.SetPanicOnFault(debug.SetPanicOnFault(true))
				defer func() { p = recover() }()
				read.do(r, o)
			}()
			r.refs = refs
			if p == nil || !strings.Contains(fmt.Sprint(p), "invalid memory address") {
				t.Fatalf("the panic is %v", p)
			}
			if r.unwound == nil || r.unwound.Value != p {
				t.Errorf("unwound is %v, want by the panic", r.unwound)
			}
			if told == 0 || r.entryDepth != 0 || r.idle.use.Load() == useHost {
				t.Errorf("the host was told %d times, %d entries deep, use %d", told, r.entryDepth, r.idle.use.Load())
			}
			if _, err := entryRun(t, r, `1`); !errors.Is(err, ErrUnwound) {
				t.Errorf("a script after it ends with %v", err)
			}
		})
	}
}

// TestReadHandsOnAGetter: an outermost read that finds a getter keeps the runtime, for an
// entry that is as one that begins anew, or until the getter is left alone; within another
// call, and where there is no getter to call, it does not.
func TestReadHandsOnAGetter(t *testing.T) {
	t.Parallel()
	r := readRuntime(t)
	o, err := entryRun(t, r, `globalThis.o = Object.create({get up() { return 3 }}, {
		a: {get() { return this === o ? 1 : 0 }}, 5: {get() { return 2 }}, w: {set(v) {}}, n: {value: 4}})`)
	if err != nil {
		t.Fatal(err)
	}
	// The heap is told that the host's call has begun, which nothing but its field says.
	told := func() bool {
		return reflect.Indirect(reflect.ValueOf(r.heap).Elem().FieldByName("goPace")).FieldByName("entered").Bool()
	}
	free := func(when string) {
		t.Helper()
		if r.InUse() || r.idle.use.Load() == useHost || told() {
			t.Fatalf("%s: the runtime is not given back, %d entries deep, use %d, the heap told %t", when, r.entryDepth, r.idle.use.Load(), told())
		}
	}
	read := func(name string) (Value, bool) {
		var got Value
		var how Read
		if i, isIndex := arrayIndexOf(name); isIndex {
			got, _, how = r.ReadIndex(o, nil, i)
		} else {
			got, _, how = r.ReadProp(o, nil, name)
		}
		return got, how == ReadGetter
	}
	var anew EntryGuard
	func() {
		var g EntryGuard
		r.EnterGuard(true, &g, nil)
		defer g.Exit()
		anew = g
		g.Complete()
	}()
	for _, c := range []struct {
		name string
		want int
	}{{"a", 1}, {"5", 2}, {"up", 3}} {
		getter, found := read(c.name)
		if !found || r.idle.use.Load() != useHost {
			t.Fatalf("%s: the getter is not handed on with the runtime, use %d", c.name, r.idle.use.Load())
		}
		r.LeaveFound()
		free(c.name + " left alone")
		if getter, found = read(c.name); !found {
			t.Fatalf("%s: the getter is not handed on a second time", c.name)
		}
		func() {
			var g EntryGuard
			r.EnterFound(&g, nil)
			defer g.Exit()
			if was := g; was.r != anew.r || was.active != anew.active || was.audited != anew.audited || was.outermost != anew.outermost ||
				was.open != anew.open || was.foreign != anew.foreign || was.prevNoGC != anew.prevNoGC || was.prevG != anew.prevG ||
				was.prevBelow != anew.prevBelow || was.prevHeld != anew.prevHeld || was.prevFrameDepth != anew.prevFrameDepth ||
				was.prevHandleValMark != anew.prevHandleValMark || was.prevHandleAtomMark != anew.prevHandleAtomMark || r.entryDepth != 1 || !told() {
				t.Errorf("%s: the entry is %+v, %d deep, the heap told %t, one that begins anew %+v", c.name, was, r.entryDepth, told(), anew)
			}
			if got, err := r.GetFound(getter, o); err != nil || got.Number() != float64(c.want) {
				t.Errorf("%s is %v, %v, want %d", c.name, got.Number(), err, c.want)
			}
			g.Complete()
		}()
		free(c.name + " called")
	}
	for _, name := range []string{"w", "n", "none"} {
		if _, found := read(name); found {
			t.Errorf("%s: a getter is handed on", name)
			r.LeaveFound()
		}
		free(name)
	}
	within := func(when string) {
		deep := r.entryDepth
		for _, name := range []string{"a", "5", "up"} {
			if _, found := read(name); found || r.entryDepth != deep {
				t.Errorf("%s: %s is handed on, %d entries deep and not %d", when, name, r.entryDepth, deep)
			}
		}
	}
	asHost(r, func() { within("in an entry") })
	r.BeginUse()
	within("in a use")
	r.EndUse()
	idleTestFunc(r, "within", func(r *Runtime, this Value, args []Value) (Value, error) {
		within("in a function of Go's")
		return Undefined, nil
	})
	if _, err := entryRun(t, r, `within()`); err != nil {
		t.Fatal(err)
	}
	free("the end")
}

// TestReadLeavesTheHeapShut: a read opens a heap that is shut while nobody has the runtime,
// and leaves it shut, as an entry does.
func TestReadLeavesTheHeapShut(t *testing.T) {
	t.Parallel()
	r := readRuntime(t)
	o, err := entryRun(t, r, `globalThis.o = {a: 1, 3: 2}`)
	if err != nil {
		t.Fatal(err)
	}
	r.take()
	r.idle.shuts = true
	r.giveUp()
	defer func() {
		r.take()
		r.idle.shuts = false
		r.giveUp()
	}()
	for _, read := range []struct {
		name string
		do   func()
	}{
		{"an entry", func() { g := r.EnterEntry(false, nil); g.Complete(); g.Exit() }},
		{"ReadProp", func() { r.ReadProp(o, nil, "a") }},
		{"ReadIndex", func() { r.ReadIndex(o, nil, 3) }},
		{"ReadBytes", func() { r.ReadBytes(o, nil) }},
		{"WriteProp", func() { r.WriteProp(o, "a", Null, false) }},
		{"MakeObject", func() { r.MakeObject() }},
	} {
		if read.do(); r.idle.use.Load() != useShut {
			t.Errorf("after %s the heap is not shut, use %d", read.name, r.idle.use.Load())
			r.take()
			r.giveUp()
		}
	}
}

// TestReadsBesideIdleCollections: a host reads while its runtime, which it leaves alone
// between the reads, is collected on another goroutine.
func TestReadsBesideIdleCollections(t *testing.T) {
	t.Parallel()
	r := readRuntime(t)
	c := newIdleTestClock(r)
	c.run(t, r, `globalThis.o = {a: 1}; globalThis.kept = []; for (let i = 0; i < 20000; i++) kept.push({ i })`)
	o, err := entryRun(t, r, `o`)
	if err != nil {
		t.Fatal(err)
	}
	reads, others := 0, 0
	for range 20 {
		c.run(t, r, idleTestGarbage)
		done := make(chan struct{})
		go func() {
			defer close(done)
			for range 4 {
				c.pass()
			}
		}()
		for over := false; !over; {
			select {
			case <-done:
				over = true
			default:
			}
			if v, _, ok := plainRead(r, o, nil, "a"); ok {
				if v.Number() != 1 {
					t.Fatal("read ", v.Number())
				}
				reads++
				r.WriteProp(o, "a", v, false)
				continue
			}
			others++
			g := r.EnterEntry(false, nil)
			if v, err := r.GetProp(o, r.Intern("a")); err != nil || v.Number() != 1 {
				t.Error(v.Number(), err)
			}
			g.Complete()
			g.Exit()
		}
	}
	if reads == 0 {
		t.Errorf("no read was made without an entry, %d with", others)
	}
}
