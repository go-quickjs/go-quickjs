package vm

import (
	"fmt"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/heap"
)

// layoutKinds are the ways a program has the runtime make one object after another
// at one place, each the body of a function of i whose results are asked for.
var layoutKinds = [][2]string{
	{"[]", "return []"},
	{"[a, b]", "return [i, 2]"},
	{"constant array", "return [1, 2, 3]"},
	{"rest parameter", "return ((...a) => a)(i, 2)"},
	{"rest element", "let [...a] = [i, 1]; return a"},
	{"rest object", "let {a, ...o} = {a: 1, b: i, c: 2}; return o"},
	{"spread array", "return [...[i, 1]]"},
	{"new Array", "return new Array(3)"},
	{"slice", "return [1, 2].slice()"},
	{"map", "return [1, 2].map(x => x)"},
	{"split", "return 'a,b'.split(',')"},
	{"exec", "return /a(b)/.exec('ab')"},
	{"exec with groups", "return /a(?<g>b)/.exec('ab').groups"},
	{"keys", "return Object.keys({a: i})"},
	{"strict arguments", "return (function () { 'use strict'; return arguments })(i)"},
	{"arguments", "return (function (a) { return arguments })(i)"},
	{"generator", "return gen()"},
	{"generator with a parameter", "return gen2(i)"},
	{"async generator", "return agen()"},
	{"function", "return function () { return i }"},
	{"arrow", "return () => i"},
	{"async arrow", "return async () => i"},
	{"async function", "return async function () { return i }"},
	{"generator function", "return function* () { yield i }"},
	{"class", "return class { }"},
	{"{}", "return {}"},
	{"{a}", "return {i}"},
	{"{a, b, [c]}", "return {a: i, b: 2, ['c']: 3}"},
	{"spread object", "return {...{a: i}, b: 2}"},
	{"null prototype", "return {__proto__: null}"},
	{"literal's prototype", "return {__proto__: pr, a: 1}"},
	{"Object.create", "return Object.create(pr)"},
	{"instance", "return new K(i)"},
	{"derived instance", "return new D(i)"},
	{"array subclass", "return new A2()"},
	{"constructor", "return new F()"},
	{"Map", "return new Map()"},
	{"Set", "return new Set()"},
	{"Date", "return new Date(0)"},
	{"RegExp", "return /x/g"},
	{"Promise", "return Promise.resolve(1)"},
	{"Error", "return new Error('x')"},
	{"iterator", "return [1][Symbol.iterator]()"},
	{"iterator result", "return [1][Symbol.iterator]().next()"},
	{"generator result", "return gen().next()"},
	{"bound function", "return f0.bind(null)"},
	{"wrapper", "return Object(1)"},
	{"String object", "return new String('ab')"},
	{"JSON array", "return JSON.parse('[1]')"},
	{"JSON object", "return JSON.parse('{\"a\":1}')"},
	{"typed array", "return new Uint8Array(2)"},
	{"DataView", "return new DataView(buf)"},
	{"ArrayBuffer", "return new ArrayBuffer(2)"},
	{"WeakMap", "return new WeakMap()"},
	{"for-in", "var o = {a: i}, n = []; o['b' + i % 3] = 1; for (var k in o) n.push(k); if (n.join() != 'a,b' + i % 3) throw n; return o"},
	{"for-in over an array", "var o = [], n = []; if (i % 2) o.z = 1; for (var k in o) n.push(k); if (n.join() != (i % 2 ? 'z' : '')) throw n; return []"},
}

// layoutKindsSrc runs each of layoutKinds a number of times, gives every seventh of
// the objects names of its own, and says which has other names than its own.
func layoutKindsSrc(times int) string {
	var b strings.Builder
	fmt.Fprintf(&b, `
function* gen() { yield 1; yield 2 }
function* gen2(a) { try { yield a } finally { } }
async function* agen() { yield 1 }
var pr = {}, buf = new ArrayBuffer(8), f0 = function () {};
class K { constructor(a) { this.a = a } }
class D extends K { constructor(a) { super(a); this.d = a } }
class A2 extends Array {}
function F() {}
function names(o) { return Reflect.ownKeys(o).map(String).sort().join().replace(/b[012]/, "b0") }
var wrong = [];
function look(kind, make) {
	var kept = [], was = names(make(0));
	for (var i = 0; i < %[1]d; i++) kept.push(make(i));
	for (var i = 0; i < %[1]d; i += 7) { kept[i]["~p" + i] = i; kept[i]["~q"] = i }
	for (var i = 0; i < %[1]d; i++) {
		var own = i %% 7 == 0, want = was + (own ? (was && ",") + "~p" + i + ",~q" : ""), got = names(kept[i]);
		if (got !== want || kept[i]["~q"] !== (own ? i : undefined) || kept[i]["~p" + i] !== (own ? i : undefined)) {
			wrong.push(kind + " " + i + ": " + got + " and not " + want);
			return;
		}
	}
}
`, times)
	for _, k := range layoutKinds {
		fmt.Fprintf(&b, "look(%q, function (i) { %s });\n", k[0], k[1])
	}
	b.WriteString(`wrong.join("; ")`)
	return b.String()
}

