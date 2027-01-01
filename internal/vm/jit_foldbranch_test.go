//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
	"github.com/go-quickjs/go-quickjs/internal/jit/ssa"
)

// foldBranchSetup is TestJITFoldsKnownBranches's: callees whose branches an
// inlined call's arguments, or what a callee inlined in them returns,
// decide, and callers of each.
const foldBranchSetup = `
	function truth(a, x) { if (a) return x + 1; return x + 2 }
	function not(a, x) { return !a ? x + 1 : x + 2 }
	function type(a, x) { return typeof a === 'object' ? x + 1 : typeof a === 'function' ? x + 2 : typeof a === 'undefined' ? x + 3 : x + 4 }
	function dflt(x, y, z = 5) { return x + (y === undefined ? 10 : y) + z }
	function opts(x, o) { o = o || { k: 7 }; return x + o.k }
	function nothing(x) { this.n = x }
	function gives(a, x) { let r = 1; if (a) r = x; return r === 1 ? x + 1 : x + 2 }
	function loops(x, n) { let s = 0; if (n) for (let i = 0; i < n; i++) { if (i === x) break; s += i } return s + x }
	function turns(x, n) { let s = x; for (let i = 0; i < n; i++) s += i; return s }

	function truths(x) { return truth(undefined, x) + truth(null, x) * 10 + truth(0, x) * 100 + truth(3, x) * 1000 + truth(true, x) * 1e4 + truth('', x) * 1e5 + truth('a', x) * 1e6 }
	function nots(x) { return not(undefined, x) + not(null, x) * 10 + not(0, x) * 100 + not(3, x) * 1000 + not(false, x) * 1e4 }
	function types(x) { return type(undefined, x) + type(null, x) * 10 + type(1, x) * 100 + type('a', x) * 1000 + type(true, x) * 1e4 }
	function dflts(x) { return dflt(x) + dflt(x, 1) * 100 + dflt(x, 1, 2) * 1e4 + dflt(x, undefined, undefined) * 1e6 }
	function noOpts(x) { return opts(x) }
	function phis(x) { return gives(undefined, x) + gives(2, x) * 100 }
	function noLoop(x) { return loops(x) }
	function aLoop(x) { return loops(x, 4) }
	function noTurns(x) { return turns(x, 0) }
	function someTurns(x) { return turns(x, 3) }
	// In a loop, its counter known at the first turn alone, and a callback's
	// arguments.
	function inLoop(x) { let s = 0; for (let i = 0; i < 4; i++) s += truth(null, i) + truth(i, x); return s }
	function each(x) { let s = 0; [1, 2, 3].forEach((v, i, a) => { s += truth(undefined, v) + (a ? x : 0) }); return s }

	// The helpers of classes compiled to functions, whole.
	function _classCallCheck(instance, C) { if (!(instance instanceof C)) throw new TypeError('Cannot call a class as a function') }
	function _possibleConstructorReturn(self, call) {
		if (!self) { throw new ReferenceError("this hasn't been initialised - super() hasn't been called") }
		return call && (typeof call === 'object' || typeof call === 'function') ? call : self
	}
	var Leaf = function Leaf(x) { _classCallCheck(this, Leaf); this.a = x };
	var Mid = function Mid(x) {
		_classCallCheck(this, Mid);
		var _this = _possibleConstructorReturn(this, Leaf.call(this, x));
		_this.b = x + 1;
		return _this;
	};
	Mid.prototype = Object.create(Leaf.prototype);
	var Or = function Or(x) { var _this = Leaf.call(this, x) || this; _this.b = x + 2; return _this };
	Or.prototype = Object.create(Leaf.prototype);
	var Arrow = function Arrow(x) { var _this; if (_this === void 0) _this = this; var get = () => _this; get().c = x };
	// What the helper is given in turn: an object, a function, a primitive,
	// nothing, and no receiver.
	const other = { o: 1 }, fun = function () { return 3 };
	function helped(self, call) { return _possibleConstructorReturn(self, call) }
	function helps(x) {
		const self = { s: x };
		return [helped(self, other) === other, helped(self, fun) === fun, helped(self, 5) === self, helped(self, 'a') === self,
			helped(self, true) === self, helped(self, null) === self, helped(self) === self].join()
	}
	function noSelf(x) { try { return _possibleConstructorReturn(undefined, x) } catch (e) { return e.name } }
	function mid(x) { const o = new Mid(x); return o.a + ',' + o.b + (o instanceof Leaf) }
	function or(x) { Leaf.prototype = Or.prototype; try { const o = new Or(x); return o.a + ',' + o.b } finally { Leaf.prototype = Object.getPrototypeOf(Mid.prototype) } }
	function arrow(x) { return new Arrow(x).c }

	// new.target of a construction, an object whatever else, and of a call.
	function Self(x) { if (!new.target) return new Self(x); this.a = x }
	function Asks(x) { this.a = new.target ? new.target === undefined ? 1 : x : 2; this.b = new.target === Asks }
	function selves(x) { return new Self(x).a + Self(x).a * 10 }
	function asks(x) { const o = new Asks(x); return o.a + ',' + o.b }

	function hot(f, n, x) { let v; for (let i = 0; i < n; i++) v = f(x); return v }
`

