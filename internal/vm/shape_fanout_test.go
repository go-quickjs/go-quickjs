package vm

import (
	"fmt"
	"runtime"
	"testing"
)

// A layout keeps a transition for each key its objects have gone on with,
// up to maxShapeFanout, a root's as any other's: past them an object's
// next layout is its own. A layout of one key had kept 64 past it.
func TestShapeFanout(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{})
	defer r.Close()
	parsed := func(text string) *Object {
		t.Helper()
		v, _, err := r.parseJSON(text, false, nil)
		if err != nil {
			t.Fatal(err)
		}
		return v.Object()
	}
	// The root has transitions of its own from the start, and room for these.
	for i := range 1000 {
		if o := parsed(fmt.Sprintf(`{"first%d":1}`, i)); o.shape.unique {
			t.Fatalf("object %d has a layout of its own", i)
		}
	}
	// maxShapeFanout transitions out of {then}.
	shared := 0
	for i := range 2 * maxShapeFanout {
		if o := parsed(fmt.Sprintf(`{"then":1,"second%d":2}`, i)); !o.shape.unique {
			shared++
		}
	}
	if shared != maxShapeFanout {
		t.Errorf("%d layouts shared past the first key, want %d", shared, maxShapeFanout)
	}
}

// A layout's transitions are counted against maxShapeFanout while their
// layouts live, a sweep's weak ones among them, and not once they are
// collected: the sweep had made every transition weak and counted none, so
// that each sweep let a layout have maxShapeFanout more, and which objects
// had layouts of their own was the sweeps' timing.
func TestShapeFanoutCountsWhatLives(t *testing.T) {
	// Serial: forces collections (runtime.GC, liveShapes), each of every
	// running test's heap.
	r := newTestRuntime(t, Config{})
	defer r.Close()
	parsed := func(text string) *Object {
		t.Helper()
		v, _, err := r.parseJSON(text, false, nil)
		if err != nil {
			t.Fatal(err)
		}
		return v.Object()
	}
	kept := make([]*Object, 0, maxShapeFanout)
	for i := range maxShapeFanout {
		o := parsed(fmt.Sprintf(`{"lead":1,"kept%d":2}`, i))
		if o.shape.unique {
			t.Fatalf("object %d has a layout of its own", i)
		}
		kept = append(kept, o)
	}
	sweepShapes[struct{}](r.shapes)
	if o := parsed(`{"lead":1,"past":2}`); !o.shape.unique {
		t.Errorf("a transition past %d that live, weak after a sweep, has a shared layout", maxShapeFanout)
	}
	// Each one an object of them takes again is counted as it was.
	if o := parsed(`{"lead":1,"kept7":3}`); o.shape != kept[7].shape {
		t.Errorf("an object of a layout a sweep made weak has another")
	}
	if o := parsed(`{"lead":1,"past2":2}`); !o.shape.unique {
		t.Errorf("a transition past %d, one taken again since the sweep, has a shared layout", maxShapeFanout)
	}
	runtime.KeepAlive(kept)
	kept = nil
	liveShapes(r)
	// What still lives of them -- the layouts JSON.parse keeps as its
	// guesses -- a few.
	lead := parsed(`{"lead":1}`).shape
	left := lead.transitions()
	if left > 2 {
		t.Errorf("%d transitions out of {lead} counted once their objects were collected", left)
	}
	shared := 0
	for i := range maxShapeFanout {
		if o := parsed(fmt.Sprintf(`{"lead":1,"new%d":2}`, i)); !o.shape.unique {
			shared++
		}
	}
	if shared != maxShapeFanout-left {
		t.Errorf("%d of %d shared once the layouts before were collected, %d left", shared, maxShapeFanout, left)
	}
}
