//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
	jitcompile "github.com/go-quickjs/go-quickjs/internal/jit/compile"
	"github.com/go-quickjs/go-quickjs/internal/jit/mir"
	"github.com/go-quickjs/go-quickjs/internal/jit/ssa"
)

const nestSetup = `
	// lin_solve's shape: a loop in a loop in a loop, the innermost hot.
	function nest(x, x0, n, w, a, inv) {
		for (var t = 0; t < n; t++) {
			for (var j = 1; j < w - 1; j++) {
				var row = j * w
				for (var i = 1; i < w - 1; i++) {
					x[row + i] = (x0[row + i] + a * (x[row + i - 1] + x[row + i + 1] + x[row + i - w] + x[row + i + w])) * inv
				}
			}
		}
	}
	function run(n, w, a, c) {
		var x = new Float64Array(w * w), x0 = new Float64Array(w * w)
		for (var k = 0; k < w * w; k++) x0[k] = k % 7
		nest(x, x0, n, w, a, 1 / c)
		var s = 0
		for (var k = 0; k < w * w; k++) s += x[k]
		return s
	}
`

// A frame code for an inner loop runs comes to the header of a loop around
// it at the end of its outer loop's turn: it leaves there, as after a poll,
// and goes on in code compiled for that loop, so that each code's own loop
// is its outermost, entered at its header alone. Each level of the nest the
// frame comes to gets code of its own, and every answer is the
// interpreter's.
func TestJITOSRNestLeavesAtTheOuterHeader(t *testing.T) {
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	jitOSRAtCompileForTest(t)
	r := jitAgreesForTestWith(t, jitStressConfig{}, nestSetup, `run(3, 400, 0.25, 2)`)
	e := regEntryNamedForTest(r, "nest")
	if e == nil {
		t.Fatal("nest has no code")
	}
	var at []int
	for _, o := range e.loopCodes() {
		if o.code != nil {
			at = append(at, o.osrAt)
		}
	}
	slices.Sort(at)
	// The inner loop's, the middle's and the outer's.
	if len(at) < 3 {
		t.Fatalf("codes for %d loops (at %v), want the nest's three", len(at), at)
	}
}

// The same nest under QJS_JIT_STRESS's mixes: each level left and gone on
// in at any turn, every answer the interpreter's.
func TestJITOSRNestUnderStress(t *testing.T) {
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	for _, c := range []jitStressConfig{{threshold: true, budget: 3, deopt: 7}, {budget: 1}, {threshold: true, budget: 2, deopt: 2}} {
		t.Run(fmt.Sprintf("%+v", c), func(t *testing.T) {
			jitAgreesForTestWith(t, c, nestSetup, `run(2, 30, 0.25, 2)`, `run(3, 20, 0.5, 3)`, `run(1, 3, 1, 1)`)
		})
	}
}

const peelSetup = `
	function sum(a, k) {
		var s = 0
		for (var i = 0; i < a.length; i++) s += a[i] * k
		return s
	}
	function scale(x, x0, a, n) {
		for (var i = 0; i < n; i++) x[i] = x0[i] * a
		return x[n - 1]
	}
	function find(a, v) {
		for (var i = 0; i < a.length; i++) if (a[i] === v) return i
		return -1
	}
	function nested(a, n) {
		var s = 0
		for (var j = 0; j < n; j++) for (var i = 0; i < a.length; i++) s += a[i] + j
		return s
	}
	function keys(o, m) {
		var s = ''
		for (var k in o) s += k + o[k] * m
		return s
	}
	function values(a, m) {
		var s = 0
		for (var v of a) s += v * m
		return s
	}
	function P(v) { this.v = v }
	P.prototype.get = function () { return this.v }
	function inlined(ps) {
		var s = 0
		for (var i = 0; i < ps.length; i++) s += ps[i].get()
		return s
	}
	function inner(a) { var s = 0; for (var i = 0; i < a.length; i++) s += a[i]; return s }
	function outer(as) {
		var s = 0
		for (var j = 0; j < as.length; j++) s += inner(as[j])
		return s
	}
	function thrower(a) {
		var s = 0
		for (var i = 0; i < a.length; i++) {
			try { s += a[i].v } catch (e) { s += 1000 }
		}
		return s
	}
	function throwsOut(a) {
		for (var i = 0; i < a.length; i++) a[i].v
		return a.length
	}
	function* gen(n) { for (var i = 0; i < n; i++) { var s = 0; for (var j = 0; j < 3; j++) s += j; yield s + i } }
	function genSum(n, m) { var s = 0; for (var v of gen(n)) s += v * m; return s }
	var nums = [], strs = [], ps = [], as = [], objs = []
	for (var i = 0; i < 200; i++) { nums.push(i); ps.push(new P(i)); objs.push({v: i}) }
	for (var i = 0; i < 10; i++) as.push(nums.slice(0, i * 7))
	var x = new Array(200).fill(0)
	function at(k, v) { var b = nums.slice(); b[k] = v; return b }
`

