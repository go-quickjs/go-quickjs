package vm

import (
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/go-quickjs/go-quickjs/internal/heap"
	weak "github.com/go-quickjs/go-quickjs/internal/weakref"
)

// realmsAlive collects until no more of refs go, a turn of the runtime's
// between collections, as a host that runs on has, and says how many are
// left. What is queued for a finalization callback no longer holds a realm
// (pendingCleanup), whenever the cleanup's goroutine runs: it had, until
// the turn after the cleanup ran, which the rounds' sleeps, twice as long
// at each, had waited for -- not long enough on a loaded Windows runner
// (TestJITDroppedRealmsAreCollected/finalization).
func realmsAlive(r *Runtime, refs []weak.Pointer[Realm]) int {
	return realmsAliveLooking(r, refs, nil)
}

// realmsAliveLooking is realmsAlive with look, if set, made after each
// round's turn: a look of the JIT's cache, its clock moved on, for what a
// callback the turn ran (DrainJobs) left it holding, as a host's next
// turns have.
func realmsAliveLooking(r *Runtime, refs []weak.Pointer[Realm], look func()) int {
	left := len(refs)
	for i := range 8 {
		r.heap.CollectMajor()
		runtime.GC()
		runtime.GC()
		time.Sleep(time.Millisecond << i)
		r.DrainJobs()
		r.heap.CollectMajor()
		if look != nil {
			look()
		}
		left = 0
		for _, w := range refs {
			if w.Value() != nil {
				left++
			}
		}
		if left == 0 {
			break
		}
	}
	return left
}

