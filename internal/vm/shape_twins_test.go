package vm

import (
	"fmt"
	"slices"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/heap"
)

// Every runtime the tests make has its layouts looked at after each full
// collection (checkShapeTwins).
func init() {
	testRuntimeMade = append(testRuntimeMade, func(_ testing.TB, r *Runtime) {
		if r == nil || r.heap == nil {
			return
		}
		after := r.heap.OnAfterMajor
		r.heap.OnAfterMajor = func(m heap.MemoryStats) {
			if after != nil {
				after(m)
			}
			if err := r.checkShapeTwins(); err != nil {
				panic(err)
			}
		}
	})
}

// checkShapeTwins says where two layouts that live are the transition out of
// one by one edge, either dropped by no sweep: the objects of the two, made
// alike, miss each other's caches. And where a layout's index does not give
// one of its keys its place: a lookup in an object of it misses the key. A
// unique layout no object has is not asked: its object left it, for a layout
// that took the index with it and writes in it from then on (shapeAdded), and
// a cache alone may name it still.
func (r *Runtime) checkShapeTwins() error {
	type transition struct {
		from *shape
		by   shapeEdge
	}
	made := map[transition]*shape{}
	for _, s := range r.shapeTable {
		if s == nil || s.recordDead {
			continue
		}
		if s.index != nil {
			for i, k := range s.keys[:s.n] {
				if k.flags&propDeleted != 0 {
					continue
				}
				if at, ok := s.index.slots.get(k.key); (!ok || at != int32(i)) && (!s.unique || r.shapeInUse(s)) {
					return fmt.Errorf("vm: the index of layout %p (unique %v, borrowed %v) has key %v, its %dth, at %d (%v)", s, s.unique, s.borrowed, k.key, i, at, ok)
				}
			}
		}
		if s.unique || s.loose || s.parent == nil || s.marks&shapeDropped != 0 {
			continue
		}
		tr := transition{s.parent, shapeEdge{s.key, s.flags}}
		if twin := made[tr]; twin != nil {
			return fmt.Errorf("vm: layouts %p and %p both grew from %p by key %v, flags %d; its first transition %p, %d past it", twin, s, s.parent, s.key, s.flags, s.parent.next, len(s.parent.more))
		}
		made[tr] = s
	}
	return nil
}

// shapeInUse says whether an object the runtime reaches has layout s.
func (r *Runtime) shapeInUse(s *shape) (found bool) {
	r.shapes.walks++
	m := &memoryMeter{epoch: r.shapes.walks}
	m.visit = func(o Object) { found = found || r.objShape(o) == s }
	m.walk(r)
	return found
}

// shapesOf runs each of srcs, a script of its own, so that no site of one
// remembers a layout through the next, and gives the layouts of the objects of
// the array the last returns. The scripts have collect, a full collection that reads no
// stack: a word another test's runtime left there names the same place in this one's heap,
// where its first objects lie as that one's do.
func shapesOf(t *testing.T, r *Runtime, srcs ...string) (shapes []*shape) {
	t.Helper()
	if err := r.SetProp(Obj(r.Global()), r.Intern("collect"), r.NewFunction("collect", 0, func(r *Runtime, _ Value, _ []Value) (Value, error) {
		collectApart(r)
		return Undefined, nil
	})); err != nil {
		t.Fatal(err)
	}
	var v Value
	for _, src := range srcs {
		var err error
		if v, err = r.Run(compileForTest(t, src)); err != nil {
			t.Fatal(err)
		}
	}
	for _, e := range r.objElems(keepValue(t, r, v).Object()) {
		shapes = append(shapes, r.objShape(e.Object()))
	}
	if err := r.checkShapeTwins(); err != nil {
		t.Error(err)
	}
	return shapes
}

// clearCalls writes over the stack slots and Go frames the calls before it
// left, in a script.
const clearCalls = `function away() { for (var i = 0; i < 20; i++) { (function (a, b, c, d) { return [a, {}, {}, {}] })(i, i, i, i); collect() } }
`

// A layout whose first transition's shape a collection found dead keeps the
// others: the next object given one of their keys has the layout those that
// live have. The first of them taken again is the first from then on
// (takeAgain), which the room an outgrown object's next ones are given
// follows (outgrowProps). It had been
// found by no lookup, and the object was given a twin of it.
func TestFirstTransitionDies(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{})
	defer r.Close()
	s := shapesOf(t, r, clearCalls+`
		var P = {z: 1}, keep = [];
		(function () { for (var i = 0; i < 3; i++) { var o = Object.create(P); o["a" + 0] = 1 } })();
		(function () { for (var k of ["b0", "c0", "d0"]) { var o = Object.create(P); o[k] = 2; keep.push(o) } })();
`, `away()`, `
		(function () { for (var k of ["b0", "c0", "d0", "a0"]) { var o = Object.create(P); o[k] = 3; keep.push(o) } })();
		keep`)
	for i, k := range []string{"b0", "c0", "d0"} {
		if s[i] != s[i+3] {
			t.Errorf("an object given %s after a collection has layout %p, the one that lived through it %p, of parents %p and %p", k, s[i+3], s[i], s[i+3].parent, s[i].parent)
		}
	}
	p := s[0].parent
	if p.next != s[0] || p.more[shapeEdge{s[0].key, s[0].flags}.word()] != nil {
		t.Errorf("the first transition is %p, want %p, the first taken since, and no other of its key", p.next, s[0])
	}
	if got := 1 + len(p.more); p.next == nil || got != 4 {
		t.Errorf("%d transitions out of the root, want 4", got)
	}
}

