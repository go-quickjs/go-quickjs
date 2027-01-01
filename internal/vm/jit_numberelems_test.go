//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"strings"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
)

// Arrays of numbers whose elements loops read as numbers, and what may come
// between two reads of a loop that has begun: an element that is no number,
// a hole, an element on the arrays' prototypes. A frame of code that took
// every element for a number has to see each at its next read. And a hole's
// word is a NaN's, so that an element read without a look at it is a number
// to the machine: what is undefined to the program must stay undefined
// wherever its value can go, and a NaN a NaN.

// numberElemsPrelude makes arrays of numbers in the four ways a program
// makes them -- appended to, new Array(n) filled upwards, filled from the
// last element down, with holes left -- and has the ways to store v in
// element k of a, DEL deleting it, that a loop's turn may take: put, which
// the code inlines or calls (numberElemsRun's noInline), a getter, a
// function of another realm, a function of the host and built-ins.
// otherPut and hostPut are numberElemsRun's, as are otherArray and otherMake,
// that realm's Array.prototype and make.
const numberElemsPrelude = `
var DEL = {};
function make(how, n) {
	var a = how === 1 ? new Array(n) : [], i;
	if (how === 2) for (i = n - 1; i >= 0; i--) a[i] = i + 0.5;
	else for (i = 0; i < n; i++) if (how !== 3 || i % 8 !== 7) a[i] = i + 0.5;
	return a;
}
function put(a, k, v) { if (v === DEL) delete a[k]; else a[k] = v; return 0; }
function show(v) { return typeof v === "object" && v !== null ? "obj" : Object.is(v, -0) ? "-0" : typeof v + ":" + String(v); }
function dump(a) { var s = a.length + "["; for (var i = 0; i < a.length; i++) s += (i in a ? show(a[i]) : "hole") + ","; return s + "]"; }
var box = { a: null, k: 0, v: 0, get g() { return put(this.a, this.k, this.v); } };
`

// numberElemsWays are the ways a loop's turn stores v in element k of a.
var numberElemsWays = []struct{ name, step string }{
	{"own", "if (v === DEL) delete a[k]; else a[k] = v;"},
	{"inlined", "put(a, k, v);"},
	{"callee", "put(a, k, v);"},
	{"getter", "box.a = a; box.k = k; box.v = v; box.g;"},
	{"realm", "otherPut(a, k, v);"},
	{"host", "hostPut(a, k, v);"},
	{"builtin", "if (v === DEL) Reflect.deleteProperty(a, k); else if (k & 1) Reflect.set(a, k, v); else a.fill(v, k, k + 1);"},
}

// numberElemsUses are what a loop does with each element it reads: x is
// a[i], s a string or a number it returns, and o an object.
var numberElemsUses = []struct{ name, use string }{
	{"add", "s += a[i];"},
	{"mul", "s += a[i] * 2;"},
	{"int", "s += a[i] | 0;"},
	{"less", "if (a[i] < 9) s++;"},
	{"undefined", "if (a[i] === undefined) s += 1000; else s += 1;"},
	{"in", "if (i in a) s += a[i] * 2; else s += 1000;"},
	{"keep", "o.x = a[i]; if (typeof o.x !== 'number') s += '<' + show(o.x) + '>';"},
	{"copy", "to[i] = a[i];"},
	{"update", "a[i] += 1;"},
	{"over", "s += a[i] * 2; a[i] = i;"},
}

// numberElemsMode is a way to run a script.
type numberElemsMode struct {
	name string
	cfg  Config
	jit  func(c *testConfig)
}

// numberElemsModes are the tiers: the Go handler table, whose answers the
// others' are held to, the native handlers, the baseline tier alone, the
// optimizing tier alone and both.
var numberElemsModes = []numberElemsMode{
	{"table", Config{}.withNative(false), nil},
	{"native", Config{}.withNative(true), nil},
	{"baseline", Config{JIT: true}.withNative(true), func(c *testConfig) { c.jit.baselineTier, c.jit.baselineOnly = true, true }},
	{"optimizing", Config{JIT: true, JITNoBaseline: true}.withNative(true), func(c *testConfig) { c.jit.baselineTier, c.jit.baselineOnly = false, false }},
	{"tiers", Config{JIT: true}.withNative(true), func(c *testConfig) { c.jit.baselineTier, c.jit.baselineOnly = true, false }},
}

