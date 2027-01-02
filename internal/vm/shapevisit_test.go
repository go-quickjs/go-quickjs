package vm

import (
	"fmt"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/heap"
)

// ownKeysProgram makes o, of a layout of its own, and symbols that take(i) takes
// from where a mark comes to them after o's layout: a large array is scanned last,
// a part at a time.
const ownKeysProgram = `var o = {}, from = [];
	for (let i = 0; i < 40; i++) o["key " + i] = i;
	for (let i = 0; i < 40; i += 4) delete o["key " + i];
	for (let i = 0; i < 6000; i++) from.push(Symbol("old " + i));
	function take(i) { const s = from[from.length - 1 - i]; from[from.length - 1 - i] = 0; return s }
	function read(x) { return x["key 38"] + x["key 39"] }
	function names() { return Object.getOwnPropertySymbols(o).map(s => s.description).join() }
	1`

// A key that an object's own layout is given while a mark in steps is open is
// visited, though the mark has been through the array of its keys: a symbol that
// the mark had not come to where it was, or one just made. The layout is the one
// the mark has seen, or another in the same array, as when a cache has remembered
// it, or in one with more room.
//
// Each case is run at each of the mark's first steps, with the barrier of layouts
// (keyTold) and without: then the symbols are lost at some of them, and the heap
// finds it.
func TestMarkVisitsKeysPutWhereItHasBeen(t *testing.T) {
	t.Parallel()
	const steps = 12
	for _, c := range []struct {
		name string
		put  string // is run once at a step, n told of it
		seen bool
	}{
		{"an old symbol", `o[take(n)] = n; 1`, false},
		{"an old symbol, another layout", `o[take(n)] = n; 1`, true},
		{"many, in arrays with more room", `for (let i = 0; i < 90; i++) o[take(i)] = i; 1`, false},
		{"a new symbol", `o[Symbol("new")] = n; 1`, false},
		{"a new symbol, another layout", `o[Symbol("new")] = n; 1`, true},
		{"after a deletion", `delete o["key 1"]; o[take(n)] = n; delete o["key 2"]; o[take(n + 1)] = n; 1`, true},
		// The layouts of before stay with the sites that have remembered them.
		{"in a table made anew", `read(o); o[take(n)] = n; read(o); for (let i = 0; i < 36; i++) { delete o["key " + i]; if (i % 6 === 0) { o[take(n + 1 + i)] = i; read(o) } } o[take(n + 40)] = n; 1`, true},
	} {
		for _, told := range []bool{true, false} {
			if !told && c.seen {
				continue // the object's barrier too tells of another layout
			}
			t.Run(fmt.Sprintf("%s/told=%v", c.name, told), func(t *testing.T) {
				t.Parallel()
				lost, behind := 0, 0
				for at := range steps {
					visited, err := putKeysAtStep(t, c.put, at, c.seen, told)
					if visited {
						behind++
					}
					if err != nil {
						if lost++; told {
							t.Errorf("at step %d: %v", at, err)
						}
					}
				}
				if behind == 0 || behind == steps {
					t.Errorf("the mark had been through the keys at %d of %d steps: they are not told apart", behind, steps)
				}
				if !told && lost == 0 {
					t.Error("nothing is lost without the barrier: the test shows nothing")
				}
			})
		}
	}
}

