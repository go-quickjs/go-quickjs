package vm

import (
	"math/bits"
	"reflect"
	"sort"
	"strings"
	"testing"
	"unsafe"

	"github.com/go-quickjs/go-quickjs/internal/heap"
)

// TestClosedHasNoAddress: nothing that is reached from a closed runtime, in a word or a
// pointer, a slice or a string, is an address in the memory its heap had, which the next
// runtime may have by then. The same walk finds many before.
func TestClosedHasNoAddress(t *testing.T) {
	// Serial: it reads all that a runtime reaches, and the process's kept cages.
	if bits.UintSize == 32 || heap.StackInGo {
		t.Skip("a heap has no range of addresses of its own")
	}
	if heapChecksDefault.Fences {
		t.Skip("a heap with fences keeps notes of the addresses behind them, and its memory is no next runtime's")
	}
	holdCollector(t)
	for _, c := range []struct {
		name string
		jit  bool
		kept bool // the cage is the next runtime's, or it goes back to the system
	}{
		{"handed on", false, true},
		{"handed on, with the JIT", true, true},
		{"gone back", false, false},
		{"gone back, with the JIT", true, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			// Serial: as the test.
			fresh := func(jit bool) *Runtime {
				return newTestRuntime(t, Config{JIT: jit, test: &testConfig{heapChecks: new(heap.Checks)}})
			}
			// Addresses that went back to the system serve again too, and those that went first
			// do so first: another's go before r's.
			other, r := fresh(false), fresh(c.jit)
			other.unwoundBy("a fault")
			other.ReleaseClosed()
			if c.jit {
				givenStress(r)
			}
			collect := r.NewFunction("collect", 0, func(r *Runtime, _ Value, _ []Value) (Value, error) {
				collectBelow(r, r.heap.CollectMinor)
				return Undefined, nil
			})
			if err := r.SetProp(Obj(r.Global()), r.Intern("collect"), collect); err != nil {
				t.Fatal(err)
			}
			if _, err := entryRun(t, r, forgetScript); err != nil {
				t.Fatal(err)
			}
			collectBelow(r, r.heap.CollectMajor)
			if _, err := entryRun(t, r, `globalThis.late = []; for (let i = 0; i < 9; i++) late.push({i}); late.push(late.concat(new Array(90).fill(1)));`); err != nil {
				t.Fatal(err)
			}
			if !c.kept {
				r.heap.EndCollections()
			}
			w := walkOfAddresses(r)
			if found := w.from(r); len(found) < 15 {
				t.Fatalf("only %d places hold an address before the close: %q", len(found), found)
			}
			r.ReleaseClosed()
			if !r.heapClosed {
				t.Fatal("the heap is not closed")
			}
			for _, at := range w.from(r) {
				t.Errorf("an address in the memory of before is in %s", at)
			}
			if r.refs != (heap.Refs{}) {
				t.Error("the runtime still makes pointers of references")
			}
			if kept := fresh(false).heap.Base() == uintptr(w.base); kept != c.kept {
				t.Errorf("the memory is the next runtime's: %v, want %v", kept, c.kept)
			}
		})
	}
}

// forgetScript has native code run of each kind, objects small and large, and matches.
const forgetScript = `
class A { constructor(x) { this.x = x } f(n) { let s = 0; for (let i = 0; i < n; i++) s += this.x + i; return s } }
function g(a, n) { const o = []; for (let i = 0; i < n; i++) o.push(a.f(3) + "x"); return o.join("") }
globalThis.out = 0;
for (let i = 0; i < 400; i++) out += g(new A(i), 5).length + ("toString" in {}) + (({}).nowhere === undefined);
globalThis.re = /a(b+)c/g; globalThis.wide = /(é+)\u4e00/;
globalThis.m = [];
for (let i = 0; i < 100; i++) m.push("xabbbc".replace(re, s => s + s), wide.exec("xéé\u4e00" + i), /(\d+)-(\d+)/.exec("10-" + i));
new Map([[1, 2]]); globalThis.ta = new Uint8Array(100); ta.fill(3);
globalThis.large = new Array(100000).fill(1.5); globalThis.dead = new Array(50000).fill(2.5); dead = null;
globalThis.half = []; for (let i = 0; i < 3000; i++) { const o = {i}; if (i % 100 < 20) half.push(o) } collect();
function* gen() { yield 1; yield 2 } globalThis.gg = gen(); gg.next();
globalThis.pr = Promise.resolve(1).then(x => x); globalThis.big = 2n ** 300n;
try { null.x } catch (e) { globalThis.err = e }
globalThis.typed = (function (stdlib, foreign, heap) {
	"use asm";
	var H32 = new stdlib.Int32Array(heap), imul = stdlib.Math.imul;
	function add(a, b) { a = a | 0; b = b | 0; return (a + b) | 0 }
	function f(n) {
		n = n | 0;
		var i = 0, s = 0;
		for (; (i | 0) < (n | 0); i = (i + 1) | 0) { H32[(i & 1023) << 2 >> 2] = s; s = add(s, imul(i, i) | 0) | 0 }
		return s | 0;
	}
	return f;
})(globalThis, {}, new ArrayBuffer(65536));
for (let i = 0; i < 300; i++) out += typed(20);
`

