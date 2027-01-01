//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"cmp"
	"fmt"
	"maps"
	"os"
	"slices"
	"strings"
	"testing"
	"unsafe"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
	"github.com/go-quickjs/go-quickjs/internal/jit"
	"github.com/go-quickjs/go-quickjs/internal/jit/ssa"
)

// jitModeProgram is a program whose compiles in the background and on the spot
// TestJITBackgroundInlinesAsOnTheSpot compares.
type jitModeProgram struct {
	name string
	// src has the function f, and what of it is to run before call does.
	src string
	// call is run 40 times, and returns want.
	call string
	want float64
	// inlined is how many callees f inlines, at least.
	inlined int
	// stays says that the program has no exit, no failed guard and no compile
	// again, in either mode.
	stays bool
}

// jitCallTwice is the call of a program that has not run f yet: long enough to
// have f compiled as it runs, then short.
const jitCallTwice = `f(2000), f(100)`

// jitModePrograms are callers of two or three functions of one template, which
// share a closure and what the calls of any of them taught it: what is asked of
// one and kept as another's is wrong of that one at every turn. A kind of
// callee is added here, and compared in both modes.
var jitModePrograms = slices.Concat(jitForwarderPrograms, jitCapturePrograms)

// jitForwarderPrograms have functions that hand their arguments on: what they
// inline depends on the call.
var jitForwarderPrograms = []jitModeProgram{
	{"classes of other counts", `
		function create() { return function () { this.initialize.apply(this, arguments) } }
		const One = create(), Two = create(), Three = create()
		One.prototype.initialize = function (a) { this.x = a; this.y = 1; this.z = 1 }
		Two.prototype.initialize = function (a, b) { this.x = b; this.y = a; this.z = 2 }
		Three.prototype.initialize = function (a, b, c) { this.x = c; this.y = b; this.z = a }
		function f(n) {
			let s = 0
			for (let i = 0; i < n; i++) {
				const a = new One(i), b = new Two(i, 3), c = new Three(i, 5, 7)
				s += a.x + a.y * 2 + a.z * 3 + b.x * 5 + b.y * 7 + b.z * 11 + c.x * 13 + c.y * 17 + c.z * 19
			}
			return s
		}`, jitCallTwice, 100*(2+3+15+22+91+85) + 4950*(1+7+19), 6, false},
	{"classes of one count", `
		function create() { return function () { this.initialize.apply(this, arguments) } }
		const A = create(), B = create(), C = create()
		A.prototype.initialize = function (a, b) { this.x = a; this.y = b }
		B.prototype.initialize = function (a, b) { this.x = b; this.y = a }
		C.prototype.initialize = function (a, b) { this.y = a - b; this.x = 7 }
		function f(n) {
			let s = 0
			for (let i = 0; i < n; i++) {
				const a = new A(i, 1), b = new B(i, 1), c = new C(i, 1)
				s += a.x + a.y * 2 + b.x * 3 + b.y * 5 + c.x * 7 + c.y * 11
			}
			return s
		}`, jitCallTwice, 100*(2+3+49-11) + 4950*(1+5+11), 6, false},
	{"a class of two counts", `
		function K() { this.initialize.apply(this, arguments) }
		K.prototype.initialize = function (a, b, c) { this.x = a; this.y = b; this.z = c }
		function f(n) {
			let s = 0
			for (let i = 0; i < n; i++) {
				const a = new K(i, 1), b = new K(i, 2, 3)
				s += a.x + a.y * 2 + (a.z === undefined ? 1 : 1000) + b.x * 3 + b.y * 5 + b.z * 7
			}
			return s
		}`, jitCallTwice, 100*(2+1+10+21) + 4950*(1+3), 4, false},
	{"classes that construct", `
		function create() { return function () { this.initialize.apply(this, arguments) } }
		const In = create(), Out = create()
		In.prototype.initialize = function (a, b) { this.a = a; this.b = b }
		Out.prototype.initialize = function (a, b, c) { this.p = new In(a, b); this.q = new In(b, c) }
		function f(n) {
			let s = 0
			for (let i = 0; i < n; i++) {
				const o = new Out(i, 1, 2)
				s += o.p.a + o.p.b * 2 + o.q.a * 3 + o.q.b * 5
			}
			return s
		}`, jitCallTwice, 100*(2+3+10) + 4950, 6, false},
	// The function applied is captured: called, not inlined.
	{"functions that apply another", `
		function forward(g) { return function () { return g.apply(this, arguments) } }
		const one = forward(a => a + 1), two = forward((a, b) => a * b), three = forward((a, b, c) => a + b + c)
		function f(n) {
			let s = 0
			for (let i = 0; i < n; i++) s += one(i) + two(i, 3) + three(i, 5, 7)
			return s
		}`, jitCallTwice, 100*(1+12) + 4950*(1+3+1), 0, false},
}

