package vm

import (
	"fmt"
	"testing"
)

// A layout keeps a transition for each key its objects have gone on with,
// a root's as any other's, and counts those to layouts something keeps --
// a cache, code, a program -- against maxShapeFanout: past them an object's
// next layout is its own. A layout no cache keeps is not counted. A layout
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
// maxShapeFanout while those layouts live, and not once a major collection has
// found them dead (letGo).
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
	run := func(src string) {
		t.Helper()
		if _, err := r.Run(compileForTest(t, src)); err != nil {
			t.Fatal(err)
		}
	}
	run(fmt.Sprintf(`var kept = []; for (var i = 0; i < %d; i++) kept.push(JSON.parse('{"lead":1,"kept' + i + '":2}'))`, maxShapeFanout))
	for i, v := range r.objElems(globalObject(r, "kept")) {
		if r.objShape(v.Object()).unique {
			t.Fatalf("object %d has a layout of its own", i)
		}
		r.rememberObj(v.Object())
	}
	r.heap.CollectMajor()
	if o := parsed(`{"lead":1,"past":2}`); !r.objShape(o).unique {
		t.Errorf("a transition past %d that live has a shared layout", maxShapeFanout)
	}
	// One an object of them takes again is counted once.
	if o := parsed(`{"lead":1,"kept7":3}`); r.objShape(o) != r.objShape(r.objElems(globalObject(r, "kept"))[7].Object()) {
		t.Errorf("an object of a layout that lived through a collection has another")
	}
	if o := parsed(`{"lead":1,"past2":2}`); !r.objShape(o).unique {
		t.Errorf("a transition past %d, one taken again since the collection, has a shared layout", maxShapeFanout)
	}
	run(`kept = 0`)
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
