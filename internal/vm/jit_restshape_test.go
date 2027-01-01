//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"strings"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/heap"
	"github.com/go-quickjs/go-quickjs/internal/jit/abi"
)

// Rests by layout (restshape.go) under the JIT: those native code leaves
// to Go, and those it makes, are Node's, with the collector idle and while
// it marks.
func TestJITRestByLayout(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	regBothMarkingParallel(t, func(t *testing.T) {
		r := jitAgreesForTest(t, restShapeSrc, "run(1)", "run(30)", "run(30)", "run(30)", "keys(40)", "keys(40)", "keys(40)")
		for _, c := range []struct{ src, want string }{{"run(30)", restShapeWant}, {"keys(40)", restKeysWant}} {
			v, err := r.Run(compileForTest(t, c.src))
			if err != nil {
				t.Fatal(err)
			}
			if got := r.strGo(v.String()); got != c.want {
				t.Errorf("%s:\ngot  %s\nwant %s", c.src, got, c.want)
			}
		}
	})
}

// A loop's rests of one layout come from the pool Go filled, one call of Go
// for as many as the pool holds: of 2,000, all but the pool's refills.
func TestJITRestFromPool(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	// A cycle of Go's collector has the engine's heap collected as the turn
	// ends, which empties the pool it counts.
	regBothMarkingParallel(t, func(t *testing.T) {
		holdCollector(t)
		r := jitRuntimeForTest(t, Config{JIT: true})
		r.SetJITWarmUp(1, 1)
		v, err := r.Run(compileForTest(t, `var src = {a: 1, b: "two", c: {}, d: 4};
			function rests(n) {
				var last;
				for (var i = 0; i < n; i++) { var {b, ...r} = src; r.a += i; last = r }
				return [Object.keys(last), last.a, last.c === src.c, last.d, src.a].join("|");
			}
			src`))
		if err != nil {
			t.Fatal(err)
		}
		src := v.Object()
		p := compileForTest(t, "rests(2000)")
		for range 4 {
			v, err := r.Run(p)
			if err != nil {
				t.Fatal(err)
			}
			if got, want := r.strGo(v.String()), "a,c,d|2000|true|4|1"; got != want {
				t.Fatalf("got %q, want %q", got, want)
			}
		}
		e := r.objShape(src).side.rest
		if e == nil || e.next != nil || e.pool == nil {
			countSkipf(t, "the source's layout keeps %+v, want one rest with a pool", e)
		}
		pool := (*abi.ObjectPool)(e.pool)
		if pool.Size != abi.PoolCapacity {
			countErrorf(t, "a pool of %d objects a refill, want %d", pool.Size, abi.PoolCapacity)
		}
		if pool.Count < 10 {
			// Past the pool's end, to one just filled.
			if _, err := r.Run(compileForTest(t, "rests(11)")); err != nil {
				t.Fatal(err)
			}
		}
		before := pool.Count
		if _, err := r.Run(compileForTest(t, "rests(10)")); err != nil {
			t.Fatal(err)
		}
		if pool.Count != before-10 {
			countErrorf(t, "10 rests took %d of the pool's objects, want 10", int(before)-int(pool.Count))
		}
	})
}

// TestJITRestPoolAtMinor has a minor collection empty the pool a refill filled
// since the last one: its objects, which nothing else holds, died there, and
// native code went on taking them.
func TestJITRestPoolAtMinor(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	r := jitRuntimeForTest(t, Config{JIT: true})
	r.SetJITWarmUp(1, 1)
	src, err := r.Run(compileForTest(t, `var src = {a: 1, b: "two", c: {}, d: 4};
		function rests(n) { var last; for (var i = 0; i < n; i++) { var {b, ...r} = src; last = r } return Object.keys(last).join() + last.a + last.d }
		rests(2000); src`))
	if err != nil {
		t.Fatal(err)
	}
	filled := 0
	// Where each safepoint collects, a pool is found filled in one turn of
	// twenty, or of fewer: until one is.
	for n := 0; n < 200 || filled == 0 && n < 5000; n++ {
		// So that the layout is old, and no record of what is new.
		r.heap.CollectMinor()
		if got, want := stressRun(t, r, "rests(3)"), "a,c,d14"; got != want {
			t.Fatalf("got %q, want %q", got, want)
		}
		e := r.objShape(src.Object()).side.rest
		if pool := (*abi.ObjectPool)(e.pool); pool != nil && pool.Count > 0 {
			filled++
			r.heap.CollectMinor()
			for _, ref := range pool.Refs[:pool.Count] {
				if r.heap.Poisoned(heap.Ref(ref)) {
					t.Fatalf("the pool holds %d objects after a minor collection, dead ones among them", pool.Count)
				}
			}
		}
	}
	if filled == 0 {
		t.Fatal("no pool was filled")
	}
}