// jitThreeConstructors are an object of each of three constructors.
const jitThreeConstructors = `
		function P(x) { this.x = x }
		function Q(x) { this.x = x }
		function R(x) { this.x = x }
		const p = new P(1), q = new Q(2), r = new R(3)
`

// jitCapturePrograms have functions that differ by what they capture: the
// constructor of an instanceof, the receiver of a read and the typed array of
// an element that had not run when the caller was compiled, a number, a class
// extended. In big's own code, one for all of them, an instanceof is compiled
// for the constructors its site has met, not for the one captured by the
// function that ran as it was. With the captures of whichever function the
// template's record named, the first five had 355 to 1,675 exits, one, and
// 2,900, and compiled again.
var jitCapturePrograms = []jitModeProgram{
	{"instanceof", jitThreeConstructors + `
		function is(K) { return function (o) { return o instanceof K } }
		const isP = is(P), isQ = is(Q), isR = is(R)
		function f(n, on) {
			let s = 0
			for (let i = 0; i < n; i++) {
				const o = i % 3 === 0 ? p : i % 3 === 1 ? q : r
				s += (isP(o) ? 1 : 0) + (isQ(o) ? 10 : 0) + (isR(o) ? 100 : 0)
			}
			return s
		}
		for (let i = 0; i < 200; i++) f(300, false)`, `f(300, true)`, 100 * 111, 3, true},
	{"instanceof not yet run", jitThreeConstructors + `
		function is(K) { return function (o, on) { if (on) return o instanceof K; return false } }
		const isP = is(P), isQ = is(Q)
		function f(n, on) {
			let s = 0
			for (let i = 0; i < n; i++) {
				const o = i % 3 === 0 ? p : i % 3 === 1 ? q : r
				s += (isP(o, on) ? 1 : 0) + (isQ(o, on) ? 10 : 0)
			}
			return s
		}
		for (let i = 0; i < 200; i++) f(300, false)`, `f(300, true)`, 100 * 11, 2, true},
	{"instanceof in code of its own", jitThreeConstructors + `
		function big(K) { return function (o, n) { let c = 0; for (let i = 0; i < n; i++) if (o instanceof K) c++; return c } }
		const bigP = big(P), bigQ = big(Q)
		function f(n, on) {
			let s = 0
			for (let i = 0; i < n; i += 10) s += bigP(p, 10) + bigQ(p, 10) * 100 + bigP(q, 10) * 10000 + bigQ(q, 10) * 10
			return s
		}
		for (let i = 0; i < 200; i++) f(300, false)`, `f(300, true)`, 300 * 11, 0, true},
	{"a read not yet run", `
		function get(o) { return function (a, on) { if (on) return o.x + a; return 0 } }
		const getA = get({x: 1}), getB = get({y: 5, x: 2})
		function f(n, on) {
			let s = 0
			for (let i = 0; i < n; i++) s += getA(i, on) + getB(i, on) * 10
			return s
		}
		for (let i = 0; i < 200; i++) f(300, false)`, `f(300, true)`, 300*21 + 44850*11, 2, true},
	{"typed arrays not yet run", `
		function read(t) { return function (i, on) { if (on) return t[i]; return 0 } }
		const readA = read(new Int32Array(300).fill(3)), readB = read(new Float64Array(300).fill(0.5))
		function f(n, on) {
			let s = 0
			for (let i = 0; i < n; i++) s += readA(i, on) + readB(i, on) * 10
			return s
		}
		for (let i = 0; i < 200; i++) f(300, false)`, `f(300, true)`, 300 * 8, 2, true},
	{"getters and setters", `
		function make(k) {
			return class {
				constructor() { this.x = 0 }
				get v() { return this.x + k }
				set v(a) { this.x = a * k }
			}
		}
		const A = make(1), B = make(2), C = make(3), a = new A(), b = new B(), c = new C()
		function f(n) {
			let s = 0
			for (let i = 0; i < n; i++) {
				a.v = i; b.v = i; c.v = i
				s += a.v + b.v + c.v
			}
			return s
		}`, jitCallTwice, 100*(1+2+3) + 4950*(1+2+3), 4, false},
	{"getters of prototypes", `
		function make(k) { const o = Object.create({ get v() { return this.x + k } }); o.x = k; return o }
		const a = make(1), b = make(2), c = make(3)
		function f(n) {
			let s = 0
			for (let i = 0; i < n; i++) s += a.v * i + b.v * i + c.v * i
			return s
		}`, jitCallTwice, 4950 * (2 + 4 + 6), 3, false},
	{"methods", `
		function make(k) { return class { constructor() { this.x = k } m(a) { return this.x + k * a } } }
		const A = make(1), B = make(2), C = make(3), a = new A(), b = new B(), c = new C()
		function f(n) {
			let s = 0
			for (let i = 0; i < n; i++) s += a.m(i) + b.m(i) + c.m(i)
			return s
		}`, jitCallTwice, 100*(1+2+3) + 4950*(1+2+3), 3, false},
	{"constructors", `
		function make(k) { return function (x) { this.x = x + k } }
		const A = make(1), B = make(10), C = make(100)
		function f(n) {
			let s = 0
			for (let i = 0; i < n; i++) s += new A(i).x + new B(i).x * 2 + new C(i).x * 3
			return s
		}`, jitCallTwice, 100*(1+20+300) + 4950*(1+2+3), 3, false},
	// A derived constructor is called, not inlined.
	{"derived classes", `
		class P { constructor(x, k) { this.p = x; this.q = k } }
		class Q { constructor(x, k) { this.q = x; this.p = k } }
		function make(Base, k) { return class extends Base { constructor(x) { super(x, k); this.z = k } } }
		const A = make(P, 1), B = make(Q, 2)
		function f(n) {
			let s = 0
			for (let i = 0; i < n; i++) {
				const a = new A(i), b = new B(i)
				s += a.p + a.q * 2 + a.z * 3 + b.p * 5 + b.q * 7 + b.z * 11
			}
			return s
		}`, jitCallTwice, 100*(2+3+10+22) + 4950*(1+7), 0, false},
}

