package vm

import (
	"fmt"
	"runtime"
	"strconv"
	"strings"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
	"github.com/go-quickjs/go-quickjs/internal/heap"
	weak "github.com/go-quickjs/go-quickjs/internal/weakref"
)

// rerunScripts are programs a host runs again and again in one realm, each
// made for what a run of it leaves in the shape tree.
var rerunScripts = []struct{ name, src string }{
	{"two literals", `var o = {a: 1, b: 2}, p = {c: 3, d: 4}; o.a + p.d`},
	{"literals of several shapes", `
		var a = {x: 1}, b = {x: 1, y: 2}, c = {y: 1, x: 2}, d = {}, e = {"k-1": 1, 2: 2}, f = {get g() { return 1 }, set g(v) {}}
		d.later = a.x + b.y + c.x; f.g`},
	{"nested literals", `var o = {a: {b: {c: {d: 1}}, e: [{f: 1}, {f: 2}]}, g: {h: 1}}; o.a.b.c.d + o.a.e[1].f`},
	{"spread and rest", `var a = {x: 1, y: 2}, b = {...a, z: 3}, {x, ...c} = b; c.z`},
	{"literal in a function", `function f(i) { return {i, j: i + 1} } var s = 0; for (var i = 0; i < 10; i++) s += f(i).j; s`},
	{"classes", `{
		class A { constructor() { this.x = 1 } m() { return this.x } static s = 2 }
		class B extends A { #p = 3; constructor() { super(); this.y = 2 } get p() { return this.#p } }
		var o = new B(); o.m() + o.y + o.p + A.s }`},
	{"functions", `
		function F(a) { this.a = a; this.b = a + 1 }
		F.prototype.get = function () { return this.a }
		F.tag = "f"
		var o = new F(1); o.get() + new F(2).b`},
	{"closures", `
		function counter() { var n = 0; return { inc: () => ++n, get: function () { return n } } }
		var c = counter(); c.inc(); c.inc(); c.get()`},
	{"regexps", `var m = /(?<y>\d+)-(\d+)/.exec("10-20"), r = /a/g; m.groups.y + "abab".replace(/b/g, "c") + r.lastIndex`},
	{"arguments", `function f() { return arguments.length + arguments[0] } function g(a) { "use strict"; arguments[0] = 2; return arguments[0] } f(1, 2) + g(1)`},
	{"generators and promises", `
		function* g() { yield {v: 1}; yield {v: 2} }
		var s = 0; for (var x of g()) s += x.v
		Promise.resolve({w: 1}).then(o => ({w: o.w + 1})); s`},
	{"prototypes of literals", `
		var base = {m() { return 1 }}, o = {__proto__: base, a: 1}, p = Object.create(base), q = Object.create({n: 1})
		p.b = 2; q.c = 3; o.m() + p.b + q.n`},
}

// liveShapesAfter runs run n times in r and reports the tree's count.
func liveShapesAfter(t *testing.T, r *Runtime, n int, run func(i int) error) int {
	t.Helper()
	for i := 0; i < n; i++ {
		if err := run(i); err != nil {
			t.Fatal(err)
		}
	}
	return liveShapes(r)
}

// A program run again and again in one realm leaves the tree no bigger than
// its first few runs did: each run prepared its code anew, so that each of
// its object literals had a new root and new shapes grown from it, which
// went with the run's closures, but were counted against the realm's
// Object.prototype, which in a runtime's only realm is never collected. Two
// literals reached maxShapes in 20,000 runs, and from then on no object had
// a shared layout. Whether the host runs it as a Program, whose literals'
// roots are kept, or otherwise, whose shapes go with each run.
func TestShapeReruns(t *testing.T) {
	// Serial: forces collections (liveShapes), each of every running
	// test's heap: beside the parallel tests it took ten to twenty times
	// as long, and slowed the rest.
	testShapeReruns(t, sweepSlack, func() *Runtime { return newTestRuntime(t, Config{}) })
}