// numberElemsRun runs src in a runtime of m, noInline a function's name the
// code calls and does not inline, then warm, which is to compile work, and
// returns what last gives. In the optimizing tier alone, work must have
// code that is valid as last begins, and run in it.
func numberElemsRun(t *testing.T, m numberElemsMode, noInline, src, warm, last string) string {
	t.Helper()
	if m.jit != nil {
		setTestSwitch(t, m.jit)
		jitTestSwitch(t, func(jc *jitTestConfig) {
			jc.noInline = func(fn *bytecode.Function) bool { return fn.Name == noInline }
		})
	}
	r := newTestRuntime(t, m.cfg)
	defer r.Close()
	if m.cfg.JIT {
		jitDefaultsForTest(r)
	}
	other := keepRealm(t, r)
	otherRoot := r.NewRealmRoot(other)
	defer r.heap.ReleaseHostRoot(otherRoot)
	run := func(re *Realm, code string) Value {
		t.Helper()
		var v Value
		var err error
		if re == nil {
			v, err = r.Run(compileForTest(t, code))
		} else {
			v, err = r.RunIn(re, compileForTest(t, code))
		}
		if err != nil {
			t.Fatalf("%s: %s: %v", m.name, code, err)
		}
		return v
	}
	global := func(name string, v Value) {
		t.Helper()
		if err := r.SetProp(Obj(r.Global()), r.Intern(name), v); err != nil {
			t.Fatal(err)
		}
	}
	run(nil, numberElemsPrelude)
	makePut := keepValue(t, r, run(other, "(function (del) { return function (a, k, v) { if (v === del) delete a[k]; else a[k] = v; return 0; } })"))
	otherPut, err := r.Call(makePut, Undefined, []Value{run(nil, "DEL")})
	if err != nil {
		t.Fatal(err)
	}
	global("otherPut", otherPut)
	global("otherArray", run(other, "Array.prototype"))
	global("otherMake", run(other, numberElemsPrelude+"make"))
	del := run(nil, "DEL").Object()
	global("hostPut", r.NewFunction("hostPut", 3, func(r *Runtime, _ Value, args []Value) (Value, error) {
		if args[2].IsObject() && args[2].Object() == del {
			_, err := r.deleteProp(args[0].Object(), Atom(atomIndexTag|uint32(args[1].Number())), false)
			return Undefined, err
		}
		return Undefined, r.SetProp(args[0], Atom(atomIndexTag|uint32(args[1].Number())), args[2])
	}))
	run(nil, src)
	run(nil, warm)
	var before uint64
	if m.name == "optimizing" {
		e := jitGlobalClosureForTest(r, "work").closureCode.jitReg
		if e == nil || e.code == nil || e.invalid {
			t.Fatalf("work has no valid code after %s", warm)
		}
		before = numberElemsNative(r)
	}
	got := r.strGo(run(nil, last).String())
	if m.name == "optimizing" && numberElemsNative(r) == before {
		t.Errorf("%s: work did not run in its code", last)
	}
	return got
}

// numberElemsPhases runs f with native code taking the collector for idle,
// phase 0, and for marking, phase 1; under checkptr, whose runs are long,
// for marking alone (jitMarkingModes).
func numberElemsPhases(t *testing.T, f func(t *testing.T, phase int)) {
	for _, marking := range jitMarkingModes() {
		if marking {
			t.Run("marking", func(t *testing.T) {
				jitMarkingForTest(t)
				nativeMarking(t, true)
				t.Cleanup(func() { nativeMarking(t, false) })
				f(t, 1)
			})
		} else {
			t.Run("idle", func(t *testing.T) { f(t, 0) })
		}
	}
}

// numberElemsCheck runs src, warm and last in every tier, holds each answer
// to the Go handler table's and returns that.
func numberElemsCheck(t *testing.T, what, noInline, src, warm, last string) string {
	t.Helper()
	want := ""
	for _, m := range numberElemsModes {
		got := numberElemsRun(t, m, noInline, src, warm, last)
		if m.name == "table" {
			want = got
		} else if got != want {
			t.Errorf("%s, %s:\n%s\nwant the Go table's\n%s", what, m.name, got, want)
		}
	}
	return want
}

// numberElemsNative is how many runs of r's functions were native.
func numberElemsNative(r *Runtime) (n uint64) {
	for _, f := range r.JITReport() {
		if strings.HasPrefix(f.Name, "work") {
			n += f.Native
		}
	}
	return n
}

