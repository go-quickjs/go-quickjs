//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"strings"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/heap"
	"github.com/go-quickjs/go-quickjs/internal/jit/abi"
)

// Pool objects have the interpreter's allocation layout, including its
// inline-property capacities and growth into separate property storage.
func TestJITObjectPoolLayouts(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{})
	defer r.Close()
	proto := r.newObj(0, ClassObject)
	root := &shape{proto: proto}
	for n := 0; n <= 16; n++ {
		pool := &abi.ObjectPool{Size: abi.PoolSize}
		r.jitFillObjectPool(pool, proto, root, n)
		want := r.newLiteralObject(proto, ClassObject, n)
		if pool.Count != pool.Size || pool.ProtoRef != uint32(proto) {
			t.Fatalf("size %d: count %d, prototype %#x", n, pool.Count, pool.ProtoRef)
		}
		for i := range int(pool.Count) {
			o := Object(pool.Refs[i])
			if r.objProto(o) != proto || r.objShape(o) != root || r.objClass(o) != r.objClass(want) || r.objFlags(o) != r.objFlags(want) || r.objValn(o) != 0 || int(r.objValc(o)) != int(r.objValc(want)) {
				t.Fatalf("size %d, object %d: wrong initial layout", n, i)
			}
			r.objSetShape(o, nil)
			for j := 0; j <= int(r.objValc(want)); j++ {
				r.objAppendProp(o, Property{key: Atom(100 + j), value: Int(i + j)})
			}
			if r.objFlags(o)&objInlineProps != 0 {
				t.Fatalf("size %d, object %d: growth did not leave inline storage", n, i)
			}
		}
		for i := range int(pool.Count) {
			if got := r.objVals(Object(pool.Refs[i]))[0]; got != Int(i) {
				t.Fatalf("size %d, object %d: property storage shared", n, i)
			}
		}
	}
}

// Keeping one pool object must not retain any other object from its refill,
// or the graph reachable from that other object, as a slab allocation would.
func TestJITObjectPoolIndependentLifetimes(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{})
	defer r.Close()
	for n := 0; n <= 9; n++ {
		sc := r.heap.OpenHandleScope()
		pool := &abi.ObjectPool{Size: abi.PoolSize}
		r.jitFillObjectPool(pool, 0, nil, n)
		kept := Object(pool.Refs[0])
		r.heap.PinValue(Obj(kept).HeapValue())
		other := watchObject(r, Object(pool.Refs[1]))
		clear(pool.Refs[:])
		pool.Count = 0
		r.heap.CollectMajor()
		if other.alive() {
			t.Fatalf("size %d: keeping one object retains another", n)
		}
		r.heap.CloseHandleScope(sc)
	}
}

// jitPooledSrc builds, in functions the JIT compiles, objects of
// constructors -- one that hands its arguments on to an initializer, as
// Box2D's classes do -- and of a literal given properties after it is
// made, all made from pools, and keeps some of each; then says each kept
// object's keys and classes, which a pool that gave its objects one layout
// of their own had mixed up: each object's keys added to the others'.
const jitPooledSrc = `
function P(x, y) { this.x = x; this.y = y; }
function F() { F.init.apply(this, arguments); }
F.init = function (a) { this.a = a; this.b = a + 1; this.c = new P(a, -a); };
function lit(i) { var o = {}; o.u = i; o.v = i * 2; return o; }
var kept = [], bad = 0;
for (var i = 0; i < 3000; i++) {
  var p = new P(i, i + 1), f = new F(i), l = lit(i);
  if (i % 2) { p.odd = i; f.odd = i; l.odd = i; } else { p.even = i; f.even = i; l.even = i; }
  if (Object.keys(p).join() !== (i % 2 ? "x,y,odd" : "x,y,even") || p.x !== i || p.y !== i + 1 || !(p instanceof P)) bad++;
  if (Object.keys(f).join() !== (i % 2 ? "a,b,c,odd" : "a,b,c,even") || f.b !== i + 1 || !(f instanceof F) || !(f.c instanceof P) || f.c.y !== -i) bad++;
  if (Object.keys(l).join() !== (i % 2 ? "u,v,odd" : "u,v,even") || l.v !== 2 * i) bad++;
  if (i % 501 === 0) kept.push(p, f, l);
}
var out = [];
for (var j = 0; j < kept.length; j++) {
  var o = kept[j];
  out.push(Object.keys(o).join("") + (o instanceof P ? "P" : o instanceof F ? "F" : "-") + (o.odd !== undefined ? o.odd : o.even));
}
bad + " " + out.join(" ")
`