// realmPrograms are what a realm a host has dropped may have run, each with
// what a cache or the runtime had kept of a realm.
var realmPrograms = []struct{ name, src string }{
	{"loop", `function f(n) { var o; for (var i = 0; i < n; i++) o = {a: i}; return o; } f(10);`},
	{"classes", `{ class A { #p = 1; static s = 2; m() { return this.#p; } get g() { return 1; } }
		class B extends A { constructor() { super(); this.x = 1; } m() { return super.m() + 1; } }
		var o; for (var i = 0; i < 50; i++) o = new B(); o.m() + o.g; }`},
	{"closures", `function mk() { var c = 0; return function () { return ++c; }; }
		var f = mk(); for (var i = 0; i < 100; i++) f(); var a = () => this; a();`},
	{"generators", `function* g() { yield 1; yield* [2, 3]; return 4; }
		var s = 0; for (var x of g()) s += x; var it = g(); it.next();
		async function* ag() { yield 1; } ag().next(); s;`},
	// The realm's RegExp's layouts (matchLayout) and the legacy statics.
	{"regexps", `var s = "abc abc".replace(/b/g, "x"); /a(?<n>b)/.exec("ab").groups.n; "a,b".split(/,/);
		RegExp.$1; "x".match(/x/); [..."aXbX".matchAll(/X/g)]; s;`},
	{"maps", `var m = new Map; var k = {}; m.set(k, 1); var st = new Set([1, 2]);
		for (var v of st) v; for (var e of m) e;`},
	// A value that reaches its key, and so does not keep it.
	{"weakmaps", `var k = {}; var w = new WeakMap; w.set(k, {k, w}); var ws = new WeakSet; ws.add(k);
		var r = new WeakRef(k); r.deref();`},
	// A cleanup held its registry, whose callback reaches the realm.
	{"finalization", `var k = {}, h = {}; var reg = new FinalizationRegistry(function () {}); reg.register(k, h, k);
		new FinalizationRegistry(function () {}).register({}, h);`},
	{"promises", `var out = 0; Promise.resolve(1).then(v => { out = v; return new Promise(r => r(2)); }).then(v => { out = v; });
		async function f() { await 1; out = 3; } f(); new Promise(function () {}); Promise.reject(new Error("x")); out;`},
	{"proxies", `var p = new Proxy({}, { get: function (t, k) { return k; } }); p.x;
		var b = (function () {}).bind(null); b(); Reflect.ownKeys(p);`},
	// The shared cache, the cache of additions and the in operator's.
	{"megamorphic", `function rd(o) { return o.x; } var os = [];
		for (var i = 0; i < 40; i++) { var o = {}; o["k" + i] = 1; o.x = i; os.push(o); }
		var s = 0; for (var j = 0; j < 400; j++) s += rd(os[j % 40]);
		function has(o) { return "x" in o; } for (var j = 0; j < 400; j++) has(os[j % 40]);
		function st(o) { o.y = 1; } for (var j = 0; j < 400; j++) st(Object.create(os[j % 40])); s;`},
	{"dictionaries", `var c = {}; for (var i = 0; i < 2000; i++) c["p" + i] = i; for (var k in c) k;
		JSON.stringify({a: [1]}); JSON.parse('{"a":[1,{"b":2}]}');`},
	{"prototypes", `function P() {} P.prototype.m = function () { return 1; };
		function Q() {} Q.prototype = Object.create(P.prototype);
		var q; for (var i = 0; i < 100; i++) { q = new Q(); q.m(); }
		Object.setPrototypeOf(q, null); var op = {__proto__: {y: 1}}; op.y;`},
	{"templates", "function tag(s) { return s; } function t() { return tag`a${1}b`; } t(); t();"},
	{"errors", `try { null.x; } catch (e) { e.stack; }
		function thrower() { throw new RangeError("x"); } try { thrower(); } catch (e) { String(e); }`},
	// The iterator results' layout, and the primitives' methods (primProps).
	{"primitives", `var s = Symbol.for("realm"); var o = {[s]: 1}; [][Symbol.iterator]().next(); ""[Symbol.iterator];
		"abc".toUpperCase().trim().at(1); (1).toFixed(2); true.toString(); 10n ** 20n;`},
	{"arguments", `function a() { return arguments; } a(1, 2); (function () { "use strict"; return arguments; })(1);
		function b(x) { arguments[0] = 2; return x; } b(1);`},
	{"typed", `var u = new Uint8Array(100); for (var i = 0; i < 100; i++) u[i] = i; var s = 0;
		u.forEach(function (x) { s += x; }); new DataView(new ArrayBuffer(8)).getInt8(0);`},
	// The math functions the engine knew by name, the runtime's last's.
	{"math", `Math.pow(2, 3); Math.atan2(1, 2); Math.hypot(1, 2); Math.random(); new Date(0).toISOString(); Date.now();`},
	{"lazy", `new Intl.NumberFormat("en").format(1); "a".localeCompare("b"); Temporal.PlainDate.from("2020-01-01").toString();`},
	// What a join, a call in tail position and a derived constructor last
	// left in the runtime's buffers.
	{"join", `[[1, {}], [new Array(2)]].join(); [{toLocaleString() { return "x"; }}].toLocaleString();`},
	{"tail", `(function () { "use strict"; function g(o, p) { return p; } function f(o) { return g(o, {o}); }
		for (var i = 0; i < 100; i++) f({}); function r(n, o) { return n ? r(n - 1, o) : 0; } r(20000, {}); })();`},
	{"derived", `{ class A { constructor() { this.a = 1; } } class B extends A { constructor() { super(); this.b = () => this; } }
		class C extends A { constructor() { super(); } } for (var i = 0; i < 100; i++) { new B(); new C(); } }`},
	{"recursion", `function d(n) { return n ? d(n - 1) + 1 : 0; } d(5000); try { (function f() { f(); })(); } catch (e) {}`},
}

// A realm a host has dropped is collected, whatever it ran, the bytecode it
// ran living on. Twenty of twenty had stayed for as long as the runtime did:
// the runtime had held each realm's built-ins (leafFns), the last's Math
// functions, what its caches last found, and a cleanup the realm of a
// registration's callback. Each program runs twice in each realm, for
// what a second run finds the caches left it.
func TestDroppedRealmsAreCollected(t *testing.T) {
	for _, p := range realmPrograms {
		t.Run(p.name, func(t *testing.T) {
			r := newTestRuntime(t, Config{})
			defer r.Close()
			fn := compileForTest(t, p.src)
			var refs []weak.Pointer[Realm]
			for range 20 {
				re := r.NewRealm()
				root := r.NewRealmRoot(re)
				refs = append(refs, weak.Make(re))
				for range 2 {
					if _, err := r.RunIn(re, fn); err != nil {
						r.heap.ReleaseHostRoot(root)
						t.Fatal(err)
					}
					if err := r.DrainJobs(); err != nil {
						r.heap.ReleaseHostRoot(root)
						t.Fatal(err)
					}
				}
				r.heap.ReleaseHostRoot(root)
			}
			if n := realmsAlive(r, refs); n != 0 {
				t.Errorf("%d of %d realms alive", n, len(refs))
			}
			runtime.KeepAlive(fn)
		})
	}
}

