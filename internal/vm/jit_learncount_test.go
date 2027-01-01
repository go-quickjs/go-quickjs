//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"unsafe"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
	"github.com/go-quickjs/go-quickjs/internal/heap"
)

// jitFeedbackSumForTest is the mark the tier had before it counted
// learnings (jitLearned), kept for the tests that the count moves wherever
// it moved: it sums what cl's function's caches hold: each entry a
// cache holds or held before (propCache.seen), by its shape, prototypes and
// index, whether it gave up (maxCacheFills), and the reads and additions
// it noted past what one holds -- its reads and writes' sites, its
// globals', and through them its calls' targets. What a cache learns
// changes it; a cache filled again with what it held before -- a fresh
// array's method, read again at each invocation -- does not, nor the
// order its entries came in.
func jitFeedbackSumForTest(cl *closure) uint64 {
	var m uint64
	generic := genericSitesForTest(cl)
	for i := range cl.ic {
		c := &cl.ic[i]
		if generic[i] {
			// Compiled megamorphic whatever it holds: the sum has that,
			// not its entries, which change only which shapes the code
			// checks first, nor whether it gave up, which no compile of
			// it reads.
			m += 0xc2b2ae3d27d4eb4f * uint64(i+1)
			continue
		}
		if c.fills >= maxCacheFills {
			m += 0x9e3779b97f4a7c15 * uint64(i+1)
		}
		var held [1 + maxPolyEntries + len(propSeen{}.entries)]*shape
		n := 0
		entry := func(x *propCache) {
			if x.shape == nil || x.shape == noShape {
				return
			}
			for _, h := range held[:n] {
				if h == x.shape {
					return
				}
			}
			if n < len(held) {
				held[n] = x.shape
				n++
			}
			idx := x.idx
			if x.shape.n == 0 {
				// Of a layout with no keys: a new_object site's record,
				// which nothing compiled reads -- its pool reads it as it
				// fills (literalkeys.go) -- or a read's or a store's of
				// such a layout, whose idx the fields beside it say: the
				// holder's layout or the transition's.
				idx = 0
			}
			h := uint64(uintptr(unsafe.Pointer(x.shape)))*31 + uint64(uintptr(x.p1))*37 +
				uint64(uintptr(unsafe.Pointer(x.s1)))*41 + uint64(uintptr(x.p2))*43 +
				uint64(uintptr(unsafe.Pointer(x.s2)))*47 + uint64(uintptr(unsafe.Pointer(x.next)))*53 + uint64(uint32(idx))*59
			if x.getter {
				h++
			}
			m += h * uint64(i+1)
		}
		entry(c)
		if p := c.poly; p != nil {
			for k := range p.entries[:p.n] {
				entry(&p.entries[k])
			}
		}
		if seen := c.seenOf(); seen != nil {
			for k := range seen.entries[:seen.n] {
				entry(&seen.entries[k])
			}
			m += uint64(len(seen.reads))<<32 + uint64(len(seen.deep))<<40
		}
	}
	return m
}

// genericSitesForTest is the sites of cl's function whose code the
// compile makes megamorphic whatever their entries hold
// (jitCacheMegamorphic): a named property's read or write, through
// megamorphicOf, and instanceof's read of Symbol.hasInstance, Go's
// (instanceOfLayouts). Every other site -- a private member's, a keyed
// one's, a literal's -- the sum takes by its entries, however often it
// filled.
func genericSitesForTest(cl *closure) map[int]bool {
	out := map[int]bool{}
	if cl.reg == nil {
		return out
	}
	rc := cl.reg.rc
	for pc, w := range rc.Code {
		site := -1
		switch w.Op() {
		case bytecode.RGetProp, bytecode.RGetPropNext, bytecode.RGetMethod, bytecode.RGetMethodW, bytecode.RSetProp, bytecode.RAddProp, bytecode.RAddPropI:
			site = int(w.C())
		case bytecode.RInstanceOf, bytecode.RInstanceOfNext:
			if pc < len(rc.Aux) {
				site = int(rc.Aux[pc])
			}
		}
		if site >= 0 && site < len(cl.ic) && jitCacheMegamorphic(&cl.ic[site]) {
			out[site] = true
		}
	}
	return out
}