// Where the layouts of the objects native code builds lead to as many as they
// may, a key given one after has it leave them for a layout of its own, and
// each object keeps its keys apart from the others of its pool. Each answers as
// the interpreter's, natively built, under every stress setting, with the
// collector idle and while it marks.
func TestJITPoolObjectsPastTheFanout(t *testing.T) {
	// Serial: each run reads time against a deadline (jitRunWithin).
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	const want = "0 xyevenP0 abcevenF0 uveven-0 xyoddP501 abcoddF501 uvodd-501 xyevenP1002 abcevenF1002 uveven-1002 " +
		"xyoddP1503 abcoddF1503 uvodd-1503 xyevenP2004 abcevenF2004 uveven-2004 xyoddP2505 abcoddF2505 uvodd-2505"
	run := func(t *testing.T, jit bool, c jitStressConfig) (string, JITStats) {
		r := newTestRuntime(t, Config{JIT: jit})
		defer r.Close()
		r.jitCallThreshold, r.jitICThreshold = 1, 1
		r.jitStress = c
		defs, rest, _ := strings.Cut(jitPooledSrc, "\nvar kept")
		if _, err := r.Run(compileForTest(t, defs+"\nfor (var i = 0; i < 4; i++) { new P(1, 2); new F(3); lit(4) }")); err != nil {
			t.Fatal(err)
		}
		crowdLayouts(r)
		got, _ := jitRunWithin(t, r, "var kept"+rest, jitTestWindow)
		return got, r.JITStats()
	}
	if got, _ := run(t, false, jitStressConfig{}); got != want {
		t.Fatalf("interpreter: got %q, want %q", got, want)
	}
	stress := []jitStressConfig{{}, {threshold: true}, {threshold: true, budget: 3, deopt: 7},
		{threshold: true, background: true, checks: 1}}
	for _, marking := range jitMarkingModes() {
		for _, c := range stress {
			t.Run(fmt.Sprintf("marking=%v/%+v", marking, c), func(t *testing.T) {
				// Serial: each run reads time against a deadline (jitRunWithin).
				if marking {
					jitMarkingForTest(t)
				}
				got, st := run(t, true, c)
				if got != want {
					t.Errorf("got %q, want %q", got, want)
				}
				if st.SSAEntries == 0 {
					t.Errorf("no native entry: %+v", st)
				}
			})
		}
	}
}

// Native code's {} at two sites of different functions makes its objects
// from pools of the realm's root for {}, as the interpreter's first object
// takes it: built alike, they share each layout, with the room of four.
func TestJITEmptyLiteralsShareAcrossSites(t *testing.T) {
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	const src = `
function A(i) { var o = {}; o.a = i; o.b = i + 1; return o; }
function B(i) { var q = {}; q.a = -i; q.b = "b"; return q; }
var s = 0, x, y;
for (var i = 0; i < 3000; i++) { x = A(i); y = B(i); s += x.b; }
s + ""
`
	r := newTestRuntime(t, Config{JIT: true})
	defer r.Close()
	r.jitCallThreshold, r.jitICThreshold = 1, 1
	got, _ := jitRunWithin(t, r, src, jitTestWindow)
	if got != "4501500" {
		t.Fatalf("got %q", got)
	}
	if st := r.JITStats(); st.SSAEntries == 0 {
		t.Fatalf("no native entry: %+v", st)
	}
	x, y := globalObject(r, "x"), globalObject(r, "y")
	if r.objShape(x) != r.objShape(y) || r.objShape(x).unique || r.objShape(x).n != 2 || r.objShape(x).root().rootClass != emptyRootClass {
		t.Errorf("layouts %p and %p (unique %v, n %d)", r.objShape(x), r.objShape(y), r.objShape(x).unique, r.objShape(x).n)
	}
	if r.objValc(x) != emptyLiteralRoom || r.objValc(y) != emptyLiteralRoom {
		t.Errorf("room %d and %d, want %d", r.objValc(x), r.objValc(y), emptyLiteralRoom)
	}
}