// numberElemsValues are what is stored in an element of an array of
// numbers a loop is reading: a string, undefined, nothing, the element
// deleted, an object, and two NaNs, the second out of a Float64Array with
// the very bits of a hole's word.
var numberElemsValues = []struct{ name, v string }{
	{"string", "'late'"}, {"undefined", "undefined"}, {"hole", "DEL"}, {"object", "{ valueOf: function () { return 7; } }"},
	{"nan", "NaN"}, {"hole's bits", fmt.Sprintf("new Float64Array(new BigUint64Array([%dn]).buffer)[0]", uint64(holeBits))},
}

// TestJITNumberElemsTurnUnderLoop stores what is no number in an element of
// an array of numbers from inside the loop that reads it, at one turn, in
// the loop's own frame, in a function its code inlined, in one it calls, in
// a getter, in another realm's function, in the host's and in a built-in:
// the element of the turn, the next one's and the last. The loop's frame is
// live as the element changes, its code compiled over runs that stored
// numbers there; what it does with each element after is the Go handler
// table's, in every tier, half of the values while the collector is idle and
// half while it marks, for arrays made in the four ways.
func TestJITNumberElemsTurnUnderLoop(t *testing.T) {
	t.Parallel()
	for wi, w := range numberElemsWays {
		for ui, u := range numberElemsUses {
			t.Run(w.name+"/"+u.name, func(t *testing.T) {
				t.Parallel()
				noInline := ""
				if w.name == "callee" {
					noInline = "put"
				}
				src := fmt.Sprintf(`function work(a, to, o, at, k, v) {
	var s = 0;
	for (var i = 0; i < a.length; i++) {
		if (i === at) { %s }
		%s
	}
	return s;
}
function warm(how) {
	for (var j = 0; j < 600; j++) work(make(how, 20), [], { x: 0.5 }, 9, 9 + j %% 11, 3.5);
}
function once(how, at, k, v) {
	var a = make(how, 20), to = [], o = { x: 0.5 };
	var s = work(a, to, o, at, k, v);
	return show(s) + " " + dump(a) + " " + dump(to) + " " + show(o.x);
}`, w.step, u.use)
				numberElemsPhases(t, func(t *testing.T, phase int) {
					for vi, v := range numberElemsValues {
						if (wi+ui+vi)%2 != phase {
							continue
						}
						how := (wi + ui + vi) % 4
						warm := fmt.Sprintf("warm(%d)", how)
						last := fmt.Sprintf("[once(%d, 9, 10, %s), once(%[1]d, 9, 9, %[2]s), once(%[1]d, 9, 19, %[2]s)].join(' | ')", how, v.v)
						numberElemsCheck(t, fmt.Sprintf("%s, arrays made way %d", v.name, how), noInline, src, warm, last)
					}
				})
			})
		}
	}
}