// learnOracle watches the tier's checks of r's functions' marks
// (jitTestConfig's markCheck): at each, against what the same template's
// caches held where the tier last took its mark (markTaken) or checked it,
// the sum of its caches (jitFeedbackSumForTest) moved only where its count
// of learnings (jitLearned) did. Where the count moved and the sum did
// not, the caches hold what they held then (a set that
// changed and came back, its shapes' addresses reused or not) or other
// entries whose sum is the same (a cancellation), which it counts.
//
// Entries that name what a collection found dead go with it, and are no
// learning (cacheSweep.prop): the sum moves, and the count must not. So the
// oracle sees each collection of the runtime it watches, asks as the sweep does
// which of the entries it noted name something dead, and takes a sum that moved
// for the loss of those alone, at every site, as one that did not.
type learnOracle struct {
	last   map[*closureCode]learnSeen
	checks int
	// missed are the checks whose sum moved and count did not.
	missed []string
	// returned and cancelled count the checks whose count moved and sum
	// did not, the caches' entries as they were or others.
	returned, cancelled int
	// swept counts those whose sum moved by what collections took alone.
	swept int
}

type learnSeen struct {
	sum   uint64
	count uint32
	held  []jitHeld
	// dead are the entries of held, by site and place, that named something
	// a collection since found dead.
	dead map[[2]int]bool
	// generic is the sites whose entries the sum leaves out.
	generic map[int]bool
}

// learnSeenOf is what cl's caches have learned and hold.
func learnSeenOf(cl *closure) learnSeen {
	return learnSeen{sum: jitFeedbackSumForTest(cl), count: cl.jitLearned, held: heldOfForTest(cl), dead: map[[2]int]bool{}, generic: genericSitesForTest(cl)}
}

// onlySwept reports whether what now has is what was had but for entries that
// named something dead: each entry left as it was, none new, a site given up
// only where it lost one.
func (was learnSeen) onlySwept(now learnSeen) bool {
	if len(was.held) != len(now.held) {
		return false
	}
	for i := range was.held {
		a, b := &was.held[i], &now.held[i]
		if was.generic[i] && now.generic[i] {
			continue
		}
		left := 0
		for j := range a.e[:a.n] {
			x, y := jitHeld{n: 1}, jitHeld{n: 1}
			x.e[0] = a.e[j]
			found := slices.ContainsFunc(b.e[:b.n], func(e jitHeldEntry) bool {
				y.e[0] = e
				return x.same(&y)
			})
			if found {
				left++
			} else if !was.dead[[2]int{i, j}] {
				return false
			}
		}
		if left != b.n || b.reads > a.reads || b.deep > a.deep || a.gaveUp && !b.gaveUp || b.gaveUp && !a.gaveUp && left == a.n {
			return false
		}
	}
	return true
}

// watch has o see r's collections, those of the runtimes before it being over.
func (o *learnOracle) watch(r *Runtime) {
	clear(o.last)
	sweep := r.heap.TraceWeak
	r.heap.TraceWeak = func(isMajor bool, isLive func(heap.Ref) bool) {
		w := cacheSweep{isMajor: isMajor, isLive: isLive, isRecordLive: r.heap.IsRecordLive}
		for _, seen := range o.last {
			for i := range seen.held {
				for j, e := range seen.held[i].e[:seen.held[i].n] {
					// One that was dead before has names that may be others' now.
					if !seen.dead[[2]int{i, j}] && w.deadEntry(&propCache{shape: e.shape, s1: e.s1, s2: e.s2, next: e.next, p1: e.p1, p2: e.p2}) {
						seen.dead[[2]int{i, j}] = true
					}
				}
			}
		}
		if sweep != nil {
			sweep(isMajor, isLive)
		}
	}
}

// heldOfForTest is what cl's caches hold, cache by cache (jitHeld).
func heldOfForTest(cl *closure) []jitHeld {
	out := make([]jitHeld, len(cl.ic))
	for i := range cl.ic {
		jitHeldOf(&cl.ic[i], &out[i])
	}
	return out
}

// heldDiffForTest says, cache by cache, where a and b hold differently.
func heldDiffForTest(a, b []jitHeld) string {
	var out strings.Builder
	for i := range min(len(a), len(b)) {
		if !a[i].same(&b[i]) {
			fmt.Fprintf(&out, "\n\tsite %d: %d entries, given up %v, %d reads, %d deep %+v\n\t\tnow %d entries, given up %v, %d reads, %d deep %+v",
				i, a[i].n, a[i].gaveUp, a[i].reads, a[i].deep, a[i].e[:a[i].n], b[i].n, b[i].gaveUp, b[i].reads, b[i].deep, b[i].e[:b[i].n])
		}
	}
	if len(a) != len(b) {
		fmt.Fprintf(&out, "\n\t%d sites, now %d", len(a), len(b))
	}
	return out.String()
}

func sameHeldForTest(a, b []jitHeld) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if !a[i].same(&b[i]) {
			return false
		}
	}
	return true
}