// copiesWidths is how many properties copiesSrc's objects have: around the
// rooms an object is made with, the most that fits in one (maxBlockRoom), and
// past it.
var copiesWidths = []int{3, 4, 7, 8, 9, 10, 17, 33, maxBlockRoom - 1, maxBlockRoom, maxBlockRoom + 1, maxBlockRoom + 2, 90}

// copiesMore is how many properties copiesSrc's last copies' sources were
// given, and then not.
const copiesMore = 9 + 3*6

// copiesMakers defines copiesSrc's makers, a literal of each width, and its
// adders, a store of each name past the first nine.
func copiesMakers() string {
	var b strings.Builder
	b.WriteString("var makers = {")
	for _, n := range copiesWidths {
		fmt.Fprintf(&b, "%d: i => ({", n)
		for j := range n {
			fmt.Fprintf(&b, "k%d: i + %[1]d, ", j)
		}
		b.WriteString("}),\n")
	}
	b.WriteString("};\nvar adders = [")
	for j := range copiesMore {
		fmt.Fprintf(&b, "o => { o.x%d = %[1]d }, ", j)
	}
	b.WriteString("];\n")
	return b.String()
}

// copiesSrc makes objects of n properties of one layout, their values in the
// object (inside), in a table of its own (apart), or in either by turns
// (mixed: one layout, objects of both kinds), and copies them: a pattern's
// rest of keys at the start, in the middle and at the end, a spread, one
// after a field, before one and onto another object's. Each copy is read by
// code that may rely on its values being in it, and then given properties
// until they are not.
//
// The site of a source given properties learns the room they need, one more
// each time its pool is filled, and its objects then hold their values again
// (noteGrowth): so each kind of copy's sources are given three more (more) than
// those of the kind before, past the first nine by stores of names, of which
// an object may be given any number (fastPropertiesSoftLimit).
const copiesSrc = `
var more = 9;
function inside(n, i) { return makers[n](i) }
function apart(n, i) {
	var o = inside(n, i);
	for (var j = 0; j < 9; j++) o["x" + j] = j;
	for (; j < more; j++) adders[j](o);
	for (var j = more - 1; j >= 0; j--) delete o["x" + j];
	return o;
}
function mixed(n, i) { return i % 2 ? apart(n, i) : inside(n, i) }
var copies = {
	first(o) { var { k0, ...r } = o; return r },
	middle(o) { var { k3, k5, ...r } = o; return r },
	missing(o) { var { zz, ...r } = o; return r },
	spread(o) { return { ...o } },
	after(o) { return { p: 1, ...o } },
	before(o) { return { ...o, q: 2 } },
	onto(o) { return { ...{ k1: "one", z: 3 }, ...o } },
};
function read(r) { return r.k1 + r.k2 * 1000 }
function grow(r) { r.g0 = 1; r.g1 = 2; r.g2 = 3; r.g3 = 4; r.g4 = 5; r.g5 = 6; r.g6 = 7; r.g7 = 8; r.g8 = 9; return r }
function sum(r) { var s = 0, n = 0; for (var k in r) { s += +r[k] || 0; n++ } return n + ":" + s }
function run(from, copy, n, turns) {
	var make = globalThis[from], f = copies[copy], out = [], kept = [];
	more = 9 + 3 * Object.keys(copies).indexOf(copy);
	for (var i = 0; i < 8; i++) kept.push(make(n, i));
	var s = 0, last;
	for (var i = 0; i < turns; i++) {
		var src = kept[i & 7], r = f(src);
		s += read(r);
		r.k1 = i;
		if (src.k1 !== (i & 7) + 1) throw new Error("the source's value written");
		if (i % 5 == 0) { grow(r); s += read(r) }
		last = r;
	}
	return from + " " + copy + " " + n + ": " + s + " " + sum(last) + " " + Object.keys(last).join();
}
`