// Native code's pools of a {} learn into its site's record as the
// interpreter's executions do: each fill reads the sample before it and
// samples the object it gives last, so that a loop compiled from its first
// turns, whose objects come from pools from then on, has its objects made
// with the room of the properties they are given -- ten names, and the key
// of the record of their ten indices (ordelems.go) -- where the realm's
// root's fixed room had each grow its table.
func TestJITEmptySitePoolLearns(t *testing.T) {
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	const src = `
function mk(i) {
	var o = {};
	o.a = i; o.b = 2; o.c = 3; o.d = 4; o.e = 5; o.f = 6; o.g = 7; o.h = 8; o.i = 9; o.j = 10;
	for (var k = 0; k < 10; k++) o[k] = k;
	return o;
}
var s = 0, x;
for (var i = 0; i < 3000; i++) { x = mk(i); s += x.j; }
s + ""
`
	r := newTestRuntime(t, Config{JIT: true})
	defer r.Close()
	r.jitCallThreshold, r.jitICThreshold = 1, 1
	got, _ := jitRunWithin(t, r, src, jitTestWindow)
	if got != "30000" {
		t.Fatalf("got %q", got)
	}
	if st := r.JITStats(); st.SSAEntries == 0 {
		t.Fatalf("no native entry: %+v", st)
	}
	x := globalObject(r, "x")
	if r.objValn(x) != 11 || r.objShape(x).unique || r.objShape(x).root().rootClass != emptyRootClass {
		t.Errorf("the last object: %d properties in room for %d (unique %v)", r.objValn(x), r.objValc(x), r.objShape(x).unique)
	} else if r.objValc(x) != 11 {
		countErrorf(t, "the last object: %d properties in room for %d (unique %v)", r.objValn(x), r.objValc(x), r.objShape(x).unique)
	}
	if ic := emptySiteOf(t, r, "mk"); emptySiteNames(ic) != 11 || ic.fills != 0 {
		countErrorf(t, "the site's record: room %d, %d samples left, want 11 and settled", emptySiteNames(ic), ic.fills)
	}
	if r.siteSamples != nil {
		t.Errorf("the turn's end left %d samples", len(r.siteSamples))
	}
	// A {} the interpreter never ran: native code compiled before the site
	// first made an object makes them all from its pool, whose fills alone
	// teach the site.
	const late = `
function mk2(i, go) {
	if (!go) return null;
	var o = {};
	o.a = i; o.b = 2; o.c = 3; o.d = 4; o.e = 5; o.f = 6; o.g = 7; o.h = 8; o.i = 9; o.j = 10;
	for (var k = 0; k < 10; k++) o[k] = k;
	return o;
}
for (var i = 0; i < 200; i++) mk2(i, false);
var y, n = 0;
for (var i = 0; i < 3000; i++) { y = mk2(i, true); n += y.j; }
n + ""
`
	if got, _ := jitRunWithin(t, r, late, jitTestWindow); got != "30000" {
		t.Fatalf("got %q", got)
	}
	y := globalObject(r, "y")
	if r.objValn(y) != 11 {
		t.Errorf("the last object of a site native code ran first: %d properties in room for %d", r.objValn(y), r.objValc(y))
	} else if r.objValc(y) != 11 {
		countErrorf(t, "the last object of a site native code ran first: %d properties in room for %d", r.objValn(y), r.objValc(y))
	}
	if ic := emptySiteOf(t, r, "mk2"); emptySiteNames(ic) != 11 || ic.fills != 0 {
		countErrorf(t, "the site native code ran first: room %d, %d samples left, want 11 and settled", emptySiteNames(ic), ic.fills)
	}
}

