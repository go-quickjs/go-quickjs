package vm

import (
	"sync/atomic"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/heap"
)

// dropRuntime is a runtime holding o, an object JSON.parse made of a
// layout no cache keeps and no second object took, which a sweep has
// dropped: a parse before it took the root's first transition, which a
// sweep keeps.
func dropRuntime(t *testing.T, src string) (*Runtime, Object) {
	t.Helper()
	r := newTestRuntime(t, Config{}.withNative(false))
	t.Cleanup(r.Close)
	if _, err := r.Run(compileForTest(t, `var warm = JSON.parse('{"warm":1}'); var o = JSON.parse('{"q1":1,"uniq":2}'); `+src)); err != nil {
		t.Fatal(err)
	}
	o := globalObject(r, "o")
	sweepShapes[struct{}](r.shapes)
	if r.objShape(o).marks&shapeDropped == 0 {
		t.Fatalf("the sweep kept o's layout")
	}
	return r, o
}

// Each place that keeps an object's layout moves the object off a layout a
// sweep dropped first, to the layout the tree holds for its keys, so that
// no cache keeps a dropped layout (undrop, rememberObj): the in operator's
// cache, for-in's start, a read's and a write's caches, a read found on a
// prototype, a dictionary's read found on its prototype, and a
// constructor's prototype slot. Under the check tag (quickjs_shapecheck) a
// dropped layout kept panics.
func TestShapeDropMovesBeforeKeeping(t *testing.T) {
	t.Parallel()
	for _, c := range []struct{ name, before, use string }{
		{"in", ``, `"q1" in o`},
		{"for-in", ``, `var n = 0; for (var k in o) n++; n`},
		{"read", ``, `o.q1`},
		{"write", ``, `o.q1 = 5`},
		{"add", ``, `o.more = 5`},
		{"prototype read", `var c = Object.create(o);`, `c.q1`},
		{"dictionary's prototype read", `var d = Object.create(o); for (var i = 0; i < 40; i++) d["k" + i] = i; delete d.k3;`, `d.q1`},
		{"constructor", `var F = function () {}; F.prototype = {};`, `new F(); new F()`},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			src := c.before
			r, o := dropRuntime(t, src)
			if c.name == "constructor" {
				// The constructor of a layout a sweep dropped.
				r2 := newTestRuntime(t, Config{}.withNative(false))
				defer r2.Close()
				if _, err := r2.Run(compileForTest(t, `JSON.parse('{"warm":1}'); var F = function () {}; F.extra = JSON.parse('{"q1":1}').q1; F.uniq = 2`)); err != nil {
					t.Fatal(err)
				}
				f := globalObject(r2, "F")
				sweepShapes[struct{}](r2.shapes)
				dropped := r2.objShape(f).marks&shapeDropped != 0
				if _, err := r2.Run(compileForTest(t, c.use)); err != nil {
					t.Fatal(err)
				}
				if r2.objShape(f).marks&shapeDropped != 0 {
					t.Errorf("new F: F's layout dropped (dropped before: %v)", dropped)
				}
				return
			}
			if _, err := r.Run(compileForTest(t, c.use)); err != nil {
				t.Fatal(err)
			}
			if r.objShape(o).marks&shapeDropped != 0 {
				t.Errorf("%s: o is still of the dropped layout", c.use)
			}
			again := JSONParse(t, r, `{"q1":1,"uniq":2}`)
			if c.name != "add" && r.objShape(o) != r.objShape(again) {
				t.Errorf("%s: o of layout %p, the next object of its keys %p", c.use, r.objShape(o), r.objShape(again))
			}
		})
	}
}