// addressWalk finds the addresses of a cage in Go's values.
type addressWalk struct {
	base, first, chunks, large uint64 // where the cage begins, and, from there, its chunks begin and end and its large objects begin
}

// walkOfAddresses is the walk for the addresses of r's heap as it is now.
func walkOfAddresses(r *Runtime) addressWalk {
	c := reflect.ValueOf(r.heap).Elem().FieldByName("cage").Elem()
	first := c.FieldByName("first").Uint()
	return addressWalk{
		base: uint64(r.heap.Base()), first: first,
		chunks: first + uint64(c.FieldByName("chunks").Len())*heap.ChunkSize,
		large:  c.FieldByName("losFloor").Uint(),
	}
}

// in reports whether x is an address of the cage's start, of its chunks, or of its large
// objects and value stacks. What lies between is mapped by nothing.
func (w addressWalk) in(x uint64) bool {
	x -= w.base
	return x == 0 || x >= w.first && x < w.chunks || x >= w.large && x < heap.MaxCageBytes
}

// from is the fields, by type, that hold an address among all that r reaches. It follows
// what has a type: not a func's variables, nor a word that is another Go object's address.
func (w addressWalk) from(r *Runtime) []string {
	type item struct {
		v  reflect.Value
		at string
	}
	type place struct {
		p unsafe.Pointer
		t reflect.Type
		n int
	}
	found, seen := map[string]bool{}, map[place]bool{}
	todo := []item{{reflect.ValueOf(r), "Runtime"}}
	// to notes p, and reports whether the walk is to follow it.
	to := func(p unsafe.Pointer, t reflect.Type, n int, at string) bool {
		if w.in(uint64(uintptr(p))) {
			found[at] = true
			return false
		}
		k := place{p, t, n}
		if p == nil || seen[k] {
			return false
		}
		seen[k] = true
		return true
	}
	for len(todo) != 0 {
		v, at := todo[len(todo)-1].v, todo[len(todo)-1].at
		todo = todo[:len(todo)-1]
		switch v.Kind() {
		case reflect.Uint64, reflect.Uintptr, reflect.Uint:
			if w.in(v.Uint()) {
				found[at] = true
			}
		case reflect.Int64, reflect.Int:
			if w.in(uint64(v.Int())) {
				found[at] = true
			}
		case reflect.UnsafePointer:
			to(v.UnsafePointer(), v.Type(), 0, at)
		case reflect.String:
			to(unsafe.Pointer(unsafe.StringData(v.String())), v.Type(), 0, at)
		case reflect.Pointer:
			if to(v.UnsafePointer(), v.Type(), 0, at) {
				to := v.Type().Elem().String()
				if v.Type().Elem().Name() == "" {
					to = at
				}
				todo = append(todo, item{v.Elem(), to})
			}
		case reflect.Struct:
			t := v.Type()
			if strings.HasPrefix(t.String(), "atomic.Pointer[") {
				p := v.FieldByName("v").UnsafePointer()
				if of := t.Field(0).Type.Elem().Elem(); to(p, t, 0, at) { // its first field is [0]*T
					todo = append(todo, item{reflect.NewAt(of, p).Elem(), of.String()})
				}
				continue
			}
			for i := range v.NumField() {
				todo = append(todo, item{v.Field(i), at + "." + t.Field(i).Name})
			}
		case reflect.Slice:
			if !to(v.UnsafePointer(), v.Type(), v.Cap(), at) || v.Type().Elem().Size() < 8 {
				continue
			}
			for i, all := 0, v.Slice(0, v.Cap()); i < all.Len(); i++ {
				todo = append(todo, item{all.Index(i), at + "[]"})
			}
		case reflect.Array:
			if v.Type().Elem().Size() < 8 {
				continue
			}
			for i := range v.Len() {
				todo = append(todo, item{v.Index(i), at + "[]"})
			}
		case reflect.Map:
			for m := v.MapRange(); m.Next(); {
				todo = append(todo, item{m.Key(), at + "[key]"}, item{m.Value(), at + "[]"})
			}
		case reflect.Interface:
			if !v.IsNil() {
				todo = append(todo, item{v.Elem(), v.Elem().Type().String()})
			}
		}
	}
	var all []string
	for at := range found {
		all = append(all, at)
	}
	sort.Strings(all)
	return all
}
