//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"testing"
)

// edgeClockSrc's functions run a known number of back edges, whichever tier
// runs them and however each calls the next: spin's body no code is compiled
// for (its with statement), so that the interpreter runs it, and turn's is
// compiled. Each entry takes c and n.
const edgeClockSrc = `
function spin(n) { with ({}) {} var s = 0; for (var i = 0; i < n; i++) s = (s + i) | 0; return s }
function turn(n) { var s = 0; for (var i = 0; i < n; i++) s = (s + i) | 0; return s }

function handlers(c, n) { with ({}) {} var s = 0; for (var j = 0; j < c; j++) s = (s + spin(n)) | 0; return s }
function bridge(c, n) { with ({}) {} var s = 0; for (var j = 0; j < c; j++) s = (s + turn(n)) | 0; return s }

function host(n) { var s = 0; for (var i = 0; i < n; i++) s = (s + i) | 0; s += JSON.stringify(s & 7).length; for (var k = 0; k < n; k++) s = (s + k) | 0; return s }
function taken(c, n) { with ({}) {} var s = 0; for (var j = 0; j < c; j++) s = (s + host(n)) | 0; return s }

function mixed(n) { return (spin(n) + turn(n) + host(n)) | 0 }
function natives(c, n) { var s = 0; for (var j = 0; j < c; j++) s = (s + mixed(n)) | 0; return s }

function tEven(d, n) { "use strict"; var s = 0; for (var i = 0; i < n; i++) s = (s + i) | 0; return d === 0 ? s : tOdd(d - 1, n) }
function tOdd(d, n) { "use strict"; var s = 0; for (var i = 0; i < n; i++) s = (s - i) | 0; return d === 0 ? s : tEven(d - 1, n) }
function deep(k, d, n) { with ({}) { if (k === 0) return tEven(d, n) } var v = deep(k - 1, d, n); return v }
function tails(c, n) { with ({}) {} var s = 0; for (var j = 0; j < c; j++) s = (s + deep(j & 1 ? 40 : 0, 9, n)) | 0; return s }

var three = [1, 2, 3];
function callbacks(c, n) {
	var s = 0;
	for (var j = 0; j < c; j++) {
		three.forEach(function (x) { s = (s + turn(n) + x) | 0 });
		s = (s + three.map(function (x) { return spin(n) + x })[1]) | 0;
		s = (s + Reflect.apply(host, undefined, [n])) | 0;
	}
	return s;
}

function leaves(x, n) { var t = 0; for (var i = 0; i < n; i++) { t = (t + i) | 0; if (i === x) t = +("0x" + (t & 15).toString(16)) } return t }
function P(v) { this.v = v }
function Q(v) { this.u = 0; this.v = v }
function reads(o, n) { var t = 0; for (var i = 0; i < n; i++) t = (t + o.v) | 0; return t }
function exits(c, n) { var s = 0; for (var j = 0; j < c; j++) s = (s + leaves(j % 3, n) + reads(j > 4 ? new Q(j) : new P(j), n) + reads(new P(j > 6 ? 0.5 : 1), n)) | 0; return s }

function thrower(x, n) { var t = 0; for (var i = 0; i < n; i++) t = (t + i) | 0; if (x & 1) throw t; return t }
function middle(x, n) { var t = thrower(x, n); return t + 1 }
function throws(c, n) { var s = 0; for (var j = 0; j < c; j++) { try { s = (s + middle(j, n)) | 0 } catch (e) { s = (s - e) | 0 } } return s }

function* gen(n) { for (var i = 0; i < n; i++) if ((i & 63) === 0) yield i }
var end = { n: 0, valueOf() { with ({}) {} return end.n } };
function until(end) { var s = 0, i = 0; do { s = (s + i) | 0; i++ } while (i < end); return s }
function compares(c, n) { var s = 0; end.n = n; for (var j = 0; j < c; j++) s = (s + until(end)) | 0; return s }

function bigs(c, n) { var s = 0; for (var j = 0; j < c; j++) { var x = 1n << 70n; for (var i = 0; i < n; i++) x = x + 3n; s = (s + Number(x & 1023n)) | 0 } return s }
var getters = Array.from({ length: 24 }, (_, i) => Object.defineProperty({ ["k" + i]: i }, "v", { get() { with ({}) {} return i } }));
function gets(c, n) { var s = 0; for (var j = 0; j < c; j++) for (var i = 0; i < n; i++) s = (s + getters[i % 24].v) | 0; return s }

var many = new Array(64).fill(1), sum = 0;
function each(x) { sum = (sum + x) | 0 }
function builtins(c, n) { sum = 0; for (var k = 0; k * 64 < c * n; k++) many.forEach(each); return sum }

function above(last) { return (x) => x < last }
var big = above(7n);
function leafs(c, n) { var s = 0; for (var j = 0; j < c; j++) for (var k = 0; k < 64; k++) s += big(BigInt(k)) ? 1 : 0; return s }

function M(stdlib, foreign, heap) {
	"use asm";
	function loop(n) { n = n | 0; var s = 0, i = 0; for (; (i | 0) < (n | 0); i = (i + 1) | 0) s = (s + i) | 0; return s | 0 }
	function run(c, n) { c = c | 0; n = n | 0; var s = 0, j = 0; for (; (j | 0) < (c | 0); j = (j + 1) | 0) s = (s + (loop(n) | 0)) | 0; return s | 0 }
	return { run: run, loop: loop };
}
var linked = M(this, {}, new ArrayBuffer(0x10000)), typedLoop = linked.loop;
function typed(c, n) { return linked.run(c, n) }

function generators(c, n) { var s = 0; for (var j = 0; j < c; j++) for (var v of gen(n)) s = (s + v) | 0; return s }
`

