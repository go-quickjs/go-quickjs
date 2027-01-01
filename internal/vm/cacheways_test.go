package vm

import (
	"fmt"
	"slices"
	"strings"
	"testing"
)

// waysCtors is a script of 100 constructors, each of whose objects has a
// layout of its own (one key of its own), an addition site add that meets
// them all and so gives up its cache, and a read site rd of their y.
var waysCtors = func() string {
	src := "var ctors = [];\n"
	for i := range 100 {
		src += fmt.Sprintf("ctors.push(function () { this.k%d = 0 });\n", i)
	}
	return src
}() + `
function add(o, v) { o.x = v; return o }
function rd(o) { return o.y }
function warm() { var s = 0; for (var i = 0; i < ctors.length; i++) { var o = add(new ctors[i](), 1); o.y = i; s += rd(o) } return s }
warm(); warm();
function adds(picks, n) { for (var r = 0; r < n; r++) for (var i = 0; i < picks.length; i++) add(new ctors[picks[i]](), r) }
`

// deepProbe has the script's probe(), which it calls after each addition
// it makes, check whether r's cache of additions (deepAdds) changed since
// the last call: an entry made, or one moved to the front of its set,
// which only an addition made the long way does (fillDeepStore). It
// returns the number of changes seen so far, which reset sets to zero.
// The collector is held off until t ends, its count of cycles settled
// (nativeSettled): a collection's end lets the sites' caches and the cache
// of additions start again, and the realm takes back no cache a cycle
// ended past (turnCachesTake). The count is a finalizer's, some time after
// the cycle: a cycle run here, counted only once the script had filled the
// caches, left reset nothing to take back, and the counted run made each
// class's additions once more -- 23 of TestDeepAddsAnyHeap's 2,400, in a
// third of its runs under QJS_JIT_STRESS on a loaded machine.
func deepProbe(t *testing.T, r *Runtime) (changes func() int, reset func()) {
	holdCollector(t)
	nativeSettled()
	var last deepAdds
	n := 0
	probe := r.NewFunction("probe", 0, func(r *Runtime, this Value, args []Value) (Value, error) {
		if r.deep != nil && *r.deep != last {
			n++
			last = *r.deep
		}
		return Undefined, nil
	})
	if err := r.SetProp(Obj(r.Global()), r.Intern("probe"), probe); err != nil {
		t.Fatal(err)
	}
	return func() int { return n }, func() {
		n = 0
		if r.turnCachesBack().deep != nil {
			last = *r.deep
		}
	}
}