// TestJITHoleReadHeldInExitState reads a hole whose value the compiled code
// uses in arithmetic alone, where undefined is NaN, and holds otherwise only
// in the state of an exit: a branch it never saw taken, an object of another
// shape, a callee's throw, an invalidation of its code from a callee, the
// frame of an inlined function, its arguments, the last turn's value, an
// object and an array never made, a closure and a generator. What follows
// the exit shows the value: undefined, and NaN what was computed of it.
func TestJITHoleReadHeldInExitState(t *testing.T) {
	t.Parallel()
	const at = "if (i === at) out.push(show(x), show(y));"
	for ei, e := range []struct{ name, noInline, decl, body string }{
		{"branch", "", "", "var x = a[i], y = x * 2; s += y; " + at},
		{"shape", "", "", "var x = a[i], y = x * 2; s += y + (i === at ? odd : even).p; " + at},
		{"throw", "thrower", "function thrower(i, at) { if (i === at) throw new Error('t'); return 1; }",
			"var x = a[i], y = x * 2; s += y; try { s += thrower(i, at); } catch (e) { out.push(show(x), show(y)); }"},
		{"throw inlined", "", "function thrower(i, at) { if (i === at) throw new Error('t'); return 1; }",
			"var x = a[i], y = x * 2; s += y; try { s += thrower(i, at); } catch (e) { out.push(show(x), show(y)); }"},
		{"invalidation", "breaker", "function breaker(i, at) { if (i === at) { Array.prototype[40] = 1; delete Array.prototype[40]; } return 1; }",
			"var x = a[i], y = x * 2; s += y + breaker(i, at); " + at},
		{"inlined frame", "", "function inner(x, i, at, out) { var y = x * 2; " + at + " return y; }", "s += inner(a[i], i, at, out);"},
		{"arguments", "", "function inner(x, i, at, out) { 'use strict'; if (i === at) out.push(show(arguments[0]), show(arguments[0] * 2)); return x * 2; }", "s += inner(a[i], i, at, out);"},
		{"last turn", "", "", "var y = last * 2; s += y; if (i === at + 1) out.push(show(last), show(y)); last = a[i];"},
		{"object", "", "", "var b = { x: a[i] }, y = b.x * 2; s += y; if (i === at) out.push(show(b.x), show(y));"},
		// The exit makes the array, in which a hole's word would be a hole and
		// read as undefined all the same: in tells it from an element that is.
		{"array", "", "", "var b = [a[i], 1], y = b[0] * 2; s += y; if (i === at) out.push(show(0 in b && b[0]), show(y));"},
		{"closure", "", "", "let x = a[i], y = x * 2; s += y; if (i === at) { var h = function () { return x; }; out.push(show(h()), show(y)); }"},
		{"generator", "", "function* steps(a, at, out) { for (var i = 0; i < a.length; i++) { var x = a[i], y = x * 2; yield y; " + at + " } }",
			"if (i === 0) for (var g of steps(a, at, out)) s += g;"},
	} {
		t.Run(e.name, func(t *testing.T) {
			t.Parallel()
			src := e.decl + fmt.Sprintf(`
var even = { p: 1 }, odd = { q: 0, p: 2 };
function work(a, at, out) {
	var s = 0, last = 0;
	for (var i = 0; i < a.length; i++) { %s }
	return s;
}
function once(how, hole, at) {
	var a = make(how, 20), out = [];
	if (hole >= 0) delete a[hole];
	return show(work(a, at, out)) + " " + out.join();
}`, e.body)
			numberElemsPhases(t, func(t *testing.T, phase int) {
				// Over code that saw no hole but those of its arrays, and over
				// code that saw one at every turn.
				for si, seen := range []string{"-1", "j % 20"} {
					for hi, hole := range []int{7, 12} {
						how := (ei + si + 2*hi + phase) % 4
						warm := fmt.Sprintf("for (var j = 0; j < 600; j++) once(%d, %s, -1)", how, seen)
						got := numberElemsCheck(t, fmt.Sprintf("arrays made way %d, holes seen at %s, hole %d", how, seen, hole),
							e.noInline, src, warm, fmt.Sprintf("once(%d, %d, %[2]d)", how, hole))
						if want := "number:NaN undefined:undefined,number:NaN"; got != want {
							t.Errorf("arrays made way %d, hole %d: %s, want %s", how, hole, got, want)
						}
					}
				}
			})
		})
	}
}

// TestJITPrototypeElementUnderNumberLoop puts an element on what an array of
// numbers with holes inherits from, from inside the loop that reads the
// array: on Array.prototype, on Object.prototype and on another realm's
// Array.prototype, for an array of that realm, in the ways of
// numberElemsWays. The loop's frame is live, its code compiled while no
// prototype had elements. The holes it reads after are the prototype's
// element, a number, a string or what a getter returns, in arithmetic as in
// a copy.
func TestJITPrototypeElementUnderNumberLoop(t *testing.T) {
	t.Parallel()
	protos := []struct{ name, proto, made string }{
		{"Array.prototype", "Array.prototype", "make"},
		{"Object.prototype", "Object.prototype", "make"},
		{"another realm's", "otherArray", "otherMake"},
	}
	values := []string{"100.5", "'p'", "undefined", "GET"}
	for wi, w := range numberElemsWays {
		for ui, u := range numberElemsUses {
			t.Run(w.name+"/"+u.name, func(t *testing.T) {
				t.Parallel()
				noInline := ""
				if w.name == "callee" {
					noInline = "put"
				}
				src := fmt.Sprintf(`var GET = {};
function store(a, k, v) {
	if (v === GET) Object.defineProperty(a, k, { get: function () { return this.length + 0.25; }, configurable: true });
	else { %s }
}
function work(b, to, o, at, a, k, v) {
	var s = 0;
	for (var i = 0; i < b.length; i++) {
		if (i === at) store(a, k, v);
		%s
	}
	return s;
}
function warm(make, how) {
	for (var j = 0; j < 600; j++) {
		var b = make(how, 20);
		delete b[15];
		work(b, [], { x: 0.5 }, 9, [0.5, 1.5], 1, 3.5);
	}
}
function once(b, at, a, k, v) {
	delete b[15];
	var to = [], o = { x: 0.5 };
	var s = work(b, to, o, at, a, k, v);
	return show(s) + " " + dump(b) + " " + dump(to) + " " + show(o.x);
}`, w.step, strings.NewReplacer("a[i]", "b[i]", "in a", "in b").Replace(u.use))
				numberElemsPhases(t, func(t *testing.T, _ int) {
					for pi, p := range protos {
						how, v := (wi+ui+pi)%4, values[(wi+ui/3+pi)%4]
						warm := fmt.Sprintf("warm(%s, %d)", p.made, how)
						last := fmt.Sprintf("once(%s(%d, 20), 9, %s, 15, %s)", p.made, how, p.proto, v)
						numberElemsCheck(t, fmt.Sprintf("%s on %s, arrays made way %d", v, p.name, how), noInline, src, warm, last)
					}
				})
			})
		}
	}
}