// JSONParse is text parsed in r.
func JSONParse(t *testing.T, r *Runtime, text string) Object {
	t.Helper()
	v, _, err := r.parseJSON(text, false, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	return v.Object()
}

// A write's cache keeps the layout its addition leads to (propCache.next),
// which the objects after the first take from it without asking the tree:
// a sweep keeps it, and an object given the key elsewhere has it. Not kept,
// the sweep had dropped it while the cache gave it on, and the tree made it
// again: two layouts of one keys, each given objects.
func TestShapeDropKeepsCacheTargets(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{}.withNative(false))
	defer r.Close()
	if _, err := r.Run(compileForTest(t, `
		function T() {}
		var first = new T(); first.b = 1
		function add(o) { o.a = 1; return o }
		var viaCache = [add(new T()), add(new T())]`)); err != nil {
		t.Fatal(err)
	}
	sweepShapes[struct{}](r.shapes)
	if _, err := r.Run(compileForTest(t, `
		viaCache.push(add(new T()))
		var elsewhere = new T(); elsewhere["a"] = 2`)); err != nil {
		t.Fatal(err)
	}
	cached := r.objElems(globalObject(r, "viaCache"))[2].Object()
	elsewhere := globalObject(r, "elsewhere")
	if r.objShape(cached) != r.objShape(elsewhere) || r.objShape(cached).marks&shapeDropped != 0 {
		t.Errorf("an addition through a write's cache after a sweep: layout %p (dropped %v); the same keys added elsewhere %p",
			r.objShape(cached), r.objShape(cached).marks&shapeDropped != 0, r.objShape(elsewhere))
	}
}

// A sweep keeps the shape a weak transition leaves, though nothing marks it
// and no transition it holds leads to a kept shape: dropped, the weak
// transition's shape, kept by a cache, had been orphaned, and the tree made
// its keys' layout again while it lived.
func TestShapeDropKeepsWeakTransitionsParents(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{}.withNative(false))
	defer r.Close()
	warm := r.objShape(JSONParse(t, r, `{"warm":1}`))
	kept := JSONParse(t, r, `{"p":1,"l":2}`)
	r.rememberObj(kept)
	leaf := r.objShape(kept)
	p := leaf.parent
	sweepShapes[struct{}](r.shapes)
	// p held again, unmarked and not the root's first transition, its
	// transition to the kept leaf weak.
	root := p.parent
	if transitionTo[struct{}](root, shapeEdge{warm.key, warm.flags}) != warm || transitionTo[struct{}](root, shapeEdge{p.key, p.flags}) != p {
		t.Fatalf("the root's transition to {p} is lost")
	}
	p.marks &^= shapeTaken
	sweepShapes[struct{}](r.shapes)
	if p.marks&shapeDropped != 0 {
		t.Fatalf("a sweep dropped the shape a weak transition to a kept one leaves")
	}
	if again := JSONParse(t, r, `{"p":3,"l":4}`); r.objShape(again) != leaf {
		t.Errorf("the next object of a kept layout's keys: layout %p, want %p", r.objShape(again), leaf)
	}
}

// A sweep run as an object is given a key keeps the shape it is given the
// key past, which nothing keeps yet: dropped, its key's layout had been
// made under a dropped shape, a second layout of the keys.
func TestShapeDropKeepsTheShapeExtended(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{}.withNative(false))
	defer r.Close()
	r.shapes.sweepEvery = 1
	r.shapes.sweepAt = r.shapes.count + 1
	if _, err := r.Run(compileForTest(t, `
		function make(i) { return i % 3 ? {p: i, q: 2} : {p: i, q: 2, r: 3} }
		var a = make(0), b = make(1), c = make(2), d = make(3), e = make(6)`)); err != nil {
		t.Fatal(err)
	}
	if a, d, e := globalObject(r, "a"), globalObject(r, "d"), globalObject(r, "e"); r.objShape(a) != r.objShape(d) || r.objShape(d) != r.objShape(e) {
		t.Errorf("objects of one literal under sweeps: layouts %p, %p, %p", r.objShape(a), r.objShape(d), r.objShape(e))
	}
}