// A realm whose registration's target the collector has let go of goes
// whether or not the runtime has had a turn since to run the callback: the
// queue of callbacks to run (cleanupQueue) holds its registration weakly. It
// had held the registry, and so its callback's realm, from the cleanup's
// run, on a goroutine of the collector's, until the next turn, which a test
// collecting dropped realms then had to wait for -- a realm left alive when
// the cleanup ran after its last turn (TestJITDroppedRealmsAreCollected's
// finalization, on a loaded runner). The test waits on what it can see: the
// queue holding the registration, which no turn takes from it here.
func TestDroppedRealmQueuedCleanupLetsGo(t *testing.T) {
	r := newTestRuntime(t, Config{})
	defer r.Close()
	fn := compileForTest(t, `var h = {}; new FinalizationRegistry(function () {}).register({}, h);`)
	re := r.NewRealm()
	reRoot := r.NewRealmRoot(re)
	ref := weak.Make(re)
	if _, err := r.RunIn(re, fn); err != nil {
		r.heap.ReleaseHostRoot(reRoot)
		t.Fatal(err)
	}
	queued := func() int {
		return len(r.pendingCleanups)
	}
	r.Heap().CollectMajor()
	for i := 0; queued() == 0; i++ {
		if i == 1000 {
			r.heap.ReleaseHostRoot(reRoot)
			t.Fatal("the target's cleanup never ran")
		}
		r.Heap().CollectMajor()
		runtime.GC()
		time.Sleep(time.Millisecond)
	}
	// The realm alive until its registration was queued; dropped now.
	r.heap.ReleaseHostRoot(reRoot)
	runtime.KeepAlive(re)
	for range 4 {
		r.Heap().CollectMajor()
		runtime.GC()
	}
	if ref.Value() != nil {
		t.Fatal("the dropped realm is alive while its registration's callback is queued")
	}
	// The registration let go of with its registry: the runtime's next turn
	// calls nothing.
	if err := r.DrainJobs(); err != nil {
		t.Fatal(err)
	}
	runtime.KeepAlive(fn)
}

// A realm that has run no script goes as one that has: the first thing that
// was found to hold one was the runtime's list of every realm's leaves.
func TestDroppedRealmNeverRun(t *testing.T) {
	r := newTestRuntime(t, Config{})
	defer r.Close()
	var refs []weak.Pointer[Realm]
	for range 20 {
		refs = append(refs, weak.Make(r.NewRealm()))
	}
	if n := realmsAlive(r, refs); n != 0 {
		t.Errorf("%d of %d realms alive", n, len(refs))
	}
}

// realmKept is a realm whose program has run, and what the program left: a
// function, an object made on a prototype of its own, an array.
func realmKept(t *testing.T, r *Runtime) (weak.Pointer[Realm], Value, Value, Value) {
	t.Helper()
	re := r.NewRealm()
	v, err := r.RunIn(re, compileForTest(t, `
		var n = 40;
		function inc() { return ++n + [1, 2].map(function (x) { return x * 2; }).length; }
		var p = {hi() { return "hi " + n + " " + /(l+)/.exec("hello")[1] + " " + new Map([[1, 2]]).get(1); }};
		[inc, Object.create(p), [1, 2, 3]];`))
	if err != nil {
		t.Fatal(err)
	}
	vals := r.objElems(v.Object())
	return weak.Make(re), vals[0], vals[1], vals[2]
}

