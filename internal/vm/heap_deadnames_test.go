package vm

import (
	"os"
	"reflect"
	"sort"
	"strings"
	"sync"
	"testing"
	"unsafe"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
	"github.com/go-quickjs/go-quickjs/internal/heap"
	"github.com/go-quickjs/go-quickjs/internal/jit/abi"
)

// deadNames walks what the runtime r's Go side holds, from r down, and
// returns the path of each word there that names an object the last
// collection freed or a layout whose record it dropped, one for each path:
// a cache that a sweep passed over, in its key, its target or anything else
// it keeps. The heap is to be one that knows its objects (heap.Checks'
// Poison), just after a major collection, with nothing running.
func deadNames(r *Runtime) []string {
	if deadStill != nil {
		deadStill(r)
	}
	w := deadWalk{r: r, seen: map[deadSeen]bool{}, found: map[string]string{}}
	w.pointer(reflect.ValueOf(r), "")
	var names []string
	for at, what := range w.found {
		names = append(names, at+": "+what)
	}
	sort.Strings(names)
	return names
}

// deadStill, where set, waits for what other goroutines write of a runtime's.
var deadStill func(r *Runtime)

type deadSeen struct {
	p unsafe.Pointer
	t reflect.Type
	n int
}

type deadWalk struct {
	r     *Runtime
	seen  map[deadSeen]bool
	found map[string]string
}

var (
	deadRefTypes = map[reflect.Type]bool{
		reflect.TypeFor[Object](): true, reflect.TypeFor[String](): true, reflect.TypeFor[Symbol](): true,
		reflect.TypeFor[upvalue](): true, reflect.TypeFor[accessor](): true, reflect.TypeFor[heap.Ref](): true,
	}
	// deadPassed are the types a walk passes over: a frame past the depth in
	// use keeps what its last call left, and the stack its slots, as does a frame's
	// window, whose type has more slots than the stack may have committed.
	deadPassed = map[reflect.Type]bool{
		reflect.TypeFor[frame](): true, reflect.TypeFor[heap.ValueStack](): true, reflect.TypeFor[[1 << 16]Value](): true,
	}
	// deadFields are the fields it passes over, which nothing follows:
	//   - the stack's slots, S1's (docs/engine-heap-design.md);
	//   - the set of what the memory limit's last walk counted;
	//   - which realm a table of the turn's is of, to tell it from another's;
	//   - a literal's root, only its literal's while its site's cache names it
	//     too (literalRootMoved), which a sweep has take the name away;
	//   - the cells of blocks that a frame has given back, or been given and
	//     not written: a frame's own are visited through its header.
	deadFields = map[string]bool{
		"Runtime.stack": true, "memoryMeter.seenRefs": true, "realmTables.re": true, "jitLiteral.root": true, "cellsSlab.cells": true,
	}
	deadValueTypes = map[reflect.Type]bool{reflect.TypeFor[Value](): true, reflect.TypeFor[heap.Value](): true}
	deadShape      = reflect.TypeFor[shape]()
	deadMega       = reflect.TypeFor[abi.MegaEntry]()
	deadHeap       = reflect.TypeFor[heap.Heap]()
	deadLater      = reflect.TypeFor[bytecode.RegLater]()

	deadMu    sync.Mutex
	deadHolds = map[reflect.Type]bool{} // by type: whether a walk of it may meet a name
)

// mayName reports whether a value of type t can lead to a name, found once
// for each type.
func mayName(t reflect.Type) bool {
	deadMu.Lock()
	defer deadMu.Unlock()
	return mayNameLocked(t)
}

func mayNameLocked(t reflect.Type) bool {
	if h, ok := deadHolds[t]; ok {
		return h
	}
	deadHolds[t] = true // of itself, where it is recursive
	h := false
	switch {
	case deadRefTypes[t] || deadValueTypes[t] || t == deadShape || t == deadMega:
		h = true
	case t == deadHeap:
	default:
		switch t.Kind() {
		case reflect.Interface:
			h = true
		case reflect.Pointer, reflect.Slice, reflect.Array:
			h = mayNameLocked(t.Elem())
		case reflect.Map:
			h = mayNameLocked(t.Key()) || mayNameLocked(t.Elem())
		case reflect.Struct:
			for i := range t.NumField() {
				h = mayNameLocked(t.Field(i).Type) || h
			}
		}
	}
	deadHolds[t] = h
	return h
}

func (w *deadWalk) note(at, what string) {
	if _, ok := w.found[at]; !ok {
		w.found[at] = what
	}
}