// putKeysAtStep runs put after so many steps of a mark, ends that mark and makes
// two more, and reports whether the first had been through o's keys before, and
// what the heap or the script finds wrong after.
func putKeysAtStep(t *testing.T, put string, at int, seen, told bool) (visited bool, err error) {
	t.Helper()
	r := newTestRuntime(t, Config{test: &testConfig{heapChecks: &heap.Checks{Poison: true},
		heapSteps: &heap.StepMode{On: true, Every: 1, Objects: 400, Hold: 20}}})
	noGoCycles(t, r)
	stressRun(t, r, ownKeysProgram)
	r.heap.CollectMajor()
	o := globalObject(r, "o")
	opened, before := r.heap.Steps().Opened, r.objShape(o).index.mark
	if err := collectUntil(r, r.heap.CollectMinor, func() bool { return r.heap.Steps().Opened != opened }); err != nil {
		t.Fatal(err)
	}
	for range at {
		r.heap.CollectMinor()
	}
	s := r.objShape(o)
	if s == nil || !s.unique || s.index == nil || s.borrowed {
		t.Fatal("o has no layout and index of its own")
	}
	if !r.heap.MarkOpen() {
		t.Fatal("the mark is at its end")
	}
	visited = s.index.mark != before && s.index.upTo == s.n
	if seen {
		s.marks |= shapeSeen
	}
	defer func() {
		if e := recover(); e != nil {
			err = fmt.Errorf("%v", e)
			r.ReleaseClosed() // the heap is broken: no other look
		}
	}()
	if !told {
		r.heap.MisTell(func(o heap.Ref) heap.Ref { return o })
	}
	stressRun(t, r, fmt.Sprintf("var n = %d; %s", at, put))
	r.heap.MisTell(nil)
	want := stressRun(t, r, "names()")
	for range 3 {
		r.heap.CollectMinor()
		r.heap.CollectMajor()
	}
	if got := stressRun(t, r, "names()"); got != want {
		err = fmt.Errorf("the keys are %q, want %q", got, want)
	}
	return visited, err
}

// The layouts that an object has had while a mark is open are each visited, and
// their common keys once: what a mark takes does not grow with how many of them
// there have been times how many keys they have.
func TestMarkVisitsSharedKeysOnce(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{test: &testConfig{heapChecks: &heap.Checks{},
		heapSteps: &heap.StepMode{On: true, Every: 1, Objects: 400, Hold: 400}}})
	noGoCycles(t, r)
	stressRun(t, r, `var o = {}; for (let i = 0; i < 1000; i++) o["key " + i] = i; delete o["key 0"]; 1`)
	o := globalObject(r, "o")
	key := r.atoms.intern("key 500")
	visits := 0
	visit := r.heap.OnVisitAtom
	r.heap.OnVisitAtom = func(v *heap.Visitor, id uint32) {
		if Atom(id) == key {
			visits++
		}
		visit(v, id)
	}
	const changes = 300
	r.heap.CollectMajor()
	marks := r.heap.Steps().Finished
	for i := range changes {
		// Each layout is recorded, as one a cache has remembered.
		r.objShape(o).marks |= shapeSeen
		r.objAppendProp(o, Property{key: r.atoms.intern(fmt.Sprint("added ", i)), value: Int(1), flags: propDefault})
		r.heap.CollectMinor() // the mark meets it
	}
	r.heap.CollectMajor()
	marks = r.heap.Steps().Finished - marks + 2
	// A mark visits it once for each array there has been: as each has a quarter
	// more room than the last at least, there are few.
	if visits == 0 || visits > int(marks)*4 {
		t.Errorf("%d marks visited one key of a layout %d times in %d changes", marks, visits, changes)
	}
}

// What the mark has visited is told of a layout by its array: one that has the
// array that was outgrown is visited by itself, and another mark visits all anew.
func TestKeysVisitedByMarkAndArray(t *testing.T) {
	t.Parallel()
	x := newPropIndex(16)
	layout := func(n, room int) *shape {
		return &shape{unique: true, index: x, n: int32(n), keys: make([]propKey, n, room)}
	}
	for i, c := range []struct {
		mark         uint32
		n, room      int
		from, sought int32
	}{
		{1, 10, 16, 0, 10},
		{1, 10, 16, 10, 10}, // told of again
		{1, 13, 16, 10, 13}, // three more
		{1, 11, 16, 11, 13}, // a layout from before
		{1, 20, 32, 0, 20},  // more room
		{1, 12, 16, 0, 12},  // the array of before
		{1, 22, 32, 0, 22},
		{2, 22, 32, 0, 22}, // the next mark
		{2, 23, 32, 22, 23},
	} {
		if from := x.unvisited(c.mark, layout(c.n, c.room)); from != c.from || x.upTo != c.sought {
			t.Errorf("%d: from %d up to %d, want %d and %d", i, from, x.upTo, c.from, c.sought)
		}
	}
}
