//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
)

// escapeSetup's functions each make objects that nothing but their own
// code sees -- object literals, the receivers of constructions they inline
// -- which native code does not make (ssa's escape.go): their properties
// are the values stored, read where they are used. Then each meets what
// leaves native code while such an object is live, where Go makes it, of
// the frame state's words and its home (jitRegMaterialize): a property read
// as a number that is no number, a throw inside an inlined constructor, a
// property added where the code had never added it -- after which probe
// sees the objects as Go made them:
// one object for every slot naming it, the one nested in another the one
// a local holds, written to after Go made it -- and a stack trace taken.
const escapeSetup = `
	function V(x, y, z) { this.x = x; this.y = y; this.z = z }
	V.prototype.minus = function (o) { return new V(this.x - o.x, this.y - o.y, this.z - o.z) }
	V.prototype.dot = function (o) { return this.x * o.x + this.y * o.y + this.z * o.z }
	V.prototype.sq = function () { return this.x * this.x + this.y * this.y + this.z * this.z }
	function T(x) { if (x === 13) throw new RangeError('at ' + x); this.x = x; this.half = x / 2 }
	class C { constructor(a, b) { this.a = a; this.b = b } sum() { return this.a + this.b } }
	var a = new V(1, 2, 3), b = new V(4, 6, 8)
	var odd = 'x'
	function probe(o, p) {
		const same = o === p || o.p === p || o.c === p
		o.extra2 = 'e'
		return same + JSON.stringify(o) + Object.keys(p) + JSON.stringify(p)
	}
	function dist(p, q) { return q.minus(p).sq() }
	function dots(n) { let s = 0; for (let i = 0; i < n; i++) s += a.minus(b).dot(b.minus(a)) + i; return s }
	function literal(n) { let s = 0; for (let i = 0; i < n; i++) { const o = { a: i, b: i * 2, c: 1 }; s += o.a + o.b + o.c } return s }
	function nested(n) { let s = 0; for (let i = 0; i < n; i++) { const o = { p: { q: i }, t: i + 1 }; s += o.p.q + o.t } return s }
	function branches(n) {
		let s = 0
		for (let i = 0; i < n; i++) { const o = { v: 0, w: 1 }; if (i & 1) o.v = i; else o.v = -i; o.w = o.v + 1; s += o.v * o.w }
		return s
	}
	function readsOther(n, at) {
		let s = ''
		for (let i = 0; i < n; i++) { const o = { v: i === at ? odd : i, k: 2 }; s = o.v * o.k + ',' + (s.length > 60 ? '' : s) }
		return s
	}
	function throwsIn(n, at) {
		let s = 0
		for (let i = 0; i < n; i++) { try { const t = new T(i === at ? 13 : i); s += t.x + t.half } catch (e) { s += e.message.length } }
		return s
	}
	function twice(n, at) {
		let r = ''
		for (let i = 0; i < n; i++) {
			const o = { k: i, v: i * 2 }, p = o
			if (i === at) { o.extra = 'x'; r = probe(o, p) + r }
			r = (r.length > 80 ? '' : r) + o.v
		}
		return r
	}
	function holds(n, at) {
		let r = ''
		for (let i = 0; i < n; i++) {
			const inner = { q: i }, o = { p: inner, k: i }
			if (i === at) { o.extra = 'x'; r = probe(o, inner) + r }
			r = (r.length > 80 ? '' : r) + o.p.q
		}
		return r
	}
	function constructs(n, at) {
		let r = 0
		for (let i = 0; i < n; i++) {
			const c = new C(i, i + 1), d = new C(c.a, 2)
			r += c.sum() + d.sum()
			if (i === at) { c.extra = 1; r += probe({ k: at, c: c, d: d }, c).length }
		}
		return r
	}
	function stack(n, at) {
		let s = ''
		for (let i = 0; i < n; i++) { const o = { v: i }; if (i === at) s = new Error('h' + o.v).stack.split('at ').length + ':' + o.v }
		return s
	}
	function construct(n) { let s = 0; for (let i = 0; i < n; i++) { const v = new V(i, i + 1, i + 2); s += v.sq() } return s }
	function added(n, at) {
		let s = 0
		for (let i = 0; i < n; i++) { const o = { v: i }; if (i === at) { o.v = odd; o.w = 5; s += o.w } s += typeof o.v === 'string' ? 100 : o.v }
		return s
	}
	function K(x) { this.x = x }
	K.prototype.m = function () { return this.x + 1 }
	function protos(n) { let s = 0; for (let i = 0; i < n; i++) { const k = new K(i); s += k.m() } return s }
	class P { #v = 1; w = 2; constructor(x) { this.x = x; this.#v += x } get v() { return this.#v } set v(n) { this.#v = n } has(o) { return #v in o } }
	function privates(n, at) {
		let s = 0
		for (let i = 0; i < n; i++) {
			const o = new P(i)
			o.v = o.v + 1
			if (i === at) { o.extra = 'x'; s += probe({ p: o }, o).length + (o.has(o) ? 1000 : 0) + (o.has({}) ? 5000 : 0) }
			s += o.v * o.w + o.x
		}
		return s
	}
`

