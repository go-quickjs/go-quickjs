//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/heap"
)

// watchOf is the protector o's layout names, or nil.
func watchOf(r *Runtime, o Object) *elemsWatch {
	if s := r.objShape(o); s != nil && s.side != nil {
		return s.side.elems
	}
	return nil
}

// collections are the ways a test has its heap collected twice: what is made
// by then is old, and then what is let go of is freed.
var collections = map[string]func(h *heap.Heap){
	"minor": func(h *heap.Heap) { h.CollectMinor() },
	"major": func(h *heap.Heap) { h.CollectMajor() },
	"steps": func(h *heap.Heap) { h.RequestMark(); h.Safepoint(); h.RequestMark(); h.Safepoint() },
}

// A layout's side visits the objects it names: a realm's Array.prototype is
// there as long as its Object.prototype is, whose layout names both while they
// are watched, whether the layout is the one they were first watched on or one
// given since; and an index on the one that is kept ends the watch of both,
// which neither names then.
func TestASidesObjectsAreKept(t *testing.T) {
	t.Parallel()
	for heapName, checks := range cursorHeaps {
		for how, collect := range collections {
			for _, moved := range []bool{false, true} {
				name := heapName + "/" + how + "/in place"
				if moved {
					name = heapName + "/" + how + "/new layout"
				}
				t.Run(name, func(t *testing.T) {
					t.Parallel()
					c := checks
					if how == "steps" && c.heapSteps == nil {
						c.heapSteps = &heap.StepMode{On: true, Small: true, Every: 1, Objects: 50, Hold: 3}
					}
					r := newTestRuntime(t, Config{test: &c})
					op := keptPrototype(t, r, moved, collect)
					for range 3 {
						collectBelow(r, func() { collect(r.heap) })
						stressRun(t, r, `for (let i = 0; i < 300; i++) ({ i, l: [i] }); 1`)
					}
					w := watchOf(r, op)
					if w == nil || w.op != op || r.objFlags(op)&objElemsWatched == 0 {
						t.Fatal("the prototype that is kept is not watched")
					}
					if !r.heap.IsLive(heap.Ref(w.ap)) ||
						r.objFlags(w.ap)&objElemsWatched == 0 || watchOf(r, w.ap) != w || r.objProto(w.ap) != op {
						t.Fatal("the other object that its layout's side names is not there")
					}
					stressRun(t, r, `op[0] = 1; 1`)
					if (r.objFlags(op)|r.objFlags(w.ap))&objElemsWatched != 0 || watchOf(r, op) != nil || watchOf(r, w.ap) != nil {
						t.Error("an index does not end the watch of both")
					}
				})
			}
		}
	}
}

// keptPrototype is another realm's Object.prototype, the global op, without a
// key of its own: nothing else of the realm is kept but by what its layout
// names. With moved, a collection has been at the realm and its layout is
// another than it was watched on.
//
//go:noinline
func keptPrototype(t *testing.T, r *Runtime, moved bool, collect func(*heap.Heap)) Object {
	re := r.NewRealm()
	op := re.proto.object
	if err := r.SetProp(Obj(r.Global()), r.Intern("op"), Obj(op)); err != nil {
		t.Fatal(err)
	}
	first := r.objShape(op)
	if moved {
		for range 2 {
			collectBelow(r, func() { collect(r.heap) })
		}
		first.marks |= shapeSeen
	}
	if got := stressRun(t, r, `for (const k of Reflect.ownKeys(op)) delete op[k]; String(Reflect.ownKeys(op).length)`); got != "0" {
		t.Fatalf("%s keys are left", got)
	}
	if now := r.objShape(op); (now != first) != moved {
		t.Fatalf("the layout is another: %v, want %v", now != first, moved)
	}
	return op
}

// A layout's side visits what it is given while a mark in steps is open that
// has been at the layout, and not at the object.
func TestASidesObjectsGivenLate(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{test: &testConfig{heapChecks: &heap.Checks{Poison: true},
		heapSteps: &heap.StepMode{On: true, Every: 1, Objects: 1 << 20, Hold: 1000}}})
	noGoCycles(t, r)
	stressRun(t, r, `var op = Object.create(null); op.x = 1; var late = { __proto__: op, y: 1 }; 1`)
	global := func(name string) Object {
		v, err := r.GetProp(Obj(r.Global()), r.Intern(name))
		if err != nil {
			t.Fatal(err)
		}
		return v.Object()
	}
	op := global("op")
	keptShape[struct{}](r, op)
	// What is not of op, so that no stack names the object.
	hidden := ^global("late")
	keptShape[struct{}](r, ^hidden)
	opened := r.heap.Steps().Opened
	collectBelow(r, r.heap.CollectMajor)
	stressRun(t, r, `late = undefined; 1`)
	for range 3 {
		collectBelow(r, r.heap.CollectMinor)
	}
	if !r.heap.MarkOpen() || r.heap.Steps().Opened != opened+1 {
		t.Fatalf("no mark is open, or not the first: %+v", r.heap.Steps())
	}
	watchThese(r, ^hidden, op)
	collectBelow(r, func() { r.heap.RequestMark(); r.heap.Safepoint() })
	if r.heap.MarkOpen() {
		t.Fatal("the mark is not ended")
	}
	if w := watchOf(r, op); w == nil || w.ap != ^hidden || !r.heap.IsLive(heap.Ref(w.ap)) || watchOf(r, w.ap) != w {
		t.Fatal("the object that the layout's side was given is not there")
	}
}

// watchThese has the running realm's protector be that of ap and op.
//
//go:noinline
func watchThese(r *Runtime, ap, op Object) {
	was := r.proto
	r.proto.array, r.proto.object = ap, op
	r.armElemsWatch()
	r.proto = was
}