// A realm stays for as long as something reachable needs it, a function or
// an object of it the host keeps, and works through collections, the realms
// around it going, as it did: the function finds its globals and its
// built-ins, the object its prototype's methods, and either makes what its
// realm makes.
func TestRealmKeptByWhatItMade(t *testing.T) {
	r := newTestRuntime(t, Config{})
	defer r.Close()
	w, inc, obj, arr := realmKept(t, r)
	incRoot := r.heap.NewHostRoot(inc.HeapValue())
	objRoot := r.heap.NewHostRoot(obj.HeapValue())
	arrRoot := r.heap.NewHostRoot(arr.HeapValue())
	defer func() {
		r.heap.ReleaseHostRoot(incRoot)
		r.heap.ReleaseHostRoot(objRoot)
		r.heap.ReleaseHostRoot(arrRoot)
	}()
	drop := compileForTest(t, `var o = {a: 1}; [1].map(x => x);`)
	var refs []weak.Pointer[Realm]
	for i := range 10 {
		re := r.NewRealm()
		refs = append(refs, weak.Make(re))
		if _, err := r.RunIn(re, drop); err != nil {
			t.Fatal(err)
		}
		if n := realmsAlive(r, refs); n != 0 {
			t.Fatalf("round %d: %d of %d others alive", i, n, len(refs))
		}
		if w.Value() == nil {
			t.Fatalf("round %d: the realm of what the host holds was collected", i)
		}
		v, err := r.call(inc, Undefined, nil)
		if err != nil || v.Number() != float64(43+i) {
			t.Fatalf("round %d: inc() = %v, %v", i, v, err)
		}
		hi, err := r.getValueProp(obj, r.atoms.intern("hi"))
		if err != nil {
			t.Fatal(err)
		}
		v, err = r.call(hi, obj, nil)
		if want := "hi " + strconv.Itoa(41+i) + " ll 2"; err != nil || r.strGo(v.String()) != want {
			t.Fatalf("round %d: hi() = %v, %v, want %q", i, v, err, want)
		}
		m, err := r.getValueProp(arr, r.atoms.intern("map"))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := r.call(m, arr, []Value{inc}); err != nil {
			t.Fatal(err)
		}
		if _, err = r.call(inc, Undefined, nil); err != nil {
			t.Fatal(err)
		}
		// Three calls of map's callback and this one.
		if _, err := r.RunIn(w.Value(), compileForTest(t, `n -= 4`)); err != nil {
			t.Fatal(err)
		}
	}
	// Let go of all of it, and it goes.
	inc, obj, arr = Undefined, Undefined, Undefined
	r.heap.ReleaseHostRoot(incRoot)
	r.heap.ReleaseHostRoot(objRoot)
	r.heap.ReleaseHostRoot(arrRoot)
	if n := realmsAlive(r, []weak.Pointer[Realm]{w}); n != 0 {
		t.Error("the realm stayed once nothing held what it made")
	}
}

// A value one realm's global holds keeps the realm that made it alive for
// as long as that realm lives, and no longer: a function of a dropped realm
// goes on working for the realm given it, and goes with it.
func TestRealmKeptByAnotherRealm(t *testing.T) {
	r := newTestRuntime(t, Config{})
	defer r.Close()
	w, inc, _, _ := realmKept(t, r)
	holder := r.NewRealm()
	holderRoot := r.NewRealmRoot(holder)
	defer r.heap.ReleaseHostRoot(holderRoot)
	r.InRealm(holder, func() { r.objSetOwnRaw(r.global, r.atoms.intern("kept"), inc, propDefault) })
	inc = Undefined
	if n := realmsAlive(r, []weak.Pointer[Realm]{w}); n != 1 {
		t.Fatal("the realm went with another's global holding its function")
	}
	v, err := r.RunIn(holder, compileForTest(t, `kept()`))
	if err != nil || v.Number() != 43 {
		t.Fatalf("kept() = %v, %v", v, err)
	}
	if _, err := r.RunIn(holder, compileForTest(t, `delete globalThis.kept`)); err != nil {
		t.Fatal(err)
	}
	if n := realmsAlive(r, []weak.Pointer[Realm]{w}); n != 0 {
		t.Error("the realm stayed once the other realm let go of its function")
	}
	runtime.KeepAlive(holder)
}