// escapeRounds drives escapeSetup's functions, each past what native code
// makes of it in the warm rounds, and at what leaves in the last ones.
func escapeRounds() []string {
	var rounds []string
	for i := range 8 {
		at := []string{"-1", "17"}[i/5]
		rounds = append(rounds, `dist(a, b)`, `dots(40)`, `literal(40)`, `nested(40)`, `branches(40)`,
			`readsOther(40, `+at+`)`, `throwsIn(40, `+at+`)`, `twice(40, `+at+`)`, `holds(40, `+at+`)`,
			`constructs(40, `+at+`)`, `stack(40, `+at+`)`, `construct(40)`, `added(40, `+at+`)`, `protos(40)`, `privates(40, `+at+`)`)
	}
	// The constructor's prototype replaced, then a setter on it for the
	// property its body adds: the code checks both.
	rounds = append(rounds, `K.prototype = { m() { return this.x * 2 } }, protos(40)`, `protos(40)`, `protos(40)`,
		`Object.defineProperty(K.prototype, 'x', { set(v) { this.y = v }, get() { return this.y + 100 } }), protos(40)`, `protos(40)`,
		// A getter replaced in place, the pair the code compares.
		`Object.defineProperty(P.prototype, 'v', { get() { return this.x - 1 } }), privates(40, -1)`, `privates(40, -1)`, `privates(40, 17)`)
	return rounds
}

// escapeUnmade are escapeSetup's functions whose code makes none of the
// objects their loops make, in the warm rounds.
var escapeUnmade = []string{"dots", "literal", "nested", "branches", "readsOther", "throwsIn", "twice", "holds", "constructs", "stack", "construct", "added", "protos", "privates"}

// Objects nothing but their code sees are not made natively, and where
// native code leaves while one is live, Go makes it, once for every slot
// naming it, as the code would have: each answer is the interpreter's,
// under every setting of the boundary's stress -- every function compiled
// at once, a budget of three back edges, and the interpreter finishing
// every few exits' invocations.
func TestJITEscapeAnalysis(t *testing.T) {
	t.Parallel()

	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	rounds := escapeRounds()
	// Its warm rounds alone: each function's code makes none of its
	// loop's objects.
	virtuals, stop := jitVirtualsForTest(t)
	r := jitAgreesForTestWith(t, jitStressConfig{}, escapeSetup, rounds[:5*15]...)
	stop()
	for _, name := range escapeUnmade {
		if code, n := virtuals(r, name); !code || n == 0 {
			t.Errorf("%s makes every object it makes: code %v, %d unmade", name, code, n)
		}
	}
	for _, c := range []jitStressConfig{{}, {threshold: true, budget: 3}, {threshold: true, budget: 3, deopt: 7}, {threshold: true, budget: 1, deopt: 2}} {
		r := jitAgreesForTestWith(t, c, escapeSetup, rounds...)
		t.Logf("%+v: %d materialized", c, r.jit.materialized)
		if r.jit.materialized == 0 {
			t.Errorf("%+v: Go made no object the code did not make", c)
		}
	}
}

// jitAgreesForTestWith is jitAgreesForTest with stress c set in the runtime
// with the JIT before anything runs.
func jitAgreesForTestWith(t *testing.T, c jitStressConfig, setup string, rounds ...string) *Runtime {
	t.Helper()
	return jitAgreesForTestIn(t, Config{}, c, setup, rounds...)
}