// jitInlineAnswersForTest is what j's function, built from fb, inlines, the
// callees' closures in the order they were decided, and refuses, each call by
// its place and why; and its listing; or, of a snapshot that a question of the
// build's was not asked of, that miss alone.
func jitInlineAnswersForTest(t *testing.T, j *jitRegJob, fb ssa.Feedback) (inlined []uintptr, refused []ssa.InlineRefusal, listing string) {
	t.Helper()
	listing = jitSnapBuildForTest(t, j, fb)
	if strings.HasPrefix(listing, "a miss: ") {
		return nil, nil, listing
	}
	w := jit.GetWorkspace()
	defer jit.PutWorkspace(w)
	w.SSA.RecordRefusals = true
	defer func() { w.SSA.RecordRefusals = false }()
	f, err := ssa.BuildIn(&w.SSA, j.p, fb)
	if err != nil {
		t.Fatal(err)
	}
	// The build lists what it refused in no order.
	refused = slices.SortedFunc(slices.Values(f.InlineRefusals), func(a, b ssa.InlineRefusal) int {
		return cmp.Or(cmp.Compare(a.Nest, b.Nest), cmp.Compare(a.PC, b.PC), cmp.Compare(a.Callee, b.Callee), cmp.Compare(a.Why, b.Why))
	})
	return slices.Clone(f.Inlined), refused, listing
}

// jitModeRan is what a run's JIT did, in one of its modes.
type jitModeRan struct {
	refused        map[string]uint64
	guards, exits  uint64
	inlined, again uint64
}

// jitModeForTest runs src and then call 40 times, whose answer is want, in
// a runtime that compiles in the background or on the spot. In the
// background each compile is waited for where the test says so (bgDone).
func jitModeForTest(t *testing.T, background bool, src, call string, want float64) (*Runtime, jitModeRan) {
	t.Helper()
	r := newTestRuntime(t, Config{JIT: true})
	jitDefaultsForTest(r)
	r.SetJITBackground(background)
	r.SetJITReport(true)
	jitRunForTest(t, r, src)
	for range 40 {
		jitCallForTest(t, r, call, want)
	}
	st, rs := r.JITStats(), r.RegNativeStats()
	return r, jitModeRan{rs.InlineRefused, rs.Guards, rs.Hosts, st.Inlined, st.Reoptimized}
}