// What the engine knows of a realm's built-ins and of the layouts of its
// objects is the realm's own: a realm made later takes over none of the
// first's. Math's functions had been the last realm's, for the JIT to know,
// and the runtime's list of leaves had had every realm's.
func TestRealmIntrinsicsAreItsOwn(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{})
	defer r.Close()
	math := func(name string) Object {
		m := r.objGetOwn(r.global, r.atoms.intern("Math")).value().Object()
		return r.objGetOwn(m, r.atoms.intern(name)).value().Object()
	}
	pow, leaves := r.powFn, len(r.leafFns)
	if pow == 0 || pow != math("pow") || r.atan2Fn != math("atan2") || r.hypotFn != math("hypot") || r.randomFn != math("random") {
		t.Fatal("the realm's Math functions are not its own")
	}
	re := r.NewRealm()
	if r.powFn != pow || len(r.leafFns) != leaves {
		t.Fatal("a realm's making changed what the runtime's first knows of its built-ins")
	}
	r.InRealm(re, func() {
		if r.powFn == pow || r.powFn != math("pow") || len(r.leafFns) != leaves || r.leafFns[0] == 0 {
			t.Error("the new realm does not know its own built-ins")
		}
	})
}

// Each realm has the caches of what its own code found: the reads that gave
// up, the additions, the in operator's answers, its objects' layouts, the
// primitives' methods. Code of one had replaced another's entries, and a
// layout it could not use had kept another's: a regular expression's result
// in any realm but the first's was made the long way.
func TestRealmCachesAreItsOwn(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{})
	defer r.Close()
	fn := compileForTest(t, `
		function rd(o) { return o.x; } function has(o) { return "x" in o; } var os = [];
		for (var i = 0; i < 40; i++) { var o = {}; o["k" + i] = 1; o.x = i; os.push(o); }
		var s = 0;
		for (var j = 0; j < 400; j++) { s += rd(os[j % 40]); has(os[j % 40]); }
		function A() { this.a = 1; this.b = 2 } function B() { A.call(this); this.c = 3 }
		B.prototype = Object.create(A.prototype);
		for (var i = 0; i < 100; i++) { var q = new B; q["y" + (i % 40)] = 1; q.z = 2; }
		(function () { return arguments; })(1); /a/.exec("a"); [][Symbol.iterator]().next(); "x".at(0);
		s;`)
	if r.caches != nil || r.matchLayout != nil || r.iterResultShape != nil {
		t.Fatal("a runtime that has run nothing has caches")
	}
	re := r.NewRealm()
	r.filledCaches(func() {
		if _, err := r.RunIn(re, fn); err != nil {
			t.Fatal(err)
		}
	})
	for _, o := range []struct {
		name string
		left bool
	}{
		{"has, deep", r.caches != nil}, {"matchLayout", r.matchLayout != nil},
		{"iterResultShape", r.iterResultShape != nil},
		{"argsLayouts", r.argsLayouts[1] != nil}, {"primProps", r.primProps != [64]primEntry{}},
	} {
		if o.left {
			t.Errorf("%s of a realm's code in the first realm", o.name)
		}
	}
	if re.has == &hasNone || re.deep == nil || re.matchLayout == nil || re.iterResultShape == nil || re.argsLayouts[1] == nil {
		t.Errorf("the realm has no caches of its code: %v %v %v %v %v", re.has != &hasNone, re.deep != nil, re.matchLayout != nil, re.iterResultShape != nil, re.argsLayouts[1] != nil)
	}
	if re.matchLayout.proto == r.proto.array {
		t.Error("the realm's match layout is the first's")
	}
	// A read whose site has given up asks the realm's shared cache.
	r.InRealm(re, func() {
		o := r.newObj(r.proto.object, ClassObject)
		r.objSetOwnRaw(o, r.atoms.intern("x"), Int(1), propDefault)
		if v, ok := r.sharedProp(o, r.atoms.intern("x"), true); !ok || v.Number() != 1 {
			t.Errorf("sharedProp: %v, %v", v, ok)
		}
	})
	if r.shared != nil || re.shared == nil {
		t.Errorf("shared cache in the first realm: %v, in the realm: %v", r.shared != nil, re.shared != nil)
	}
}