// watchLearning has the runtimes t makes from now on report to the oracle
// it returns.
func watchLearning(t *testing.T) *learnOracle {
	o := &learnOracle{last: map[*closureCode]learnSeen{}}
	jitTestSwitch(t, func(jc *jitTestConfig) {
		jc.markCheck = func(cl *closure) { o.check(cl) }
		jc.markTaken = func(cl *closure) { o.taken(cl) }
	})
	return o
}

// taken records what cl's caches hold where the tier takes the mark its
// next check compares with: what changed between the two is the check's.
func (o *learnOracle) taken(cl *closure) {
	o.last[cl.closureCode] = learnSeenOf(cl)
}

func (o *learnOracle) check(cl *closure) {
	o.checks++
	now := learnSeenOf(cl)
	if was, ok := o.last[cl.closureCode]; ok {
		switch {
		case now.sum != was.sum && now.count == was.count && was.onlySwept(now):
			o.swept++
		case now.sum != was.sum && now.count == was.count:
			name := "?"
			if cl.fn != nil {
				name = cl.fn.Name
			}
			o.missed = append(o.missed, fmt.Sprintf("%s: sum %#x to %#x, count %d%s", name, was.sum, now.sum, now.count, heldDiffForTest(was.held, now.held)))
		case now.sum == was.sum && now.count != was.count:
			if sameHeldForTest(was.held, now.held) {
				o.returned++
			} else {
				o.cancelled++
			}
		}
	}
	o.last[cl.closureCode] = now
}

// learnCase is a way a cache of a function learns: what the program sets
// up (src), what it runs first (prime), and the run in which f's caches
// learn something (learn). Each reaches one of the places a learning is
// counted (jitCacheLearned) and told to its function's count (regFilled):
// the sum of f's caches moves across learn, and so must the count.
type learnCase struct {
	name, src, prime, learn string
	// fn is the function whose caches learn, "f" if empty.
	fn string
	// goOnly runs the case with the Go table alone; nativeOnly with the
	// native handlers alone; compiled has f compiled at its first call,
	// the learning made at its native code's exit.
	goOnly, nativeOnly, compiled bool
}

func runLearnCase(t *testing.T, k learnCase, native bool) {
	t.Helper()
	r := jitRuntimeForTest(t, Config{JIT: true}.withNative(native))
	if !k.compiled {
		// The interpreter alone: no compile, so that what is learned is
		// the interpreter's handlers'.
		r.SetJITWarmUp(1<<20, 1<<20)
	}
	run := func(src string) {
		t.Helper()
		if _, err := r.Run(compileForTest(t, src)); err != nil {
			t.Fatalf("%s: %v", src, err)
		}
	}
	run(k.src)
	if k.prime != "" {
		run(k.prime)
	}
	fn := k.fn
	if fn == "" {
		fn = "f"
	}
	cl := r.objFn(globalObject(r, fn)).closure
	sum, count := jitFeedbackSumForTest(cl), cl.jitLearned
	run(k.learn)
	if jitFeedbackSumForTest(cl) == sum {
		// Under GC stress a site's cases die between its runs, and it has met
		// all it is told of before k.learn.
		countErrorf(t, "%s's caches' sum did not move across %q: the case learns nothing", fn, k.learn)
		return
	}
	if cl.jitLearned == count {
		t.Errorf("%s's caches learned across %q, their count of learnings %d did not move", fn, k.learn, count)
	}
	if r.jitLearns != 0 {
		// Every learning was told to its function (regFilled).
		t.Errorf("%d learnings left untold after %q", r.jitLearns, k.learn)
	}
}

// largeLiteralForTest is the keys of a literal past literalMapCacheSize,
// each of the value v.
var largeLiteralForTest = func() string {
	var b strings.Builder
	for i := range literalMapCacheSize + 2 {
		fmt.Fprintf(&b, "k%d: v, ", i)
	}
	return b.String()
}()

// forgottenForTest makes Q, the first object made on p, which keeps p in
// its table, and D, a dictionary object on p.
const forgottenForTest = `var p = {z: 1, getZ() { return this.z }}; var Q = Object.create(p); var D = Object.create(p); D.a = 1; D.b = 2; delete D.a; var getZ = p.getZ; `

