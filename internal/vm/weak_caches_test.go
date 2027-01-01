package vm

import (
	"slices"
	"strings"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/heap"
)

// youngCacheCase is one way a function's cache comes to hold a young
// object: a script that has the cache filled with one, drops the object and
// calls minorGC.
type youngCacheCase struct {
	name string
	// kind is what checkCachesListed calls the cache, fn its function.
	kind, fn string
	// turns are the scripts run, each a turn of its own; their results,
	// joined, are want.
	turns []string
	want  string
}

var youngCacheCases = []youngCacheCase{
	{"a method's holder", "the property cache", "read", []string{`
		function read(o) { return o.x }
		function fill() { var o = Object.create({ x: 1 }); for (var i = 0, s = 0; i < 20; i++) s += read(o); return s }
		var a = fill(); minorGC(); a + "," + fill()`}, "20,20"},
	{"an addition's prototype", "the property cache", "add", []string{`
		function add(o) { o.y = 4; return o.y }
		function fill() { var p = {}; return add(Object.create(p)) + add(Object.create(p)) + add(Object.create(p)) }
		var a = fill(); minorGC(); a + "," + fill()`}, "12,12"},
	{"the second of a site's entries", "the property cache", "read", []string{`
		var kept = Object.create({ x: 1 });
		function read(o) { return o.x }
		for (var i = 0; i < 20; i++) read(kept);
		minorGC();
		function fill() { var o = Object.create({ x: 5, z: 1 }), s = 0; for (var i = 0; i < 20; i++) s += read(o) + read(kept); return s }
		var a = fill(); minorGC(); a + "," + fill()`}, "120,120"},
	{"a call's callee", "the call cache", "call", []string{`
		function call(f) { return f(3) }
		function fill() { var k = 2; var f = function (x) { var a = [x]; return a[0] * k }; for (var i = 0, s = 0; i < 20; i++) s += call(f); return s }
		var a = fill(); minorGC(); a + "," + fill()`}, "120,120"},
	{"a callee of the template the cache has, met first after a collection", "the call cache", "call", []string{`
		function make(k) { return function (x) { var a = [x]; return a[0] * k } }
		var kept = make(1);
		function call(f) { return f(3) }
		function twice(f) { return call(f) + call(f) }
		for (var i = 0; i < 20; i++) twice(kept);
		minorGC(); minorGC();
		function fill() { return twice(make(2)) }
		var a = fill(); minorGC(); a + "," + fill()`}, "12,12"},
	{"a method's receiver", "the call cache", "call", []string{`
		function call(o) { return o.m(3) }
		function fill() { var o = { k: 2, m: function (x) { var a = [x]; return a[0] * this.k } }; for (var i = 0, s = 0; i < 20; i++) s += call(o); return s }
		var a = fill(); minorGC(); a + "," + fill()`}, "120,120"},
	{"a class", "the call cache", "make", []string{`
		function make(C) { return new C(3) }
		function fill() { var C = class { constructor(v) { this.v = v; this.w = [v] } }; for (var i = 0; i < 40; i++) make(C); return make(C).v }
		var a = fill(); minorGC(); a + "," + fill()`}, "3,3"},
	{"a prototype given anew", "the construction cache", "make", []string{`
		function C(v) { this.v = v }
		function make() { return new C(3) }
		C.prototype = { k: 1 };
		for (var i = 0; i < 40; i++) make();
		minorGC(); minorGC();
		function fill() { C.prototype = { k: 2 }; for (var i = 0, o; i < 40; i++) o = make(); return o.v + o.k }
		var a = fill(); minorGC(); a + "," + fill()`}, "5,5"},
	{"an initializer a constructor forwards to", "the construction cache", "make", []string{`
		function C() { this.initialize.apply(this, arguments) }
		function first(v) { this.v = v }
		C.prototype.initialize = first;
		function make() { return new C(3) }
		for (var i = 0; i < 40; i++) make();
		minorGC(); minorGC();
		function fill() { C.prototype.initialize = function (v) { this.v = v + 1 }; for (var i = 0, o; i < 40; i++) o = make(); C.prototype.initialize = first; return o.v }
		var a = fill(); minorGC(); a + "," + fill()`}, "4,4"},
}