// A dropped layout asked for again is put back only where its parent has no
// transition by its edge, held or weak: where the tree made its keys' layout
// again, and a sweep made that one weak, the object moves to it. Put back
// beside it, the two had both been given objects.
func TestShapeDropMovesToAWeakTwin(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{}.withNative(false))
	defer r.Close()
	warm := r.objShape(JSONParse(t, r, `{"warm":1}`))
	o := JSONParse(t, r, `{"q1":1,"uniq":2}`)
	sweepShapes[struct{}](r.shapes)
	if r.objShape(o).marks&shapeDropped == 0 {
		t.Fatalf("the sweep kept o's layout")
	}
	twin := JSONParse(t, r, `{"q1":3,"uniq":4}`)
	r.rememberObj(twin)
	sweepShapes[struct{}](r.shapes)
	// The root's first transition held again: the twin's transitions are
	// weak, past it.
	if transitionTo[struct{}](warm.parent, shapeEdge{warm.key, warm.flags}) != warm {
		t.Fatalf("the root's first transition is lost")
	}
	if r.rememberObj(o); r.objShape(o) != r.objShape(twin) {
		t.Errorf("an object of a dropped layout kept by a cache: layout %p, want its keys' %p", r.objShape(o), r.objShape(twin))
	}
}

// A sweep's next is due once as many shapes as it walked -- those it kept
// and those it dropped -- have been made since, and so at no more than
// twice the count it began at: after a sweep that drops 70,000 one-object
// layouts, whose objects a third of live, the next is due 70,000 shapes
// on, past the first sweep's count, where twice what it kept is not.
func TestShapeSweepPacing(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{}.withNative(false))
	defer r.Close()
	tr := r.shapes
	tr.sweepAt = maxShapes
	if _, err := r.Run(compileForTest(t, `var keep = []; for (var i = 0; i < 70000; i++) { var o = {}; o["k" + i] = i; if (i % 3 == 0) keep.push(o) }`)); err != nil {
		t.Fatal(err)
	}
	before, dropped := tr.count, tr.stats.Dropped
	sweepShapes[struct{}](tr)
	kept := tr.count
	dropped = tr.stats.Dropped - dropped
	walked := kept + dropped
	if dropped == 0 || kept == 0 || 2*kept >= firstSweep {
		t.Fatalf("the sweep of %d shapes kept %d and dropped %d", before, kept, dropped)
	}
	if want := min(max(kept+walked, firstSweep), maxShapes); tr.sweepAt != want || tr.sweepAt > 2*before {
		t.Errorf("next sweep at %d, want %d: kept %d, walked %d, of %d before", tr.sweepAt, want, kept, walked, before)
	}
}

// A sweep that drops the transition to a layout an object still has marks
// the layout's parent lent, as it does where it makes the transition weak:
// the dropped layout's keys extend its parent's in place, so that a layout
// added to the parent after the sweep copies them, not writes its key over
// the dropped one's.
func TestShapeDropLendsTheParent(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{}.withNative(false))
	defer r.Close()
	if _, err := r.Run(compileForTest(t, `var warm = JSON.parse('{"warm":1}'); var p1 = JSON.parse('{"q1":1,"q2":2,"q3":3}'), p2 = JSON.parse('{"q1":4,"q2":5,"q3":6}'); var o = JSON.parse('{"q1":1,"q2":2,"q3":3,"uniq":4}')`)); err != nil {
		t.Fatal(err)
	}
	o := globalObject(r, "o")
	sweepShapes[struct{}](r.shapes)
	p := r.objShape(o).parent
	if r.objShape(o).marks&shapeDropped == 0 || p == nil || p.marks&shapeDropped != 0 {
		t.Fatalf("the sweep kept o's layout, or dropped its parent")
	}
	if p.marks&shapeLent == 0 {
		t.Errorf("the parent of a dropped first transition is not lent")
	}
	v, err := r.Run(compileForTest(t, `var x = JSON.parse('{"q1":1,"q2":2,"q3":3,"other":5}'); JSON.stringify([o, x, Object.keys(o)])`))
	if err != nil {
		t.Fatal(err)
	}
	if got, want := r.strGo(v.String()), `[{"q1":1,"q2":2,"q3":3,"uniq":4},{"q1":1,"q2":2,"q3":3,"other":5},["q1","q2","q3","uniq"]]`; got != want {
		t.Errorf("after a layout added to the parent: %s, want %s", got, want)
	}
}