// A peeled loop does what the interpreter does: of no turn, one or many,
// left in its peeled iteration and in a later turn by a guard (a string
// where numbers were), by a return and by a throw, for-in's and for-of's
// steps, a callee inlined in it and a loop of an inlined callee, and a
// generator's loop, which suspends and is not peeled. Each loop peeled
// guards a value defined outside it -- a parameter it unboxes, an array it
// reads -- which its peeled iteration takes out of it (ssa's decidePeel).
// A loop with a try in it is not: Go goes on at its handler inside the
// loop with every slot loaded again, so that no value the loop reads is
// the same on every way into it, and its copy would take nothing out; nor
// is gen's inner loop, of its own counter alone. Each answer is the
// interpreter's, peeled or not.
func TestJITPeeledLoops(t *testing.T) {
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	rounds := []string{}
	for range 30 {
		rounds = append(rounds, `sum(nums, 2)`, `scale(x, nums, 3, 150)`, `find(nums, 77)`, `nested(nums, 3)`,
			`keys({a: 1, b: 2, c: 3}, 2)`, `values(nums, 2)`, `inlined(ps)`, `outer(as)`, `thrower(objs)`, `genSum(20, 2)`)
	}
	rounds = append(rounds,
		// No turn, one, and the first turn's guards failing.
		`sum([], 2)`, `sum([5], 2)`, `scale(x, nums, 3, 0)`, `scale(x, nums, 3, 1)`,
		`sum(at(0, 'z'), 2)`, `sum(at(1, 'z'), 2)`, `sum(at(150, 'z'), 2)`, `sum(nums, 'k')`,
		`scale(x, at(0, null), 3, 10)`, `scale(x, nums, undefined, 5)`,
		`find(nums, -1)`, `find([], 1)`, `find(at(0, 'q'), 'q')`,
		`nested([], 3)`, `nested(nums, 0)`, `nested(at(0, 'n'), 2)`,
		`inlined([])`, `inlined([new P(1)])`, `inlined([{get() { return 'o' }}, new P(2)])`,
		`outer([[], [1], [1, 'x']])`,
		`thrower([null])`, `thrower([objs[0], null, objs[1]])`,
		`(function () { try { return throwsOut([null]) } catch (e) { return e.constructor.name } })()`,
		`(function () { try { return throwsOut([{}, {}, null]) } catch (e) { return e.constructor.name } })()`,
		`genSum(0, 2)`, `genSum(1, 2)`, `values(nums, 'k')`, `keys({a: 1}, 'k')`, `genSum(3, 'k')`,
		`sum(nums, 2)`, `inlined(ps)`, `outer(as)`)
	for _, c := range []jitStressConfig{{}, {threshold: true, budget: 3, deopt: 7}, {budget: 1}, {threshold: true, budget: 2, deopt: 2}} {
		t.Run(fmt.Sprintf("%+v", c), func(t *testing.T) {
			peeled := map[string]int{}
			jitTestSwitch(t, func(jc *jitTestConfig) {
				jc.ssaOptimized = func(fn *bytecode.Function, f *ssa.Func) { peeled[fn.Name] = max(peeled[fn.Name], f.Peel.Loops) }
			})
			r := jitAgreesForTestWith(t, c, peelSetup, rounds...)
			if c != (jitStressConfig{}) {
				return
			}
			// Each function's loop peeled, and run natively; genSum's,
			// whose loop steps the generator.
			for _, name := range []string{"sum", "scale", "find", "nested", "keys", "values", "inlined", "inner", "outer", "genSum"} {
				if e := regEntryNamedForTest(r, name); peeled[name] == 0 || e == nil || e.code == nil {
					t.Errorf("%s: %d loops peeled, code %v", name, peeled[name], e != nil && e.code != nil)
				}
			}
			// thrower's, with its try, run natively and not peeled.
			if e := regEntryNamedForTest(r, "thrower"); peeled["thrower"] != 0 || e == nil || e.code == nil {
				t.Errorf("thrower: %d loops peeled, code %v; want none peeled", peeled["thrower"], e != nil && e.code != nil)
			}
			// inner's, inlined in outer's loop, which holds it and is not
			// peeled.
			if peeled["outer"] != 1 {
				t.Errorf("outer: %d loops peeled, want 1", peeled["outer"])
			}
			if r.jit.ssaEntries == 0 {
				t.Error("no native code entered")
			}
		})
	}
	t.Run("marking", func(t *testing.T) {
		jitMarkingForTest(t)
		jitAgreesForTestWith(t, jitStressConfig{}, peelSetup, rounds...)
	})
}

// A frame that comes to a peeled loop in the interpreter goes on in code
// for that loop, entered at its header, which goes to the peeled
// iteration: at its second turn and at its hundredth, every answer the
// interpreter's.
func TestJITOSRIntoAPeeledLoop(t *testing.T) {
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	jitOSRAtCompileForTest(t)
	setup := `
		function long(a, k, n) {
			var s = 0
			for (var i = 0; i < n; i++) s += a[i % a.length] * k
			return s
		}
		var nums = []
		for (var i = 0; i < 100; i++) nums.push(i)
	`
	r := jitAgreesForTestWith(t, jitStressConfig{}, setup, `long(nums, 2, 300000)`, `long(nums, 3, 2)`, `long(nums, 3, 100)`,
		`long(nums, 'k', 5)`, `long(nums, 2, 300000)`)
	e := regEntryNamedForTest(r, "long")
	if e == nil || !slices.ContainsFunc(e.loopCodes(), func(o *jitRegEntry) bool { return o.code != nil }) {
		t.Fatalf("long: no code compiled for its loop: %+v", e)
	}
}