// foldBranchCases are foldBranchSetup's callers, each with its argument and
// its answer as the language gives it.
var foldBranchCases = []struct{ fn, arg, want string }{
	{"truths", "3", "4544555"},
	{"nots", "3", "45444"},
	{"types", "3", "77746"},
	{"dflts", "3", "18060918"},
	{"noOpts", "3", "10"},
	{"noOpts", "'a'", "a7"},
	{"phis", "3", "504"},
	{"phis", "1", "202"},
	{"noLoop", "3", "3"},
	{"aLoop", "3", "6"},
	{"noTurns", "3", "3"},
	{"someTurns", "3", "6"},
	{"inLoop", "3", "31"},
	{"each", "3", "21"},
	{"helps", "3", "true,true,true,true,true,true,true"},
	{"noSelf", "3", "ReferenceError"},
	{"noSelf", "'a'", "ReferenceError"},
	{"mid", "3", "3,4true"},
	{"or", "3", "3,5"},
	{"arrow", "3", "3"},
	{"selves", "3", "33"},
	{"asks", "3", "3,true"},
}

// TestJITFoldsKnownBranches checks what inlined callees answer where the
// build finds their branches' conditions known (ssa's foldBranch): of each
// kind of constant and its negation, a parameter not given, typeof of one,
// a callee's result, loops the way not taken holds or a test keeps from
// their first turn, and the helpers classes compiled to functions call,
// warm, with the collector idle and marking, on the native handlers and the
// Go table.
func TestJITFoldsKnownBranches(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	regFourParallel(t, func(t *testing.T) {
		for _, c := range []jitStressConfig{{}, {threshold: true, budget: 3, deopt: 7}} {
			r := newTestRuntime(t, Config{JIT: true})
			defer r.Close()
			r.SetJITWarmUp(1, 1)
			r.jitStress = c
			if _, err := r.Run(compileForTest(t, foldBranchSetup)); err != nil {
				t.Fatal(err)
			}
			for range 5 {
				for _, x := range foldBranchCases {
					src := fmt.Sprintf("'' + hot(%s, 60, %s)", x.fn, x.arg)
					v, err := r.Run(compileForTest(t, src))
					if err != nil {
						t.Fatalf("%s: %v", src, err)
					}
					if got := r.strGo(v.String()); got != x.want {
						t.Fatalf("%+v: %s = %q, want %q", c, src, got, x.want)
					}
				}
			}
		}
	})
}