// runYoungCacheCase runs c's scripts in r, each minorGC a minor collection.
// It returns their results and the caches that name a young object at the
// collections, those no store would have listed were the lists empty. Where
// the heap made a major collection meanwhile, after which nothing is young,
// clean is false.
func runYoungCacheCase(t *testing.T, r *Runtime, c youngCacheCase) (got string, young []string, clean bool) {
	t.Helper()
	minor := r.NewFunction("minorGC", 0, func(rt *Runtime, _ Value, _ []Value) (_ Value, err error) {
		lists := rt.young
		rt.young = youngCaches{}
		young = append(young, rt.cachesUnlisted()...)
		rt.young = lists
		majors := rt.heap.MemoryStats().MajorGCs
		collectBelow(rt, rt.heap.CollectMinor)
		if rt.heap.MemoryStats().MajorGCs != majors && heapSteps.Every == 0 { // or it ends a mark in steps
			t.Error("a minor collection was made a major")
		}
		return Undefined, nil
	})
	if err := r.SetProp(Obj(r.Global()), r.Intern("minorGC"), minor); err != nil {
		t.Fatal(err)
	}
	r.heap.CollectMajor() // what the runtime was made with is old
	majors := r.heap.MemoryStats().MajorGCs
	for _, src := range c.turns {
		v, err := r.Run(compileForTest(t, src))
		if err != nil {
			t.Fatal(err)
		}
		got += r.toGoString(t, v)
	}
	return got, young, r.heap.MemoryStats().MajorGCs == majors
}

func (r *Runtime) toGoString(t *testing.T, v Value) string {
	t.Helper()
	s, err := r.ToString(v)
	if err != nil {
		t.Fatal(err)
	}
	return r.strCopyGo(s)
}

// A cache that takes a young object is one a minor collection looks
// through, whichever store filled it: the site answers right after the
// object died, and the check of a heap that poisons (checkCachesListed)
// finds each cache with a young object among those listed. Each case has a
// young object in what it is about as it collects.
func TestYoungCachesListed(t *testing.T) {
	t.Parallel()
	testYoungCaches(t, youngCacheCases, true, func(t *testing.T) *Runtime { return newTestRuntime(t, Config{}) })
}

// testYoungCaches runs the cases, each in a runtime newRuntime makes for its test. Where
// filled is false, only their answers and the lists' completeness are looked
// at, not that the cache a case is about came to hold a young object.
func testYoungCaches(t *testing.T, cases []youngCacheCase, filled bool, newRuntime func(t *testing.T) *Runtime) {
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			var got string
			var young []string
			for clean := false; !clean; clean = clean || !countsJudged() {
				got, young, clean = runYoungCacheCase(t, newRuntime(t), c)
			}
			if got != c.want {
				t.Errorf("got %s, want %s", got, c.want)
			}
			if !filled || c.kind == "the construction cache" && !newRuntime(t).runNative {
				return // the native handlers alone fill it
			}
			if !slices.ContainsFunc(young, func(s string) bool {
				return strings.HasPrefix(s, c.kind+" ") && strings.HasSuffix(s, ` "`+c.fn+`"`)
			}) {
				countErrorf(t, "no collection found a young object in %s of %s, but in\n%s", c.kind, c.fn, strings.Join(young, "\n"))
			}
		})
	}
}

