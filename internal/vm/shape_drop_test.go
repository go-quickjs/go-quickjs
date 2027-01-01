package vm

import (
	"fmt"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/heap"
)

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
// where a collection has found every object of it dead, an object given the
// key elsewhere has it too. Were it taken out of the tree while the cache gave
// it on, the tree would make it again: two layouts of one list of keys.
func TestShapeDropKeepsCacheTargets(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{}.withNative(false))
	defer r.Close()
	if _, err := r.Run(compileForTest(t, `
		function T() {}
		var first = new T(); first.b = 1
		function add(o) { o.a = 1; return o }
		add(new T()); add(new T()); add(new T()); 0`)); err != nil {
		t.Fatal(err)
	}
	r.heap.CollectMajor()
	if _, err := r.Run(compileForTest(t, `
		var cached = add(new T()), elsewhere = new T(); elsewhere["a"] = 2`)); err != nil {
		t.Fatal(err)
	}
	cached, elsewhere := globalObject(r, "cached"), globalObject(r, "elsewhere")
	if r.objShape(cached) != r.objShape(elsewhere) || r.objShape(cached).unique {
		t.Errorf("an addition through a write's cache after a collection: layout %p, unique %v; the same key added elsewhere %p",
			r.objShape(cached), r.objShape(cached).unique, r.objShape(elsewhere))
	}
}

// A layout that has objects keeps those it grew from, which nothing else
// does, and its place among their transitions: the next object of its keys
// has it.
func TestShapeDropKeepsTheParents(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{}.withNative(false))
	defer r.Close()
	if _, err := r.Run(compileForTest(t, `var warm = JSON.parse('{"warm":1}'), kept = JSON.parse('{"p":1,"l":2,"m":3}'); 0`)); err != nil {
		t.Fatal(err)
	}
	leaf := r.objShape(globalObject(r, "kept"))
	for range 2 {
		r.heap.CollectMajor()
	}
	for s := leaf; s != nil; s = s.parent {
		if s.recordDead {
			t.Fatalf("a layout of %d keys that one of %d grew from is dead", s.n, leaf.n)
		}
	}
	if again := JSONParse(t, r, `{"p":3,"l":4,"m":5}`); r.objShape(again) != leaf {
		t.Errorf("the next object of the keys: layout %p, want %p", r.objShape(again), leaf)
	}
}

// Where the layout a layout's objects first went on to is dead, the next takes
// its place, and copies the keys: the dead one's extend its parent's in place,
// and a cache may read them still.
func TestShapeDropLendsTheParent(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{}.withNative(false))
	defer r.Close()
	if _, err := r.Run(compileForTest(t, `var p = JSON.parse('{"q1":1,"q2":2,"q3":3}'); var o = JSON.parse('{"q1":1,"q2":2,"q3":3,"uniq":4}')`)); err != nil {
		t.Fatal(err)
	}
	p, was := r.objShape(globalObject(r, "p")), r.objShape(globalObject(r, "o"))
	if was.parent != p || p.next != was || p.marks&shapeLent != 0 {
		t.Fatalf("o's layout %p is not the first out of p's %p: %p, lent %v", was, p, p.next, p.marks&shapeLent != 0)
	}
	keys, uniq := was.keys, was.keys[3]
	if _, err := r.Run(compileForTest(t, `o = 0`)); err != nil {
		t.Fatal(err)
	}
	r.turnCachesAway()
	r.heap.CollectMajor()
	if !was.recordDead || p.recordDead || p.next != nil || p.marks&shapeLent == 0 {
		t.Fatalf("after a collection: o's layout dead %v, p's %v, its first transition %p, lent %v; want true, false, nil and true",
			was.recordDead, p.recordDead, p.next, p.marks&shapeLent != 0)
	}
	v, err := r.Run(compileForTest(t, `var x = JSON.parse('{"q1":1,"q2":2,"q3":3,"other":5}'); JSON.stringify([p, x, Object.keys(x)])`))
	if err != nil {
		t.Fatal(err)
	}
	if got, want := r.strGo(v.String()), `[{"q1":1,"q2":2,"q3":3},{"q1":1,"q2":2,"q3":3,"other":5},["q1","q2","q3","other"]]`; got != want {
		t.Errorf("after a layout added to the parent: %s, want %s", got, want)
	}
	s := r.objShape(globalObject(r, "x"))
	if p.next != s {
		t.Errorf("the first transition is %p, want x's %p", p.next, s)
	}
	if keys[3] != uniq || &s.keys[0] == &keys[0] {
		t.Errorf("x's key was written over the dead layout's")
	}
}

