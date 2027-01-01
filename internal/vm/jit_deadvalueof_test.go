//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"reflect"
	"testing"
	"unsafe"

	"github.com/go-quickjs/go-quickjs/internal/heap"
)

// Object.prototype.valueOf that nothing has any more leaves its place to
// another function. That one, given to Object.prototype as its valueOf, is
// called by an operator as any script's is. Where the realm's own did not live
// on for the realm, native code took the new one for it and called neither:
// object == 1 was false where valueOf answered 1.
func TestJITValueOfAfterTheRealms(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{JIT: true}.withNative(true))
	main := r.Realm
	for n := range 18 {
		run := func(re *Realm, src string) Value {
			v, err := r.RunIn(re, compileForTest(t, src))
			if err != nil {
				t.Fatal(err)
			}
			return v
		}
		// The realm's functions lie elsewhere in their lines each time.
		run(main, "globalThis.fill ??= []; for (let i = 0; i < "+fmt.Sprint(n)+"; i++) fill.push(i % 2 ? { a: 1 } : function () {})")
		re, root := r.NewHostRealm()
		defer r.ReleaseHostRoot(root)
		was := re.objectValueOfFn
		run(re, `
			var keep = [], proto = Object.prototype
			for (const k of Object.getOwnPropertyNames(proto)) if (k !== 'toString') delete proto[k]
			for (const k of Object.getOwnPropertyNames(Object)) if (k !== 'prototype') delete Object[k]
			delete globalThis.Object`)
		r.heap.CollectMajor()
		r.heap.CollectMajor()
		run(re, `for (let i = 0; i < 4000; i++) keep.push(function () { calls++; return 1 })
			var calls = 0`)
		at := 0 // any other, where none lies there
		kept, err := r.arrayToSlice(run(re, "keep"))
		if err != nil {
			t.Fatal(err)
		}
		for i, v := range kept {
			if v.Object() == was {
				at = i
				t.Errorf("realm %d: a function of a script's lies where the Object.prototype.valueOf the realm knows did", n)
			}
		}
		got := r.strGo(run(re, fmt.Sprintf(`
			proto.valueOf = keep[%d];
			(() => {
				const eq = (a, b) => a == b, add = (a, b) => a + b, less = (a, b) => a < b, A = { a: 1 }
				let wrong = 0
				for (let i = 0; i < 6000; i++) wrong += (eq(A, 1) !== true) + (add(A, A) !== 2) + (less(A, A) !== false)
				return wrong + ' wrong, ' + calls + ' calls'
			})()`, at)).String())
		if want := "0 wrong, 30000 calls"; got != want {
			t.Errorf("realm %d: %s; want %s", n, got, want)
		}
	}
}

// What a realm's fields say of its objects, its functions as they were made
// among them, lives as long as the realm: they are compared with what a script
// has put where they were, by their places.
func TestRealmHoldsItsObjects(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{JIT: true, test: &testConfig{noStackScan: true, heapChecks: &heap.Checks{Poison: true}}})
	object, value := reflect.TypeFor[Object](), reflect.TypeFor[Value]()
	n := 0
	var walk func(name string, v reflect.Value)
	walk = func(name string, v reflect.Value) {
		switch {
		case name == ".genIteration":
			// Not held, and all of it emptied once from has died, below. While
			// from lives and the cell is valid, the others are from or
			// prototypes of from's.
		case v.Type() == object, v.Type() == value:
			n++
			o := r.NewObject()
			at := unsafe.Pointer(v.UnsafeAddr())
			if v.Type() == object {
				was := *(*Object)(at)
				if was != 0 {
					r.heap.NewHostRoot(Obj(was).HeapValue()) // for when it is put back
				}
				defer func() { *(*Object)(at) = was }()
				*(*Object)(at) = o
			} else {
				was := *(*Value)(at)
				r.heap.NewHostRoot(was.HeapValue())
				defer func() { *(*Value)(at) = was }()
				*(*Value)(at) = Obj(o)
			}
			r.heap.CollectMajor()
			if r.heap.Poisoned(heap.Ref(o)) {
				t.Errorf("Realm%s: what it holds died", name)
			}
		case v.Kind() == reflect.Struct:
			for i := range v.NumField() {
				walk(name+"."+v.Type().Field(i).Name, v.Field(i))
			}
		case v.Kind() == reflect.Array:
			if e := v.Type().Elem(); e == object || e == value {
				for i := range v.Len() {
					walk(fmt.Sprintf("%s[%d]", name, i), v.Index(i))
				}
			}
		}
	}
	walk("", reflect.ValueOf(r.Realm).Elem())
	if n < 60 {
		t.Errorf("%d fields seen", n)
	}
	r.genIteration = genIterationCache{from: r.NewObject(), next: ownProp{o: r.NewObject()}, iter: ownProp{o: r.NewObject()}}
	r.heap.CollectMajor()
	if c := r.genIteration; c.from != 0 || c.next.o != 0 || c.iter.o != 0 {
		t.Errorf("Realm.genIteration is %+v once what it was made from has died; want it empty", c)
	}
}