var learnCases = []learnCase{
	{name: "own read", src: `function f(o) { return o.x }`, prime: `f({x: 1}); f({x: 1})`, learn: `f({y: 0, x: 2})`},
	{name: "prototype read", src: `function f(o) { return o.x }; var P = {x: 1}, Q = {z: 0, x: 2}`,
		prime: `f(Object.create(P)); f(Object.create(P))`, learn: `f(Object.create(Q))`},
	{name: "own method", src: `function f(o) { return o.m() }; function m() { return 1 }`,
		prime: `f({m: m}); f({m: m})`, learn: `f({y: 0, m: m})`},
	{name: "prototype method", src: `function f(o) { return o.m() }; class A { m() { return 1 } }; class B { n() {} m() { return 2 } }`,
		prime: `f(new A()); f(new A())`, learn: `f(new B())`},
	{name: "write", src: `function f(o) { o.x = 3 }`, prime: `f({x: 1}); f({x: 1})`, learn: `f({y: 0, x: 2})`},
	{name: "addition", src: `function f(o) { o.x = 3 }`, prime: `f({}); f({})`, learn: `f({y: 0})`},
	{name: "update", src: `function f(o) { o.x += 1 }`, prime: `f({x: 1}); f({x: 1})`, learn: `f({y: 0, x: 2})`},
	{name: "private read", src: `class A { #x = 1; static f(o) { return o.#x } }; class B extends A { y = 2 }; var f = A.f`,
		prime: `f(new A()); f(new A())`, learn: `f(new B())`},
	{name: "private write", src: `class A { #x = 1; static f(o) { o.#x = 3 } }; class B extends A { y = 2 }; var f = A.f`,
		prime: `f(new A()); f(new A())`, learn: `f(new B())`},
	{name: "keyed define", src: `function f(k, v) { return {[k]: v} }`, prime: `f("a", 1); f("a", 1)`, learn: `f("b", 2)`},
	{name: "keyed write", src: `function f(o, k) { o[k] = 1 }`, prime: `f({a: 0}, "a"); f({a: 0}, "a")`, learn: `f({b: 0}, "b")`},
	{name: "instanceof", src: `function f(o, C) { return o instanceof C }; class A {}; class B { static s = 1 }`,
		prime: `f(new A(), A); f(new A(), A)`, learn: `f(new B(), B)`},
	{name: "chain read", src: `function f(o) { return o.z }; class A {}; class B { y() {} }`,
		prime: `f(new A()); f(new A())`, learn: `f(new B())`},
	{name: "deep read", src: `function f(o) { return o.m }; class A { m() {} }; class B extends A {}; class C extends B {}; class D extends C {}; class E extends A {}; class G extends E {}; class H extends G {}`,
		prime: `f(new D()); f(new D())`, learn: `f(new H())`},
	{name: "setter", src: `function f(o) { o.x = 3 }; class A { set x(v) {} }; class B { y() {} set x(v) {} }`,
		prime: `f(new A()); f(new A())`, learn: `f(new B())`},
	{name: "dictionary read", src: `function f(o) { return o.x }; function dict() { var o = {x: 1, a: 1, b: 2}; delete o.a; return o }`,
		prime: `f({x: 1}); f({x: 1})`, learn: `f(dict())`},
	// A site meeting a second dictionary object takes an entry for them
	// all (dictSite): by the read's own scan of the object's table, and, at
	// native code's exit, by the read's fill.
	{name: "dictionary site", src: `function f(o) { return o.x }; function dict() { var o = {x: 1, a: 1, b: 2}; delete o.a; return o }`,
		prime: `f(dict())`, learn: `f(dict())`},
	{name: "deoptimized dictionary read", compiled: true, nativeOnly: true,
		src: `function f(o) { var s = 0; for (var i = 0; i < 3; i++) s += o.x; return s }
		function dict() { var o = {x: 1, a: 1, b: 2}; delete o.a; return o }`,
		prime: `f(dict())`, learn: `f(dict())`},
	// An object that keeps its prototype in its table (polyproto.go), read
	// a second time through the entry its first read added for it, naming
	// the prototype: the entry is forgotten (polyReread), by a read, and by
	// a leaf's (leafCall).
	{name: "dictionary entry forgotten", src: forgottenForTest + `function f(o) { return o.z }`, prime: `f(D); f(Q)`, learn: `f(Q)`},
	{name: "dictionary entry forgotten by a leaf", goOnly: true, fn: "getZ", src: forgottenForTest,
		prime: `D.getZ(); D.getZ(); Q.getZ()`, learn: `Q.getZ()`},
	{name: "dictionary prototype read", src: `function f(o) { return o.x }; var P = {x: 1}; function dict() { var o = Object.create(P); o.a = 1; o.b = 2; delete o.a; return o }`,
		prime: `f({x: 1}); f({x: 1})`, learn: `f(dict())`},
	{name: "dictionary write", src: `function f(o) { o.x = 3 }; function dict() { var o = {x: 1, a: 1, b: 2}; delete o.a; return o }`,
		prime: `f({x: 1}); f({x: 1})`, learn: `f(dict())`},
	{name: "deep addition", src: `function f(o) { o.x = 1 }; class A {}; class B extends A {}; class C extends B {}; class D extends C {}`,
		prime: `f({}); f({})`, learn: `f(new D())`},
	{name: "typed array's prototype read", src: `function f(o) { return o.subarray }`,
		prime: `f(new Int8Array(1)); f(new Int8Array(1))`, learn: `f(new Float64Array(1))`},
	{name: "addition past a long chain", src: `function f(o) { o.x = 1 }; var K = class {}; for (var i = 0; i < 34; i++) K = class extends K {}`,
		prime: `f({}); f({})`, learn: `f(new K())`},
	// An addition past a chain an entry's cell holds, the site's notes of
	// deeper additions full (jitPropertyCases): the entry alone learns.
	{name: "chain addition", src: `function f(o) { o.x = 1 }; class A {}; class B extends A {}; class C extends B {}; class D extends C {}
		function mk(i) { var o = new D(); o["p" + i] = 1; return o }`,
		prime: `for (var i = 0; i < 4; i++) f(mk(i))`, learn: `f(mk(4))`},
	{name: "keyed define own", src: `function f(k) { return {a: 0, b: 0, [k]: 1} }`, prime: `f("a"); f("a")`, learn: `f("b")`},
	// A named site is compiled megamorphic from the fill that takes it past
	// its cases (jitCacheMegamorphic): a fill no entry holds, counted
	// alone, past a fresh prototype's object's layout, which says no
	// prototype (polyproto.go). A keyed site is compiled from its entries
	// until it gives up, at its maxCacheFills-th fill.
	{name: "past its cases reading", src: `function f(o) { return o.x }`,
		prime: `f({x: 1}); for (var i = 0; i < 4; i++) f(Object.create({x: 1}))`, learn: `f(Object.create({x: 1}))`},
	{name: "past its cases writing", src: `function f(o) { o.y = 1 }`,
		prime: `for (var i = 0; i < 4; i++) f(Object.create({}))`, learn: `f(Object.create({}))`},
	{name: "given up keyed writing", src: `function f(o, k) { o[k] = 1 }`,
		prime: `for (var i = 0; i < 15; i++) f(Object.create({}), "y")`, learn: `f(Object.create({}), "y")`},
	{name: "given up keyed defining", src: `function f(k) { return {__proto__: {}, [k]: 1} }`,
		prime: `for (var i = 0; i < 15; i++) f("y")`, learn: `f("y")`},
	// Native code's exits, f compiled at its first call.
	{name: "deoptimized read", compiled: true, nativeOnly: true, src: `function f(o) { var s = 0; for (var i = 0; i < 3; i++) s += o.x; return s }`,
		prime: `for (var i = 0; i < 3; i++) f({x: 1})`, learn: `f({y: 0, x: 2})`},
	{name: "deoptimized update", compiled: true, nativeOnly: true, src: `function f(o) { for (var i = 0; i < 3; i++) o.x += 1 }`,
		prime: `for (var i = 0; i < 3; i++) f({x: 1})`, learn: `f({y: 0, x: 2})`},
	{name: "compiled instanceof", compiled: true, nativeOnly: true, src: `function f(o, C) { return o instanceof C }; class A {}; class B { static s = 1 }`,
		prime: `for (var i = 0; i < 3; i++) f(new A(), A)`, learn: `f(new B(), B)`},
	{name: "compiled getter", compiled: true, nativeOnly: true, src: `function f(o) { var s = 0; for (var i = 0; i < 3; i++) s += o.x; return s }; class A { get x() { return 1 } }; class B { y() {} get x() { return 2 } }`,
		prime: `for (var i = 0; i < 3; i++) f(new A())`, learn: `f(new B())`},
	// An arrow accessor, which native code neither inlines nor calls: Go
	// reads or writes for the code (jitRegPropertyMade), whatever the
	// receiver, and its fill learns.
	{name: "Go's read for native code", compiled: true, nativeOnly: true,
		src:   `var P = {}; Object.defineProperty(P, "x", {get: () => 1}); function f(o) { var s = 0; for (var i = 0; i < 3; i++) s += o.x; return s }`,
		prime: `for (var i = 0; i < 3; i++) f(Object.create(P))`, learn: `var q = Object.create(P); q.y = 0; f(q)`},
	{name: "Go's write for native code", compiled: true, nativeOnly: true,
		src:   `var P = {}; Object.defineProperty(P, "x", {set: v => {}}); function f(o) { for (var i = 0; i < 3; i++) o.x = i }`,
		prime: `for (var i = 0; i < 3; i++) f(Object.create(P))`, learn: `var q = Object.create(P); q.y = 0; f(q)`},
	// An object literal's site learns the root its objects start from and
	// the layout its keys lead to from it (siteLearned): {} by new_object,
	// a literal of names and a method by new_object's keyed root, a literal
	// of values by new_object_lit, one of literalMapCacheSize keys or more
	// by a layout of its own (literalLayout).
	{name: "empty literal", src: `function f() { return {} }`, learn: `f()`},
	{name: "literal with a method", src: `function f(v) { return {a: v, m() { return 1 }} }`, learn: `f(1)`},
	{name: "literal", src: `function f(v) { return {a: v, b: v} }`, learn: `f(1)`},
	{name: "large literal", src: `function f(v) { return {` + largeLiteralForTest + `} }`, learn: `f(1)`},
	// A compile plans a literal its runs have not reached (jitObjectLiteral):
	// the site's root keyed by its literal's keys (keySite, literalOf's
	// regLiteralKeyedRoot) or its own (siteRoot).
	{name: "compiled literal", compiled: true, src: `function f(v) { var s = 0; for (var i = 0; i < 3; i++) s += i; if (v) return {a: v, b: 1}; return s }`,
		learn: `for (var j = 0; j < 20; j++) f(0)`},
	{name: "compiled empty literal", compiled: true, src: `function f(v) { var s = 0; for (var i = 0; i < 3; i++) s += i; if (v) return {}; return s }`,
		learn: `for (var j = 0; j < 20; j++) f(0)`},
	{name: "compiled literal with a method", compiled: true, src: `function f(v) { var s = 0; for (var i = 0; i < 3; i++) s += i; if (v) return {a: v, m() {}}; return s }`,
		learn: `for (var j = 0; j < 20; j++) f(0)`},
	{name: "compiled computed literal", compiled: true, src: `function f(v, k) { var s = 0; for (var i = 0; i < 3; i++) s += i; if (v) return {[k]: v}; return s }`,
		learn: `for (var j = 0; j < 20; j++) f(0)`},
	// The Go table's pure body, run without its frame: its read's own
	// scan fills its cache (ownScan); its cache's read alone fills none
	// (cachedData).
	{name: "pure body", goOnly: true, fn: "g", src: `function g(o) { return o.x + 1 }; function f(o) { return g(o) }; var P = {x: 1}, Q = {y: 0, x: 2}`,
		prime: `for (var i = 0; i < 3; i++) f(Object.create(P))`, learn: `f(Object.create(Q))`},
	{name: "pure own", goOnly: true, fn: "g", src: `function g(o) { return o.x + 1 }; function f(o) { return g(o) }`,
		prime: `for (var i = 0; i < 3; i++) f({x: 1})`, learn: `f({y: 0, x: 2})`},
}