// A call's result the peeled iteration keeps -- the first character, which
// the string it begins is -- is live through the loop, where the turn's
// call at the same instruction makes another: each keeps its result in a
// cell of its own. Kept in the cell planning took by the instruction, the
// loop's call overwrote the first character with each it read, and a
// lexer's strings began with their second character ("ss." for "ts.").
// str's loop reads s.b, whose check that s is an object its peeled
// iteration takes out of the loop, so that it is peeled.
func TestJITPeeledCallsKeepApart(t *testing.T) {
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	const setup = `
		// A loop of its own keeps getc from being inlined: str calls it.
		function getc(s) {
			var c = null
			for (var k = 0; k < 1; k++) if (s.pos < s.b.length) c = String.fromCharCode(s.b[s.pos++])
			return c
		}
		function str(s) {
			var out = '', ch
			do {
				ch = getc(s)
				if (ch === ')' || ch === null || s.b === null) break
				out += ch
			} while (true)
			return out
		}
		function lex(text) {
			var b = []
			for (var i = 0; i < text.length; i++) b.push(text.charCodeAt(i))
			var s = {b: b, pos: 0}, r = []
			while (s.pos < b.length) r.push(str(s))
			return r.join(',')
		}
	`
	rounds := []string{}
	for range 300 {
		rounds = append(rounds, `lex('ts.)Con)v)en)tional)')`)
	}
	rounds = append(rounds, `lex(')a)ab)')`, `lex('ts.)Con)v)en)tional)')`)
	peeled := 0
	jitTestSwitch(t, func(jc *jitTestConfig) {
		jc.ssaOptimized = func(fn *bytecode.Function, f *ssa.Func) {
			if fn.Name == "str" {
				peeled = max(peeled, f.Peel.Loops)
			}
		}
	})
	r := jitAgreesForTestWith(t, jitStressConfig{}, setup, rounds...)
	if e := regEntryNamedForTest(r, "str"); peeled == 0 || e == nil || e.code == nil {
		t.Errorf("str: %d loops peeled, code %v", peeled, e != nil && e.code != nil)
	}
}

// A loop of maths.min(i, 500), maths a global assigned Math after another
// value, reads maths and its min at every turn, a load
// of the global binding's cell and of the property's, and guards each is
// the object and the function it was: no operand defined outside the
// loop, but loads of cells of such, which load elimination finds again in
// the peeled iteration where the loop writes nothing (ssa's loadsAgain).
// mins' inner loop is peeled, and its guards leave it; minsStored's,
// which writes a global binding at every turn, is not, its copy dropped.
// So is fills' loop, which stores to a global typed array it read before
// the loop too: its check of the array is the one before the loop, peeled
// or not (ssa's loadGuardedBefore), as Mandreel's heap's were, whose loops
// had been peeled for nothing. fillsFresh's, which reads it in the loop
// alone, is peeled.
// Math itself is a constant global, whose load checks nothing: minsConst's
// loop is peeled for its min. points' is not, once its site has learned the
// constructor: that Point is a function, and which, is known of a constant
// without a copy.
// Unpeeled, mins' loop made its five loads and checks at every turn, half
// as fast as peeled. Each answer is the interpreter's, Math.min replaced
// between runs too.
func TestJITPeelsALoopOfAGlobalsLoad(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	const setup = `
		var global_res = 0, maths = 0
		maths = Math
		function mins(n) {
			var r = 0
			for (var j = 0; j < n; j++) {
				for (var i = 0; i < 1000; i++) r = maths.min(i, 500)
				global_res = r
			}
			return r
		}
		function minsStored(n) {
			var r = 0
			for (var j = 0; j < n; j++) {
				for (var i = 0; i < 1000; i++) { r = maths.min(i, 500); global_res = r }
			}
			return r + global_res
		}
		function minsConst(n) {
			var r = 0
			for (var i = 0; i < n; i++) r = Math.min(i, 500)
			return r
		}
		function Point(x) { this.x = x }
		function points(n) {
			var s = 0
			for (var i = 0; i < n; i++) s += new Point(i).x
			return s
		}
		var heap = 0
		heap = new Int32Array(64)
		function fills(n) {
			var s = heap[0]
			for (var i = 1; i < n; i++) heap[i] = s + i
			return heap[n - 1]
		}
		function fillsFresh(n) {
			for (var i = 1; i < n; i++) heap[i] = i * 3
			return heap[n - 1]
		}
	`
	var mu sync.Mutex
	type peel struct {
		loops, unguarded int
		last             int // the loops of the last compile
		guards           []ssa.Op
	}
	got := map[string]*peel{}
	jitTestSwitch(t, func(jc *jitTestConfig) {
		jc.ssaOptimized = func(fn *bytecode.Function, f *ssa.Func) {
			mu.Lock()
			defer mu.Unlock()
			if f.FrameAt != 0 && fn.Name == "fills" {
				// Code entered at the loop's header reads the array in the
				// loop alone, and is peeled.
				return
			}
			p := got[fn.Name]
			if p == nil {
				p = &peel{}
				got[fn.Name] = p
			}
			p.loops, p.unguarded = max(p.loops, f.Peel.Loops), max(p.unguarded, f.Peel.Unguarded)
			p.last = f.Peel.Loops
			for _, c := range f.PeelGuards() {
				p.guards = append(p.guards, c.Guard.Op)
			}
		}
	})
	var rounds []string
	for range 20 {
		rounds = append(rounds, `mins(20)`, `minsStored(20)`, `fills(64)`, `fillsFresh(64)`, `minsConst(1000)`, `points(1000)`)
	}
	rounds = append(rounds, `(Math.min = Math.max, mins(3) + minsStored(3) + minsConst(300))`, `mins(3) + minsStored(3) + minsConst(300)`,
		`(heap = new Float64Array(8), fills(8) + fillsFresh(8))`, `fills(8) + fillsFresh(8)`)
	r := jitAgreesForTestWith(t, jitStressConfig{}, setup, rounds...)
	mu.Lock()
	defer mu.Unlock()
	m, s := got["mins"], got["minsStored"]
	if e := regEntryNamedForTest(r, "mins"); m == nil || e == nil || e.code == nil {
		t.Fatalf("mins: not compiled")
	}
	if m.loops == 0 || slices.Contains(m.guards, ssa.OpObjectOf) || slices.Contains(m.guards, ssa.OpSameObject) {
		t.Errorf("mins: %d loops peeled, guards of invariants left in a loop %v; want its inner loop peeled, none left", m.loops, m.guards)
	}
	if s == nil || s.loops != 0 || s.unguarded == 0 {
		t.Errorf("minsStored: %+v; want no loop peeled, its inner loop's copy dropped", s)
	}
	if f := got["fills"]; f == nil || f.loops != 0 || f.unguarded == 0 {
		t.Errorf("fills: %+v; want its function's code's loop's copy dropped", f)
	}
	if f := got["fillsFresh"]; f == nil || f.loops == 0 {
		t.Errorf("fillsFresh: %+v; want its loop peeled", f)
	}
	if f := got["minsConst"]; f == nil || f.loops == 0 || slices.Contains(f.guards, ssa.OpObjectOf) || slices.Contains(f.guards, ssa.OpSameObject) {
		t.Errorf("minsConst: %+v; want its loop peeled, no guard of an object left", f)
	}
	if f := got["points"]; f == nil || f.last != 0 {
		t.Errorf("points: %+v; want no loop peeled in its last code", f)
	}
}

