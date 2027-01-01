package vm

import (
	"fmt"
	"runtime"
	"testing"
)

// A layout keeps a transition for each key its objects have gone on with,
// a root's as any other's, and counts those to layouts something keeps --
// a cache, code, a program -- against maxShapeFanout: past them an object's
// next layout is its own. A layout no cache keeps is not counted, before or
// after a sweep, which drops it while its objects alone hold it. A layout
// of one key had kept 64 past it, and every transition had counted.
func TestShapeFanout(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{})
	defer r.Close()
	parsed := func(text string) Object {
		t.Helper()
		v, _, err := r.parseJSON(text, false, 0, 0)
		if err != nil {
			t.Fatal(err)
		}
		return v.Object()
	}
	// The root has transitions of its own from the start, and room for these.
	for i := range 1000 {
		if o := parsed(fmt.Sprintf(`{"first%d":1}`, i)); r.objShape(o).unique {
			t.Fatalf("object %d has a layout of its own", i)
		}
	}
	// Layouts no cache keeps fill no fanout: twice maxShapeFanout out of
	// {then}, all shared.
	for i := range 2 * maxShapeFanout {
		if o := parsed(fmt.Sprintf(`{"then":1,"second%d":2}`, i)); r.objShape(o).unique {
			t.Fatalf("object %d past the first key has a layout of its own", i)
		}
	}
	// maxShapeFanout kept out of {also}, as a cache keeps each it reads.
	shared := 0
	for i := range 2 * maxShapeFanout {
		if o := parsed(fmt.Sprintf(`{"also":1,"second%d":2}`, i)); !r.objShape(o).unique {
			shared++
			r.rememberObj(o)
		}
	}
	if shared != maxShapeFanout {
		t.Errorf("%d kept layouts shared past the first key, want %d", shared, maxShapeFanout)
	}
}

// A layout's transitions to layouts something keeps are counted against
// maxShapeFanout while those layouts live, a sweep's weak ones among them,
// and not once they are collected: the sweep had made every transition weak
// and counted none, so that each sweep let a layout have maxShapeFanout
// more, and which objects had layouts of their own was the sweeps' timing.
// A layout only its objects hold is dropped by the sweep and counted at no
// time; an object of it found again by a cache moves to the layout the tree
// holds for its keys, which the next object of those keys has.
func TestShapeFanoutCountsWhatLives(t *testing.T) {
	// Serial: forces collections (runtime.GC, liveShapes), each of every
	// running test's heap.
	r := newTestRuntime(t, Config{})
	defer r.Close()
	parsed := func(text string) Object {
		t.Helper()
		v, _, err := r.parseJSON(text, false, 0, 0)
		if err != nil {
			t.Fatal(err)
		}
		return v.Object()
	}
	kept := make([]Object, 0, maxShapeFanout)
	for i := range maxShapeFanout {
		o := parsed(fmt.Sprintf(`{"lead":1,"kept%d":2}`, i))
		if r.objShape(o).unique {
			t.Fatalf("object %d has a layout of its own", i)
		}
		r.rememberObj(o)
		kept = append(kept, o)
	}
	// One no cache keeps, which the sweep drops: its layout counts nowhere,
	// and its keys' next object has the layout the tree makes again.
	lone := parsed(`{"solo":1,"lone":2}`)
	sweepShapes[struct{}](r.shapes)
	if r.objShape(lone).marks&shapeDropped == 0 {
		t.Errorf("a layout no cache keeps, which no second object took, kept by the sweep")
	}
	again := parsed(`{"solo":1,"lone":3}`)
	if r.objShape(again).unique || r.objShape(again) == r.objShape(lone) || canonicalShape[struct{}](r.objShape(lone)) != r.objShape(again) {
		t.Errorf("the next object of a dropped layout's keys: layout %p, unique %v; the dropped one's %p, holding %p",
			r.objShape(again), r.objShape(again).unique, r.objShape(lone), canonicalShape[struct{}](r.objShape(lone)))
	}
	if r.rememberObj(lone); r.objShape(lone) != r.objShape(again) {
		t.Errorf("an object of a dropped layout kept by a cache: layout %p, want %p", r.objShape(lone), r.objShape(again))
	}
	if o := parsed(`{"lead":1,"past":2}`); !r.objShape(o).unique {
		t.Errorf("a transition past %d that live, weak after a sweep, has a shared layout", maxShapeFanout)
	}
	// Each one an object of them takes again is counted as it was.
	if o := parsed(`{"lead":1,"kept7":3}`); r.objShape(o) != r.objShape(kept[7]) {
		t.Errorf("an object of a layout a sweep made weak has another")
	}
	if o := parsed(`{"lead":1,"past2":2}`); !r.objShape(o).unique {
		t.Errorf("a transition past %d, one taken again since the sweep, has a shared layout", maxShapeFanout)
	}
	runtime.KeepAlive(kept)
	kept = nil
	liveShapes(r)
	// What still lives of them -- the layouts JSON.parse keeps as its
	// guesses -- a few.
	lead := r.objShape(parsed(`{"lead":1}`))
	left := int(lead.keptOut)
	if left > 2 {
		t.Errorf("%d transitions out of {lead} counted once their objects were collected", left)
	}
	shared := 0
	for i := range maxShapeFanout {
		if o := parsed(fmt.Sprintf(`{"lead":1,"new%d":2}`, i)); !r.objShape(o).unique {
			shared++
			r.rememberObj(o)
		}
	}
	if shared != maxShapeFanout-left {
		t.Errorf("%d of %d shared once the layouts before were collected, %d left", shared, maxShapeFanout, left)
	}
}