// Each place a cache's learning is counted and told to its function moves
// the function's count of learnings (jitLearned), with the native
// handlers and with the Go table: a case for each, whose caches' sum
// moves, the count moving with it, and no learning left untold.
func TestJITLearningCounted(t *testing.T) {
	t.Parallel()
	for _, k := range learnCases {
		for _, native := range []bool{true, false} {
			if k.goOnly && native || k.nativeOnly && !native {
				continue
			}
			t.Run(fmt.Sprintf("%s/native=%v", k.name, native), func(t *testing.T) {
				t.Parallel()
				runLearnCase(t, k, native)
			})
		}
	}
}

// learnChurn is a program whose functions' caches keep learning while the
// tier checks them: shapes met in turn, prototypes, getters and setters,
// keyed sites, dictionaries, prototypes made fresh, chains deeper than an
// entry holds, private fields, a site that gives up.
const learnChurn = `
class A { constructor(v) { this.v = v } get g() { return this.v } set s(x) { this.v = x } m() { return 1 } }
class B extends A { constructor(v) { super(v); this.w = 1 } m() { return 2 } }
class C extends B {}
class D extends C { constructor(v) { super(v); this.z = v } }
class P { #p = 1; static get(o) { return o.#p } static put(o, v) { o.#p = v } }
class Q extends P { q = 1 }
function dict(v) { var o = {v: v, a: 1, b: 2}; delete o.a; return o }
var makers = [
	v => ({v: v}), v => ({u: 0, v: v}), v => new A(v), v => new B(v), v => new D(v),
	v => Object.create({v: v}), v => dict(v), v => ({w: 1, u: 2, v: v}), v => Object.create(new A(v)),
];
function read(o) { return o.v }
function method(o) { return o.m ? o.m() : 0 }
function getter(o) { return o.g }
function write(o, v) { o.v = v; o.extra = v }
function setter(o, v) { o.s = v }
function keyed(o, k, v) { o[k] = v; return o[k] }
function lit(k, v) { return {[k]: v, other: v} }
function priv(o, v) { P.put(o, v); return P.get(o) }
function inst(o) { return (o instanceof A) + (o instanceof B) + (o instanceof D) }
function churn(n) {
	var s = 0, keys = ["a", "b", "c", "v", "w"];
	for (var i = 0; i < n; i++) {
		var o = makers[(i * 7) % makers.length](i);
		s += read(o) | 0;
		s += method(o) | 0;
		if (o instanceof A) { s += getter(o) | 0; setter(o, i) }
		write(o, i);
		s += keyed(o, keys[i % keys.length], i) | 0;
		s += lit(keys[(i >> 2) % keys.length], i).other | 0;
		s += priv(i & 1 ? new P() : new Q(), i) | 0;
		s += inst(o);
	}
	return s;
}
`