// A loop of DeltaBlue's Plan.execute reads this.at, a method of this's
// prototype, and this.v.at, one of the collection's, at every turn, and
// checks each is the function it was, while it writes each element's
// value, a property of another shape: the write kills that shape's cell
// alone (ssa's cellKills, load elimination's own account), and the
// methods' loads are the copy's again, their checks with them. run's loop
// is peeled, and none of those checks is left in it; runGlobal's, which
// writes a global binding at every turn, a property of the global
// object's that kills every property's cell, is not, its copy dropped:
// this's check is the one before the loop, whose test reads this.size.
// Unpeeled, run's loop loaded and checked both methods at
// every turn, DeltaBlue 6.8% slower. Each answer is the interpreter's,
// the method replaced between runs too.
func TestJITPeelsALoopOfAMethodsLoad(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	const setup = `
		function Coll() { this.elms = [] }
		Coll.prototype.at = function (i) { return this.elms[i] }
		Coll.prototype.size = function () { return this.elms.length }
		function Box(v) { this.value = v }
		function Plan(n) { this.v = new Coll(); for (var i = 0; i < n; i++) this.v.elms.push(new Box(i)) }
		Plan.prototype.at = function (i) { return this.v.at(i) }
		Plan.prototype.size = function () { return this.v.size() }
		Plan.prototype.run = function run() {
			for (var i = 0; i < this.size(); i++) { var b = this.at(i); b.value = b.value + 1 }
			return this.at(0).value
		}
		var last = null
		Plan.prototype.runGlobal = function runGlobal() {
			for (var i = 0; i < this.size(); i++) { var b = this.at(i); b.value = b.value + 1; last = b }
			return this.at(0).value
		}
		// Keep both methods mutable. This tests that peeling removes
		// the guards even without protected copies of the methods.
		Coll.prototype.version = Plan.prototype.version = 1
		var plan = new Plan(50)
	`
	var mu sync.Mutex
	type peel struct {
		loops, unguarded int
		guards           []ssa.Op
	}
	got := map[string]*peel{}
	jitTestSwitch(t, func(jc *jitTestConfig) {
		jc.ssaOptimized = func(fn *bytecode.Function, f *ssa.Func) {
			mu.Lock()
			defer mu.Unlock()
			if f.FrameAt != 0 {
				return
			}
			p := got[fn.Name]
			if p == nil {
				p = &peel{}
				got[fn.Name] = p
			}
			p.loops, p.unguarded = max(p.loops, f.Peel.Loops), max(p.unguarded, f.Peel.Unguarded)
			for _, c := range f.PeelGuards() {
				p.guards = append(p.guards, c.Guard.Op)
			}
		}
	})
	var rounds []string
	for range 30 {
		rounds = append(rounds, `plan.run()`, `plan.runGlobal()`)
	}
	rounds = append(rounds, `(Coll.prototype.at = function (i) { return this.elms[i + 1] || this.elms[0] }, plan.run() + plan.runGlobal())`,
		`plan.run() + plan.runGlobal()`)
	jitAgreesForTestWith(t, jitStressConfig{}, setup, rounds...)
	mu.Lock()
	defer mu.Unlock()
	if p := got["run"]; p == nil || p.loops == 0 || slices.Contains(p.guards, ssa.OpSameObject) {
		t.Errorf("run: %+v; want its loop peeled, no check of a method left in it", p)
	}
	if p := got["runGlobal"]; p == nil || p.loops != 0 || p.unguarded == 0 {
		t.Errorf("runGlobal: %+v; want no loop peeled, its copy dropped", p)
	}
}