// edgeClockCases are edgeClockSrc's entries, the back edges c and n run,
// and how many of them optimized code may count more or fewer: a poll at
// each start of a function, at a call in tail position and at a turn of a
// built-in's loop, more; and the last edge of a loop it tests at its end,
// which it does not take, and the edge of a loop around the one a stress
// budget's exit has it entered again at, to whose header it then goes as to
// a loop it enters, fewer.
var edgeClockCases = []struct {
	name                 string
	edges, starts, loops func(c, n int) int
}{
	{"spin", func(c, n int) int { return c }, func(c, n int) int { return 1 }, func(c, n int) int { return 1 }},
	{"turn", func(c, n int) int { return c }, func(c, n int) int { return 1 }, func(c, n int) int { return 1 }},
	{"handlers", func(c, n int) int { return c + c*n }, func(c, n int) int { return 1 + c }, func(c, n int) int { return 1 }},
	{"bridge", func(c, n int) int { return c + c*n }, func(c, n int) int { return 1 + c }, func(c, n int) int { return 1 + c }},
	{"taken", func(c, n int) int { return c + 2*c*n }, func(c, n int) int { return 1 + c }, func(c, n int) int { return 1 + 2*c }},
	{"natives", func(c, n int) int { return c + 4*c*n }, func(c, n int) int { return 1 + 4*c }, func(c, n int) int { return 1 + 3*c }},
	{"tails", func(c, n int) int { return c + 10*c*n }, func(c, n int) int { return 1 + 61*c }, func(c, n int) int { return 1 + 10*c }},
	{"callbacks", func(c, n int) int { return c + 8*c*n }, func(c, n int) int { return 1 + 24*c }, func(c, n int) int { return 1 + 5*c }},
	{"exits", func(c, n int) int { return c + 3*c*n }, func(c, n int) int { return 1 + 6*c }, func(c, n int) int { return 1 + 3*c }},
	{"throws", func(c, n int) int { return c + c*n }, func(c, n int) int { return 1 + 2*c }, func(c, n int) int { return 1 + c }},
	{"compares", func(c, n int) int { return c + c*(n-1) }, func(c, n int) int { return 1 + c }, func(c, n int) int { return 1 + c }},
	{"bigs", func(c, n int) int { return c + c*n }, func(c, n int) int { return 1 }, func(c, n int) int { return 1 + 2*c }},
	{"gets", func(c, n int) int { return c + c*n }, func(c, n int) int { return 1 + c*n }, func(c, n int) int { return 1 + c }},
	{"builtins", func(c, n int) int { return (c*n + 63) / 64 }, func(c, n int) int { return 1 + 3*(c*n+63) }, func(c, n int) int { return 1 }},
	{"leafs", func(c, n int) int { return c + 64*c }, func(c, n int) int { return 1 + 64*c }, func(c, n int) int { return 1 + 2*c }},
	{"typed", func(c, n int) int { return c + c*n }, func(c, n int) int { return 2 + c }, func(c, n int) int { return 1 + c }},
	{"generators", func(c, n int) int { return c + c*(n+(n+63)/64) }, func(c, n int) int { return 1 + c*(2+(n+63)/64) }, func(c, n int) int { return 1 + 2*c }},
}