// Each way Go fills a cache lists it, with an object that dies at once: a
// named site's and a computed key's, a global name's, a constant's string.
// An initializer's cache, which native code fills, is looked at whatever
// it holds. A cache of what is old is not listed. The heap checks each minor
// collection against a trace of everything, which finds what the template of
// a function holds and the minor freed.
func TestYoungCachesListedInGo(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{test: &testConfig{heapChecks: &heap.Checks{VerifyMinor: true}}})
	r.heap.CollectMajor()
	if _, err := r.Run(compileForTest(t, `globalThis.g = 1; function f(o, k) { return o.x + o[k] + g } f({ x: 1, y: 2 }, "y")`)); err != nil {
		t.Fatal(err)
	}
	cl := r.objFn(r.objGetOwn(r.global, r.atoms.intern("f")).value().Object()).closure
	site := func() *propCache { cl.ic[0] = propCache{shape: noShape, ownShape: noShape}; return &cl.ic[0] }
	entry := func(o Object) propCache {
		return propCache{shape: remember(r.objShape(r.global)), p1: o}
	}
	for _, c := range []struct {
		name string
		fill func(Object)
		held func() Object
	}{
		{"a named site's", func(o Object) { r.fillCache(site(), entry(o), false) }, func() Object { return cl.ic[0].p1 }},
		{"a computed key's", func(o Object) { r.fillKeyed(site(), entry(o)) }, func() Object { return cl.ic[0].p1 }},
		{"a global name's", func(o Object) { r.cacheGlobal(site(), o) }, func() Object { return cl.ic[0].p1 }},
		{"a global slot's", func(o Object) { r.noteGlobalSlot(site(), o, 0) }, func() Object { return cl.ic[0].p1 }},
		{"an initializer's", func(o Object) {
			if cl.ctorInit == nil {
				cl.ctorInit = &initCache{}
				r.young.inits = append(r.young.inits, cl.closureCode)
			}
			cl.ctorInit.p1 = o
		}, func() Object { return cl.ctorInit.p1 }},
	} {
		c.fill(r.NewObject())
		if c.held() == 0 {
			t.Errorf("%s cache was not filled", c.name)
		}
		r.heap.CollectMinor()
		if c.held() != 0 {
			t.Errorf("%s cache holds the dead object", c.name)
		}
		keep := r.NewObject()
		keepValue(t, r, Obj(keep))
		c.fill(keep)
		r.heap.CollectMinor()
		c.fill(keep)
		if n := len(r.young.props); n != 0 && !r.heap.MarkOpen() {
			t.Errorf("%s: %d caches listed for an old object, want none", c.name, n)
		}
		r.heap.CollectMinor()
		if c.held() != keep {
			t.Errorf("%s cache lost a live object", c.name)
		}
	}
	const text = "a constant that nothing holds"
	r.constString(text)
	r.heap.CollectMinor()
	if _, ok := r.strConsts[text]; ok {
		t.Error("the constants hold the dead string")
	}
}

// A template that has died is let go of with its initializer's cache by a heap that has
// major collections alone, as by one that has minor ones.
func TestDeadInitializersLeaveInMajor(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{})
	fn := compileForTest(t, `(function () { class C { constructor(a, b) { this.a = a; this.b = b } } return new C(1, 2).a })()`)
	most := 0
	for range 20 {
		if _, err := r.Run(fn); err != nil {
			t.Fatal(err)
		}
		most = max(most, len(r.young.inits))
		collectApart(r)
	}
	// The last run's stays for one collection, since the program has run.
	collectApart(r)
	if n := r.HeapStats().MinorGCs; n != 0 {
		countFatalf(t, "%d minor collections, want none", n)
	}
	if most == 0 {
		t.Fatal("no template has an initializer's cache")
	}
	if n := len(r.young.inits); n != 0 {
		t.Errorf("%d dead templates are listed, of 20 runs", n)
	}
}