// A loop reading properties a read before it has checked, a join between
// them, is not peeled for the checks: the read before comes before the loop
// on every way, and load elimination and Optimize take the loop's out
// without a copy. Where one of the ways calls what may run any code, the
// object's shape is checked and its property loaded anew at every turn
// unless the loop is peeled, and it is. Each answer is the interpreter's.
func TestJITPeelsByWhatIsCheckedPastAJoin(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	const setup = `
		var last = 0, o = {a: {x: 1.5}, b: 2}
		function past(o, n, k) {
			var s = o.a.x
			if (k) s += k
			for (var i = 0; i < n; i++) s += o.a.x
			return s
		}
		function killed(o, n, k) {
			var s = o.a.x
			if (k) last = Object.keys(o).length
			for (var i = 0; i < n; i++) s += o.a.x
			return s
		}
	`
	var mu sync.Mutex
	got := map[string]*ssa.PeelCounts{}
	jitTestSwitch(t, func(jc *jitTestConfig) {
		jc.ssaOptimized = func(fn *bytecode.Function, f *ssa.Func) {
			mu.Lock()
			defer mu.Unlock()
			if f.FrameAt != 0 {
				return
			}
			if got[fn.Name] == nil {
				got[fn.Name] = new(ssa.PeelCounts)
			}
			c := got[fn.Name]
			c.Loops, c.Unguarded = max(c.Loops, f.Peel.Loops), max(c.Unguarded, f.Peel.Unguarded)
		}
	})
	var rounds []string
	for range 30 {
		rounds = append(rounds, `past(o, 50, 0) + past(o, 50, 3)`, `killed(o, 50, 4) + killed(o, 50, 0) + last`)
	}
	rounds = append(rounds, `(o.a = {x: 2}, past(o, 50, 3) + killed(o, 50, 5) + last)`)
	jitAgreesForTestWith(t, jitStressConfig{}, setup, rounds...)
	mu.Lock()
	defer mu.Unlock()
	if c := got["past"]; c == nil || c.Loops != 0 || c.Unguarded == 0 {
		t.Errorf("past: %+v; want no loop peeled, its copy dropped", c)
	}
	if c := got["killed"]; c == nil || c.Loops == 0 {
		t.Errorf("killed: %+v; want its loop peeled", c)
	}
}

// An inner loop's unboxing of a value its outer loop carries is a guard of
// an invariant the copy takes out only where the outer loop writes it:
// one the outer loop leaves alone is, once the outer header is sealed, the
// constant it was before the loop, whose unboxing Optimize folds, and the
// builder decides so of the outer phi from the outer loop's register code
// (ssa's beforeLoops), not peeling the inner loop. The nests of Octane's
// zlib and Mandreel, compiled from C, had been peeled for nothing.
func TestJITPeelsAnOuterPhiOnlyWhereWritten(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	const setup = `
		function unwritten(n) {
			var step = 3, s = 0
			for (var i = 0; i < n; i++) {
				for (var j = 0; j < 10; j++) s = (s + step) | 0
			}
			return s
		}
		function written(n, a) {
			var step = 3, s = 0
			for (var i = 0; i < n; i++) {
				for (var j = 0; j < 10; j++) s = (s + step) | 0
				step = a[i & 3]
			}
			return s
		}
		var arr = [1, 2.5, 4, 8]
	`
	var mu sync.Mutex
	type peel struct{ loops, unguarded int }
	got := map[string]*peel{}
	jitTestSwitch(t, func(jc *jitTestConfig) {
		jc.ssaOptimized = func(fn *bytecode.Function, f *ssa.Func) {
			mu.Lock()
			defer mu.Unlock()
			if f.FrameAt != 0 {
				return
			}
			p := got[fn.Name]
			if p == nil {
				p = &peel{}
				got[fn.Name] = p
			}
			p.loops, p.unguarded = max(p.loops, f.Peel.Loops), max(p.unguarded, f.Peel.Unguarded)
		}
	})
	var rounds []string
	for range 30 {
		rounds = append(rounds, `unwritten(20)`, `written(20, arr)`)
	}
	jitAgreesForTestWith(t, jitStressConfig{}, setup, rounds...)
	mu.Lock()
	defer mu.Unlock()
	if p := got["unwritten"]; p == nil || p.loops != 0 || p.unguarded == 0 {
		t.Errorf("unwritten: %+v; want its inner loop not peeled, its copy dropped", p)
	}
	if p := got["written"]; p == nil || p.loops == 0 {
		t.Errorf("written: %+v; want its inner loop peeled", p)
	}
}