// A layout a sweep dropped, put back by what keeps it (reviveShape), goes
// back among its parent's transitions past the first, which stays the one
// the parent's objects first took, held again where it lives: the room's
// walk follows it (outgrowProps, firstTransition).
func TestShapeReviveKeepsTheFirst(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{}.withNative(false))
	defer r.Close()
	if _, err := r.Run(compileForTest(t, `var warm = JSON.parse('{"warm":1}'); var g1 = JSON.parse('{"q1":1,"g":1}'), g2 = JSON.parse('{"q1":2,"g":2}'); var o = JSON.parse('{"q1":1,"uniq":2}')`)); err != nil {
		t.Fatal(err)
	}
	o, g := globalObject(r, "o"), globalObject(r, "g1")
	f, first := r.objShape(o), r.objShape(g)
	p := f.parent
	if p == nil || first.parent != p || p.next != first {
		t.Fatalf("o's and g1's layouts: parents %p and %p, the first transition %p, g1's %p", p, first.parent, p.next, first)
	}
	sweepShapes[struct{}](r.shapes)
	if f.marks&shapeDropped == 0 || first.marks&shapeDropped != 0 || p.marks&shapeDropped != 0 {
		t.Fatalf("the sweep kept o's layout, or dropped g1's or their parent")
	}
	if _, err := r.Run(compileForTest(t, `o.q1`)); err != nil {
		t.Fatal(err)
	}
	if r.objShape(o) != f || f.marks&shapeDropped != 0 {
		t.Fatalf("o's layout not put back: %p (was %p), dropped %v", r.objShape(o), f, f.marks&shapeDropped != 0)
	}
	if p.next != first || p.firstTransition() != first || p.more[shapeEdge{f.key, f.flags}.word()] != f {
		t.Errorf("after o's layout put back: the first transition %p (read %p), g1's %p; o's among the others %v", p.next, p.firstTransition(), first, p.more[shapeEdge{f.key, f.flags}.word()] == f)
	}
}

// TestLayoutsAskForNoMark: that a sweep of the layouts is due, and no
// collection has run since the last, has nothing marked. What the layouts take
// is the heap's, which collects when it is due by that. A program among a
// million living objects had had all of them marked for every 49,152 layouts it
// made. Only a tree that is half full asks.
func TestLayoutsAskForNoMark(t *testing.T) {
	// Serial: the collector's percent: a cycle of Go's brings a collection too.
	holdCollector(t)
	// Of a heap that forces no collections, whatever the lane sets.
	r := newTestRuntime(t, Config{test: &testConfig{heapChecks: &heap.Checks{}, heapSteps: &heap.StepMode{}}}.withNative(false))
	defer r.Close()
	r.heap.SetMajorMinBytes(1 << 30) // none is due by growth
	tr := r.shapes
	sweepShapes[struct{}](tr)
	tr.sweepAt = tr.count + 100
	made, majors := tr.count, r.heap.MemoryStats().MajorGCs
	if _, err := r.Run(compileForTest(t, `for (let i = 0; i < 3000; i++) { const o = {}; o["k" + i] = i }`)); err != nil {
		t.Fatal(err)
	}
	if tr.stats.Sweeps == 1 && tr.count < made+3000 {
		t.Fatalf("%d layouts were made, want 3000", tr.count-made)
	}
	if n := r.heap.MemoryStats().MajorGCs - majors; n != 0 {
		t.Errorf("%d major collections for 3000 layouts made with a sweep due, want none", n)
	}
	for _, c := range []struct {
		count int
		want  uint64
	}{{maxShapes/2 - 1, 0}, {maxShapes / 2, 1}} {
		count, swept := tr.count, tr.swept
		tr.count, tr.swept = c.count, new(atomic.Bool)
		majors = r.heap.MemoryStats().MajorGCs
		if !shapeRoom[struct{}](tr) {
			t.Errorf("no room at %d layouts", c.count)
		}
		tr.count, tr.swept = count, swept
		r.heap.Safepoint()
		if n := r.heap.MemoryStats().MajorGCs - majors; n != c.want {
			t.Errorf("%d major collections asked for at %d layouts, want %d", n, c.count, c.want)
		}
	}
}