// collectingStack is the stack, in values, of the runtimes of a test that
// runs the collector at every few calls of Go or polls, rather than the
// 256K values (4 MB) of a runtime's own: a collection marks every live
// runtime's stack whole, its unused slots as much as its frames, and with
// a few runtimes alive that marking was most of each collection's time.
// TestJITArrowThisAllocate and TestJITGivenClosuresAllocate, some 15,000
// collections each, took 132 and 102 s on a 4-CPU Windows runner beside
// the checkptr lane; on a Windows Ryzen 9 9950X3D2 held to 4 CPUs beside
// a checkptr run of the package, 25 to 33 and 16 to 20 s with their own
// stacks, 7.2 to 7.5 and 4.5 to 6.2 s with this. The frames these tests
// make fit in it many times over; a stack too small for them throws,
// which jitAgreesForTestIn fails on rather than finding the two runtimes
// agree.
const collectingStack = 1 << 14

// jitAgreesForTestIn is jitAgreesForTestWith with both runtimes made with
// cfg's stack size (collectingStack, say), MaxCallDepth and NodeQuirks. On a stack of its own size, a
// round that runs out of stack fails the test.
func jitAgreesForTestIn(t *testing.T, cfg Config, c jitStressConfig, setup string, rounds ...string) *Runtime {
	t.Helper()
	return jitAgreesForTestKept(t, cfg, c, "as it is made", func(*Runtime) {}, setup, rounds...)
}

// jitAgreesForTestMade is jitAgreesForTestIn with made told of both
// runtimes before setup runs in them.
func jitAgreesForTestMade(t *testing.T, cfg Config, c jitStressConfig, made func(*Runtime), setup string, rounds ...string) *Runtime {
	t.Helper()
	return jitAgreesForTestKept(t, cfg, c, "", made, setup, rounds...)
}

// jitAgreesForTestKept is jitAgreesForTestMade where how names what made does:
// the interpreter's answers are kept for the next call with the same program,
// cfg and how (jitInterpreterAnswers).
func jitAgreesForTestKept(t *testing.T, cfg Config, c jitStressConfig, how string, made func(*Runtime), setup string, rounds ...string) *Runtime {
	t.Helper()
	wants := jitInterpreterAnswers(t, cfg, how, made, setup, rounds)
	r := jitRuntimeForTest(t, Config{JIT: true, StackSize: cfg.StackSize, MaxCallDepth: cfg.MaxCallDepth, NodeQuirks: cfg.NodeQuirks})
	r.jitStress = c
	made(r)
	if _, err := r.Run(compileForTest(t, setup)); err != nil {
		t.Fatal(err)
	}
	for i, src := range rounds {
		src = "''+(" + src + ")"
		want, werr := wants[i].answer, wants[i].err
		gv, gerr := r.Run(compileForTest(t, src))
		if (werr == nil) != (gerr == nil) {
			t.Fatalf("%+v round %d (%s): error %v, interpreter's %v", c, i, src, gerr, werr)
		}
		if cfg.StackSize > 0 && werr != nil && strings.Contains(werr.Error(), "maximum call stack size exceeded") {
			t.Fatalf("%+v round %d (%s): out of a stack of %d values", c, i, src, cfg.StackSize)
		}
		if werr != nil {
			if got, want := gerr.Error(), werr.Error(); got != want {
				t.Fatalf("%+v round %d (%s): error %q, interpreter's %q", c, i, src, got, want)
			}
			continue
		}
		if got := r.strGo(gv.String()); got != want {
			t.Fatalf("%+v round %d (%s): got %s, interpreter %s", c, i, src, got, want)
		}
	}
	return r
}

// jitKeptAnswers has the answers of programs the interpreter has run for
// jitInterpreterAnswers, by the program and the runtime it ran in.
var jitKeptAnswers sync.Map // [sha256.Size]byte to *jitKeptAnswer

type jitKeptAnswer struct {
	once    sync.Once
	answers []jitAnswer // nil where the run failed its test
}

// jitAnswer is what a round gives: its answer as a string, or what it throws.
type jitAnswer struct {
	answer string
	err    error
}