// peelPolySetup's loops, each innermost and peeled, hold calls of several
// functions inlined at once: two, every one inlined (two); three, far not
// inlined -- a loop of its own -- and made natively past the checks of
// those that are (three, chars, whose peeled turn calls far first); and
// the same, each inlined function calling far from its frame (framed), and
// one function inlined calling it so (mids). Each result the loop's first
// turn makes is a string the later turns append to (chars, mids). Each
// loop guards a value defined outside it, which its peeled iteration takes
// out of it (ssa's decidePeel): fs's kind, read at every turn, and mids'
// o, whose a it reads.
const peelPolySetup = `
	function inc(o, x) { return o.a + x }
	function dbl(o, x) { return o.a * x }
	function far(o, x) {
		let s = 0
		for (let j = 0; j < 3; j++) { s = (s + o.a * j + x) | 0; if (s > 99999) s = 0 }
		return String.fromCharCode(97 + s % 26)
	}
	function incF(o, x) { return far(o, x) + 'i' }
	function dblF(o, x) { return far(o, x * 2) + 'd' }
	function mid(o, x) { return far(o, x + 1) }
	var two = [inc, dbl], three = [inc, dbl, far], first = [far, inc, dbl], fr = [incF, dblF]
	function polyTwo(fs, o, n) { let s = 0; for (let i = 0; i < n; i++) s = (s + fs[i % fs.length](o, i)) | 0; return s }
	function polyThree(fs, o, n) { let s = ''; for (let i = 0; i < n; i++) s = s + fs[i % fs.length](o, i); return s.length + s }
	function chars(fs, o, n) { let s = ''; for (let i = 0; i < n; i++) s += fs[i % fs.length](o, i); return s }
	function framed(fs, o, n) { let s = ''; for (let i = 0; i < n; i++) s += fs[i % fs.length](o, i); return s }
	function mids(o, n) { let s = ''; for (let i = 0; i < n; i++) s += mid(o, i + o.a); return s }
	var o = {a: 3}
`

// A loop holding a call of several functions inlined at once is peeled
// with each of them inlined again in its peeled iteration (cloneFrame):
// the copy's checks of the call's function lead to its own copies of the
// callees, each check to the callee it compares the function with, and a
// call of one not inlined, made natively past them, keeps its result in a
// cell of its own, as does a call an inlined callee makes from its frame.
// The copy of a call of several had been the first callee's alone, with
// the list of them all the loop's: planned for the copy, the loop's frames
// were planned over again at the copy's blocks, and the build failed. Every
// answer is the interpreter's, with the collector idle and marking.
func TestJITPeeledPolymorphicCalls(t *testing.T) {
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	// Run by the native handlers. Run by the Go table's loop, the loops'
	// feedback has Go go on after an instruction of their turn, at an
	// entry inside the loop that loads every slot, so that no value the
	// loop reads is the same on every way into it: none is peeled.
	nativeForTest(t, true)
	rounds := []string{}
	for range 40 {
		rounds = append(rounds, `polyTwo(two, o, 50)`, `polyThree(three, o, 50)`, `chars(first, o, 40)`,
			`framed(fr, o, 40)`, `mids(o, 40)`)
	}
	rounds = append(rounds, `polyTwo(two, o, 0)`, `polyTwo(two, o, 1)`, `polyTwo(two, {a: 'x'}, 5)`,
		`polyTwo([dbl, inc], o, 7)`, `polyTwo(three, o, 9)`, `polyThree(three, o, 1)`, `polyThree(first, o, 13)`,
		`chars(first, o, 1)`, `chars(first, {a: 7}, 40)`, `chars([far], o, 5)`, `chars(two, o, 5)`,
		`framed(fr, o, 1)`, `framed([dblF, incF, mid], o, 30)`, `mids(o, 1)`, `mids({a: 1.5}, 9)`,
		`polyTwo(two, o, 50)`, `chars(first, o, 40)`, `framed(fr, o, 40)`, `mids(o, 40)`)
	type shape struct {
		peeled         int
		checks         map[uintptr]int
		wrong          []string
		calls, cells   int
		frameCalls     int
		frameCells     int
		inlineCallsEnd int
	}
	for _, marking := range []bool{false, true} {
		t.Run(fmt.Sprintf("marking=%v", marking), func(t *testing.T) {
			if marking {
				jitMarkingForTest(t)
			}
			shapes := map[string]*shape{}
			jitTestSwitch(t, func(jc *jitTestConfig) {
				jc.ssaOptimized = func(fn *bytecode.Function, f *ssa.Func) {
					s := &shape{peeled: f.Peel.Loops, checks: map[uintptr]int{}, inlineCallsEnd: f.InlineCallsEnd}
					shapes[fn.Name] = s
					cells, frameCells := map[int]bool{}, map[int]bool{}
					for _, blk := range f.Blocks {
						if c := blk.Control; blk.Kind == ssa.BlockIf && c != nil && c.Op == ssa.OpObjectIs {
							callee := uintptr(c.Const.Bits)
							s.checks[callee]++
							// The check's true branch is its callee's
							// frame: the first state inside one is its.
							if got := firstInlineCallee(blk.Succs[0]); got != callee {
								s.wrong = append(s.wrong, fmt.Sprintf("b%d checks %#x, goes to %#x", blk.ID, callee, got))
							}
						}
						for _, v := range blk.Values {
							if v.Op != ssa.OpCall || v.State == nil {
								continue
							}
							if v.State.Inline == nil {
								s.calls++
								cells[v.Index] = true
							} else {
								s.frameCalls++
								frameCells[v.Index] = true
							}
						}
					}
					s.cells, s.frameCells = len(cells), len(frameCells)
				}
			})
			jitAgreesForTestWith(t, jitStressConfig{}, peelPolySetup, rounds...)
			for _, name := range []string{"polyTwo", "polyThree", "chars", "framed", "mids"} {
				s := shapes[name]
				if s == nil || s.peeled == 0 {
					countErrorf(t, "%s: not built with a loop peeled: %+v", name, s)
					continue
				}
				// Each check of a callee leads to its frame, and is made
				// twice: in the peeled iteration and in the loop.
				if len(s.wrong) != 0 {
					t.Errorf("%s: %v", name, s.wrong)
				}
				if name != "mids" && len(s.checks) == 0 {
					t.Errorf("%s: no check of a callee", name)
				}
				for callee, n := range s.checks {
					if n != 2 {
						t.Errorf("%s: %d checks of %#x, want 2: the peeled iteration's and the loop's", name, n, callee)
					}
				}
				// Every call made natively, past the checks or from an
				// inlined frame, keeps its result in a cell of its own.
				if s.cells != s.calls || s.frameCells != s.frameCalls {
					t.Errorf("%s: %d calls in %d cells, %d from inlined frames in %d; want each in its own", name, s.calls, s.cells, s.frameCalls, s.frameCells)
				}
			}
			// far, made natively past the checks, in the peeled iteration
			// and in the loop.
			for _, name := range []string{"polyThree", "chars"} {
				if s := shapes[name]; s != nil && s.calls < 2 {
					t.Errorf("%s: %d calls made natively; want far's, twice", name, s.calls)
				}
			}
			// far, called from each inlined frame, in each copy, the
			// frames' slots past which its window is.
			for name, want := range map[string]int{"framed": 4, "mids": 2} {
				if s := shapes[name]; s != nil && (s.frameCalls < want || s.inlineCallsEnd == 0) {
					t.Errorf("%s: %d calls from inlined frames, frames' end %d; want %d at least, past the frames", name, s.frameCalls, s.inlineCallsEnd, want)
				}
			}
		})
	}
}