// TestJITFoldsHelperAfterCall checks that a constructor's code, a function
// it calls and the helper that chooses between that function's result and
// the receiver inlined, asks nothing of the result, which is undefined: no
// test of it is left in its graph, nor a phi of the result and the receiver.
func TestJITFoldsHelperAfterCall(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	const setup = `
		function chosen(self, call) {
			if (!self) { throw new ReferenceError("this hasn't been initialised - super() hasn't been called") }
			return call && (typeof call === 'object' || typeof call === 'function') ? call : self
		}
		function set(o, x) { o.a = x }
		function Helped(x) { var t = chosen(this, set(this, x)); t.b = x + 1 }
		function Ored(x) { var t = set(this, x) || this; t.b = x + 1 }
		function hot(n) { let s = 0; for (let i = 0; i < n; i++) s += new Helped(i).b + new Ored(i).b; return s }`
	r := newTestRuntime(t, Config{JIT: true})
	defer r.Close()
	r.SetJITWarmUp(1, 1)
	r.jitStress = jitStressConfig{}
	if _, err := r.Run(compileForTest(t, setup)); err != nil {
		t.Fatal(err)
	}
	for range 6 {
		if v, err := r.Run(compileForTest(t, "hot(200)")); err != nil || v.Number() != 40200 {
			t.Fatalf("hot(200) = %v, %v; want 40200", v, err)
		}
	}
	for _, name := range []string{"Helped", "Ored"} {
		cl := jitGlobalClosureForTest(r, name)
		c := r.regOf(cl)
		p, err := r.jitRegLower(cl, c.rc, jitLowerInline)
		if err != nil {
			t.Fatal(err)
		}
		f, err := ssa.BuildIn(&ssa.Workspace{}, p, r.jitRegFeedbackFor(cl, p))
		if err != nil {
			t.Fatal(err)
		}
		if f.Folded == 0 {
			t.Errorf("%s: no branch folded\n%s", name, f)
		}
		for _, blk := range f.Blocks {
			for _, v := range blk.Values {
				switch v.Op {
				case ssa.OpTruth:
					// Of the receiver the constructor itself is given.
					if v.Args[0].Op == ssa.OpLoadSlot {
						continue
					}
					fallthrough
				case ssa.OpTypeIs, ssa.OpNot, ssa.OpPhi:
					t.Errorf("%s: v%d (%v) is left of the choice\n%s", name, v.ID, v.Op, f)
				}
			}
		}
	}
}

// TestJITFoldsFirstTurnsBreak runs loops whose first turn is known to leave
// them, peeled for a guard that turn takes out, so that nothing reaches the
// loop itself, whose blocks the build has filled by then (ssa's leaveLoop):
// a read past the loop asked them for a slot, around and around, until the
// stack was gone.
func TestJITFoldsFirstTurnsBreak(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	for _, c := range []struct{ f, want string }{
		{`function f(o) { let s = 5; while (1) { if (s > 0) break; !o } return s }`, "5,5,5,5,5"},
		{`function f(o) { let s = 5, t = 1; for (let i = 0; i < 9; i++) { if (s > 0) break; t = -o } return s + t + o }`, "6,7,8,9,10"},
		{`function f(o) { let s = 5, t = 1; for (let i = 0; i < 9; i++) { if (s > 0) return t + o; t = -o } return s }`, "1,2,3,4,5"},
		// Its own way around taken twice, and out of it in two places.
		{`function f(o) { let s = 5, t = 1; for (let i = 0; i < 9; i++) { if (s > 0) break; if (!o) continue; t = -o; if (t < i) break } return s + t + o }`, "6,7,8,9,10"},
		// In a loop the first turn does not leave.
		{`function f(o) { let s = 5, t = 1; for (let j = 0; j < 3; j++) { for (let i = 0; i < 9; i++) { if (s > 0) break; t = -o } t += j } return s + t + o }`, "9,10,11,12,13"},
		// Before a loop peeled for the same guard, and after one.
		{`function f(o) { let s = 5, t = 1; while (1) { if (s > 0) break; !o } for (let i = 0; i < 3; i++) t += +!o; return s + t }`, "9,6,6,6,6"},
		{`function f(o) { let s = 5, t = 1; for (let i = 0; i < 3; i++) t += +!o; while (1) { if (s > 0) break; !o } return s + t }`, "9,6,6,6,6"},
		// Of a turn that leaves by what it is given, inlined.
		{`function g(o, s) { let t = 1; while (1) { if (s) break; s = !o; t++; if (t > 5) break } return t } function f(o) { return g(o, 5) + g(o, 0) * 10 }`, "21,61,61,61,61"},
	} {
		src := c.f + `; let a; for (let j = 0; j < 4; j++) { a = []; for (let k = 0; k < 5; k++) a.push(f(k)) } a.join()`
		r := newTestRuntime(t, Config{})
		v, err := r.Run(compileForTest(t, src))
		if err != nil || r.strGo(v.String()) != c.want {
			t.Errorf("%s\ninterpreted: %v, %v, want %s", c.f, v, err, c.want)
		}
		r.Close()
		jitDifferential(t, src)
	}
}

// foldBuilt is what a compile made of a function: how many branches it
// folded, its element reads taken for a number and read whole, the tests of
// what a value is left in it, and whether it has a loop.
type foldBuilt struct {
	folded, numbers, whole, asks int
	loop                         bool
}