// At every check of a function's mark, the sum of its caches moved only
// where its count of learnings did (the count is the mark): with the
// native handlers and with the Go table, the tier's checks frequent, over
// a program whose caches keep learning. Where the count moved and the sum
// did not -- a cancellation of the sum's terms, or a set of entries that
// changed and came back -- is logged, not an error: the count is what
// learned, and the sum missed it.
func TestJITLearningOracle(t *testing.T) {
	t.Parallel()
	for _, native := range []bool{true, false} {
		t.Run(map[bool]string{false: "go", true: "native"}[native], func(t *testing.T) {
			t.Parallel()
			o := watchLearning(t)
			// The cases' programs, each in a runtime of its own, then the
			// churn, run again and again.
			runtime := func() *Runtime {
				r := jitRuntimeForTest(t, Config{JIT: true}.withNative(native))
				r.SetJITWarmUp(3, 2)
				o.watch(r)
				return r
			}
			for _, k := range learnCases {
				r := runtime()
				if _, err := r.Run(compileForTest(t, k.src)); err != nil {
					t.Fatalf("%s: %v", k.name, err)
				}
				for range 3 {
					if _, err := r.Run(compileForTest(t, k.prime+"\n"+k.learn)); err != nil {
						t.Fatalf("%s: %v", k.name, err)
					}
				}
			}
			r := runtime()
			if _, err := r.Run(compileForTest(t, learnChurn)); err != nil {
				t.Fatal(err)
			}
			for range 4 {
				if _, err := r.Run(compileForTest(t, `churn(300)`)); err != nil {
					t.Fatal(err)
				}
			}
			// The micro-benchmarks, each run a few times past its warm-up.
			src, names := jitMarkingCorpus(t)
			r = runtime()
			if _, err := r.Run(compileForTest(t, src)); err != nil {
				t.Fatal(err)
			}
			for _, name := range names {
				for range 3 {
					if _, err := r.Run(compileForTest(t, name+"(16)")); err != nil {
						t.Fatalf("%s: %v", name, err)
					}
				}
			}
			if o.checks < 100 {
				t.Fatalf("%d checks of marks: the test's program reaches too few", o.checks)
			}
			for _, m := range o.missed {
				t.Errorf("sum moved, count did not: %s", m)
			}
			t.Logf("%d checks; the count moved where the sum did not at %d with the entries as they were, at %d with others summing alike; the sum moved by what collections took at %d",
				o.checks, o.returned, o.cancelled, o.swept)
		})
	}
}