// Object patterns' rests and spreads of sources whose values are in the
// object, in a table apart, and either on one layout: native code follows
// the source's pointer whatever its layout says, and the copy is made with
// its values in it where they fit and is marked where they do not
// (shapeapart.go). The answers are the interpreter's, and every object of the
// heap is where its layout says.
func TestJITCopiesOfValuesApart(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	regBothMarkingParallel(t, func(t *testing.T) {
		for _, from := range []string{"inside", "apart", "mixed"} {
			var rounds []string
			for _, n := range copiesWidths {
				for _, copy := range []string{"first", "middle", "missing", "spread", "after", "before", "onto"} {
					src := fmt.Sprintf("run(%q, %q, %d, 40)", from, copy, n)
					rounds = append(rounds, src, src, src)
				}
			}
			r := jitAgreesForTest(t, copiesMakers()+copiesSrc, rounds...)
			checkApartNow(t, r, from)
			// The sources are where the test means them to be, both kinds
			// on one shared layout.
			for _, n := range []int{3, 10, maxBlockRoom} {
				v, err := r.Run(compileForTest(t, fmt.Sprintf("[inside(%d, 0), %s(%[1]d, 0), %[2]s(%[1]d, 1)]", n, from)))
				if err != nil {
					t.Fatal(err)
				}
				els := r.objElems(v.Object())
				of := els[0].Object()
				for i, e := range els[1:] {
					o := e.Object()
					// An object given more properties holds its values where the
					// room its literal has learned is for them all, as it comes to
					// be after some hundreds of objects, and in no other case.
					learned := int(r.objShape(of).root().slack) >= n+copiesMore && n+copiesMore <= maxBlockRoom
					if got, want := r.holdsValues(o), from == "inside" || from == "mixed" && i == 0; got != want && !(got && learned) {
						t.Errorf("%s(%d, %d) holds its values: %v, want %v", from, n, i, got, want)
					}
					if s := r.objShape(o); s != r.objShape(of) || s.unique || s.loose {
						t.Errorf("%s(%d, %d) is not of the shared layout of inside's", from, n, i)
					}
				}
			}
		}
	})
}

// A rest of a source whose values are apart is native code's too, one of
// the pool's objects each, as of a source that holds them, and so is each
// of a layout that has both.
func TestJITRestOfValuesApartFromPool(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	// As TestJITRestFromPool.
	regBothMarkingParallel(t, func(t *testing.T) {
		holdCollector(t)
		r := jitRuntimeForTest(t, Config{JIT: true})
		r.SetJITWarmUp(1, 1)
		if _, err := r.Run(compileForTest(t, copiesMakers()+copiesSrc+`
			var kept = [inside(10, 0), apart(10, 1)];
			function rests(n) {
				var s = 0;
				for (var i = 0; i < n; i++) { var { k0, ...r } = kept[i & 1]; s += r.k1 + r.k9 }
				return s;
			}`)); err != nil {
			t.Fatal(err)
		}
		run := func(n, want int) {
			t.Helper()
			v, err := r.Run(compileForTest(t, fmt.Sprintf("String(rests(%d))", n)))
			if err != nil {
				t.Fatal(err)
			}
			if got := r.strGo(v.String()); got != fmt.Sprint(want) {
				t.Fatalf("rests(%d): %s, want %d", n, got, want)
			}
		}
		for range 4 {
			run(2000, 22000)
		}
		v, err := r.Run(compileForTest(t, "kept[1]"))
		if err != nil {
			t.Fatal(err)
		}
		src := v.Object()
		if r.holdsValues(src) {
			countFatalf(t, "the source holds its values, want them apart")
		}
		e := r.objShape(src).side.rest
		if e == nil || e.next != nil || e.pool == nil {
			countSkipf(t, "the source's layout keeps %+v, want one rest with a pool", e)
		}
		pool := (*abi.ObjectPool)(e.pool)
		if pool.Count < 10 {
			run(12, 132)
		}
		before := pool.Count
		run(10, 110)
		if pool.Count != before-10 {
			countErrorf(t, "10 rests took %d of the pool's objects, want 10", int(before)-int(pool.Count))
		}
		checkApartNow(t, r, "rests")
	})
}