// A template that died and is given a record again has its initializer's cache looked at by
// minor collections as before, and is on their list once.
func TestRevivedInitializerIsLookedAt(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name  string
		since int
	}{{"at once", 0}, {"after a collection", 1}} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			r := newTestRuntime(t, Config{})
			r.atoms.keepDead = false // a template given a record again is what it tests
			v, err := r.Run(compileForTest(t, `var C = class { constructor(a, b) { this.a = a; this.b = b } }; new C(1, 2); C`))
			if err != nil {
				t.Fatal(err)
			}
			tmpl := r.templateTable[r.objFn(v.Object()).closure.recordID]
			if _, err := r.Run(compileForTest(t, `C = null; 0`)); err != nil {
				t.Fatal(err)
			}
			for n := 0; !tmpl.recordDead; n++ {
				if n == 20 {
					t.Fatal("the template does not die")
				}
				r.heap.CollectMajor()
			}
			for range c.since {
				r.heap.CollectMajor()
			}
			if tmpl.ctorInit == nil {
				t.Fatal("the template has no initializer's cache")
			}
			r.registerTemplateClosure(tmpl)
			listed := 0
			for _, cc := range r.young.inits {
				if cc == tmpl.closureCode {
					listed++
				}
			}
			if listed != 1 {
				t.Errorf("the template is listed %d times, want once", listed)
			}
			tmpl.ctorInit.p1 = r.NewObject()
			r.heap.CollectMinor()
			if tmpl.ctorInit.p1 != 0 {
				t.Error("the initializer's cache holds the dead object")
			}
		})
	}
}

// The template of a function holds nothing its caches name, in a major
// collection as in a minor: what a global's site and the initializer's cache
// name dies in both, with the function alive.
func TestCachesHoldNothingInMajor(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{})
	if _, err := r.Run(compileForTest(t, `
		globalThis.g = 1; function f() { return g } f();
		var kept, dropped;
		function pair() { return class { constructor(a, b) { this.a = a; this.b = b } } }
		(function () {
			kept = pair();
			for (var i = 0; i < 20; i++) new kept(i, 1);
			var C = pair();
			for (var i = 0; i < 20; i++) new C(i, 2);
			dropped = new WeakRef(C.prototype);
		})()`)); err != nil {
		t.Fatal(err)
	}
	cl := r.objFn(r.objGetOwn(r.global, r.atoms.intern("f")).value().Object()).closure
	site := &cl.ic[0]
	*site = propCache{shape: noShape, ownShape: noShape}
	r.cacheGlobal(site, r.NewObject())
	ci := initCacheOf(r, "kept")
	if r.runNative && (ci == nil || ci.p1 == 0) {
		// Not judged under stress: a collection between the script's last use
		// of the class and its end empties the cache, as this one is to.
		countFatalf(t, "the initializer's cache was not filled")
	}
	r.heap.CollectMajor()
	if site.p1 != 0 {
		t.Error("a global's site holds the object it alone names")
	}
	if ci != nil && ci.p1 != 0 {
		t.Error("the initializer's cache holds the prototype of a class that is gone")
	}
	if v, err := r.Run(compileForTest(t, `dropped.deref() === undefined && new kept(3, 4).b === 4`)); err != nil || v != True {
		t.Errorf("a class of the template: got %v, %v, want it gone and the other's instances right", v, err)
	}
}

// The array a site's literals share is the template's, held by it and not
// weakly: made young for a function that is old, it outlives a minor
// collection with no literal alive.
func TestSharedLiteralOutlivesMinor(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{})
	installHeapGC(t, r)
	v, err := r.Run(compileForTest(t, `
		function lit() { return [1, 2, 3, 4, 5, 6, 7, 8] }
		minorGC(); minorGC();
		function sum() { var s = 0, a = lit(); for (var i = 0; i < a.length; i++) s += a[i]; return s }
		var s = sum(); minorGC(); s += sum(); minorGC(); s + sum()`))
	if err != nil || v.Number() != 108 {
		t.Fatalf("got %v, %v, want 108", v, err)
	}
	cl := r.objFn(r.objGetOwn(r.global, r.atoms.intern("lit")).value().Object()).closure
	held := false
	for i := range cl.ic {
		if p := cl.ic[i].p1; p != 0 && r.objIsArray(p) {
			held = true
		}
	}
	if !held {
		t.Error("no site of the function holds the array its literals share")
	}
}