func foldBuiltOf(f *ssa.Func) foldBuilt {
	b := foldBuilt{folded: f.Folded}
	for _, blk := range f.Blocks {
		b.loop = b.loop || blk.LoopHeader
		for _, v := range blk.Values {
			switch v.Op {
			case ssa.OpElemRead:
				b.numbers++
			case ssa.OpElemCell:
				b.whole++
			case ssa.OpLooseNullish, ssa.OpStrictNullish, ssa.OpTypeIs, ssa.OpTruth, ssa.OpEqTagged:
				b.asks++
			}
		}
	}
	return b
}

// foldBuild builds the global function name again, of what it has learned:
// its own code, or, at a register pc that is a loop's header, the code for
// a frame there (on-stack replacement).
func foldBuild(t *testing.T, r *Runtime, name string, at int) *ssa.Func {
	t.Helper()
	cl, e := jitGlobalClosureForTest(r, name), jitRegEntryForTest(r, name)
	if e == nil || e.code == nil || e.invalid {
		t.Fatalf("%s: no code", name)
	}
	f, err := r.jitSSABuild(jitSiteSpot, &ssa.Workspace{}, e.p, r.jitRegFeedbackFor(cl, e.p), at)
	if err != nil {
		t.Fatalf("%s: %v", name, err)
	}
	jitRegShape(f, e.p, cl, r.regOf(cl))
	ssa.Optimize(f)
	return f
}

// foldModes runs f in parallel subtests with code compiled on the spot and
// in the background, each compile installed at the check after it was
// handed over, both with the native handlers and the Go table and with the
// collector idle and marking (regFourParallel). f's runtimes are r's, a
// compile at a function's first call; has is what the global function name's
// code, or its code for a loop, is built as (foldBuild), checked, on the
// spot, where a test can look at a compile, against the last such compile
// the function had.
func foldModes(t *testing.T, f func(t *testing.T, r func() *Runtime, has func(r *Runtime, name string, at int) foldBuilt)) {
	regFourParallel(t, func(t *testing.T) {
		for _, background := range []bool{false, true} {
			t.Run(map[bool]string{false: "spot", true: "background"}[background], func(t *testing.T) {
				t.Parallel()
				type code struct {
					fn *bytecode.Function
					at int
				}
				last := map[code]foldBuilt{}
				if !background {
					jitTestSwitch(t, func(jc *jitTestConfig) {
						jc.ssaOptimized = func(fn *bytecode.Function, f *ssa.Func) { last[code{fn, f.FrameAt}] = foldBuiltOf(f) }
					})
				}
				f(t, func() *Runtime {
					r := newTestRuntime(t, Config{JIT: true})
					t.Cleanup(func() { r.Close(); r.ReleaseClosed() })
					jitDefaultsForTest(r)
					r.jitStress = jitStressConfig{background: background, checks: 1}
					r.SetJITWarmUp(1, 1)
					return r
				}, func(r *Runtime, name string, at int) foldBuilt {
					t.Helper()
					if n := r.jit.bgSubmitted; background != (n != 0) {
						t.Fatalf("%s: %d compiles handed to the background", name, n)
					}
					b := foldBuiltOf(foldBuild(t, r, name, at))
					if was, ok := last[code{jitGlobalClosureForTest(r, name).fn, at}]; !background && (!ok || was != b) {
						t.Fatalf("%s: compiled as %+v, built again as %+v", name, was, b)
					}
					return b
				})
			})
		}
	})
}

// foldCount is what the code of a function has done over its compiles:
// Go's entries into it, and its exits, to Go, at a guard, and to end in the
// interpreter.
type foldCount struct{ entries, hosts, guards, ended uint64 }

// foldRan is the global function name's foldCount.
func foldRan(r *Runtime, name string) foldCount {
	e := jitRegEntryForTest(r, name)
	if e == nil || e.life == nil {
		return foldCount{}
	}
	st := &e.life.ssaStats
	return foldCount{st.entries, st.hosts, st.guards, st.ended}
}

// foldRead is a function of TestJITFoldsElementReads, which reads T[i] as b
// and asks whether what it read is there, and its answers to the number 3,
// undefined, null and NaN, as the language gives them.
type foldRead struct{ name, body, number, undefined, null, nan string }