// A registry a script has let go of goes on working, while its realm lives,
// for as long as it has cells: a registration's cleanup holds the cell only
// weakly, so that a target of a realm no longer keeps the realm (and what
// held the registry had been the cleanup). Once its cells are gone so is it.
func TestFinalizationRegistryKeptByItsRealm(t *testing.T) {
	r := newTestRuntime(t, Config{})
	defer r.Close()
	if _, err := r.Run(compileForTest(t, `
		var seen = [];
		(function () {
			new FinalizationRegistry(h => seen.push(h)).register({}, "held");
		})();`)); err != nil {
		t.Fatal(err)
	}
	read := compileForTest(t, `seen.length`)
	v := Undefined
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		runtime.GC()
		time.Sleep(time.Millisecond)
		var err error
		if v, err = r.Run(read); err != nil {
			t.Fatal(err)
		}
		if err := r.DrainJobs(); err != nil {
			t.Fatal(err)
		}
		if v.Number() != 0 {
			break
		}
	}
	if v.Number() != 1 {
		t.Fatalf("the callback ran %v times", v)
	}
	if len(r.finalizing) != 1 {
		t.Fatalf("%d registries kept", len(r.finalizing))
	}
	// The set is looked through as it doubles, not at each registration.
	if _, err := r.Run(compileForTest(t, `
		for (var i = 0; i < 100; i++) {
			var t = {};
			var fr = new FinalizationRegistry(h => h);
			fr.register(t, "held", t);
			fr.unregister(t);
		}`)); err != nil {
		t.Fatal(err)
	}
	if n := len(r.finalizing); n > 32 {
		t.Errorf("%d registries of no cells kept", n)
	}
}

// TestCleanupsOutliveTheirRealm: the cleanups due are run one after another,
// each a script's. One may drop the realm of the next's registry, which
// nothing else keeps, and a collection in it freed the registry, with what
// it held for its target, before its callback's turn.
func TestCleanupsOutliveTheirRealm(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{test: &testConfig{heapChecks: &heap.Checks{Poison: true}}})
	defer r.Close()
	var root *heap.RootCell
	var seen []string
	r.objSetOwnRaw(r.global, r.atoms.intern("drop"), r.NewFunction("drop", 0, func(rt *Runtime, _ Value, _ []Value) (Value, error) {
		seen = append(seen, "drop")
		rt.heap.ReleaseHostRoot(root)
		collectBelow(rt, rt.heap.CollectMajor)
		return Undefined, nil
	}), propDefault)
	if _, err := r.Run(compileForTest(t, `
		(function () { new FinalizationRegistry(() => drop()).register({}, 1) })();`)); err != nil {
		t.Fatal(err)
	}
	func() {
		re := r.NewRealm()
		root = r.NewRealmRoot(re)
		prev := r.pushRealm(re)
		defer r.popRealm(prev)
		r.objSetOwnRaw(r.global, r.atoms.intern("note"), r.NewFunction("note", 1, func(rt *Runtime, _ Value, args []Value) (Value, error) {
			seen = append(seen, rt.strGo(args[0].String()))
			return Undefined, nil
		}), propDefault)
		if _, err := r.Run(compileForTest(t, `
			(function () {
				const fr = new FinalizationRegistry(h => note(h.name + h.of.join()));
				fr.register({}, { name: "held", of: [1, 2] });
			})();`)); err != nil {
			t.Fatal(err)
		}
	}()
	r.heap.CollectMajor()
	if n := len(r.pendingCleanups); n != 2 {
		t.Fatalf("%d cleanups are due, want 2", n)
	}
	if err := r.DrainJobs(); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(seen, " "); got != "drop held1,2" {
		t.Errorf("the callbacks ran as %q, want %q", got, "drop held1,2")
	}
}

// Realms made and dropped give the shape tree back what they took: the
// shapes on their prototypes, and the roots of their literals, which code
// counts as it runs, had filled it after some tens of thousands of runs of
// a program, a realm for each, and every layout after that was of its own.
func TestShapeBudgetRealms(t *testing.T) {
	// Serial: waits a bounded time for the collector to free realms
	// (realmsAlive).
	r := newTestRuntime(t, Config{})
	defer r.Close()
	fn := compileForTest(t, `
		var o = {a: 1, b: 2}, e = {};
		function f() { return {c: 1, d: 2}; } f();
		class K { constructor() { this.x = 1; } } new K();
		var n = new (function N() { this.q = 1; })();
		[1, 2].map(x => ({v: x}));
		Promise.resolve().then(() => ({w: 1}));`)
	const realms = 500
	var refs []weak.Pointer[Realm]
	for range realms {
		re := r.NewRealm()
		refs = append(refs, weak.Make(re))
		if _, err := r.RunIn(re, fn); err != nil {
			t.Fatal(err)
		}
		if err := r.DrainJobs(); err != nil {
			t.Fatal(err)
		}
	}
	if n := realmsAlive(r, refs); n != 0 {
		t.Fatalf("%d realms alive", n)
	}
	// What is left is the tree's own roots and a chunk of budgets' realms,
	// which the tree holds until the next (liveShapes).
	if n := liveShapes(r); n > sweepSlack {
		t.Errorf("%d shapes left of %d realms'", n, realms)
	}
}