// learnCancelForTest fills site 0 of f's caches with an entry for each of
// three shapes, then each again with prototypes whose addresses sum as
// those it held: objects and layouts of one array each, at a uniform
// stride, 6, 7 and -4 strides from a base, then 4, 2 and 3. It returns the
// closure and fills the second three when second is called.
func learnCancelForTest(t *testing.T, r *Runtime) (*closure, func()) {
	t.Helper()
	cl := r.objFn(globalObject(r, "f")).closure
	// f never runs, so that its caches learn from the fills below alone, and
	// has its tables as a first run makes them.
	r.regOf(cl)
	c := &cl.ic[0]
	var layouts [3]shape
	// Objects made in a row lie so but where a block of the heap ends.
	var protos []Object
	for tries := 0; len(protos) < 16; tries++ {
		if tries == 1000 {
			t.Fatal("objects made in a row do not lie at a uniform stride: the test's premise changed")
		}
		o := keepValue(t, r, Obj(r.NewObject())).Object()
		if n := len(protos); n > 1 && o-protos[n-1] != protos[1]-protos[0] {
			protos = protos[:0]
		}
		protos = append(protos, o)
	}
	protoLayouts := make([]shape, 16)
	const base = 5
	// Each fill counted as the first of its shape's: a site that has met
	// three shapes, within its cases (jitCacheMegamorphic), whose every
	// change its compile reads.
	fill := func(i, at int) {
		learns := r.jitLearnsNow()
		r.fillCache(c, propCache{shape: &layouts[i], idx: 1, fills: uint8(i + 1), p1: protos[base+at], s1: &protoLayouts[base+at]}, true)
		r.regFilled(cl, learns)
	}
	for i, at := range []int{6, 7, -4} {
		fill(i, at)
	}
	return cl, func() {
		for i, at := range []int{4, 2, 3} {
			fill(i, at)
		}
	}
}