// jitBuildsSameForTest compiles r's global function name of one state both
// ways, from a snapshot and from the live feedback, fails where they inline,
// refuse or build differently, and returns how many callees it inlines.
func jitBuildsSameForTest(t *testing.T, r *Runtime, name string) int {
	t.Helper()
	cl := jitGlobalClosureForTest(r, name)
	j := jitRegJobForTest(t, r, cl)
	defer jit.PutWorkspace(j.w)
	in, no, listing := jitInlineAnswersForTest(t, j, j.snap)
	liveIn, liveNo, live := jitInlineAnswersForTest(t, j, r.jitRegFeedbackFor(cl, j.p))
	if !slices.Equal(in, liveIn) || !slices.Equal(no, liveNo) {
		t.Errorf("from the snapshot %d callees inlined, refused %v; from the feedback %d, refused %v", len(in), no, len(liveIn), liveNo)
	} else if listing != live {
		t.Errorf("built from the snapshot:\n%s\nfrom the feedback:\n%s", listing, live)
	}
	return len(liveIn)
}

// TestJITBackgroundInlinesAsOnTheSpot holds a compile in the background to
// inline and to refuse what one on the spot does, for one state of each of
// jitModePrograms and over a run. A callee's answers are asked once a compile
// and kept by what they depend on (jitSnapCallee), of which a compile on the
// spot, which asks each call's callee anew, knows nothing: kept by the closure,
// which all the functions of a template share, the constructions of
// jitForwarderPrograms' classes had one another's answers, and of the callees
// of the V8 suite's RayTrace the background inlined 85 of 134. And it holds
// both to ask of the function a call calls, not of another its template made,
// what its captured bindings hold: what one captures is no other's.
func TestJITBackgroundInlinesAsOnTheSpot(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	jitTestSwitch(t, func(jc *jitTestConfig) { jc.bgDone = true })
	for _, p := range jitModePrograms {
		t.Run(p.name, func(t *testing.T) {
			t.Parallel()
			ran := map[bool]jitModeRan{}
			for _, background := range []bool{false, true} {
				r, m := jitModeForTest(t, background, p.src, p.call, p.want)
				// Of one state, which either mode's run has left.
				if n := jitBuildsSameForTest(t, r, "f"); n < p.inlined {
					t.Errorf("background %v: %d callees inlined, want %d", background, n, p.inlined)
				}
				if p.stays && (m.exits != 0 || m.guards != 0 || m.again != 0) {
					t.Errorf("background %v: %d exits, %d failed guards, %d compiles again; want none", background, m.exits, m.guards, m.again)
				}
				ran[background] = m
			}
			// And the whole runs, which compile at other times.
			spot, bg := ran[false], ran[true]
			t.Logf("on the spot %+v, in the background %+v", spot, bg)
			if p.inlined != 0 && bg.inlined == 0 {
				t.Error("nothing inlined in the background")
			}
			for _, why := range slices.Sorted(maps.Keys(bg.refused)) {
				if spot.refused[why] == 0 {
					t.Errorf("%q refused %d calls in the background and none on the spot", why, bg.refused[why])
				}
			}
			if bg.exits > spot.exits+20 || bg.guards > spot.guards+5 {
				t.Errorf("%d exits, %d failed guards in the background; %d and %d on the spot", bg.exits, bg.guards, spot.exits, spot.guards)
			}
		})
	}
}

// jitRunForTest runs src in r.
func jitRunForTest(t *testing.T, r *Runtime, src string) {
	t.Helper()
	if _, err := r.Run(compileForTest(t, src)); err != nil {
		t.Fatal(fmt.Errorf("%s: %w", src, err))
	}
}

// jitInlinedCodeForTest is the code of each of the closures inlined: a call
// checked by its callee's code may name any of the closures that have it.
func jitInlinedCodeForTest(inlined []uintptr) []*bytecode.Function {
	fns := make([]*bytecode.Function, len(inlined))
	for i, cl := range inlined {
		fns[i] = (*(**closure)(unsafe.Pointer(&cl))).fn
	}
	return fns
}