// TestLiteralRootsLeaveTheCount: the roots of new code's literals are out of
// the tree's count once a turn is over, and in a turn at the script's checks
// for interrupts. Counted for good they had a host that evaluates new
// code pay for a sweep of the tree every 49,152 literals.
func TestLiteralRootsLeaveTheCount(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{})
	run := func(n int, src string) {
		t.Helper()
		for range n {
			if _, err := r.Run(compileForTest(t, src)); err != nil {
				t.Fatal(err)
			}
			if err := r.DrainJobs(); err != nil {
				t.Fatal(err)
			}
		}
	}
	run(1, `({__proto__: null, b: 1})`)
	before := r.shapes.count
	run(100, `({__proto__: null, b: 1})`)
	if n := r.shapes.count - before; n != 0 {
		t.Errorf("a hundred runs of a literal's new code left %d roots in the tree's count", n)
	}
	const evals = 30_000
	most := 0
	r.SetEvaluator(func(source string, req EvalRequest) (*bytecode.Function, error) {
		most = max(most, r.shapes.count-before)
		return captureEvaluator(source, req)
	})
	run(1, `for (let i = 0; i < `+strconv.Itoa(evals)+`; i++) eval("({__proto__: null, b: 1})")`)
	if most > evals/2 {
		t.Errorf("%d of a loop's %d roots were in the count at once", most, evals)
	}
}

// testShapeReruns is TestShapeReruns for runtimes newRuntime makes, the tree
// allowed to grow by slack of what a budget's chunk or two can keep.
func testShapeReruns(t *testing.T, slack int, newRuntime func() *Runtime) {
	for _, mode := range rerunModes {
		t.Run(mode.name, func(t *testing.T) {
			for _, s := range rerunScripts {
				t.Run(s.name, func(t *testing.T) {
					r := newRuntime()
					defer r.Close()
					fn := compileForTest(t, s.src)
					run := func(int) error { return mode.run(r, fn) }
					first := liveShapesAfter(t, r, 200, run)
					second := liveShapesAfter(t, r, 800, run)
					third := liveShapesAfter(t, r, 1000, run)
					t.Logf("after 200, 1000 and 2000 runs: %d, %d, %d shapes", first, second, third)
					if third > first+slack || second > first+slack {
						t.Errorf("after 200, 1000 and 2000 runs the tree holds %d, %d and %d shapes; want it flat", first, second, third)
					}
				})
			}
		})
	}
}

// rerunModes are the ways a host runs one compiled script again.
var rerunModes = []struct {
	name string
	run  func(r *Runtime, fn *bytecode.Function) error
}{
	{"Run", func(r *Runtime, fn *bytecode.Function) error {
		if _, err := r.Run(fn); err != nil {
			return err
		}
		return r.DrainJobs()
	}},
	{"RunProgram", func(r *Runtime, fn *bytecode.Function) error {
		if _, err := RunProgram[struct{}](r, fn); err != nil {
			return err
		}
		return r.DrainJobs()
	}},
}

// A literal of a program that says no list of keys starts from the same root
// at each run, though no object of the last run is left, and none of its
// templates, which a second collection with no run between lets go of
// (sweepKept).
func TestProgramRootsOutliveACollection(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{})
	fn := compileForTest(t, "({['b' + 1]: 2, c: 3})")
	var first *shape
	for run := range 5 {
		v, err := RunProgram[struct{}](r, fn)
		if err != nil {
			t.Fatal(err)
		}
		root := r.objShape(v.Object())
		for root.parent != nil {
			root = root.parent
		}
		if first == nil {
			first = root
		}
		if root != first || root.recordDead {
			t.Fatalf("run %d started from root %p (dead %t), the first from %p", run, root, root.recordDead, first)
		}
		collectApart(r)
		collectApart(r)
	}
}