// The first exec result supplies the realm's match layout. After a later
// match replaces the legacy statics it must no longer hold the first input.
func TestMatchLayoutReleasesInput(t *testing.T) {
	// Serial: forces collections to check that the input is released.
	r := newTestRuntime(t, Config{})
	defer r.Close()
	v, err := r.Run(compileForTest(t, `/(?<part>a)/.exec("a".repeat(1024 * 1024)).input`))
	if err != nil {
		t.Fatal(err)
	}
	ref := watchObject(r, Object(v.String()))
	v = Undefined
	if r.matchLayout == nil {
		t.Fatal("no match layout")
	}
	if _, err := r.Run(compileForTest(t, `/b/.exec("b"); 0`)); err != nil {
		t.Fatal(err)
	}
	r.Heap().CollectMajor()
	if ref.alive() {
		t.Fatal("first match input still reachable")
	}
}

// TestBuiltinFunctionsShareALayout: the functions of a realm that have no
// property have one layout, as a script's have, each realm's its own; one that
// is given a property, as the realm is made or by a script, leaves it, and the
// others are as they were. Each layout is a record of the heap, which every
// realm made pays for: a realm had 668 of them, and has 121.
func TestBuiltinFunctionsShareALayout(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{})
	defer r.ReleaseClosed()
	eval := func(src string) Value {
		t.Helper()
		v, err := r.RunIn(r.Realm, compileForTest(t, src))
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
	layout := func(src string) *shape { return r.objShape(eval(src).Object()) }
	shared := layout(`Array.prototype.map`)
	if shared == nil || shared.unique {
		t.Fatal("a built-in function has a layout of its own, or none")
	}
	for _, src := range []string{`Math.max`, `String.prototype.at`, `Object.getOwnPropertyDescriptor(Map.prototype, "size").get`, `parseInt`} {
		if layout(src) != shared {
			t.Errorf("%s has another layout than Array.prototype.map", src)
		}
	}
	if s := layout(`Array`); s == shared || !s.unique {
		t.Error("a constructor, which has properties, has the layout of those that have none")
	}
	v := eval(`Math.max.extra = 1; delete Math.min.name;
		[Math.max.extra, "extra" in Math.min, Math.min.name, Math.max.name, Math.abs.name, "extra" in Math.abs,
			Object.getOwnPropertyNames(Math.max), Object.getOwnPropertyNames(Math.min), Object.getOwnPropertyNames(Math.abs)].join("|")`)
	if got := r.describe(v); got != `"1|false||max|abs|false|length,name,extra|length|length,name"` && got != "1|false||max|abs|false|length,name,extra|length|length,name" {
		t.Errorf("a property given to one built-in function, and one taken from another: %s", got)
	}
	if layout(`Math.max`) == shared || layout(`Math.min`) == shared || layout(`Math.abs`) != shared {
		t.Error("the layout of a function that changed is that of those that did not")
	}
	// Each plain object is made on the first of the roots of Object.prototype
	// (rootFor), whose first function is Function.prototype.
	eval(`for (let i = 0; i < 9; i++) (class { m() {} }); 1`)
	if s := r.objShape(r.proto.object).protoRoot(); s == nil || s.rootClass != ClassObject {
		t.Error("the first layout kept on Object.prototype is not that of plain objects")
	}
	before := r.heap.RecordCount(heap.RecordShape)
	re := r.NewRealm()
	if n := r.heap.RecordCount(heap.RecordShape) - before; n > 150 {
		t.Errorf("a realm has %d layouts, want about 121", n)
	}
	v, err := r.RunIn(re, compileForTest(t, `Math.abs`))
	if err != nil {
		t.Fatal(err)
	}
	other := r.objShape(v.Object())
	if other == shared || other.unique {
		t.Error("two realms' built-in functions, of two prototypes, share a layout")
	}
}