var foldReads = []foldRead{
	{"loose", "if (b != undefined) return b + 1; return -1", "4", "-1", "-1", "NaN"},
	{"strict", "return b === undefined ? -1 : b * 2", "6", "-1", "0", "NaN"},
	{"isNull", "return b === null ? -1 : b + 1", "4", "NaN", "-1", "NaN"},
	{"type", "return typeof b === 'number' ? b + 1 : -1", "4", "-1", "-1", "NaN"},
	// Of an array's, no operation of its takes a number.
	{"whole", "if (b != undefined) return 'n' + b; return 'none'", "n3", "none", "none", "nNaN"},
}

// TestJITFoldsElementReads holds what a fold of T[i] === undefined rests
// on. An element read is a number to the build (kindOf, of OpBoxF64) only
// where its guard leaves the code for anything else (OpElemRead): a hole, an
// index past the end, no index, undefined and null, which go to the
// interpreter at the read, before the branch the build left out. Each
// function is compiled of numbers alone, its branch gone, and its read run
// natively with no exit; only then is one read met that is none, whose
// answer is the language's and whose one exit is that read's. An array's
// code compiled again reads the element whole (OpElemCell), of which
// nothing is known, and asks; so does, from the first, a function that takes
// the element for no number. A typed array's, which holds nothing but
// numbers, stays a number's read and leaves at an index past its end.
func TestJITFoldsElementReads(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	setup := ""
	for _, f := range foldReads {
		setup += fmt.Sprintf("function %s(T, i) { var b = T[i]; %s }\n", f.name, f.body)
	}
	const spoil = `if (Array.isArray(T)) { T[30] = undefined; T[31] = null; T[32] = NaN; T.length = 40 }`
	// Fewer in all than the JIT judges a function's code by (jitSSAProbe),
	// which these are too short for.
	const calls = 20
	foldModes(t, func(t *testing.T, runtime func() *Runtime, has func(r *Runtime, name string, at int) foldBuilt) {
		for _, recv := range []string{"Array", "Uint8Array", "Float64Array"} {
			for _, bad := range []struct{ index, is string }{
				{"25", "undefined"}, {"99", "undefined"}, {"-1", "undefined"}, {"1.5", "undefined"},
				{"30", "undefined"}, {"31", "null"}, {"32", "nan"},
			} {
				if recv != "Array" && bad.is != "undefined" {
					continue // It holds neither: past its end.
				}
				r := runtime()
				run := func(src string) Value {
					v, err := r.Run(compileForTest(t, src))
					if err != nil {
						t.Fatal(err)
					}
					return v
				}
				run(setup + "var T = " + recv + ".from({ length: 20 }, (_, i) => i + 1)")
				arr, index := run("T"), run(bad.index)
				for _, f := range foldReads {
					at := fmt.Sprintf("%s, %s of %s", f.name, bad.index, recv)
					fn, _ := r.GetProp(Obj(r.Global()), r.Intern(f.name))
					ask := func(i Value, want string) {
						t.Helper()
						v, err := r.Call(fn, Undefined, []Value{arr, i})
						if got := regNativeShow(r, v, err); got != want {
							t.Fatalf("%s: %s, want %s", at, got, want)
						}
					}
					want := map[string]string{"undefined": f.undefined, "null": f.null, "nan": f.nan}[bad.is]
					number, whole := foldBuilt{folded: 1, numbers: 1}, foldBuilt{whole: 1, asks: 1}
					first := number
					if recv == "Array" && f.name == "whole" {
						first = whole
					}
					// Of numbers alone, whatever the function before met.
					run("if (Array.isArray(T)) T.length = 20")
					for range calls {
						ask(Float(2), f.number)
					}
					if b := has(r, f.name, 0); b != first {
						t.Fatalf("%s: compiled of numbers as %+v, want %+v", at, b, first)
					}
					was := foldRan(r, f.name)
					for range calls {
						ask(Float(2), f.number)
					}
					is := foldRan(r, f.name)
					if want := (foldCount{was.entries + calls, was.hosts, was.guards, was.ended}); is != want {
						t.Fatalf("%s: %d calls of numbers left %+v, want %+v", at, calls, is, want)
					}
					// Met by that code.
					run(spoil)
					ask(index, want)
					was, is = is, foldRan(r, f.name)
					exits, then := uint64(1), whole
					if first == whole || bad.is == "nan" {
						exits, then = 0, first
					} else if recv != "Array" {
						then = number
					}
					if is.entries-was.entries != 1 || is.hosts+is.guards-was.hosts-was.guards != exits || is.ended-was.ended != exits {
						t.Fatalf("%s: one call took %+v to %+v, want one entry and %d exits", at, was, is, exits)
					}
					for range calls / 2 {
						ask(index, want)
						ask(Float(2), f.number)
					}
					if b := has(r, f.name, 0); b != then {
						t.Errorf("%s: compiled again as %+v, want %+v", at, b, then)
					}
				}
			}
		}
	})
}