// Programs run in turn keep the tree as flat as one does.
func TestShapeRerunsAlternating(t *testing.T) {
	// Serial: forces collections (liveShapes), each of every running
	// test's heap: beside the parallel tests it took ten to twenty times
	// as long, and slowed the rest.
	for _, mode := range rerunModes {
		t.Run(mode.name, func(t *testing.T) {
			// Serial: forces collections (runtime.GC), each a cycle over the
			// whole process's heap, which beside the parallel tests scans
			// theirs too and stalls them.
			r := newTestRuntime(t, Config{})
			defer r.Close()
			var fns []*bytecode.Function
			for _, s := range rerunScripts {
				fns = append(fns, compileForTest(t, s.src))
			}
			run := func(i int) error { return mode.run(r, fns[i%len(fns)]) }
			first := liveShapesAfter(t, r, 200*len(fns), run)
			second := liveShapesAfter(t, r, 800*len(fns), run)
			t.Logf("after 200 and 1000 rounds: %d, %d shapes", first, second)
			if second > first+sweepSlack {
				t.Errorf("after 200 and 1000 rounds the tree holds %d and %d shapes; want it flat", first, second)
			}
		})
	}
}

// A host that compiles what it runs each time -- Eval, for each request --
// or code that evaluates source has no program to run again, and each run a
// new literal: the tree stays as flat as for a Program.
func TestShapeFreshCodeRuns(t *testing.T) {
	// Serial: forces collections (liveShapes), each of every running
	// test's heap: beside the parallel tests it took ten to twenty times
	// as long, and slowed the rest.
	r := newTestRuntime(t, Config{})
	defer r.Close()
	run := func(i int) error {
		_, err := r.Run(compileForTest(t, fmt.Sprintf(`var o = {a: %d, b: {c: 1}}, e = {}; o.a`, i)))
		return err
	}
	first := liveShapesAfter(t, r, 200, run)
	second := liveShapesAfter(t, r, 1800, run)
	t.Logf("after 200 and 2000 runs: %d, %d shapes", first, second)
	if second > first+sweepSlack {
		t.Errorf("after 200 and 2000 runs the tree holds %d and %d shapes; want it flat", first, second)
	}
}

// Past what the tree held on main, a program's runs have left it room: a
// new constructor's objects and a new literal's share a layout, and the
// program's own literals have kept theirs.
func TestShapeAfterReruns(t *testing.T) {
	for _, mode := range rerunModes {
		t.Run(mode.name, func(t *testing.T) {
			r := newTestRuntime(t, Config{})
			defer r.Close()
			fn := compileForTest(t, `var o = {a: 1, b: 2}, p = {c: 3, d: 4}; o.a + p.d`)
			for i := 0; i < 25000; i++ {
				if err := mode.run(r, fn); err != nil {
					t.Fatal(err)
				}
			}
			if got := liveShapes(r); got > 64 {
				t.Fatalf("after 25,000 runs the tree holds %d shapes", got)
			}
			v, err := r.Run(compileForTest(t, `
				function Q(a) { this.a = a; this.b = a + 1 }
				function make(a) { return new Q(a) }
				function lit(a) { return {u: a, v: 2} }
				// The first object made on a prototype keeps it in its table
				// (polyproto.go): the ones compared are made after it.
				make(0)
				var q1 = make(1), q2 = make(2), l1 = lit(1), l2 = lit(2)
				String(q1.a + q2.b + l1.u + l2.v)`))
			if err != nil {
				t.Fatal(err)
			}
			if got := r.strGo(v.String()); got != "7" {
				t.Fatalf("got %s, want 7", got)
			}
			for _, pair := range [][2]string{{"q1", "q2"}, {"l1", "l2"}} {
				a, b := globalObject(r, pair[0]), globalObject(r, pair[1])
				if r.objShape(a) != r.objShape(b) || r.objShape(a).unique || r.objShape(a).loose {
					t.Errorf("%s and %s: shapes %p and %p, unique %v; want one shared layout", pair[0], pair[1], r.objShape(a), r.objShape(b), r.objShape(a).unique)
				}
			}
			if o := globalObject(r, "o"); r.objShape(o).unique || r.objShape(o).loose {
				t.Errorf("the program's literal: unique %v, loose %v; want a shared layout", r.objShape(o).unique, r.objShape(o).loose)
			}
		})
	}
}