// A pool is filled for what its site makes between two collections: the
// objects a collection finds in it die unused (drainPool), so that one a site
// takes few from shrinks, and one it runs out of grows to its capacity.
func TestJITPoolSizedByUse(t *testing.T) {
	t.Parallel()
	for _, make := range []string{`function () { return n }`, `() => n`, `{n: n}`, `[n, 1]`, `new P(n)`} {
		// The collections are the test's own.
		r := newTestRuntime(t, Config{JIT: true, test: &testConfig{heapChecks: &heap.Checks{}, heapSteps: &heap.StepMode{}}})
		if _, err := r.Run(compileForTest(t, `
			function P(n) { this.n = n }
			function site(n) { return `+make+` }
			function turns(k) { var last; for (var i = 0; i < k; i++) last = site(i); return last }
			for (var i = 0; i < 40; i++) turns(500)`)); err != nil {
			t.Fatal(err)
		}
		// The largest pool that has objects.
		size := func() (most uint64) {
			for _, pool := range r.jit.young.pools {
				most = max(most, pool.Size)
			}
			return most
		}
		turns := func(k int) uint64 {
			var after uint64
			for range 20 {
				r.heap.CollectMinor()
				if _, err := r.Run(compileForTest(t, fmt.Sprintf(`turns(%d)`, k))); err != nil {
					t.Fatal(err)
				}
				after = size()
			}
			return after
		}
		if n := turns(5000); n != abi.PoolCapacity {
			t.Errorf("%s: 5000 made between two collections come from a pool of %d, want %d", make, n, abi.PoolCapacity)
		}
		if n := turns(5); n == 0 || n > 8 {
			t.Errorf("%s: 5 made between two collections come from a pool of %d, want at most 8", make, n)
		}
		for _, pool := range r.jit.young.pools {
			if pool.Filled > 8 {
				t.Errorf("%s: %d made for a site that takes 5 between two collections, want at most 8", make, pool.Filled)
			}
		}
		r.Close()
	}
}

// A function's cells wait in a pool that a minor collection empties as any
// other. Kept, they were old when native code took them, and each that took a
// young value was one more object for the next minor collection to look at: a
// thousand each in some of Web Tooling's programs.
func TestJITCellPoolsDieUnused(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	// The collections are the test's own.
	r := newTestRuntime(t, Config{JIT: true, test: &testConfig{heapChecks: &heap.Checks{}}})
	defer r.Close()
	if _, err := r.Run(compileForTest(t, `
		function site(n) { var o = { n: n }; return () => o }
		function turns(k) { var s = 0; for (var i = 0; i < k; i++) s += site(i)().n; return s }
		for (var i = 0; i < 40; i++) turns(500)`)); err != nil {
		t.Fatal(err)
	}
	cells, waiting := 0, 0
	r.heap.OnRememberedScan = func(owner heap.Ref) {
		if r.heap.Header(owner).Kind == heap.KindCell {
			cells++
		}
	}
	for range 20 {
		for _, pool := range r.jit.young.pools {
			if pool.Cells != 0 {
				waiting += int(pool.Count)
			}
		}
		r.heap.CollectMinor()
		for _, e := range r.jit.regLearned {
			if e != nil && e.cellsPool != nil && e.cellsPool.Count != 0 {
				t.Fatalf("%d blocks of cells are left in their pool by a minor collection", e.cellsPool.Count)
			}
		}
		if v, err := r.Run(compileForTest(t, `turns(500)`)); err != nil || v.Number() != 124750 {
			t.Fatalf("turns(500) is %v, %v, want 124750", v, err)
		}
	}
	if waiting == 0 {
		t.Error("no block of cells waited in a pool at a collection")
	}
	if cells != 0 {
		// Not judged where the script's own allocations bring collections, which
		// make a cell old that is yet to be written, and it is remembered then.
		countErrorf(t, "%d old cells were written between the collections, want 0", cells)
	}
	listed := map[*abi.ObjectPool]bool{}
	for _, pool := range r.jit.young.pools {
		if listed[pool] {
			t.Error("a pool is listed twice for the next minor collection")
		}
		listed[pool] = true
	}
}