// edgeClockRun calls each case's entry several times on a runtime of its
// own, from its first call on, and checks each answers as the interpreter
// does, and that the clock of back edges (edgeClock) fell by the edges the
// call ran: exactly without the JIT, and with it by at most a poll a start
// more.
func edgeClockRun(t *testing.T, cfg Config, setup func(r *Runtime)) {
	const c, n = 12, 3000
	for _, tc := range edgeClockCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			call := func(r *Runtime) (string, int) {
				fn, _ := r.GetProp(Obj(r.Global()), r.Intern(tc.name))
				before := r.edgeClock()
				v, err := r.Call(fn, Undefined, []Value{Float(c), Float(n)})
				return regNativeShow(r, v, err), before - r.edgeClock()
			}
			start := func(cfg Config) *Runtime {
				r := newTestRuntime(t, cfg)
				t.Cleanup(func() { r.Close() })
				if _, err := r.Run(compileForTest(t, edgeClockSrc)); err != nil {
					t.Fatal(err)
				}
				return r
			}
			want, _ := call(start(Config{}.withNative(false)))
			r := start(cfg)
			if setup != nil {
				setup(r)
			}
			edges, polls, lasts := tc.edges(c, n), 0, 0
			if cfg.JIT && !r.jitState().blOnly {
				polls, lasts = tc.starts(c, n), tc.loops(c, n)
			}
			for k := range 12 {
				got, fell := call(r)
				if got != want {
					t.Fatalf("call %d gave %s, want %s", k, got, want)
				}
				if fell < edges-lasts || fell > edges+polls {
					countErrorf(t, "call %d: the clock fell %d, want the %d edges run, at most %d polls and %d loops' last edges", k, fell, edges, polls, lasts)
				}
			}
			if tc.name == "typed" && cfg.JIT && !cfg.JITNoBaseline && blArch() && nativeTypedBaselineTable != 0 {
				if jitGlobalClosureForTest(r, "typedLoop").closureCode.jitBLTyped == nil {
					t.Error("the module's loop has no typed baseline code")
				}
			}
		})
	}
}