// jitInterpreterAnswers is what the interpreter answers to each of rounds after
// setup, in a runtime made with cfg and told to made. A program is the
// interpreter's once in the process, and its answers are those of every setting
// of the JIT it is compared under, but where how is empty: made is the caller's
// alone then.
func jitInterpreterAnswers(t *testing.T, cfg Config, how string, made func(*Runtime), setup string, rounds []string) []jitAnswer {
	t.Helper()
	key := sha256.Sum256(fmt.Appendf(nil, "%d %d %t %q %q %q", cfg.StackSize, cfg.MaxCallDepth, cfg.NodeQuirks, how, setup, rounds))
	v, _ := jitKeptAnswers.LoadOrStore(key, &jitKeptAnswer{})
	kept := v.(*jitKeptAnswer)
	if how == "" {
		kept = &jitKeptAnswer{}
	}
	kept.once.Do(func() {
		want := newTestRuntime(t, Config{StackSize: cfg.StackSize, MaxCallDepth: cfg.MaxCallDepth, NodeQuirks: cfg.NodeQuirks})
		defer func() { want.Close(); want.ReleaseClosed() }()
		made(want)
		if _, err := want.Run(compileForTest(t, setup)); err != nil {
			t.Fatal(err)
		}
		answers := make([]jitAnswer, len(rounds))
		for i, src := range rounds {
			v, err := want.Run(compileForTest(t, "''+("+src+")"))
			if err != nil {
				// Its text alone: what it throws is the runtime's.
				answers[i].err = errors.New(err.Error())
				continue
			}
			answers[i].answer = strings.Clone(want.strGo(v.String()))
		}
		kept.answers = answers
	})
	if kept.answers == nil && len(rounds) != 0 {
		t.Fatal("the interpreter's run of the program failed")
	}
	return kept.answers
}

// A loop whose objects nothing else sees makes none: its allocations are
// those of the run, not one an object.
func TestJITEscapeAllocates(t *testing.T) {
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	runtime.GC()
	defer holdCollectorNow(t)()
	r := jitAgreesForTestWith(t, jitStressConfig{}, escapeSetup, `literal(50)`, `literal(50)`, `construct(50)`, `construct(50)`, `nested(50)`, `nested(50)`, `dots(50)`, `dots(50)`)
	for _, src := range []string{`literal(20000)`, `construct(20000)`, `nested(20000)`, `dots(20000)`} {
		jitCallbackMallocs(t, r, src, anyBytes)
		if n := jitCallbackMallocs(t, r, src, few); n > 200 {
			countErrorf(t, "%s: %d allocations", src, n)
		}
	}
}

// An object native code does not make holds what its properties hold where
// those values came from -- a string Go made, an object read from another
// -- which the collector, run at every call of Go, must find there while
// the object lives only in registers, and in what Go makes of it at an
// exit: each answer is the interpreter's, every property's value the one
// stored.
func TestJITEscapeCollector(t *testing.T) {
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	runtime.GC()
	defer holdCollectorNow(t)()
	calls := 0
	jitTestSwitch(t, func(jc *jitTestConfig) {
		jc.goCallWork = func() {
			if calls++; calls%3 == 0 {
				runtime.GC()
			}
		}
	})
	setup := `
		var names = ['ab', 'cde', 'f'], boxes = [{ v: 1 }, { v: 2 }, { v: 3 }], odd = 'x'
		function held(n, at) {
			let s = ''
			for (let i = 0; i < n; i++) {
				const o = { name: names[i % 3] + i, box: boxes[i % 3], k: i }
				const t = o.name + '/' + o.box.v
				if (i === at) s = JSON.stringify(o) + (odd * 2)
				else s = t + (s.length > 40 ? '' : s)
			}
			return s
		}`
	var rounds []string
	for i := range 10 {
		rounds = append(rounds, `held(30, `+[]string{"-1", "11"}[i/6]+`)`)
	}
	for _, c := range []jitStressConfig{{}, {threshold: true, budget: 2, deopt: 3}} {
		r := jitAgreesForTestWith(t, c, setup, rounds...)
		if r.jit.materialized == 0 {
			countErrorf(t, "%+v: Go made no object the code did not make", c)
		}
	}
	if calls == 0 {
		countErrorf(t, "no call of Go")
	}
}