// noRoomForTest has r's tree without room for another shape, whatever its sweeps find.
func noRoomForTest(r *Runtime) {
	t := r.shapes
	t.held = maxShapes
	t.count, t.settled, t.swept = t.count+maxShapes, t.settled+maxShapes, new(atomic.Bool)
	treesFilledForTest.Store(t.stats, true)
}

// layoutTiers are the ways to run a program, those of the JIT appended where it is
// built: how a runtime is configured, and what is set of it once it is made.
var layoutTiers = []layoutTier{
	{"go table", Config{}.withNative(false), nil},
	{"native", Config{}.withNative(true), nil},
}

type layoutTier struct {
	name string
	cfg  Config
	set  func(*Runtime)
}

// A layout is kept for other objects only if objects share it: of the objects made one
// after another at one place each has its own names, in every tier, in two realms, with
// the collector at rest, after each of its collections, and with its marks held open. No
// two of them have a layout that is one object's own (heap.OwnLayout).
func TestKeptLayoutsAreShared(t *testing.T) {
	t.Parallel()
	collects := []struct {
		name   string
		checks heap.Checks
		steps  *heap.StepMode
		times  int
	}{
		{"at rest", heap.Checks{}, nil, 300},
		{"minors", heap.Checks{Stress: heap.StressMinor, Every: 100, Poison: true, VerifyHeap: true}, nil, 100},
		{"majors", heap.Checks{Stress: heap.StressMajor, Every: 700, Poison: true, VerifyHeap: true}, nil, 100},
		{"marks held open", heap.Checks{Stress: heap.StressMinor, Every: 100, Poison: true, VerifyHeap: true},
			&heap.StepMode{On: true, Small: true, Every: 1, Objects: 300, Hold: 4}, 100},
	}
	for _, tier := range layoutTiers {
		for _, c := range collects {
			for _, other := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/%s/another realm %v", tier.name, c.name, other), func(t *testing.T) {
					t.Parallel()
					cfg, test, checks := tier.cfg, testConfig{}, c.checks
					if cfg.test != nil {
						test = *cfg.test
					}
					test.heapChecks, test.heapSteps = &checks, c.steps
					cfg.test = &test
					r := newTestRuntime(t, cfg)
					if tier.set != nil {
						tier.set(r)
					}
					noRoomForTest(r)
					re := r.Realm
					if other {
						re = r.NewRealm()
					}
					v, err := r.RunIn(re, compileForTest(t, layoutKindsSrc(c.times)))
					if err != nil {
						t.Fatal(err)
					}
					if got := r.strGo(v.String()); got != "" {
						t.Error(got)
					}
					st := r.heap.MemoryStats()
					t.Logf("%d minor and %d major collections, %+v", st.MinorGCs, st.MajorGCs, r.heap.Steps())
					if r.shapes.count < maxShapes {
						t.Errorf("the tree has room: %d shapes", r.shapes.count)
					}
				})
			}
		}
	}
}