// programsForTest is the programs the current realm keeps.
func programsForTest(r *Runtime) *programTable {
	return r.objShape(r.proto.object).side.programs
}

// runProgramForTest runs fn as a Program and drains the jobs it left.
func runProgramForTest(t testing.TB, r *Runtime, fn *bytecode.Function) Value {
	t.Helper()
	v, err := RunProgram[struct{}](r, fn)
	if err != nil {
		t.Fatal(err)
	}
	cell := r.NewHostRoot(v) // the jobs may collect
	defer r.ReleaseHostRoot(cell)
	if err := r.DrainJobs(); err != nil {
		t.Fatal(err)
	}
	return v
}

// A Program's literals start from the roots the realm keeps for it: its
// second run, and each after it, grows the tree by nothing, with no
// collection to give anything back, and its objects have the layouts the
// first run's had. Each run had made its literals' shapes anew, and what any
// cache or native code knew of them was of one run.
func TestProgramRerunsMakeNoShapes(t *testing.T) {
	t.Parallel()
	for _, s := range rerunScripts[:5] {
		t.Run(s.name, func(t *testing.T) {
			r := newTestRuntime(t, Config{})
			defer r.Close()
			fn := compileForTest(t, s.src)
			runProgramForTest(t, r, fn)
			settleSites[struct{}](r)
			count := r.shapes.count
			shapes := map[string]*shape{}
			for _, name := range []string{"o", "a", "b"} {
				if p := r.objGetOwn(r.global, r.atoms.intern(name)); p.ok() && p.value().IsObject() {
					shapes[name] = r.objShape(p.value().Object())
				}
			}
			for run := 2; run <= 50; run++ {
				runProgramForTest(t, r, fn)
				settleSites[struct{}](r)
				if r.shapes.count != count {
					countFatalf(t, "run %d: the tree counts %d shapes, %d after the first", run, r.shapes.count, count)
				}
				for name, sh := range shapes {
					if o := globalObject(r, name); r.objShape(o) != sh {
						countFatalf(t, "run %d: %s has a layout the first run's had not", run, name)
					}
				}
			}
		})
	}
}

// What a run learned of a literal's objects' room, the next starts with.
func TestProgramRerunsKeepRoom(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{})
	defer r.Close()
	fn := compileForTest(t, `var o = {a: 1}; o.b = 2; o.c = 3; o.d = 4; o.e = 5`)
	runProgramForTest(t, r, fn)
	first := r.objShape(globalObject(r, "o")).root()
	if first.slack == 0 {
		t.Fatal("the literal's objects learned no room")
	}
	runProgramForTest(t, r, fn)
	if root := r.objShape(globalObject(r, "o")).root(); root != first {
		t.Errorf("the second run's object grew from root %p, the first's from %p", root, first)
	}
}

// A literal keeps its object's meaning however many runs share its root:
// each run's objects are its own, what it does to them is not seen by the
// next, and a run that keeps one sees it unchanged.
func TestProgramRerunsAnswers(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{})
	defer r.Close()
	fn := compileForTest(t, `
		var kept = this.kept || (this.kept = {n: 0, list: []})
		var o = {a: kept.n, b: {c: kept.n * 2}, __proto__: {p: 1}}
		function make(i) { return {i, get twice() { return this.i * 2 }, ["k" + (i & 1)]: i} }
		var m = make(kept.n)
		delete o.a
		o.d = 1
		Object.freeze(m)
		kept.list.push(m)
		kept.n++
		JSON.stringify([Object.keys(o), o.p, o.b.c, Object.keys(m), m.twice, kept.list.length, Object.getPrototypeOf({}) === Object.prototype])`)
	for run := 0; run < 6; run++ {
		want := fmt.Sprintf(`[["b","d"],1,%d,["i","twice","k%d"],%d,%d,true]`, run*2, run&1, run*2, run+1)
		if got := r.strGo(runProgramForTest(t, r, fn).String()); got != want {
			t.Fatalf("run %d: got %s, want %s", run, got, want)
		}
	}
}