// firstInlineCallee is the callee of the first state inside an inlined
// frame met from blk on, along each block's first successor; 0 for none.
func firstInlineCallee(blk *ssa.Block) uintptr {
	for seen := 0; blk != nil && seen < 64; seen++ {
		for _, v := range blk.Values {
			if v.State != nil && v.State.Inline != nil {
				in := v.State.Inline
				for in.Parent != nil {
					in = in.Parent
				}
				return in.Callee
			}
		}
		if len(blk.Succs) == 0 {
			return 0
		}
		blk = blk.Succs[0]
	}
	return 0
}

// Loops nested through inlined callees -- a loop calling a small leaf
// loop, and a loop calling a callee whose loop calls the closure it is
// given, itself a leaf loop -- peel the leaf loop alone, once, whatever
// the depth of the frames around it: the loops holding it are not peeled,
// so no callee is planned again for a copy and its loop peeled in both.
// Every inlined loop is built: the compile's values and its code are at
// most twice those of the build that peels nothing (ssa.PeelNone). Each answer is the interpreter's.
func TestJITPeelsInlinedLeafLoopsOnce(t *testing.T) {
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	const setup = `
		function leaf(a, k) { var s = 0; for (var i = 0; i < 4; i++) s = s + a[i] * k; return s }
		function two(a, n) { var s = 0; for (var i = 0; i < n; i++) s = s + leaf(a, i); return s }
		function each(a, f) { var s = 0; for (var j = 0; j < 3; j++) s = s + f(a, j); return s }
		function three(a, n) {
			var s = 0
			for (var i = 0; i < n; i++) s = s + each(a, function (x, k) { var q = 0; for (var i = 0; i < 4; i++) q = q + x[i] * k; return q })
			return s
		}
		var arr = [1, 2, 3, 4, 5, 6, 7, 8]
	`
	rounds := []string{}
	for range 30 {
		rounds = append(rounds, `two(arr, 20)`, `three(arr, 20)`)
	}
	rounds = append(rounds, `two(arr, 0)`, `three(arr, 1)`, `two([1, 'b', 3, 4], 3)`, `three([1, 2, 'c', 4], 3)`)
	r := jitAgreesForTestWith(t, jitStressConfig{}, setup, rounds...)
	for _, c := range []struct {
		name  string
		inner int
	}{{"two", 1}, {"three", 2}} {
		fn, _ := r.GetProp(Obj(r.Global()), r.Intern(c.name))
		cl := r.objFn(fn.Object()).closure
		e := r.jit.regCache[r.jitRegKeyOf(cl)]
		if e == nil || e.p == nil || e.code == nil {
			t.Fatalf("%s: not compiled", c.name)
		}
		var values, code [2]int
		var peel ssa.PeelCounts
		for k, mode := range []ssa.PeelMode{ssa.PeelPlanned, ssa.PeelNone} {
			f, err := ssa.BuildIn(&ssa.Workspace{Peel: mode}, e.p, r.jitRegFeedbackFor(cl, e.p))
			if err != nil {
				t.Fatal(err)
			}
			jitRegShape(f, e.p, cl, cl.reg)
			if mode == ssa.PeelPlanned {
				peel = f.Peel
			}
			values[k] = f.NumValues()
			ssa.Optimize(f)
			mc, err := mir.CompileWith(new(mir.Workspace), f, jitEncoding, mir.Settings())
			if err != nil {
				t.Fatal(err)
			}
			code[k] = len(mc.Bytes)
		}
		t.Logf("%s: %+v; values %d, %d peeling nothing; code %d bytes, %d", c.name, peel, values[0], values[1], code[0], code[1])
		if peel.Loops != 1 || peel.Inner != c.inner {
			t.Errorf("%s: %d loops peeled, %d holding a loop, want 1 and %d", c.name, peel.Loops, peel.Inner, c.inner)
		}
		if values[0] > 2*values[1] || code[0] > 2*code[1] {
			t.Errorf("%s: %d values and %d bytes of code, peeling nothing %d and %d", c.name, values[0], code[0], values[1], code[1])
		}
	}
}