// More layouts than one collection takes out of the transitions of the one they
// grew from (letGoAtOnce) all go in the collection that finds them dead where few
// others live. Where many do they go over several after a mark in steps, and at once
// where nothing may stay. Until one has gone, an object given its key has a new
// layout, which takes its place and stays as the dead one goes; and the transitions
// left take no more room than they need. Go's pace is told of them once the last
// has gone.
func TestShapeDropManyAtOnce(t *testing.T) {
	t.Parallel()
	for name, others := range map[string]int{"few live": 0, "many live": letGoAtOnce} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			shapeDropMany(t, others)
		})
	}
}

func shapeDropMany(t *testing.T, others int) {
	told := uint64(0)
	r := newTestRuntime(t, Config{HeapHooks: stepsAwayFromLimit(nil), test: &testConfig{
		heapChecks: &heap.Checks{Poison: true}, // a minor collection at each safepoint would let them go as they are found
		heapSteps:  &heap.StepMode{On: true, Small: true},
		goDropped:  func(n uint64) { told += n },
	}}.withNative(false))
	noGoCycles(t, r) // the major collection of one lets all go at once
	run := func(src string) Object {
		t.Helper()
		v, err := r.Run(compileForTest(t, src))
		if err != nil {
			t.Fatal(err)
		}
		return v.Object()
	}
	const many = 3*letGoAtOnce + 100
	const parents = 20
	const beside = parents * (3 + 6 + 1 + 3) // which die of the layouts besides, under these
	// The last objects made, and a word of the stack that looks like an object, keep
	// the layouts of some.
	const few = 64
	root := r.objShape(run(fmt.Sprintf(`
		// Made as long as it gets, and emptied before it is dropped: a word of the stack that
		// looks like a place among its elements, as where a word has 32 bits an address of
		// the program's code does, would else keep them all.
		var all = new Array(%d).fill(0), at = 0, others = [], base = Object.create({}), kept = {root: 1}
		for (var i = 0; i < %d; i++) others.push({['o' + i]: 1})
		function put(o, k) { o[k] = 1; return o }
		function add(k) { return put({root: 1}, k) }
		function rec() { var o = {root: 1}; o[5] = 1; return o }
		all[at++] = add('k0'); all[at++] = rec()
		// Each a layout that has grown a first time, by an index, and by keys of which some
		// live: before the many, so that no cache of put's names them.
		var parents = [], live = []
		function grow(p, index, living, dead) {
			parents.push(put({}, p))
			live.push(put(put({}, p), 'first'))
			var o = put(put({}, p), 5)
			if (index === all) all[at++] = o; else index.push(o)
			for (var i = 0; i < living; i++) live.push(put(put({}, p), 'l' + i))
			for (var i = 0; i < dead; i++) all[at++] = put(put({}, p), 'd' + i)
		}
		for (var n = 0; n < %d; n++) {
			grow('anew' + n, all, 2, 6); grow('inPlace' + n, all, 6, 1)
			grow('dropped' + n, all, 0, 3); grow('kept' + n, live, 3, 0)
		}
		for (var i = 1; i < %d; i++) all[at++] = add('k' + i)
		var names = {k1: 1, k2: 1, k3: 1} // which keeps them the names they are
		kept`, many+1+beside, others, parents, many)))
	first := r.objShape(run(`all[0]`))
	if first.parent != root || root.next != first || len(root.more) != many || root.recordChild() == nil {
		t.Fatalf("%d transitions out of the layout past its first, want %d, one of them, %p, by the key of a record", len(root.more), many, root.recordChild())
	}
	// The child by an index is named apart (shapeSide's rec), however the others go.
	type grown struct{ s, rec *shape }
	ways := map[string][]grown{}
	for i := range parents {
		for j, way := range []string{"anew", "inPlace", "dropped", "kept"} {
			s := r.objShape(run(fmt.Sprintf("parents[%d]", 4*i+j)))
			if s.recordChild() == nil || s.more[recordEdge.word()] != s.recordChild() {
				t.Fatalf("%s: no layout has grown by an index beside the first", way)
			}
			ways[way] = append(ways[way], grown{s, s.recordChild()})
		}
	}
	// A mark that is open takes what it began with for living, all of these among it. When
	// the heap opens one of its own goes by its size, which is another where a word has 32
	// bits: it is looked for last, after all that allocates.
	for i := 0; r.heap.MarkOpen(); i++ {
		if i == 4 {
			t.Fatalf("a mark stays open: %+v", r.heap.Steps())
		}
		r.heap.RequestMark()
		run(`for (var i = 0; i < 200; i++) kept; kept`)
	}
	told = 0
	had, majors := r.heap.Steps().Finished, r.heap.MemoryStats().MajorGCs
	run(`if (at != all.length) throw at; all.fill(0); all = 0; kept`)
	r.turnCachesAway()
	for i := 0; r.heap.Steps().Finished == had; i++ { // one opens a mark, the next ends it
		if i == 4 {
			t.Fatalf("no mark is made since the objects were dropped, but %d collections at a stroke: %+v", r.heap.MemoryStats().MajorGCs-majors, r.heap.Steps())
		}
		r.heap.RequestMark()
		run(`for (var i = 0; i < 200; i++) kept; kept`)
	}
	const bytes = (many - few) * uint64(shapeBytes)
	left := 0
	if others != 0 {
		left = many + 1 + beside - letGoAtOnce
	}
	if n := len(r.shapes.gone); n < left-few || n > left {
		t.Fatalf("after the major collection %d layouts are to go, want %d", n, left)
	}
	if left != 0 && told >= bytes/2 {
		t.Errorf("Go's pace is told of %d bytes while most of the layouts, %d bytes, are named still", told, bytes)
	}
	if !r.heap.IdleSoon() || left != 0 && !r.heap.IdleWorth() {
		t.Error("left alone the runtime is not to be collected for them")
	}
	live := 0
	if root.next != nil {
		live++
	}
	for _, c := range root.more {
		if !c.recordDead {
			live++
		}
	}
	if live > few || left == 0 && len(root.more) > live || root.untaken() != (live == 0) || root.next != nil && root.next.recordDead {
		t.Errorf("of a layout's %d transitions %d live, where all that grew from it is dead, and it is untaken %v", len(root.more), live, root.untaken())
	}
	again := r.objShape(run(`var again = [add('k1'), add('k2'), add('k3')]; again[1]`))
	if again.recordDead || again.parent != root || root.transitionTo(shapeEdge{again.key, again.flags}) != again {
		t.Fatalf("a key whose layout has died gives layout %p, dead %v, and the layout's transition is %p", again, again.recordDead, root.transitionTo(shapeEdge{again.key, again.flags}))
	}
	if v, dead := r.objShape(run(`var one = rec(); one`)), root.recordChild(); dead != v || v.recordDead {
		t.Fatalf("an object given a record has layout %p, dead %v, and the layout's transition is %p", v, v.recordDead, dead)
	}
	n := 0
	for ; len(r.shapes.gone) > 0 && n < 10; n++ {
		r.heap.CollectMinor()
	}
	if left != 0 && (n < 2 || n > 4) {
		t.Errorf("the rest went over %d minor collections, %d left, want 3", n, len(r.shapes.gone))
	}
	for way, of := range ways {
		died := 0
		for _, p := range of {
			if p.rec.recordDead {
				died++
			}
			if rec := p.s.side.rec; rec != p.rec && !p.rec.recordDead || rec != nil && rec.recordDead {
				t.Errorf("%s: a layout names %p as its child by an index, which is dead %v, of %d others", way, rec, p.rec.recordDead, len(p.s.more))
			}
		}
		if way == "kept" && died != 0 || way != "kept" && died < parents/2 {
			t.Errorf("%s: of %d children by an index %d have died", way, parents, died)
		}
	}
	if got := root.transitionTo(shapeEdge{again.key, again.flags}); got != again || len(root.more) > live+4 || root.moreRoom > 8 {
		t.Errorf("once all have gone: the transition %p, want %p, %d others, want %d, in room for %d", got, again, len(root.more), live+4, 1<<root.moreRoom)
	}
	if told < bytes {
		t.Errorf("once all have gone Go's pace is told of %d bytes, want the layouts' %d", told, bytes)
	}
	if bad := layoutTreeFaults(r); bad != "" {
		t.Error(bad)
	}
	// A major collection at a stroke, a host's, leaves nothing to come, and what
	// lives is found again.
	run(fmt.Sprintf(`for (all = [], i = 0; i < %d; i++) all.push(add('j' + i)); all = 0`, many))
	r.turnCachesAway()
	if r.heap.CollectMajor(); len(r.shapes.gone) != 0 {
		t.Errorf("a major collection at a stroke leaves %d layouts to go", len(r.shapes.gone))
	}
	if bad := layoutTreeFaults(r); bad != "" {
		t.Error(bad)
	}
	for src, want := range map[string]*shape{`add('k2')`: again, `one = rec()`: r.objShape(run(`one`))} {
		if got := r.objShape(run(src)); got != want {
			t.Errorf("%s has layout %p after it, want %p", src, got, want)
		}
	}
}
