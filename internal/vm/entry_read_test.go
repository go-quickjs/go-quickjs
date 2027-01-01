package vm

import (
	"errors"
	"fmt"
	"runtime/debug"
	"slices"
	"strings"
	"testing"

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
			took := 0
			for at, v := range pool {
				for _, name := range readNames {
					had := r.heap.TotalAllocatedBytes()
					got, ok := r.ReadProp(v, name)
					if n := r.heap.TotalAllocatedBytes() - had; n != 0 || r.entryDepth != 0 {
						t.Fatalf("object %d: the read of %q made %d bytes, %d entries deep", at, name, n, r.entryDepth)
					}
					want, err := r.GetProp(v, r.Intern(name))
					if ok && (err != nil || !got.sameBits(want)) {
						t.Errorf("object %d: ReadProp(%q) is %x, GetProp %x, %v", at, name, uint64(got), uint64(want), err)
					}
					if ok {
						took++
					}
					if i, isIndex := arrayIndexOf(name); isIndex && i < atomIndexTag {
						if got, ok := r.ReadIndex(v, i); ok && !got.sameBits(want) {
							t.Errorf("object %d: ReadIndex(%d) is %x, GetProp %x", at, i, uint64(got), uint64(want))
						}
					}
				}
			}
			if all := len(pool) * len(readNames); took < all/3 {
				t.Errorf("%d reads of %d took no entry, want a third at least", took, all)
			}
		})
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
	if _, ok := r.ReadProp(o, "a"); !ok {
		t.Fatal("a read of a runtime at rest has its caller enter")
	}
	had := r.heap.MemoryStats().MajorGCs
	r.heap.RequestMajorGC()
	if _, ok := r.ReadProp(o, "a"); ok {
		t.Error("a read is made though a collection is due")
	}
	enter()
	if n := r.heap.MemoryStats().MajorGCs - had; n != 1 {
		t.Errorf("%d collections at the end of the entry, want one", n)
	}
	if _, ok := r.ReadProp(o, "a"); !ok {
		t.Error("a read has its caller enter though the collection has been made")
	}
	r.unwound = &Unwound{Value: "a test"}
	if _, ok := r.ReadProp(o, "a"); ok {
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
				if _, ok := r.ReadProp(Obj(o), name); ok {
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
			if _, ok := r.ReadProp(o, "a"); ok {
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
			if _, ok := r.ReadProp(o, "a"); ok == c.want {
				t.Errorf("with %s wanted a read within a call is made without an entry: %t", c.name, ok)
			}
			if n := entered(100); n > 2 || c.want && n == 0 {
				t.Errorf("%d of 100 reads enter for %s", n, c.name)
			}
		}
		r.atEnd |= dueRelease
		if _, ok := r.ReadProp(o, "a"); ok {
			t.Error("a read within a call is made in a runtime that is being closed")
		}
		r.atEnd &^= dueRelease
		return Undefined, nil
	})
	if _, err := entryRun(t, r, `read()`); err != nil || !called {
		t.Fatal(called, err)
	}
	r.heap.WantIdle()
	if _, ok := r.ReadProp(o, "a"); ok {
		t.Error("an outermost read is made though a look at the runtime at rest is wanted")
	}
	entered(1) // whose end makes it
	if _, ok := r.ReadProp(o, "a"); !ok {
		t.Error("an outermost read enters though nothing waits")
	}
	r.atEnd |= dueHeld
	if _, ok := r.ReadProp(o, "a"); ok {
		t.Error("an outermost read is made though very much is to be let go of")
	}
	if entered(1); r.atEnd != 0 {
		t.Error("the end of the entry has let go of nothing")
	}
}

// TestReadThatPanics: a fault of the engine's within a read leaves the runtime as one
// within an entry does: unwound, told to its host, nobody's, and the panic goes on.
func TestReadThatPanics(t *testing.T) {
	t.Parallel()
	for _, read := range []struct {
		name string
		do   func(r *Runtime, o Value)
	}{
		{"ReadProp", func(r *Runtime, o Value) { r.ReadProp(o, "a") }},
		{"ReadIndex", func(r *Runtime, o Value) { r.ReadIndex(o, 3) }},
		{"ReadBytes", func(r *Runtime, o Value) { r.ReadBytes(o) }},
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
			if v, ok := r.ReadProp(o, "a"); ok {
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