// A unique layout an object left after a cache saw it is no fault where the
// index says otherwise, which went with the object to its next layout; of the
// layout the object has it is one.
func TestIndexOfALayoutLeft(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{})
	defer r.Close()
	v, err := r.Run(compileForTest(t, `var o = {}; for (var i = 0; i < 40; i++) o["k" + i] = i; delete o.k3; o.k40 = 40; o`))
	if err != nil {
		t.Fatal(err)
	}
	o := keepValue(t, r, v).Object()
	left, key := r.objShape(o), r.atoms.intern("k7")
	if !left.unique || left.index == nil || left.borrowed {
		t.Fatalf("the object's layout is unique %v, borrowed %v, index %v: want one with an index of its own", left.unique, left.borrowed, left.index != nil)
	}
	next := newUniqueShape(left.tree, left.proto, slices.Clone(left.keys[:left.n]), left.index)
	r.objSetShape(o, next)
	h := r.head(o)
	r.objTombstone(o, h, r.headShape(h), r.objFindOwn(o, key))
	if at, ok := left.index.slots.get(key); ok {
		t.Fatalf("the index has the deleted key at %d still", at)
	}
	if err := r.checkShapeTwins(); err != nil {
		t.Errorf("a layout its object left: %v", err)
	}
	has := r.objShape(o)
	last := has.keys[has.n-1].key
	at, _ := has.index.slots.get(last)
	has.index.slots.del(last)
	if err := r.checkShapeTwins(); err == nil {
		t.Error("the layout the object has lacks a key in its index: no fault found")
	}
	has.index.add(last, at)
	if err := r.checkShapeTwins(); err != nil {
		t.Error(err)
	}
}

// The transition by the key of an object's record of its index keys is found
// where it becomes the first, and as the others are.
func TestFirstTransitionDiesBeforeARecords(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{})
	defer r.Close()
	s := shapesOf(t, r, clearCalls+`
		var P = {z: 1}, keep = [];
		(function () { for (var i = 0; i < 3; i++) { var o = Object.create(P); o["a" + 0] = 1 } })();
		(function () { for (var i = 0; i < 2; i++) { var o = Object.create(P); o[1e6] = i; o[5] = i; keep.push(o) } })();
`, `away()`, `
		(function () { var o = Object.create(P); o[1e6] = 3; o[5] = 3; keep.push(o) })();
		keep`)
	if s[0] != s[1] || s[0] != s[2] {
		t.Errorf("objects of two index keys have layouts %p, %p and, after a collection, %p", s[0], s[1], s[2])
	}
	if p := s[0].parent; p.next != nil && (p.next != s[0] || p.nextEdge() != recordEdge) || p.recordChild() != s[0] {
		t.Errorf("the root's first transition is %p by %v, by a record %p; want none or %p by %v", p.next, p.nextEdge(), p.recordChild(), s[0], recordEdge)
	}
}

// An object that left its layout by a delete looks its keys up in that
// layout's index, which it shares with the one it grew from: once a
// collection has found the layouts it left dead, the one they grew from gives
// another key their place in an index of its own.
func TestFirstTransitionDiesOfABorrowedIndex(t *testing.T) {
	t.Parallel()
	for _, native := range []bool{false, true} {
		r := newTestRuntime(t, Config{}.withNative(native))
		s := shapesOf(t, r, clearCalls+`
			function base() { var o = JSON.parse('{"k0":0,"k1":1,"k2":2,"k3":3,"k4":4,"k5":5,"k6":6,"k7":7,"k8":8,"k9":9,"k10":10}'); return o }
			var keep = [base(), base()];
			(function () { var o = keep[1]; o["x" + 0] = "x"; o["y" + 0] = "y"; delete o.k3 })();
`, `away()`, `
			(function () { var o = base(); o["y" + 0] = "other"; o["x" + 0] = "last"; keep.push(o) })();
			keep`)
		if !s[1].unique || !s[1].borrowed || s[1].index != s[0].index || s[2].parent.parent != s[0] {
			t.Fatalf("native %v: the object with a key deleted: unique %v, borrowed %v, its index the parent's %v; the last grew from the parent %v",
				native, s[1].unique, s[1].borrowed, s[1].index == s[0].index, s[2].parent.parent == s[0])
		}
		for i, want := range []string{
			`{"k0":0,"k1":1,"k2":2,"k3":3,"k4":4,"k5":5,"k6":6,"k7":7,"k8":8,"k9":9,"k10":10}undefinedundefined`,
			`{"k0":0,"k1":1,"k2":2,"k4":4,"k5":5,"k6":6,"k7":7,"k8":8,"k9":9,"k10":10,"x0":"x","y0":"y"}xy`,
			`{"k0":0,"k1":1,"k2":2,"k3":3,"k4":4,"k5":5,"k6":6,"k7":7,"k8":8,"k9":9,"k10":10,"y0":"other","x0":"last"}lastother`,
		} {
			v, err := r.Run(compileForTest(t, fmt.Sprintf(`JSON.stringify(keep[%d]) + keep[%d]["x" + 0] + keep[%d]["y" + 0]`, i, i, i)))
			if err != nil {
				t.Fatal(err)
			}
			if got := r.strGo(v.String()); got != want {
				t.Errorf("native %v: object %d is %s, want %s", native, i, got, want)
			}
		}
		r.Close()
	}
}
