//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"slices"
	"strings"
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
	function keys(o) {
		var s = ''
		for (var k in o) s += k + o[k]
		return s
	}
	function values(a) {
		var s = 0
		for (var v of a) s += v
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
	function genSum(n) { var s = 0; for (var v of gen(n)) s += v; return s }
	var nums = [], strs = [], ps = [], as = [], objs = []
	for (var i = 0; i < 200; i++) { nums.push(i); ps.push(new P(i)); objs.push({v: i}) }
	for (var i = 0; i < 10; i++) as.push(nums.slice(0, i * 7))
	var x = new Array(200).fill(0)
	function at(k, v) { var b = nums.slice(); b[k] = v; return b }
`

// A peeled loop does what the interpreter does: of no turn, one or many,
// left in its peeled iteration and in a later turn by a guard (a string
// where numbers were), by a return and by a throw, for-in's and for-of's
// steps, a callee inlined in it and a loop of an inlined callee, a try in
// it, a generator's loop, which suspends and is not peeled, and the
// non-suspending loop inside it, which is.
func TestJITPeeledLoops(t *testing.T) {
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	rounds := []string{}
	for range 30 {
		rounds = append(rounds, `sum(nums, 2)`, `scale(x, nums, 3, 150)`, `find(nums, 77)`, `nested(nums, 3)`,
			`keys({a: 1, b: 2, c: 3})`, `values(nums)`, `inlined(ps)`, `outer(as)`, `thrower(objs)`, `genSum(20)`)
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
		`genSum(0)`, `genSum(1)`,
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
			// whose loop steps the generator, and gen's inner loop, which
			// does not suspend.
			for _, name := range []string{"sum", "scale", "find", "nested", "keys", "values", "inlined", "inner", "outer", "thrower", "genSum"} {
				if e := regEntryNamedForTest(r, name); peeled[name] == 0 || e == nil || e.code == nil {
					t.Errorf("%s: %d loops peeled, code %v", name, peeled[name], e != nil && e.code != nil)
				}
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
				if (ch === ')' || ch === null) break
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

// peelPolySetup's loops, each innermost and peeled, hold calls of several
// functions inlined at once: two, every one inlined (two); three, far not
// inlined -- a loop of its own -- and made natively past the checks of
// those that are (three, chars, whose peeled turn calls far first); and
// the same, each inlined function calling far from its frame (framed), and
// one function inlined calling it so (mids). Each result the loop's first
// turn makes is a string the later turns append to (chars, mids).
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
	function mids(o, n) { let s = ''; for (let i = 0; i < n; i++) s += mid(o, i); return s }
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
					t.Errorf("%s: not built with a loop peeled: %+v", name, s)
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
// most twice those of the build that peels nothing (its keep cells
// limited, as a rebuild's are). Each answer is the interpreter's.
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
		cl := fn.Object().fn().closure
		e := r.jit.regCache[r.jitRegKeyOf(cl)]
		if e == nil || e.p == nil || e.code == nil {
			t.Fatalf("%s: not compiled", c.name)
		}
		var values, code [2]int
		var peel ssa.PeelCounts
		for k, limited := range []bool{false, true} {
			fb := r.jitRegFeedbackFor(cl, e.p)
			if limited {
				fb.fb.keepLimit = ssa.VirtualKeeps
			}
			f, err := ssa.BuildWith(e.p, fb)
			if err != nil {
				t.Fatal(err)
			}
			jitRegShape(f, e.p, cl, cl.reg)
			if !limited {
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
		if n := jitcompile.InlineSize(fn.Object().fn().closure.reg.rc); n < 300 || n > ssa.MaxInline {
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