// The realm's cache of additions (deepAdds) holds four to a set: four
// additions whose shapes and keys share a set -- the layouts picked so,
// from those made until five share one -- keep their entries, each found
// and none made again, however many times they are made in turn, where
// five in turn displace one another, each made again. Each addition is made as a write at a
// site that has given up makes it (setPropCached): looked up
// (deepStore), and where it is not found made and remembered
// (fillDeepStore).
func TestDeepAddsFourWays(t *testing.T) {
	t.Parallel()
	// The variable x keeps the name's atom, which the test has in Go alone.
	src := `var x, ctors = [], made = [];
function batch(picks, n) { var out = []; for (var r = 0; r < n; r++) for (var i = 0; i < picks.length; i++) out.push(new ctors[picks[i]]()); return out }`
	// more makes the layouts from..from+599, each a constructor's.
	more := func(from int) string {
		var b strings.Builder
		for i := from; i < from+600; i++ {
			fmt.Fprintf(&b, "ctors.push(function () { this.k%d = 0 }); made.push(new ctors[%d]());\n", i, i)
		}
		return b.String()
	}
	r := newTestRuntime(t, Config{})
	defer r.Close()
	run := func(src string) Value {
		t.Helper()
		v, err := r.Run(compileForTest(t, src))
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
	run(src)
	// The layouts by the set their addition of x is in, made 600 at a time
	// until five share one: the sets are hashed from the shapes' addresses,
	// the heap's. Of 4,000 runtimes' first 600 layouts, the fullest set
	// held exactly five in some 2%, so that now and then a heap put no five
	// in one; up to 4,800 make the chance of none nil.
	x := r.atoms.intern("x")
	sets := map[uintptr][]int{}
	var five []int
	made := 0
	for five == nil && made < 4800 {
		run(more(made))
		elems := r.objElems(r.objGetOwn(r.global, r.atoms.intern("made")).value().Object())
		for i := made; i < len(elems) && five == nil; i++ {
			set := deepSetOf(r.objShape(elems[i].Object()), x)
			if sets[set] = append(sets[set], i); len(sets[set]) == deepWays+1 {
				five = sets[set]
			}
		}
		made = len(elems)
	}
	if five == nil {
		t.Fatalf("no five of %d layouts whose additions share a set", made)
	}
	// adds makes the additions of x to objects of picks' layouts, n
	// rounds of them, and returns how many were not found.
	adds := func(picks []int, n int) (misses int) {
		out := r.objElems(run(`batch(` + jsInts(picks) + `, ` + fmt.Sprint(n) + `)`).Object())
		r.turnCachesBack()
		for i, v := range out {
			o := v.Object()
			if r.deepStore(o, x, Float(float64(i))) {
				continue
			}
			misses++
			before := r.objShape(o)
			if _, err := r.setProp(o, x, Float(float64(i)), Obj(o), false); err != nil {
				t.Fatal(err)
			}
			r.fillDeepStore(o, before, x)
		}
		return misses
	}
	for _, c := range []struct {
		picks []int
		fills bool
	}{{five[:deepWays], false}, {five, true}} {
		// Again where one of the cycles of Go's collector, past which the cache
		// is not taken back, a parallel test's too, ended meanwhile, or a major
		// collection of the runtime's heap, which leaves no entry whose layouts
		// have died.
		n, e, majors := 0, uint32(0), -1
		for tries := 0; tries < 20 && (gcEpoch.Load() != e || int(r.heap.MemoryStats().MajorGCs) != majors); tries++ {
			e, majors = gcEpoch.Load(), int(r.heap.MemoryStats().MajorGCs)
			adds(c.picks, 2)
			n = adds(c.picks, 100)
		}
		switch {
		case !c.fills && n != 0:
			countErrorf(t, "%v: %d of %d additions made again: some looked up again", c.picks, n, 100*len(c.picks))
		case c.fills && n == 0:
			countErrorf(t, "%v: no addition of %d in one set of four ways made again, want some", c.picks, 100*len(c.picks))
		}
	}
}

// The same additions, in sets as the shapes' addresses put them, in
// runtimes whose heaps differ by what was allocated before each: 24
// classes' three additions each, as Class.create's initializers make
// them, are each found after the first round in every runtime, none made
// again -- but where more of them than a set's ways share a set, which
// the shapes' addresses decide: those, made in turn, displace one another
// each round, so that each round an object of each of their classes
// makes one again (deepOverfull): five of the 72 in one set of four make
// 500 of the 2,400 again. Direct-mapped, from 1 in 35 to 3 in 4 of them
// had been made the long way, by where the layouts were.
func TestDeepAddsAnyHeap(t *testing.T) {
	// Serial: holds the collector off (deepProbe), the process's.
	fn := compileForTest(t, `
var Class = { create: function () { return function () { this.initialize.apply(this, arguments) } } };
var classes = [];
for (var k = 0; k < 24; k++) {
  var C = Class.create();
  C.prototype = { initialize: function (x, y, z) { this.x = x; this.y = y; this.z = z } };
  classes.push(C);
}
function run(n) { var s = 0; for (var i = 0; i < n; i++) for (var j = 0; j < 24; j++) { var o = new classes[j](i, 1, 2); probe(); s += o.y } return s }
run(50);`)
	var keep [][]byte
	for seed := range 20 {
		keep = append(keep, make([]byte, 112*(seed*37%61+1)))
		r := newTestRuntime(t, Config{})
		changes, reset := deepProbe(t, r)
		// The script fills the cache and the counted run reads it, two
		// programs: a cycle between them, which the process's memory limit
		// asks for with the collector held, lets the cache go
		// (turnCachesTake), and the counted run makes the additions again.
		// Both are made again then, the script's classes new.
		var over []int
		var n, held int
		nativeStill(t, fmt.Sprintf("seed %d", seed), func() {
			if _, err := r.Run(fn); err != nil {
				t.Fatal(err)
			}
			over = deepOverfull(t, r)
			reset()
			if _, err := r.Run(compileForTest(t, `run(100)`)); err != nil {
				t.Fatal(err)
			}
			n = changes()
			// And it holds the classes' additions: the cache is where they
			// were found.
			held = 0
			if r.turnCachesBack().deep != nil {
				for _, e := range r.deep {
					if k := r.atoms.name(e.key); e.from != nil && (k == "x" || k == "y" || k == "z") {
						held++
					}
				}
			}
		})
		if want := 100 * len(over); n != want {
			countErrorf(t, "seed %d: the cache changed after %d of %d objects' additions, want %d: classes %v with an addition in a set of more than %d",
				seed, n, 24*100, want, over, deepWays)
		}
		if held == 0 {
			t.Errorf("seed %d: the cache holds none of the classes' additions", seed)
		}
		r.Close()
	}
	_ = keep
}

// deepOverfull is the classes of TestDeepAddsAnyHeap's script one of
// whose three additions is in a set of the realm's cache of additions
// (deepSetOf) with more than deepWays of those the cache is asked for, by
// the shapes an object of each class goes through: each round makes
// theirs again, the others none. The cache is asked only for an addition
// the store's site does not make itself: a site that has given up still
// makes those its entry and its poly entries remember (setPropCached),
// which every closure of initialize's template shares. probe() sees an
// object's additions at once, so a class counts once however many of its
// additions are in such sets.
func deepOverfull(t *testing.T, r *Runtime) []int {
	t.Helper()
	fn, err := r.Run(compileForTest(t, "classes[0].prototype.initialize"))
	if err != nil {
		t.Fatal(err)
	}
	ic := r.objFn(fn.Object()).closure.closureCode.ic
	siteMakes := func(before *shape, key Atom) bool {
		for i := range ic {
			c := &ic[i]
			entries := []propCache{*c}
			if c.poly != nil {
				entries = append(entries, c.poly.entries[:c.poly.n]...)
			}
			for _, e := range entries {
				if e.shape == before && e.next != nil && e.next != setterNext && e.next.key == key {
					return true
				}
			}
		}
		return false
	}
	sets := map[uintptr][]int{}
	for j := range 24 {
		v, err := r.Run(compileForTest(t, fmt.Sprintf("new classes[%d](0, 1, 2)", j)))
		if err != nil {
			t.Fatal(err)
		}
		// Its shape after z, y, x and the one it was made with.
		s := r.objShape(v.Object())
		for i := 0; i < 3; i++ {
			if s == nil || s.parent == nil {
				t.Fatalf("class %d: an object of fewer than three additions", j)
			}
			if !siteMakes(s.parent, s.key) {
				set := deepSetOf(s.parent, s.key)
				sets[set] = append(sets[set], j)
			}
			s = s.parent
		}
	}
	var over []int
	seen := map[int]bool{}
	for _, js := range sets {
		if len(js) <= deepWays {
			continue
		}
		for _, j := range js {
			if !seen[j] {
				seen[j] = true
				over = append(over, j)
			}
		}
	}
	slices.Sort(over)
	return over
}

// A read site that has given up keeps in its own table (megaOwn) where
// its property is in objects of each layout, four to a set: four layouts
// of one set, read in turn, keep their entries however many times they
// are read, which the set's order, changed by each entry made, shows; a
// fifth displaces the oldest. That is the Go table's, whose reads ask it;
// the native handlers read a small table's own property themselves at such
// a site (nativegen's megaRead), and leave it no table to make.
func TestMegaOwnFourWays(t *testing.T) {
	// Serial: holds the collector off, a cycle of which has a site let go
	// of its table (megaSite), whose entries this reads.
	holdCollector(t)
	for _, native := range []bool{false, true} {
		t.Run(fmt.Sprint("native=", native), func(t *testing.T) { megaOwnFourWays(t, native) })
	}
}

func megaOwnFourWays(t *testing.T, native bool) {
	r := newTestRuntime(t, nativeConfig(native))
	defer r.Close()
	if native && !r.runNative {
		// What it checks of the native handlers is not there to check:
		// a build without them (386, QJS_NONATIVE) runs the Go table's.
		t.Skip("no native handlers in this build")
	}
	if _, err := r.Run(compileForTest(t, waysCtors+`
var objs = [];
for (var i = 0; i < ctors.length; i++) { var o = new ctors[i](); o.y = i; objs.push(o) }
function rds(picks, n) { var s = 0; for (var r = 0; r < n; r++) for (var i = 0; i < picks.length; i++) s += rd(objs[picks[i]]); return s }`)); err != nil {
		t.Fatal(err)
	}
	objs := r.objElems(r.objGetOwn(r.global, r.atoms.intern("objs")).value().Object())
	sets := map[uintptr][]int{}
	var five []int
	for i, v := range objs {
		set := megaSet(r.objShape(v.Object()))
		if sets[set] = append(sets[set], i); len(sets[set]) == megaWays+1 {
			five = sets[set]
			break
		}
	}
	if five == nil {
		countSkipf(t, "no five layouts share a set")
	}
	rd := r.objFn(r.objGetOwn(r.global, r.atoms.intern("rd")).value().Object()).closure
	// own is rd's table of its own, nil where it has none.
	own := func() *megaOwn {
		var m *megaOwn
		for i := range rd.ic {
			if p := rd.ic[i].poly; p != nil && p.mega != nil {
				m = r.megaOwnBack(p).own
			}
		}
		return m
	}
	if native {
		if own() != nil {
			countErrorf(t, "rd's reads of objects' own small tables made it a table of its own: Go's, not the native handlers'")
		}
		return
	}
	picks := jsInts
	run := func(src string) {
		t.Helper()
		if _, err := r.Run(compileForTest(t, src)); err != nil {
			t.Fatal(err)
		}
	}
	// The set as the reads leave it, each a program of its own: a cycle
	// among them, which the process's memory limit asks for with the
	// collector held, has the site let go of its table (megaSite), and the
	// reads are made again then, in the table the site has after it.
	var before, again, hundred, fifth [megaWays]megaEntry
	againAt, noTable := -1, false
	nativeStill(t, "four layouts of one set and a fifth", func() {
		// The table is the one the first reads fill, taken after them: a
		// cycle before them may have had the site let go of the last.
		run(`rds(` + picks(five[:megaWays]) + `, 2)`)
		m := own()
		if noTable = m == nil; noTable {
			return
		}
		ways := (*[megaWays]megaEntry)(m[megaSet(r.objShape(objs[five[0]].Object())):])
		// Read one at a time, so that an entry made again shows in the
		// order of the set, which four made again in turn would bring
		// back.
		before, againAt = *ways, -1
		for k := range 4 * megaWays {
			run(`rds([` + fmt.Sprint(five[k%megaWays]) + `], 1)`)
			if *ways != before {
				again, againAt = *ways, k
				return
			}
		}
		run(`rds(` + picks(five[:megaWays]) + `, 100)`)
		hundred = *ways
		run(`rds([` + fmt.Sprint(five[megaWays]) + `], 1)`)
		fifth = *ways
	})
	if noTable {
		countFatalf(t, "rd has no table of its own")
	}
	if againAt >= 0 {
		countFatalf(t, "four layouts of one set: an entry made again at read %d: %v, was %v", againAt, again, before)
	}
	if hundred != before {
		countErrorf(t, "four layouts of one set: entries made again: %v, was %v", hundred, before)
	}
	for _, i := range five[:megaWays] {
		found := false
		for _, e := range hundred {
			found = found || e.shape == r.objShape(objs[i].Object())
		}
		if !found {
			countErrorf(t, "objs[%d]'s layout has no entry", i)
		}
	}
	if fifth[0].shape != r.objShape(objs[five[megaWays]].Object()) {
		countErrorf(t, "a fifth layout is not the newest of its set")
	}
	for _, e := range fifth {
		if e.shape == r.objShape(objs[five[0]].Object()) {
			countErrorf(t, "the oldest layout is still in its set")
		}
	}
}

// jsInts is ix as a script's array literal.
func jsInts(ix []int) string {
	s := "["
	for i, x := range ix {
		if i > 0 {
			s += ", "
		}
		s += fmt.Sprint(x)
	}
	return s + "]"
}

// The table of a forwarder's method reads (fwdSite) keeps up to four
// layouts to an entry, its own and its others (poly), which native code
// reads too: two classes whose layouts meet in an entry, constructed in
// turn, are each filled once, where each had been filled again at every
// construction until the entry gave up after sixteen.
func TestFwdTableEntryKeepsItsOthers(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{})
	defer r.Close()
	if _, err := r.Run(compileForTest(t, `
var Class = { create: function () { return function () { this.initialize.apply(this, arguments) } } };
var classes = [];
for (var k = 0; k < 100; k++) {
  var C = Class.create();
  C.prototype = { initialize: function (x) { this.x = x } };
  classes.push(C);
}
for (var r = 0; r < 3; r++) for (var k = 0; k < 100; k++) new classes[k](r);
function fresh(k) { return new classes[k](0) }`)); err != nil {
		t.Fatal(err)
	}
	objs := make([]Object, 100)
	first := map[uint64]int{}
	pair := [2]int{-1, -1}
	sc := r.heap.OpenHandleScope()
	defer r.heap.CloseHandleScope(sc)
	for k := range objs {
		v, err := r.Run(compileForTest(t, fmt.Sprintf("fresh(%d)", k)))
		if err != nil {
			t.Fatal(err)
		}
		r.heap.PinValue(v.HeapValue())
		objs[k] = v.Object()
		if r.objFlags(objs[k])&objPolyProto != 0 {
			t.Fatalf("classes[%d]'s object keeps its prototype in its table", k)
		}
		slot := r.objShape(objs[k]).number() % fwdWays
		if j, ok := first[slot]; ok && pair[0] < 0 && r.objShape(objs[j]) != r.objShape(objs[k]) {
			pair = [2]int{j, k}
		}
		first[slot] = k
	}
	if pair[0] < 0 {
		t.Fatal("no two layouts share an entry")
	}
	v, err := r.Run(compileForTest(t, "classes[0]"))
	if err != nil {
		t.Fatal(err)
	}
	cl := r.objFn(v.Object()).closure
	c := r.regOf(cl)
	site := int(c.fwdSites & 0xffff)
	key := cl.names[c.siteName[site]]
	cl.ic[site].fills = maxCacheFills
	cl.fwd = nil
	var e *propCache
	for i := range 100 {
		e = r.fwdCache(cl, site, objs[pair[i%2]], key)
	}
	if e.fills != 2 {
		t.Errorf("two layouts of one entry, constructed in turn: %d fills, want 2", e.fills)
	}
	for _, k := range pair {
		if m, ok := r.cachedData(e, objs[k], key); !ok || !m.IsObject() {
			t.Errorf("classes[%d]'s method not answered by its entry", k)
		}
	}
}