// TestJITHoleWordIsNoNumbersWord holds NaNs with the bits of a hole's word,
// of its neighbours, of the other words that are no number's and of
// signalling NaNs apart from holes: read out of a Float64Array and out of a
// DataView, a NaN stays a number in an array, over a number and in a hole, in
// an object, in arithmetic, across an exit and in a comparison with undefined, and an
// array holds it where a hole beside it is absent and undefined.
func TestJITHoleWordIsNoNumbersWord(t *testing.T) {
	t.Parallel()
	hole := uint64(holeBits)
	var bits []string
	for _, b := range []uint64{hole, hole - 1, hole + 1, hole | 1<<32, hole &^ (1 << 63), tagBase, tagBase | 0xffff,
		0x7ff8000000000000, 0x7ff0000000000001, 0xfff0000000000001, 0xffffffffffffffff, 0x7fffffffffffffff} {
		bits = append(bits, fmt.Sprintf("%dn", b))
	}
	src := fmt.Sprintf(`
var bits = [%s];
var nans = new Float64Array(new BigUint64Array(bits).buffer), n = nans.length;
var nums = new Float64Array(n);
for (var i = 0; i < n; i++) nums[i] = i + 0.5;
function read(view, i) { return view.getFloat64(i * 8, true); }
function work(f, a, over, to, o, at, out) {
	var view = new DataView(f.buffer), undef = 0;
	for (var i = 0; i < f.length; i++) {
		var x = f[i], y = read(view, i), z = -x;
		a[2 * i] = x;
		over[i] = x;
		to[i] = y * 2;
		o.x = x;
		if (a[2 * i] === undefined) undef++;
		if (over[i] === undefined) undef++;
		if (o.x === undefined) undef++;
		if (to[i] === undefined) undef++;
		if (z === undefined) undef++;
		if (a[2 * i + 1] === undefined) undef += 100;
		var w = a[2 * i + 1] * 2;
		if (i === at) out.push(show(x), show(y), show(z), show(o.x), show(w), show(a[2 * i]), show(over[i]), show(a[2 * i + 1]));
	}
	return undef;
}
function warm() {
	for (var j = 0; j < 600; j++) work(nums, new Array(2 * n), make(0, n), new Array(n), { x: 0.5 }, -1, []);
}
function once(f, at) {
	var a = new Array(2 * n), over = make(0, n), to = new Array(n), o = { x: 0.5 }, out = [];
	var undef = work(f, a, over, to, o, at, out);
	return undef + " " + out.join() + " " + dump(a) + " " + dump(over) + " " + dump(to) + " " + a.indexOf(undefined) + a.includes(undefined) + a.indexOf(NaN) + a.includes(NaN);
}`, strings.Join(bits, ", "))
	n := len(bits)
	numberElemsPhases(t, func(t *testing.T, _ int) {
		for at := range n {
			got := numberElemsCheck(t, fmt.Sprintf("exit at %d", at), "", src, "warm()", fmt.Sprintf("once(nans, %d)", at))
			nan := "number:NaN,"
			want := fmt.Sprintf("%d %sundefined:undefined %d[%s] %d[%s] %[5]d[%[6]s] -1true-1true", n*100, strings.Repeat(nan, 7),
				2*n, strings.Repeat(nan+"hole,", n), n, strings.Repeat(nan, n))
			if got != want {
				t.Errorf("exit at %d:\n%s\nwant\n%s", at, got, want)
			}
		}
	})
}