// TestEdgeClockFallsByEdgesRun holds what the credit of native code is
// counted by: the clock falls by one a back edge run and by nothing else --
// not by a budget given anew or thrown away for a check that is due --
// whichever tier runs the edge and whichever way its function was called:
// by the handlers, from native code to the interpreter and back, through
// the bridge, a level of it taken over by Go, in tail position, by a
// built-in; and with code that leaves for Go, is compiled again, throws,
// or is suspended in a generator.
func TestEdgeClockFallsByEdgesRun(t *testing.T) {
	t.Parallel()
	for _, m := range []struct {
		name  string
		cfg   Config
		setup func(r *Runtime)
	}{
		{"table", Config{}.withNative(false), nil},
		{"handlers", Config{}.withNative(true), nil},
		{"jit", Config{JIT: true}.withNative(true), nil},
		{"jit-table", Config{JIT: true}.withNative(false), nil},
		{"jit-nobaseline", Config{JIT: true, JITNoBaseline: true}.withNative(true), nil},
		{"jit-first", Config{JIT: true}.withNative(true), func(r *Runtime) { r.SetJITWarmUp(1, 1) }},
		{"jit-budget", Config{JIT: true}.withNative(true), func(r *Runtime) { regStressForTest(r, jitStressConfig{budget: 3}) }},
		{"jit-deopt", Config{JIT: true}.withNative(true), func(r *Runtime) { regStressForTest(r, jitStressConfig{deopt: 7}) }},
	} {
		t.Run(m.name, func(t *testing.T) {
			if !m.cfg.JIT {
				t.Parallel()
				edgeClockRun(t, m.cfg, m.setup)
				return
			}
			regBothMarkingParallel(t, func(t *testing.T) { edgeClockRun(t, m.cfg, m.setup) })
		})
	}
	for _, native := range []bool{true, false} {
		t.Run(fmt.Sprintf("baseline/native=%v", native), func(t *testing.T) {
			t.Parallel()
			baselineTierForTest(t)
			edgeClockRun(t, Config{JIT: true}.withNative(native), nil)
		})
	}
}

// TestJITWorkIsEdgesRun checks what the falls of the clock are credited to:
// turn's code, entered by Go, by the bridge and taken over from it at the
// polls between, is credited the back edges it ran at its loop's length and
// the few instructions around the loop, whatever budgets were given anew
// meanwhile -- its stretches' work and the bridge's levels' together.
func TestJITWorkIsEdgesRun(t *testing.T) {
	t.Parallel()
	const c, n = 400, 300
	for _, entry := range []string{"bridge", "go"} {
		t.Run(entry, func(t *testing.T) {
			t.Parallel()
			regBothMarkingParallel(t, func(t *testing.T) {
				r := newTestRuntime(t, Config{JIT: true}.withNative(true))
				defer r.Close()
				jitDefaultsForTest(r)
				r.SetJITWarmUp(1, 1)
				if _, err := r.Run(compileForTest(t, edgeClockSrc)); err != nil {
					t.Fatal(err)
				}
				run := func() {
					if entry == "go" {
						fn, _ := r.GetProp(Obj(r.Global()), r.Intern("turn"))
						for range c {
							if _, err := r.Call(fn, Undefined, []Value{Float(n)}); err != nil {
								t.Fatal(err)
							}
						}
						return
					}
					fn, _ := r.GetProp(Obj(r.Global()), r.Intern("bridge"))
					if _, err := r.Call(fn, Undefined, []Value{Float(c), Float(n)}); err != nil {
						t.Fatal(err)
					}
				}
				for range 4 {
					run()
				}
				e := jitGlobalClosureForTest(r, "turn").closureCode.jitReg
				l := e.life
				stretches, bridged := l.ssaStats.work, l.bridgeWork
				run()
				if got := jitGlobalClosureForTest(r, "turn").closureCode.jitReg; got != e {
					t.Fatal("turn compiled again while it was measured")
				}
				stretches, bridged = l.ssaStats.work-stretches, l.bridgeWork-bridged
				t.Logf("work %d in stretches, %d in the bridge's levels; a turn's length %d", stretches, bridged, e.loopMean)
				if entry == "bridge" && bridged == 0 {
					countErrorf(t, "no work of a level the bridge entered counted")
				}
				if low, high := uint64(c*(n-1)*e.loopMean), uint64(c*(n+1)*e.loopMean+c*100); stretches+bridged < low || stretches+bridged > high {
					t.Errorf("turn credited work %d, want the edges it ran at %d each: %d to %d", stretches+bridged, e.loopMean, low, high)
				}
			})
		})
	}
}