// A pure body's method read (pureCallAt's get_method_w) that forgets its
// site's entry for dictionary objects (dictRead) tells the learning to the
// body's function. A body that reads a method calls it, and is run
// frameless only where pureCall is asked for it, so the test asks.
func TestJITLearningPureMethodRead(t *testing.T) {
	t.Parallel()
	// pureCall leaves a call to a frame while a check is due.
	collectWhenDue(t)
	r := jitRuntimeForTest(t, Config{JIT: true}.withNative(false))
	r.SetJITWarmUp(1<<20, 1<<20)
	src := forgottenForTest + `function g(o) { return o.getZ() }; g(D); g(Q)`
	if _, err := r.Run(compileForTest(t, src)); err != nil {
		t.Fatal(err)
	}
	gObj := globalObject(r, "g")
	g := r.objFn(gObj)
	cl := g.closure
	if cl.reg == nil || cl.reg.rc.Leaf != bytecode.LeafPure {
		t.Fatalf("g's body is not a pure one (%v): the test's premise changed", cl.reg.rc.Leaf)
	}
	sum, count := jitFeedbackSumForTest(cl), cl.jitLearned
	// An object for this: a sloppy body called without one is not run
	// frameless.
	q := Obj(globalObject(r, "Q"))
	if _, ok := r.pureCall(gObj, g, q, []Value{q}); !ok {
		t.Fatal("pureCall did not answer g(Q)")
	}
	if jitFeedbackSumForTest(cl) == sum {
		t.Fatal("g's caches' sum did not move across its pure run: no entry was forgotten")
	}
	if cl.jitLearned == count {
		t.Errorf("g's caches learned in its pure run, their count of learnings %d did not move", count)
	}
	if r.jitLearns != 0 {
		t.Errorf("%d learnings left untold after g's pure run", r.jitLearns)
	}
}

// Three entries' prototypes changed at once to three whose addresses sum
// as theirs -- layouts at a uniform stride, as the allocator lays out
// objects of one size -- moved no sum of the caches' entries, which a
// collection's marking runs had met in Typescript's and the micro suite's
// code (TestJITSameWorkWhileMarking): the compile came a budget early.
// The count of learnings moves at each.
func TestJITLearningCancelsNoSum(t *testing.T) {
	t.Parallel()
	r := jitRuntimeForTest(t, Config{JIT: true})
	r.SetJITWarmUp(1<<20, 1<<20)
	if _, err := r.Run(compileForTest(t, `function f(o) { return o.x }`)); err != nil {
		t.Fatal(err)
	}
	cl, second := learnCancelForTest(t, r)
	sum, count := jitFeedbackSumForTest(cl), cl.jitLearned
	second()
	if got := jitFeedbackSumForTest(cl); got != sum {
		t.Fatalf("the sum moved, %#x to %#x: the test's entries do not cancel", sum, got)
	}
	if got := cl.jitLearned - count; got != 3 {
		t.Errorf("the count of learnings moved by %d for the three entries' new prototypes, want 3", got)
	}
}

// A function spending its budget whose caches' three entries change so
// (TestJITLearningCancelsNoSum) is not compiled at the budget's end: the
// change raises what is left (jitRegWarmUp), where the sum, unmoved, had
// let the compile through.
func TestJITLearningCancelsWarmUpWithheld(t *testing.T) {
	t.Parallel()
	r := jitRuntimeForTest(t, Config{JIT: true})
	r.SetJITWarmUp(60000, 60000)
	if _, err := r.Run(compileForTest(t, `function f(o) { return o.x }; var a = {x: 1}`)); err != nil {
		t.Fatal(err)
	}
	reaskCallForTest(t, r, "f", 3, Obj(globalObject(r, "a")))
	cl, second := learnCancelForTest(t, r)
	life := r.jitRegLifeIfAny(cl)
	if life == nil || !life.warming {
		t.Fatalf("f is not spending its budget after 3 calls: %+v", life)
	}
	jitRegTierMark(cl.closureCode, life, jitFeedbackMark(cl))
	sum := jitFeedbackSumForTest(cl)
	second()
	if jitFeedbackSumForTest(cl) != sum {
		t.Fatal("the sum moved: the test's entries do not cancel")
	}
	if r.jitRegWarmUp(cl, cl.reg, life, life.tierBudget) {
		t.Error("f's budget spent after its caches learned three prototypes: compiled, the learning not waited for")
	}
}