// Each realm has roots of its own for a program, of its own Object.prototype:
// a realm's objects never have another's layouts.
func TestProgramRerunsRealmsApart(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{})
	defer r.Close()
	fn := compileForTest(t, `var o = {a: 1}; o instanceof Object && Object.getPrototypeOf(o) === Object.prototype`)
	inRealm := func(re *Realm) Object {
		t.Helper()
		var o Object
		r.InRealm(re, func() {
			if v := runProgramForTest(t, r, fn); !v.Truthy() {
				t.Fatal("an object of another realm's prototype")
			}
			o = globalObject(r, "o")
		})
		return o
	}
	a, b := r.NewRealm(), r.NewRealm()
	aRoot, bRoot := r.NewRealmRoot(a), r.NewRealmRoot(b)
	defer func() {
		r.heap.ReleaseHostRoot(aRoot)
		r.heap.ReleaseHostRoot(bRoot)
	}()
	for range 3 {
		x, y := inRealm(a), inRealm(b)
		if r.objShape(x) == r.objShape(y) || r.objShape(x).root() == r.objShape(y).root() {
			t.Fatal("two realms share a literal's layout")
		}
		if r.objShape(x).proto != a.proto.object || r.objShape(y).proto != b.proto.object {
			t.Fatal("a literal's layout is of another realm's prototype")
		}
	}
}

// Keeping a program's roots keeps neither a realm a host has dropped nor a
// program it has.
func TestProgramRerunsLetGo(t *testing.T) {
	// Serial: waits a bounded time for the collector to free realms
	// (realmsAlive).
	t.Run("realms", func(t *testing.T) {
		r := newTestRuntime(t, Config{})
		defer r.Close()
		fn := compileForTest(t, `var o = {a: 1, b: 2}, e = {}; function f() { return {c: 1, d: 2} } f()`)
		const realms = 200
		var refs []weak.Pointer[Realm]
		for range realms {
			re, drop := rootedRealm(r)
			refs = append(refs, weak.Make(re))
			r.InRealm(re, func() {
				runProgramForTest(t, r, fn)
				runProgramForTest(t, r, fn)
			})
			drop()
		}
		if n := realmsAlive(r, refs); n != 0 {
			t.Fatalf("%d realms alive", n)
		}
		if n := liveShapes(r); n > sweepSlack {
			t.Errorf("%d shapes left of %d realms'", n, realms)
		}
	})
	t.Run("programs", func(t *testing.T) {
		r := newTestRuntime(t, Config{})
		defer r.Close()
		const programs = 2000
		var last weak.Pointer[bytecode.Function]
		for i := range programs {
			fn := compileForTest(t, fmt.Sprintf(`var o = {a: %d, b: {c: 1}}`, i))
			last = weak.Make(fn)
			runProgramForTest(t, r, fn)
			if i%500 == 0 {
				runtime.GC()
			}
		}
		// A program's template is kept by the first major collection after
		// its run (traceKept) and let go by the second; Go's then collects
		// the program, and the next major collection drops its roots.
		r.heap.CollectMajor()
		r.heap.CollectMajor()
		runtime.GC()
		runtime.GC()
		if last.Value() != nil {
			t.Error("the last program, dropped, is alive")
		}
		r.heap.CollectMajor()
		if n := len(programsForTest(r).byCode); n > 2 {
			t.Errorf("the realm keeps %d programs' roots of %d, each dropped", n, programs)
		}
		if n := liveShapes(r); n > 1024*4 {
			t.Errorf("the tree holds %d shapes", n)
		}
	})
}