func (w *deadWalk) ref(ref heap.Ref, at string) {
	if ref == 0 || ref == heap.Ref(absentHolder) {
		return
	}
	if err := w.r.heap.CheckRef(ref); err != nil {
		w.note(at, err.Error())
	}
}

func (w *deadWalk) shape(s *shape, at string) bool {
	if s != nil && (s.recordDead || s.recordID != 0 && !w.r.heap.IsRecordLive(heap.RecordShape, s.recordID)) {
		w.note(at, "a layout that is gone")
		return false
	}
	return true
}

func (w *deadWalk) pointer(v reflect.Value, at string) {
	if v.IsNil() || !mayName(v.Type().Elem()) || deadPassed[v.Type().Elem()] {
		return
	}
	k := deadSeen{v.UnsafePointer(), v.Type(), 1}
	if w.seen[k] {
		return
	}
	w.seen[k] = true
	switch p := v.UnsafePointer(); v.Type().Elem() {
	case deadShape:
		if !w.shape((*shape)(p), at) {
			return
		}
	case reflect.TypeFor[Realm]():
		if re := (*Realm)(p); re.recordDead || re.recordID != 0 && !w.r.heap.IsRecordLive(heap.RecordRealm, re.recordID) {
			w.note(at, "a realm that is gone")
			return
		}
	case reflect.TypeFor[closure]():
		if cl := (*closure)(p); cl.recordDead {
			w.note(at, "a template that is gone")
			return
		}
	}
	w.value(v.Elem(), at)
}

func (w *deadWalk) value(v reflect.Value, at string) {
	t := v.Type()
	switch {
	case !mayName(t) || deadPassed[t]:
		return
	case deadRefTypes[t]:
		w.ref(heap.Ref(v.Uint()), at)
		return
	case deadValueTypes[t]:
		if x := heap.Value(v.Uint()); x.IsHeapRef() {
			w.ref(x.Ref(), at)
		}
		return
	case t == reflect.TypeFor[programTable]():
		// A program's a host has let go stays until the table is looked
		// through: nothing finds it.
		for fn, p := range (*programTable)(v.Addr().UnsafePointer()).byCode {
			if fn.Value() != nil {
				w.pointer(reflect.ValueOf(p), at+"|programTable.byCode{}")
			}
		}
		return
	case t == deadMega:
		e := (*abi.MegaEntry)(v.Addr().UnsafePointer())
		if e.Shape == 0 {
			return
		}
		number := func(id uint32, at string) {
			if s := w.r.shapeByID(id); s == nil {
				w.note(at, "the number of a shape that is gone")
			} else {
				w.shape(s, at)
			}
		}
		number(e.Shape, at+".Shape")
		switch {
		case e.Index&abi.MegaNear != 0:
			w.ref(heap.Ref(uint32(e.Next)), at+".Next")
			number(uint32(e.Next>>32), at+".Next")
		case e.Index&abi.MegaCell != 0:
			if e.Index&abi.MegaAbsent == 0 {
				w.ref(heap.Ref(e.Next), at+".Next")
			}
		case e.Index&abi.MegaFar != 0:
			if e.Next != 0 {
				w.shape(*(**shape)(unsafe.Pointer(&e.Next)), at+".Next")
			}
			for _, id := range (*abi.MegaChain)(e.Chain) {
				if id == 0 {
					break
				}
				number(id, at+".Chain")
			}
		}
		return
	}
	if t == deadLater {
		v = laterNow(v)
	}
	switch v.Kind() {
	case reflect.Interface:
		if !v.IsNil() {
			w.inside(v.Elem(), at)
		}
	case reflect.Pointer:
		w.pointer(v, at)
	case reflect.Slice:
		if v.Len() != 0 {
			k := deadSeen{v.UnsafePointer(), t, v.Len()}
			if w.seen[k] {
				return
			}
			w.seen[k] = true
			for i := range v.Len() {
				w.value(v.Index(i), at+"[]")
			}
		}
	case reflect.Array:
		for i := range v.Len() {
			w.value(v.Index(i), at+"[]")
		}
	case reflect.Map:
		for it := v.MapRange(); it.Next(); {
			w.inside(it.Key(), at+"{key}")
			w.inside(it.Value(), at+"{}")
		}
	case reflect.Struct:
		for i := range v.NumField() {
			f := t.Field(i)
			if deadFields[t.Name()+"."+f.Name] {
				continue
			}
			w.value(v.Field(i), deadPath(at, t, f.Name))
		}
	}
}