// peelArmsSetup's loops call one of two functions inlined at once: plain
// and leaf, a leaf loop small enough to inline, checked in either order
// (leafLast, leafFirst); and armA and armB, each some 350 bytes, whose
// loop's own instructions are some 250 (sized).
var peelArmsSetup = `
	function plain(a, k) { return a[0] * k }
	function leaf(a, k) { var s = 0; for (var i = 0; i < 4; i++) s = s + a[i] * k; return s }
	function armA(a, k) { var x = k | 0; ` + strings.Repeat(`x = (x * 31 + a[1]) | 0; `, 16) + `return x }
	function armB(a, k) { var x = (k * 3) | 0; ` + strings.Repeat(`x = (x * 17 + a[2]) | 0; `, 16) + `return x }
	var pl = [plain, leaf], lp = [leaf, plain], ab = [armA, armB]
	function leafLast(fs, a, n) { var s = 0; for (var i = 0; i < n; i++) s = s + fs[i & 1](a, i); return s }
	function leafFirst(fs, a, n) { var s = 0; for (var i = 0; i < n; i++) s = s + fs[i & 1](a, i); return s }
	function sized(fs, a, n) {
		var s = 0
		for (var i = 0; i < n; i++) { s = (s + fs[i & 1](a, i)) | 0; ` + strings.Repeat(`s = (s * 7 + a[3]) | 0; `, 16) + `}
		return s
	}
	var arr = [1, 2, 3, 4, 5, 6, 7, 8]
`

// A loop's size and its leafness count every function a call of several
// inlines at once, as TurboFan's peeling counts the nodes of the graph
// after inlining (loop-peeling.cc 218-236), where each function inlined
// is a branch of the call: a loop calling plain or leaf, a function with
// a loop, holds a loop whichever the call checks first, and is not
// peeled, leaf's loop alone is; one calling armA or armB is 900 bytes or
// more with both counted. Counting the first function the call checks
// alone, the loop had been peeled where leaf was the second, and leaf's
// loop peeled in both the copy and the loop, and the loop of armA and
// armB had been peeled under the bound.
func TestJITPeelCountsEveryFunctionInlined(t *testing.T) {
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	rounds := []string{}
	for range 30 {
		rounds = append(rounds, `leafLast(pl, arr, 20)`, `leafFirst(lp, arr, 20)`, `sized(ab, arr, 20)`)
	}
	rounds = append(rounds, `leafLast(pl, arr, 0)`, `leafFirst(lp, [1, 'b', 3, 4], 3)`, `sized(ab, [1, 2, 'c', 4], 3)`)
	peel, inlined := map[string]ssa.PeelCounts{}, map[string]int{}
	jitTestSwitch(t, func(jc *jitTestConfig) {
		jc.ssaOptimized = func(fn *bytecode.Function, f *ssa.Func) {
			peel[fn.Name], inlined[fn.Name] = f.Peel, len(f.Inlined)
		}
	})
	r := jitAgreesForTestWith(t, jitStressConfig{}, peelArmsSetup, rounds...)
	for _, name := range []string{"armA", "armB"} {
		fn, _ := r.GetProp(Obj(r.Global()), r.Intern(name))
		if n := jitcompile.InlineSize(r.objFn(fn.Object()).closure.reg.rc); n < 300 || n > ssa.MaxInline {
			t.Errorf("%s: %d bytes; want 300 to %d", name, n, ssa.MaxInline)
		}
	}
	for _, c := range []struct {
		name string
		want ssa.PeelCounts
	}{
		{"leafLast", ssa.PeelCounts{Loops: 1, Inner: 1}},
		{"leafFirst", ssa.PeelCounts{Loops: 1, Inner: 1}},
		{"sized", ssa.PeelCounts{Large: 1}},
	} {
		got := peel[c.name]
		got.Bytes = 0
		t.Logf("%s: %+v, %d functions inlined", c.name, peel[c.name], inlined[c.name])
		if inlined[c.name] < 2 {
			t.Errorf("%s: %d functions inlined; want both of its call's", c.name, inlined[c.name])
		}
		if got != c.want {
			t.Errorf("%s: %+v; want %+v", c.name, got, c.want)
		}
	}
}