// jitModesApartForTest are the micro-benchmarks whose compile from a snapshot
// is known not to be the one from the live feedback, each with how its
// listing begins, where the native handlers have run it.
var jitModesApartForTest = map[string]string{
	// o - 1 asks which types the operand met, and an operator is an
	// ir.Host, of which no snapshot is asked it: built again on the
	// runtime's goroutine, to the same code. The Go handlers keep no
	// operand's types (jitRegOps), and x++ of an object has not met one.
	"operator_step_objects": "a miss: jit: the snapshot has no Operands(",
}

// TestJITMicroSuiteInlinesTheSameInBackground asks of every function the
// micro-benchmarks run what TestJITBackgroundInlinesAsOnTheSpot asks of its
// programs' one: compiled of one state from a snapshot and from the live
// feedback, it inlines the same callees and refuses the same for the same
// reasons; and the snapshot was asked every question the build asks, as a
// miss has the compile made on the runtime's goroutine. It is the small form
// of `jitdiff -modes`, which compares whole runs of the suites
// (docs/tools.md); with QUICKJS_JIT_CORPUS, the functions are Octane's.
//
// jitModesApartForTest names what is known to differ, a list that only
// shrinks, and a function whose build asked for a callee its snapshot's walk
// had not gathered, out of its budget (jitWalkBudget), is counted, not
// compared: Octane has some, the micro-benchmarks none.
//
// No micro-benchmark calls two functions of one template that captured other
// values, or hand on other arguments: that a snapshot answers for the right one
// of them is asked of jitModePrograms.
func TestJITMicroSuiteInlinesTheSameInBackground(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	var r *Runtime
	var cls []*closure
	if dir := os.Getenv("QUICKJS_JIT_CORPUS"); dir != "" {
		r, cls = jitOctaneCorpusForTest(t, dir)
	} else {
		src, _ := microSuiteSrc(t)
		r = newTestRuntime(t, Config{JIT: true})
		// The interpreter alone: the caches learn, and nothing is compiled.
		r.jitState().unavailable = true
		jitRunForTest(t, r, src)
		jitRunForTest(t, r, `for (const f of names) try { globalThis[f](24) } catch (e) {}`)
		cls = jitReachedForTest(t, r)
	}
	r.jitState().unavailable = false
	apart := maps.Clone(jitModesApartForTest)
	built, inlined, refused, budget := 0, 0, 0, 0
	for _, cl := range cls {
		c := r.regOf(cl)
		if c == nil {
			continue
		}
		if _, err := r.jitRegLower(cl, c.rc, jitLowerSSA); err != nil {
			continue
		}
		j := jitRegJobForTest(t, r, cl)
		in, no, listing := jitInlineAnswersForTest(t, j, j.snap)
		liveIn, liveNo, live := jitInlineAnswersForTest(t, j, r.jitRegFeedbackFor(cl, j.p))
		late := 0
		if w := j.snap.s.walk; w != nil {
			late = w.notGathered
		}
		jit.PutWorkspace(j.w)
		switch {
		case apart[cl.fn.Name] != "" && strings.HasPrefix(listing, apart[cl.fn.Name]):
			delete(apart, cl.fn.Name)
		case late != 0:
			budget++
		case listing != live && strings.HasPrefix(listing, "a miss: "):
			t.Errorf("%s: %s, asked by the build and not of the snapshot", cl.fn.Name, listing)
		case !slices.Equal(jitInlinedCodeForTest(in), jitInlinedCodeForTest(liveIn)) || !slices.Equal(no, liveNo):
			t.Errorf("%s: from the snapshot %d callees inlined, refused %v; from the feedback %d, refused %v", cl.fn.Name, len(in), no, len(liveIn), liveNo)
		}
		built, inlined, refused = built+1, inlined+len(liveIn), refused+len(liveNo)
	}
	t.Logf("%d functions, %d callees inlined, %d calls refused; %d walks out of their budget", built, inlined, refused, budget)
	if built < 100 || inlined == 0 || refused == 0 {
		t.Error("too little compiled to show anything")
	}
	if os.Getenv("QUICKJS_JIT_CORPUS") != "" {
		return
	}
	if budget != 0 {
		t.Errorf("%d functions' walks ran out of their budget, want none", budget)
	}
	if !slices.ContainsFunc(cls, func(cl *closure) bool { return cl.jitRegOps != nil }) {
		apart = nil
	}
	for name, how := range apart {
		t.Errorf("%s no longer has %q: take it from jitModesApartForTest", name, how)
	}
}