// TestJITFoldsNotWhereALoopIsEntered runs functions whose loop their code
// has none of: the branch before it folds the other way, of a value that is
// constant on the one path the code goes on along. A call for which the
// condition is false leaves before that, comes to the loop in the
// interpreter, and goes on natively in code compiled for the loop
// (on-stack replacement). That code is entered at the loop's header alone
// and builds nothing before it (ssa's loopEntries): it asks the branch
// nowhere, and what the frame holds it reads from it and knows nothing of,
// in the loop and after it.
func TestJITFoldsNotWhereALoopIsEntered(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	const setup = `
		var six = { by() { return 6 } };
		// The loop past the branch.
		function after(a, n) {
			var r = 0;
			if (a) r = a.by();
			if (r === 0) return -1;
			var s = 0;
			for (var i = 0; i < n; i++) s += r + (i & 1);
			return s
		}
		// The condition asked again in the loop and past it.
		function again(a, n) {
			var r = 0;
			if (a) r = a.by();
			if (r === 0) return -1;
			var s = 0;
			for (var i = 0; i < n; i++) { if (r === 0) return -2; s += r }
			if (r === 0) return -3;
			return s + r
		}
		// It comes to hold in the loop.
		function turns(a, n) {
			var r = 0;
			if (a) r = a.by();
			if (r === 0) return -1;
			var s = 0;
			for (var i = 0; i < n; i++) { if (r === 0) s++; else s += 2; if (i === 9000) r = 0 }
			return s + ',' + r
		}`
	foldModes(t, func(t *testing.T, runtime func() *Runtime, has func(r *Runtime, name string, at int) foldBuilt) {
		for _, c := range []struct{ name, long, short string }{
			{"after", "65000", "650"}, {"again", "60006", "606"}, {"turns", "19001,0", "200,6"},
		} {
			r := runtime()
			if _, err := r.Run(compileForTest(t, setup)); err != nil {
				t.Fatal(err)
			}
			fn, _ := r.GetProp(Obj(r.Global()), r.Intern(c.name))
			six, _ := r.GetProp(Obj(r.Global()), r.Intern("six"))
			ask := func(a Value, n float64, want string) {
				t.Helper()
				v, err := r.Call(fn, Undefined, []Value{a, Float(n)})
				if got := regNativeShow(r, v, err); got != want {
					t.Fatalf("%s: of %v turns %s, want %s", c.name, n, got, want)
				}
			}
			for range 20 {
				ask(Float(0), 10000, "-1")
			}
			if b := has(r, c.name, 0); b.folded == 0 || b.loop {
				t.Fatalf("%s: compiled as %+v, want the branch folded and no loop", c.name, b)
			}
			was, handed := foldRan(r, c.name), r.jit.bgSubmitted
			ask(six, 10000, c.long)
			// Entered at its start, and in its loop, whose code is the one
			// compile of the call.
			if is := foldRan(r, c.name); is.entries-was.entries != 2 || is.ended-was.ended != 1 {
				t.Errorf("%s: a call took %+v to %+v, want its start and its loop entered", c.name, was, is)
			}
			if n := r.jit.bgSubmitted - handed; handed != 0 && n != 1 {
				t.Errorf("%s: a call handed %d compiles to the background, want its loop's", c.name, n)
			}
			heads := foldBuild(t, r, c.name, 0).Unentered
			if len(heads) != 1 {
				t.Fatalf("%s: loops at %v, want one", c.name, heads)
			}
			if b := has(r, c.name, heads[0]); !b.loop || b.folded != 0 {
				t.Errorf("%s: compiled for its loop as %+v, want the loop and no branch folded", c.name, b)
			}
			for range 60 {
				ask(Float(0), 10000, "-1")
				ask(six, 100, c.short)
			}
		}
	})
}