// The layout a realm's arrays start from, which its sites and pools keep, stays the
// same one for as long as the realm lives, whatever becomes of Array.prototype, over
// sweeps and collections.
func TestArraysStartFromOneLayout(t *testing.T) {
	t.Parallel()
	changes := []string{
		"Array.prototype.foo = 1", "delete Array.prototype.foo", "delete Array.prototype.map",
		"Object.defineProperty(Array.prototype, 'g', {get() { return 1 }, configurable: true})", "delete Array.prototype.g",
		"for (let i = 0; i < 3000; i++) Array.prototype['k' + i] = i", "for (let i = 0; i < 3000; i++) delete Array.prototype['k' + i]",
		"for (let i = 0; i < 300; i++) Array.prototype[Symbol()] = i",
		"Array.prototype[5] = 1; delete Array.prototype[5]", "Array.prototype.length = 100; Array.prototype.length = 0",
		"Object.setPrototypeOf(Array.prototype, null)", "Object.setPrototypeOf(Array.prototype, {a: 1})",
		"Object.setPrototypeOf(Array.prototype, new Proxy({}, {}))", "Object.setPrototypeOf(Array.prototype, Object.prototype)",
		"class X extends Array {}; var xs = [new X, new X]; xs[0].a = 1",
		"for (const C of [Function, Map, Set, Date, Error, RegExp, Promise, Uint8Array, Object, String, ArrayBuffer]) " +
			"for (let i = 0; i < 3; i++) Reflect.construct(C, C === Uint8Array ? [1] : C === Promise ? [() => {}] : [], Object.assign(function () {}, {prototype: Array.prototype})).own = i",
		"var o = Object.create(Array.prototype); o.x = 1; for (const k in []) k",
		"Array.prototype.push = 3; for (const k in []) k",
		"Object.preventExtensions(Array.prototype)", "Object.seal(Array.prototype)", "Object.freeze(Array.prototype)",
	}
	for _, tier := range layoutTiers {
		for _, room := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s/room %v", tier.name, room), func(t *testing.T) {
				t.Parallel()
				r := newTestRuntime(t, tier.cfg)
				if tier.set != nil {
					tier.set(r)
				}
				r.SetEvaluator(captureEvaluator)
				if !room {
					noRoomForTest(r)
				}
				re := r.NewRealm()
				held := r.NewRealmRoot(re)
				defer r.ReleaseHostRoot(held)
				start := func() *shape {
					ps := r.objShape(re.proto.array)
					for i := 0; ; i++ {
						if s := rootAt[struct{}](ps, i); s == nil || s.rootClass == ClassArray {
							return s
						}
					}
				}
				was := start()
				if was == nil || sharedLayout(was) == nil {
					t.Fatalf("the realm's arrays start from %+v", was)
				}
				number := was.recordID
				for _, change := range changes {
					v, err := r.RunIn(re, compileForTest(t, change+"; function made() { return [] } made(); made()"))
					if err != nil {
						t.Errorf("%s: %v", change, err)
						continue
					}
					if s := r.objShape(v.Object()); s != was {
						t.Errorf("%s: an array starts from the layout %d and not %d", change, s.recordID, number)
					}
					sweepShapes[struct{}](r.shapes)
					r.heap.CollectMajor()
					if s := start(); s != was || s.recordID != number || s.recordDead {
						t.Errorf("%s: the realm's arrays start from another layout", change)
					}
				}
			})
		}
	}
}

// A realm's layout for its arrays is counted as the tree's others are, and goes out
// of the count with its realm, in a tree with room and in one without.
func TestArraysLayoutGoesWithItsRealm(t *testing.T) {
	// Serial: forces collections (liveShapes).
	for _, room := range []bool{true, false} {
		t.Run(fmt.Sprintf("room %v", room), func(t *testing.T) {
			// Serial: forces collections (liveShapes).
			r := newTestRuntime(t, Config{})
			if !room {
				noRoomForTest(r)
			}
			const realms = 60
			fn := compileForTest(t, "function made() { return [] } made(); made().length")
			make := func(n int) {
				for range n {
					if _, err := r.RunIn(r.NewRealm(), fn); err != nil {
						t.Fatal(err)
					}
				}
			}
			make(3)
			before := liveShapes(r)
			start := r.shapes.count
			make(realms)
			if made := r.shapes.count - start; made < realms {
				t.Errorf("%d realms counted %d layouts", realms, made)
			}
			if after := liveShapes(r); after > before+sweepSlack {
				t.Errorf("%d realms made and dropped left %d layouts, from %d", realms, after-before, before)
			}
		})
	}
}

// A heap that verifies itself finds two objects with a layout that is one object's own.
func TestHeapFindsASecondWithAnOwnLayout(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{})
	if _, err := r.Run(compileForTest(t, "var a = {x: 1}, b = {y: 1}; for (const o of [a, b]) for (let i = 0; i < 3000; i++) o['k' + i] = i")); err != nil {
		t.Fatal(err)
	}
	global := func(name string) Object { return r.objGetOwn(r.global, r.atoms.intern(name)).value().Object() }
	a, b := global("a"), global("b")
	verify := func() (found string) {
		defer func() { found, _ = recover().(string) }()
		r.heap.CollectMajor()
		r.heap.VerifyHeap()
		return
	}
	if sharedLayout(r.objShape(a)) != nil || sharedLayout(r.objShape(b)) != nil {
		t.Fatal("the objects have no layouts of their own")
	}
	if got := verify(); got != "" {
		t.Fatal(got)
	}
	h := r.heap.Header(heap.Ref(b))
	was := h.Aux32
	h.Aux32 = r.heap.Header(heap.Ref(a)).Aux32
	defer func() { h.Aux32 = was }()
	if got := verify(); !strings.Contains(got, "have both the layout") {
		t.Errorf("the heap says %q of two objects with one's own layout", got)
	}
}