// TestEdgeClockBuiltinLoopPolls has a built-in's loop native code runs
// (jitRegLoopLeft) leave at the poll that spends a stress budget of three
// turns, Go making the rest of its turns, which run no back edge, and checks
// the clock fell by the turns native code made, as it does where the polls
// stay in the code.
func TestEdgeClockBuiltinLoopPolls(t *testing.T) {
	t.Parallel()
	regBothMarkingParallel(t, func(t *testing.T) {
		const c, n = 12, 3000
		fell := func(budget uint16) (n0 int, polls uint64) {
			r := newTestRuntime(t, Config{JIT: true}.withNative(true))
			defer r.Close()
			regStressForTest(r, jitStressConfig{budget: budget})
			if _, err := r.Run(compileForTest(t, edgeClockSrc)); err != nil {
				t.Fatal(err)
			}
			fn, _ := r.GetProp(Obj(r.Global()), r.Intern("builtins"))
			for range 8 {
				before, b := r.edgeClock(), r.jitState().budgets
				if _, err := r.Call(fn, Undefined, []Value{Float(c), Float(n)}); err != nil {
					t.Fatal(err)
				}
				n0, polls = before-r.edgeClock(), r.jit.budgets-b
			}
			return n0, polls
		}
		in, _ := fell(0)
		out, polls := fell(3)
		t.Logf("the clock fell %d, and %d leaving at %d polls", in, out, polls)
		if polls < c*n/64 {
			t.Fatalf("left at %d polls, want one a loop of 64 turns, %d", polls, c*n/64)
		}
		if in < c*n || out < 3*int(polls) {
			t.Errorf("the clock fell %d, and %d leaving at %d polls: want the %d turns, and three a poll", in, out, polls, c*n)
		}
	})
}

// TestEdgeClockComparisonEndsBudget has the back edge that spends a
// template's work for back edges be a comparison baseline code calls Go for
// (nativeBLCompare), which ends the interrupt budget there: the clock falls
// by the edges run all the same.
func TestEdgeClockComparisonEndsBudget(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{JIT: true}.withNative(true))
	defer r.Close()
	jitDefaultsForTest(r)
	const n = 3000
	// limit answers the loop's bound, and has the comparison that asks at a
	// call's thousandth turn spend the last of the work.
	asked, cut, spent := 0, false, 0
	var until *closureCode
	r.objSetOwnRaw(r.global, r.atoms.intern("limit"), Obj(r.newNativeFunc("limit", 0, func(*Runtime, Value, []Value) (Value, error) {
		if asked++; asked == 1000 && cut {
			until.jitRegEdges = 1
		} else if asked == 1001 && cut && until.jitRegEdges != 1 {
			spent++
		}
		return Float(n), nil
	})), propWritable|propConfigurable)
	if _, err := r.Run(compileForTest(t, `
		var end = { valueOf() { with ({}) {} return limit() } };
		function until(end) { var s = 0, i = 0; do { s = (s + i) | 0; i++ } while (i < end); return s }`)); err != nil {
		t.Fatal(err)
	}
	until = jitGlobalClosureForTest(r, "until").closureCode
	fn, _ := r.GetProp(Obj(r.Global()), r.Intern("until"))
	end, _ := r.GetProp(Obj(r.Global()), r.Intern("end"))
	for k := range 24 {
		asked, cut = 0, k >= 8
		before := r.edgeClock()
		if _, err := r.Call(fn, Undefined, []Value{end}); err != nil {
			t.Fatal(err)
		}
		if fell := before - r.edgeClock(); fell < n-1 || fell > n+1 {
			countErrorf(t, "call %d: the clock fell %d, want %d edges", k, fell, n-1)
		}
	}
	if spent < 8 {
		countErrorf(t, "%d calls spent the work at a comparison, want most of 16", spent)
	}
}