// initCacheOf is the initializer cache of the global function name.
func initCacheOf(r *Runtime, name string) *initCache {
	return r.objFn(r.objGetOwn(r.global, r.atoms.intern(name)).value().Object()).closure.ctorInit
}

// A collection takes from a site's cache the entries that name what died and
// leaves the rest of what it learned: a site that has met objects of one
// prototype each gives up its cache once, not once more after every
// collection, and an entry for a layout that lives stays, the site's first
// now, where the one in front of it died. Before, one dead entry emptied the
// site, the count of its fills with it.
func TestSweptSiteKeepsWhatItLearned(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{})
	run := func(src string) string {
		v, err := r.Run(compileForTest(t, src))
		if err != nil {
			t.Fatal(err)
		}
		return r.toGoString(t, v)
	}
	run(`function read(o) { return o.x }
		function two(o) { return o.x }
		function dying(f, n) { for (var i = 0, s = 0; i < n; i++) { let F = function () { this.y = 1 }; F.prototype.x = 1; s += f(new F) } return s }
		var kept = { x: 5 }`)
	site := func(name string) *propCache {
		ic := r.objFn(r.objGetOwn(r.global, r.atoms.intern(name)).value().Object()).closure.ic
		return &ic[len(ic)-1]
	}
	if got := run(`dying(read, 40)`); got != "40" {
		t.Errorf("read's sum is %s, want 40", got)
	}
	if n := site("read").fills; n != maxCacheFills {
		// Under GC stress each fill finds the site emptied of the dead one
		// before, and counts only where it takes a live one's place.
		countErrorf(t, "read's site was filled %d times, want %d", n, maxCacheFills)
		return
	}
	r.heap.CollectMajor()
	if c := site("read"); c.fills != maxCacheFills || c.shape != noShape || c.poly != nil && c.poly.n != 0 {
		t.Errorf("after a collection read's site has %d fills, shape %p, want %d and none", c.fills, c.shape, maxCacheFills)
	}
	if got := run(`two(kept) + "," + dying(two, 1)`); got != "5,1" {
		t.Errorf("two read %s, want 5,1", got)
	}
	kept := r.objShape(r.objGetOwn(r.global, r.atoms.intern("kept")).value().Object())
	if c := site("two"); c.shape == kept || c.poly == nil || c.poly.n != 1 || c.poly.entries[0].shape != kept {
		t.Fatal("two's site does not hold the dying object's layout first and the kept one's behind it")
	}
	fills := site("two").fills
	r.heap.CollectMajor()
	if c := site("two"); c.shape != kept || c.ownShape != kept || c.ownShapeID != kept.recordID || c.fills != fills || c.poly != nil && c.poly.n != 0 {
		t.Errorf("after a collection two's site holds layout %p, filled %d times; want %p, %d", c.shape, c.fills, kept, fills)
	}
	if got := run(`two(kept) + "," + dying(two, 2) + "," + two(kept)`); got != "5,2,5" {
		t.Errorf("two read %s, want 5,2,5", got)
	}
	// Past the layouts code is compiled for, a site that loses one gives up.
	run(`function past(o) { return o.x }
		function classes(f, n) { for (var i = 0, s = 0; i < n; i++) { class C { constructor() { this.y = 1 } x() {} } s += f(new C) === C.prototype.x } return s }`)
	if got := run(`classes(past, 6) + "," + past(kept)`); got != "6,5" {
		t.Errorf("past read %s, want 6,5", got)
	}
	r.heap.CollectMajor()
	if c := site("past"); c.fills != maxCacheFills || c.shape != kept {
		// Under stress a collection between its fills takes each first.
		countErrorf(t, "after a collection past's site has %d fills, layout %p; want %d, %p", c.fills, c.shape, maxCacheFills, kept)
	}
	if got := run(`classes(past, 6) + "," + past(kept)`); got != "6,5" {
		t.Errorf("past read %s, want 6,5", got)
	}
	if c := site("past"); c.shape != kept || c.poly != nil && c.poly.n != 0 {
		countErrorf(t, "past's site, given up, took another layout")
	}
}