// mergeSetup's functions each merge objects their code does not make: at
// a join, where a phi merges the objects its branches made, and round a
// loop, where the object a loop's body makes becomes the one the next
// turn starts with -- an accumulator -- each such merge an object not
// made of its own, its properties phis (escape.go's mergeAt). Then each
// meets what leaves native code while one is live, where Go makes it of
// its home: a property read as a number that is no number. aliased keeps
// a merged object live past its merge, which must be made: its write is
// seen through the other name.
const mergeSetup = `
	function P(v, w) { this.v = v; this.w = w }
	var odd = 'x'
	function joins(n, at) {
		let s = 0
		for (let i = 0; i < n; i++) { let o = new P(i, 1); if (i & 1) o = new P(i === at ? odd : -i, 2); s += o.v * o.w }
		return s
	}
	function aliased(n) {
		let s = 0
		for (let i = 0; i < n; i++) { let a = new P(i, 1); const b = a; if (i & 1) a = new P(-i, 2); a.v = 7; s += b.v + a.v }
		return s
	}
	function carried(n, at) {
		let c = new P(0, 1)
		for (let i = 0; i < n; i++) { if (i & 1) c = new P(c.v + (i === at ? odd : i), c.w * 2 % 7) }
		return c.v + ':' + c.w
	}
	function cycle(n, at) {
		let c = new P(1, 2)
		for (let i = 0; i < n; i++) { if (i % 3) c = new P(c.w, c.v + i); if (i === at) c.w = odd }
		return c.v + ',' + c.w
	}
	function nestedLoops(n) {
		let c = new P(0, 0)
		for (let i = 0; i < n; i++) for (let j = 0; j < 3; j++) c = new P(c.v + j, c.w + i)
		return c.v + c.w
	}
	function longLoop(n) {
		let c = new P(0, 0)
		for (let i = 0; i < n; i++) c = new P(c.v + i, c.w + 1)
		return c.v + c.w
	}
`

// Objects merged at a join or round a loop are not made natively, and
// where native code leaves while one is live, Go makes it: each answer is
// the interpreter's, under every setting of the boundary's stress. A loop
// that runs long in a frame Go cannot enter, its header's entry dropped
// for the object it carries (ssa.Entry's OSR), has code compiled with the
// entry, and goes on natively there.
func TestJITEscapeMerges(t *testing.T) {
	t.Parallel()

	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	var rounds []string
	for i := range 8 {
		at := []string{"-1", "17"}[i/5]
		rounds = append(rounds, `joins(40, `+at+`)`, `aliased(40)`, `carried(40, `+at+`)`, `cycle(40, `+at+`)`, `nestedLoops(20)`, `longLoop(40)`)
	}
	virtuals, stop := jitVirtualsForTest(t)
	r := jitAgreesForTestWith(t, jitStressConfig{}, mergeSetup, rounds[:5*6]...)
	stop()
	for _, name := range []string{"joins", "carried", "cycle", "nestedLoops", "longLoop"} {
		if code, n := virtuals(r, name); !code || n == 0 {
			t.Errorf("%s makes every object it makes: code %v, %d unmade", name, code, n)
		}
	}
	for _, c := range []jitStressConfig{{}, {threshold: true, budget: 3}, {threshold: true, budget: 3, deopt: 7}, {threshold: true, budget: 1, deopt: 2}} {
		r := jitAgreesForTestWith(t, c, mergeSetup, rounds...)
		t.Logf("%+v: %d materialized", c, r.jit.materialized)
		if r.jit.materialized == 0 {
			t.Errorf("%+v: Go made no object the code did not make", c)
		}
	}
	// One long run, whose compile was asked for at its loop: the frame
	// goes on natively, by the entry kept for it (TestJITFrameKeepsItsLoop).
	r = jitAgreesForTestWith(t, jitStressConfig{}, mergeSetup, `longLoop(3000000)`)
	if c := jitCallbackCodeForTest(r, "longLoop"); !c.code || r.jit.ssaEntries == 0 {
		t.Errorf("longLoop did not go on natively: %+v", c.e)
	}
}