// A program whose literals' objects are given keys it makes up grows shapes
// from its roots at each run, which go with the objects given them: the
// roots are kept for as long as the program is, made once, and the tree
// holds no more than what its last run's objects have.
func TestProgramRerunsMakingUpKeys(t *testing.T) {
	// Serial: forces collections (liveShapes), each of every running
	// test's heap: beside the parallel tests it took ten to twenty times
	// as long, and slowed the rest.
	r := newTestRuntime(t, Config{})
	defer r.Close()
	// Keys from a few, in orders of their own: each level of an object's
	// path has room for a transition no run has taken.
	fn := compileForTest(t, `
		var x = this.x = this.x || 1, o = {}
		for (var i = 0; i < 6; i++) {
			x = (Math.imul(x, 1103515245) + 12345) & 0x7fffffff
			o["k" + (x >> 8) % 60] = i
		}
		this.x = x`)
	runProgramForTest(t, r, fn)
	base := liveShapes(r)
	kept := programsForTest(r).byCode[weak.Make(fn)]
	lets := 0
	for run := 0; run < 60000; run++ {
		runProgramForTest(t, r, fn)
		if p := programsForTest(r).byCode[weak.Make(fn)]; p != kept {
			kept = p
			lets++
		}
	}
	n := liveShapes(r)
	t.Logf("roots made again %d times; %d shapes live, %d after the first run; %d sweeps", lets, n, base, r.shapes.stats.Sweeps)
	if lets != 0 {
		t.Errorf("the program's roots made again %d times", lets)
	}
	if n > base+16 {
		t.Errorf("the tree holds %d shapes of a program that made up its keys, %d after its first run", n, base)
	}
	if r.shapes.count >= maxShapes {
		t.Error("the tree is full")
	}
}

// An object given a thousand keys one at a time from {} has a shared
// layout of a thousand keys, grown from the realm's root for {}. A literal
// of a thousand keys grows no chain at all: it has a layout of its own
// (literalOwnTable).
func TestShapeOfAThousandKeys(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name   string
		shared bool
		key    func(b *strings.Builder, i int)
		start  string
		end    string
	}{
		{"literal", false, func(b *strings.Builder, i int) { fmt.Fprintf(b, "k%d: %d,", i, i) }, "var o = {", "}; o"},
		{"additions", true, func(b *strings.Builder, i int) { fmt.Fprintf(b, "o.k%d = %d;", i, i) }, "var o = {};", "o"},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			r := newTestRuntime(t, Config{})
			var b strings.Builder
			b.WriteString(c.start)
			for i := range 1000 {
				c.key(&b, i)
			}
			b.WriteString(c.end)
			v, err := r.Run(compileForTest(t, b.String()))
			if err != nil {
				t.Fatal(err)
			}
			s := r.objShape(v.Object())
			if !c.shared {
				if s == nil || !s.unique || s.n != 1000 {
					t.Fatalf("a literal of a thousand keys: unique %v, %d keys; want a layout of its own of 1000", s != nil && s.unique, s.n)
				}
				return
			}
			if s == nil || s.unique || s.n != 1000 {
				t.Fatalf("no shared layout of a thousand keys: %+v", s)
			}
			if root := s.root(); root.rootClass != emptyRootClass {
				t.Fatalf("the layout grew from a root of class %d, not the realm's for {}", root.rootClass)
			}
		})
	}
}

// A program run in a runtime after another ran it starts the caches of its
// functions' literals with the realm's roots before any of them runs, each
// function's caches made at once: they had been grown a literal at a time,
// which for a function of many literals copied them as many times.
func TestProgramSeedsItsCachesAtOnce(t *testing.T) {
	// Serial: counts the process's allocation.
	const literals = 4000
	fn := compileForTest(t, "function f() { return ["+strings.Repeat("{a: 1},", literals)+"].length }; f()")
	for i := range 2 {
		r := newTestRuntime(t, Config{})
		m0 := figuresOf(r)
		v, err := RunProgram[struct{}](r, fn)
		m1 := m0.since(t, r, literals*(heap.ObjectHdrSize+4*heap.ValueSize))
		r.Close()
		if err != nil || v != Float(literals) {
			t.Fatalf("runtime %d: %v, %v, want %d", i, v, err, literals)
		}
		// The caches are 320 KB; copied for each literal, 640 MB.
		if got := m1.bytes; got > 32<<20 {
			t.Errorf("runtime %d allocated %d MB, want under 32", i, got>>20)
		}
	}
}