// laterNow is a copy of the RegLater v, made with its lock held. The process's
// freezing worker and another runtime of the program may write a function's at
// any time, but under that lock alone; and what they put there -- a block of
// frozen bodies, compiled code -- is whole before, and never written after, so
// that it is read without.
func laterNow(v reflect.Value) reflect.Value {
	l := reflect.NewAt(deadLater, v.Addr().UnsafePointer()).Elem()
	now := reflect.New(deadLater).Elem()
	mu := l.FieldByName("mu").Addr().UnsafePointer()
	(*sync.Mutex)(mu).Lock()
	defer (*sync.Mutex)(mu).Unlock()
	now.Set(l)
	return now
}

// inside is value for what is not addressable: a map's or an interface's.
func (w *deadWalk) inside(v reflect.Value, at string) {
	if v.Kind() == reflect.Pointer {
		w.pointer(v, at)
		return
	}
	if mayName(v.Type()) {
		w.value(v, at)
	}
}

// deadPath is field name of type t reached by the path at: the type and the
// field where the type has a name, so that a path does not grow with the
// depth of a list or a tree.
func deadPath(at string, t reflect.Type, name string) string {
	if t.Name() != "" {
		if parts := strings.Split(at, "|"); len(parts) > 5 {
			at = strings.Join(parts[len(parts)-5:], "|")
		}
		return at + "|" + t.Name() + "." + name
	}
	return at + "." + name
}

// deadNamesAsked has every runtime a test of the package makes looked
// through as the test ends (docs/tools.md): some 60 ms each.
var deadNamesAsked = os.Getenv("QUICKJS_VM_DEADNAMES") != ""

func init() {
	if !deadNamesAsked {
		return
	}
	testRuntimeMade = append(testRuntimeMade, func(tb testing.TB, r *Runtime) {
		tb.Cleanup(func() {
			if tb.Failed() || r.stack == nil || r.heapClosed || r.heap.Broken() || r.Running() || !r.heap.Poisons() {
				return
			}
			checkDeadNames(tb, r)
		})
	})
}

// checkDeadNames fails tb for each place of r's that names what a major
// collection made now has freed.
func checkDeadNames(tb testing.TB, r *Runtime) {
	tb.Helper()
	collectApart(r)
	for _, name := range deadNames(r) {
		tb.Errorf("%s", name)
	}
}

// TestNoDeadNames: what the runtime keeps in Go's memory -- caches, learned
// feedback, compiled code's records, tables of layouts -- names nothing that a
// major collection has freed: whatever is allocated in its place would be
// taken for it. Each program fills what it can of that, and its objects
// and functions are let go of by the collection.
func TestNoDeadNames(t *testing.T) {
	t.Parallel()
	for _, c := range deadNameModes {
		for _, s := range [][2]string{
			{"class_order", "classOrder()"}, {"param_names", "paramNames()"}, {"typed_iterate", "typedIterate()"},
		} {
			t.Run(c.name+"/"+s[0], func(t *testing.T) {
				t.Parallel()
				cfg := c.cfg.withNative(true)
				cfg.test = &testConfig{heapChecks: &heap.Checks{Poison: true}}
				r := newTestRuntime(t, cfg)
				t.Cleanup(func() { r.Close() })
				if c.setUp != nil {
					c.setUp(r)
				}
				// A turn's caches go with it, so that a program looks from
				// inside its own.
				look := r.NewFunction("look", 0, func(r *Runtime, _ Value, _ []Value) (Value, error) {
					checkDeadNames(t, r)
					return Undefined, nil
				})
				if err := r.SetProp(Obj(r.Global()), r.Intern("look"), look); err != nil {
					t.Fatal(err)
				}
				scriptAnswers(t, r, s[0], s[1], false)
				checkDeadNames(t, r)
				for _, src := range []string{"{" + megaSource + "; deep(3); look() }", deadAdditions} {
					for range 2 {
						if _, err := r.Run(compileForTest(t, src)); err != nil {
							t.Fatal(err)
						}
						checkDeadNames(t, r)
					}
				}
			})
		}
	}
}

// deadAdditions adds a property to objects of twelve layouts, which it keeps
// an object of each of, and to none of those the additions lead to.
const deadAdditions = `
	var Made = class {}, kept = [];
	function made(k) { const o = new Made(); for (let j = 0; j < k; j++) o['a' + j] = j; return o }
	function put(o, v) { for (let i = 0; i < 2; i++) v += i; o.x = v; return o }
	function warm(n) { let s = 0; for (let i = 0; i < n; i++) for (let k = 11; k >= 0; k--) s += put(made(k), i).x; return s }
	for (let k = 0; k < 12; k++) kept.push(made(k));
	warm(300);
	look()`

// deadNameModes are the runtimes TestNoDeadNames runs its programs in.
var deadNameModes = []struct {
	name  string
	cfg   Config
	setUp func(r *Runtime)
}{{name: "interpreter"}}