// An object made on every path, here at its return, is made where it is
// taken: left unmade it saves nothing. The function's code has no entry at
// its loop's header (unentered), a frame there going on in the code for
// on-stack replacement, and none after what Go ran is dropped for it.
func TestJITEscapeMadeAnyway(t *testing.T) {
	t.Parallel()

	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	setup := `
		function P(v, w) { this.v = v; this.w = w }
		function madeAnyway(n) {
			const o = new P(1, 2)
			let s = 0
			for (let i = 0; i < n; i++) s += o.v + i
			o.w = s
			return o
		}
		function run(n) { let s = 0; for (let i = 0; i < n; i++) s += madeAnyway(8).w; return s }`
	var rounds []string
	for range 8 {
		rounds = append(rounds, `run(40)`)
	}
	virtuals, stop := jitVirtualsForTest(t)
	r := jitAgreesForTestWith(t, jitStressConfig{}, setup, rounds...)
	stop()
	// The register code's entries dropped: its own, by register pc.
	e := regEntryNamedForTest(r, "madeAnyway")
	if e == nil {
		t.Fatalf("madeAnyway was not compiled: %+v", regLifeNamedForTest(r, "madeAnyway"))
	}
	// An entry after what Go ran is there only where Go has gone on there
	// (resumed); the others are listed in unresumed too, built without
	// one: those escape analysis dropped are the ones Go had gone on at.
	var dropped []int
	for _, pc := range e.unresumed {
		if slices.Contains(e.life.resumed, uint32(pc)) {
			dropped = append(dropped, pc)
		}
	}
	if _, n := virtuals(r, "madeAnyway"); n != 0 || len(dropped) != 0 || len(e.unentered) != 1 {
		t.Errorf("%d objects unmade, entries dropped at %v and %v", n, dropped, e.unentered)
	}
}

// A loop's accumulator that each turn replaces with an object the turn
// constructs, inlined, is an object not made round the loop: the phi at
// the loop's header merges the object before it with the one its back
// edge brings, which the blocks' order meets after the header. Escape
// analysis waits for that one's role rather than have the object escape
// at the header -- it had found the loop's objects unmade only where the
// back edge's value came through a merge with an entry after the
// construction, a phi it waited for. Each answer is the interpreter's.
func TestJITEscapeLoopAccumulator(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	setup := `
		function P(v, w) { this.v = v; this.w = w }
		function acc(n) { let p = new P(0, 1); for (let i = 0; i < n; i++) p = new P(p.v + i, p.w * 2 % 7); return p.v + p.w }
		function run(n) { let s = 0; for (let i = 0; i < n; i++) s += acc(50); return s }`
	var rounds []string
	for range 8 {
		rounds = append(rounds, `run(40)`)
	}
	virtuals, stop := jitVirtualsForTest(t)
	r := jitAgreesForTestWith(t, jitStressConfig{}, setup, rounds...)
	stop()
	if code, n := virtuals(r, "acc"); !code || n == 0 {
		t.Errorf("acc's code %v leaves %d objects unmade", code, n)
	}
}

// Escape analysis leaves the function valid SSA itself, checked after it
// alone (ssa.Func's CheckPasses, which this package's tests set). Its walks
// give o, live across the loop, phis at the loop's header whose back edges'
// operands are the phis themselves until the walk has been round the loop;
// o is then made after all (sink), its phis left with those operands, and
// the catch handlers are entries into the loop's body, so that the back
// edge is from a block the header does not dominate. The pass has such a
// phi be the one value it merges, as the next round of simplification would
// have it: the check after escape analysis had failed with "b9 v82 (phi)'s
// operand v82 of b9 does not dominate its predecessor b8". q is left
// unmade, so that escape analysis changes the function and is checked.
func TestJITEscapeLeavesNoSelfPhi(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	setup := `
		var keep = {}
		function sink(x) { keep.x = x }
		function f(i, c) {
			let q = { a: 1 }, o = { a: 1, b: 2 }, n = 1
			for (let j = 0; j < 1; j++) {
				if (c > 1) {
					if (c) {
						sink(o)
					} else {
						try {
							try { o.c = i } catch (e) { n = 3 }
						} catch (e) { n = 4 }
					}
				} else {
				}
			}
			return n
		}
		function run(n, c) { let s = 0; for (let i = 0; i < n; i++) s += f(i, c); return s }`
	var rounds []string
	for range 16 {
		rounds = append(rounds, `run(30, 0)`, `run(30, 1)`)
	}
	for _, c := range []jitStressConfig{{}, {threshold: true, budget: 3}, {threshold: true, budget: 1, deopt: 2}} {
		func() {
			defer func() {
				if p := recover(); p != nil {
					t.Fatalf("%+v: %v", c, p)
				}
			}()
			virtuals, stop := jitVirtualsForTest(t)
			r := jitAgreesForTestWith(t, c, setup, rounds...)
			stop()
			if code, n := virtuals(r, "f"); !code || n == 0 {
				t.Errorf("%+v: f's code %v leaves %d objects unmade", c, code, n)
			}
		}()
	}
}
