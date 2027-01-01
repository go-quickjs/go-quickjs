package vm

import (
	"fmt"
	"strings"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/heap"
)

// openWaitModes are what runs the scripts below: jit_openwait_test.go has more.
var openWaitModes = []openWaitMode{
	{name: "native", test: testConfig{native: switchOn}},
	{name: "table", test: testConfig{native: switchOff}},
	// What a function of the engine's has in Go's variables alone no collection finds.
	{name: "Go's stack unread", test: testConfig{noStackScan: true}},
}

type openWaitMode struct {
	name string
	jit  bool
	test testConfig
	// ready, for optimized code, which has the levels closed where it is under way, readies
	// a runtime. compiled asks after the scripts whether any of them ran in code of the mode's.
	ready    func(*Runtime)
	compiled func(*Runtime) bool
}

// openWaitSweep collects in a function whose own registers are all written.
const openWaitSweep = `let b = i, c = b + 1, d = c + 1, e = d + 1, f = e + 1, g = f + 1, h = g + 1, l = h + 1, m = l + 1, n = m + 1, o = n + 1, p = o + 1; sweep([b, c, d, e, f, g, h, l, m, n, o, p])`

// openWaitMade makes what the scripts give away.
const openWaitMade = `
// What made an array leaves its elements in registers that a function called next has,
// where it has not written them yet.
function wiped(a) { let b = a.length, c = b + 1, d = c + 1, e = d + 1, f = e + 1, g = f + 1, h = g + 1, k = h + 1, l = k + 1, m = l + 1, n = m + 1, o = n + 1, p = o + 1, q = p + 1; return [b, c, d, e, f, g, h, k, l, m, n, o, p, q].length ? a : 0 }
function pair(i) { return wiped([{ v: 'a' + i }, { v: 'b' + i }]) }
function bound(f) { return f.bind() }
function shown(v) { return Array.isArray(v) ? '[' + v.map(shown).join() + ']' : v && typeof v === 'object' ? '' + v.v : '' + v }
`

// An openWait runs scripts of a runtime of mode's whose function collect waits while
// another goroutine, whose script collects, has the runtime, once it is on: the collection
// is made, and the dead are overwritten. opens is whether collect is to find the levels
// below it open. Where it is not, collect itself collects, as sweep does everywhere.
type openWait struct {
	t     *testing.T
	r     *Runtime
	mode  openWaitMode
	on    bool
	opens bool

	marked Object // mark's
	class  Class
}

func newOpenWait(t *testing.T, mode openWaitMode, opens bool) *openWait {
	test := mode.test
	test.heapChecks = &heap.Checks{Poison: true}
	w := &openWait{t: t, mode: mode, opens: opens, r: newTestRuntime(t, Config{JIT: mode.jit, test: &test})}
	t.Cleanup(w.r.Close)
	if mode.ready != nil {
		mode.ready(w.r)
	}
	for name, fn := range map[string]HostFunc{
		"collect": func(_ *Runtime, _ Value, _ []Value, open bool) (Value, error) {
			w.wait(open)
			return Undefined, nil
		},
		"sweep": func(r *Runtime, _ Value, _ []Value, _ bool) (Value, error) {
			if w.on {
				collectBelow(r, r.heap.CollectMajor)
			}
			return Undefined, nil
		},
		// What it was given is there after the wait.
		"given": func(r *Runtime, _ Value, args []Value, open bool) (Value, error) {
			w.wait(open)
			v, err := r.GetProp(args[0], r.Intern("v"))
			if err == nil && (!v.IsString() || r.strGo(v.String()) == "") {
				err = fmt.Errorf("an element's v is %s", r.describe(v))
			}
			return args[0], err
		},
		"apply": w.apply,
		// Whether what mark was last given, and gives back, has been collected since.
		"mark": func(r *Runtime, _ Value, args []Value, _ bool) (Value, error) {
			w.marked = args[0].Object()
			w.class = headClass(r.head(w.marked))
			return args[0], nil
		},
		"marked": func(r *Runtime, _ Value, _ []Value, _ bool) (Value, error) {
			if headClass(r.head(w.marked)) != w.class {
				return Str(r.NewString("collected")), nil
			}
			return Str(r.NewString("there")), nil
		},
	} {
		if err := w.r.SetProp(Obj(w.r.Global()), w.r.Intern(name), w.r.NewHostFunction(name, 0, fn)); err != nil {
			t.Fatal(err)
		}
	}
	return w
}

func (w *openWait) wait(open bool) {
	if !w.on {
		return
	}
	if open != w.opens && (open || w.mode.ready == nil) {
		w.t.Errorf("the levels below are open: %t, want %t", open, w.opens)
	}
	if !open {
		w.r.heap.CollectMajor()
		return
	}
	w.r.HostCode(open)
	before := w.r.heap.MemoryStats().MajorGCs
	done := make(chan struct{})
	go func() {
		defer close(done)
		var g EntryGuard
		w.r.EnterGuard(true, &g, nil)
		defer g.Exit()
		w.r.GC()
		g.Complete()
	}()
	<-done
	if w.r.heap.MemoryStats().MajorGCs == before {
		w.t.Error("no collection was made in a wait")
	}
	if !w.r.HostBack(open) {
		w.t.Error("the function is said not to have had the runtime alone")
	}
}

// apply is the host's call of a function, with a this and an argument that two others make:
// the host has neither of them, so that what the call does not hold nobody does. A collection
// is due as it is made.
func (w *openWait) apply(r *Runtime, _ Value, args []Value, open bool) (Value, error) {
	this, err := r.Call(args[1], Undefined, nil)
	if err != nil {
		return Undefined, err
	}
	h := r.heap.PinValue(this.HeapValue())
	arg, err := r.Call(args[2], Undefined, nil)
	if err != nil {
		return Undefined, err
	}
	h.Set(r.heap, Undefined.HeapValue())
	r.HostCode(open)
	defer r.HostBack(open)
	var g EntryGuard
	r.EnterGuard(true, &g, nil)
	defer g.Exit()
	r.SayEntry(&g)
	if w.on {
		r.heap.RequestMajorGC()
		r.interruptCounter = 1
	}
	v, err := r.Call(args[0], this, []Value{arg})
	h.Set(r.heap, v.HeapValue()) // the end of the use may collect
	g.Complete()
	return v, err
}

// eval is what src comes to, a string, its jobs run after it.
func (w *openWait) eval(src string) string {
	w.t.Helper()
	var g EntryGuard
	w.r.EnterGuard(true, &g, nil)
	defer g.Exit()
	w.r.SayEntry(&g)
	v, err := w.r.Run(compileForTest(w.t, src))
	if err != nil {
		w.t.Fatal(err)
	}
	g.Complete()
	s := w.r.strGo(v.String())
	if err := w.r.DrainJobs(); err != nil {
		w.t.Fatal(err)
	}
	return s
}

// same calls each of the functions bodies of src, warm times and then a few, and with the
// waits on it has the same answers.
func (w *openWait) same(src string, warm int, bodies ...string) {
	w.t.Helper()
	if _, err := w.r.Run(compileForTest(w.t, openWaitMade+src+`
		function all(n) { let out = []; for (let f of [`+strings.Join(bodies, ", ")+`]) for (let i = 1; i <= n; i++) out.push(f.name, f(i)); return () => out.map(shown).join('|') }`)); err != nil {
		w.t.Fatal(err)
	}
	run := func(n int) string {
		w.eval(fmt.Sprintf("globalThis.show = all(%d); ''", n))
		return w.eval("show()")
	}
	run(warm)
	want := run(3)
	w.on = true
	if got := run(3); got != want || strings.Count(got, "|") != 6*len(bodies)-1 || strings.Contains(got, "|undefined") {
		w.t.Errorf("%s, want %s", got, want)
	}
	w.on = false
}

// openWaits are ways to the host's function, each as a function of i: those said to hold
// nothing and, closed, some that are not, whose collection is the function's own. What a
// script gave is out of its own variables as the function waits, so that what is there
// after the wait is what the engine's own functions have.
var openWaits = []struct {
	name, src string
	closed    bool
}{
	{name: "a call", src: `return (function (a) { let y = { v: 'y' + i }; collect(); return this.v + a.v + y.v }).call({ v: 't' + i }, { v: 'a' + i })`},
	{name: "a bound function", src: `return (function (a, b) { collect(); return this.v + a.v + b.v }).bind({ v: 't' + i }, { v: 'a' + i })({ v: 'b' + i })`},
	{name: "a bound function of a bound one", src: `return (function (a, b) { collect(); return this.v + a.v + b.v }).bind({ v: 't' + i }, { v: 'a' + i }).bind(0, { v: 'b' + i })()`},
	{name: "the host's, bound", src: `return given.bind(0, { v: 'a' + i })()`},
	{name: "a constructor", src: `class C { constructor(x) { this.x = { v: x }; x = 0; collect(); this.y = 'y' } } let c = new C('c' + i); return c.x.v + c.y`},
	{name: "a constructor, its object unread", src: `function F(x) { collect(); return x } return new F({ v: 'f' + i })`},
	{name: "a getter", src: `return ({ get a() { collect(); return this.b }, b: { v: 'b' + i } }).a`},
	{name: "a prototype's getter", src: `class C { get a() { collect(); return this.b } constructor() { this.b = { v: 'b' + i } } } return new C().a`},
	{name: "a getter far up", src: `class C { get a() { collect(); return this.b } } class D extends C {} class E extends D {} class F extends E { b = { v: 'b' + i } } return new F().a`},
	{name: "a primitive's getter", src: `let s = ''; for (let x of ['s' + i, i, i > 0, Symbol('y' + i), BigInt(i)]) { let p = Object.getPrototypeOf(x); Object.defineProperty(p, 'aa', { get() { 'use strict'; let y = { v: this.toString() }; SWEEP; collect(); return y }, configurable: true }); s += x.aa.v; delete p.aa } return s`},
	{name: "a length's getter", src: `return ({ get length() { collect(); return this.b }, b: { v: 'b' + i } }).length`},
	{name: "a global's getter", src: `Object.defineProperty(globalThis, 'aa', { get() { let y = { v: 'y' + i }; SWEEP; collect(); return y }, configurable: true }); let t = typeof aa + aa.v; delete globalThis.aa; return t`},
	{name: "a getter, bound, of a method", src: `let z = { v: 'o' + i }; Object.defineProperty(z, 'm', { get: bound(() => { z = 0; SWEEP; collect(); return function () { return this.v } }) }); return z.m()`},
	{name: "a getter, bound, of charCodeAt", src: `let z = { v: 'o' + i }, j = 0; Object.defineProperty(z, 'charCodeAt', { get: bound(() => { z = 0; SWEEP; collect(); return function () { return this.v } }) }); return z.charCodeAt(j)`},
	{name: "a getter that writes the argument, of a method", src: `return (function (z) { let args = arguments; Object.defineProperty(z, 'm', { get: bound(() => { args[0] = 0; SWEEP; collect(); return function () { return this.v } }) }); return z.m() })({ v: 'o' + i })`},
	{name: "a getter that writes the argument, of charCodeAt", src: `return (function (z) { let args = arguments, j = 0; Object.defineProperty(z, 'charCodeAt', { get: bound(() => { args[0] = 0; SWEEP; collect(); return function () { return this.v } }) }); return z.charCodeAt(j) })({ v: 'o' + i })`},
	{name: "forEach", src: `let out = ''; pair(i).forEach(function (x, j, a) { out += x.v; x = a[j] = 0; collect(); out += a.length + this.v }, { v: 't' + i }); return out`},
	{name: "forEach, bound", src: `let out = ''; pair(i).forEach(bound((x, j, a) => { out += x.v; x = a[j] = 0; collect(); out += a.length })); return out`},
	{name: "forEach, a string", src: `let out = ''; Array.prototype.forEach.call('ab' + i, (x, j, s) => { out += x; x = s = 0; collect() }); return out`},
	{name: "forEach, of a getter's", src: `let out = ''; [1, 2, 3].forEach(function () {}); pair(i).concat(Object.defineProperty([0], 0, { get() { SWEEP; return { v: 'g' + i } } })).forEach(function (x) { out += x.v; x = 0; collect() }, {}); return out`},
	{name: "forEach, the host's", src: `pair(i).forEach(given); return 'f' + i`},
	{name: "next", src: `return (function* (x) { let y = { v: 'y' + i }; collect(); yield x.v + y.v })({ v: 'x' + i }).next().value`},
	{name: "next, again", src: `let g = (function* (x) { let y = { v: 'y' + i }; yield 0; collect(); yield x.v + y.v })({ v: 'x' + i }); g.next(); return [g].pop(g = 0).next().value`},
	{name: "a loop over a generator", src: `let out = ''; for (let x of (function* (x) { let y = { v: 'y' + i }; collect(); yield y; collect(); yield x })({ v: 'x' + i })) { out += x.v; x = 0; collect() } return out`},
	{name: "a loop over a generator, its cursor alone", src: `let out = ''; for (let x of { [Symbol.iterator]: () => mark((function* () { yield 1; collect(); yield marked(); collect(); yield marked() })()) }) { SWEEP; out += x } return out`},
	{name: "Call", src: `return apply(function (a) { collect(); return this.v + a.v }, () => ({ v: 't' + i }), () => ({ v: 'a' + i }))`},
	{name: "Call of a leaf", src: `return [apply((a) => a, () => 0, () => ({ v: 'a' + i })), apply(function () { return this }, () => ({ v: 't' + i }), () => 0)]`},
	{name: "Call of a bound function", src: `return apply(function (a, b) { collect(); return this.v + a.v + b.v }.bind({ v: 't' + i }, { v: 'a' + i }), () => 0, () => ({ v: 'b' + i }))`},
	{name: "Call of the host's", src: `return apply(given, () => 0, () => ({ v: 'a' + i }))`},
	{name: "Call of forEach", src: `let out = ''; apply([].forEach, () => pair(i), () => (x) => { out += x.v; x = 0; collect() }); return out`},
	{name: "Call of next", src: `return apply((function* () {})().next, () => mark((function* () { let y = { v: 'y' + i }; collect(); yield y.v + marked() })()), () => 0).value`},
	{name: "Promise", src: `return [new Promise((f) => { let y = { v: 'y' + i }; collect(); f(y) })].map((p) => { let o = {}; p.then((y) => { o.v = y.v }); return o })[0]`},
	{name: "Promise, rejected by a throw", src: `let o = {}; new Promise((f, g) => { f = g = 0; collect(); throw { v: 'e' + i } }).catch((e) => { o.v = e.v }); return o`},
	{name: "then", src: `let o = {}; Promise.resolve({ v: 'a' + i }).then((x) => { let v = x.v; x = 0; collect(); return { v } }).then((x) => { o.v = x.v }); return o`, closed: true},
	{name: "await", src: `let o = {}; (async (x) => { await 0; collect(); o.v = x.v + (await { v: 'b' + i }).v })({ v: 'a' + i }); return o`, closed: true},
}

// A read by a name has the answer that Reflect.get has, whose walk is another, where the
// levels below are open and where they are not.
func TestReadByNameAsReflectGet(t *testing.T) {
	t.Parallel()
	const src = `(function (log) {
		'use strict';
		for (const k of ['aa', 'NaN', 'name', 'length']) Object.defineProperty(Object.prototype, k, { get() { return [k, this] }, configurable: true });
		class C { #a = 1; aa = 2; static name() {} static s = (o) => #a in o }
		class D extends C { get bb() { return this } }
		function F() {} function G() {} function H(a, b) {}
		delete G.name; delete G.length;
		const put = (o, value) => Object.defineProperty(o, 'aa', { value });
		const own = [
			{}, Object.create(null), [1, 2], put([1], 3), new String('abc'), F, G, H, C, D, (x) => x, F.bind(), new C, new D,
			new Uint8Array(3), put(new Float64Array(2), 4), new Map([[1, 2]]), /a/g, new Date(0), new Error('e'),
			(function () { return arguments })(1, 2), sloppy(1, 2), new Proxy({ aa: 5 }, {}), new Proxy([1], { get: (o, k) => k }),
			Object.defineProperty({}, 'aa', { set() {} }), Object.create({ aa: 6 }), parseFloat, Math, globalThis,
		];
		const all = [...own, ...own.map((o) => Object.create(o)), ...own.map((o) => Object.create(Object.create(Object.create(o))))];
		const same = (a, b) => Object.is(a, b) || Array.isArray(a) && Array.isArray(b) && a.length === b.length && a.every((x, i) => Object.is(x, b[i]));
		const answer = (f, o, k, p) => { try { return f(o, k, p) } catch (e) { return String(e) } }; // no spread: it is an apply
		let n = 0;
		for (const k of ['aa', 'bb', 'NaN', 'Infinity', 'name', 'length', 'prototype', 'caller', 'constructor', 'byteLength', 'size', 'description', 'toString', 'zz']) {
			// One site for all, and one for each.
			const made = () => new Function('o', 'return o.' + k), one = made();
			all.forEach((o, i) => {
				const want = answer(Reflect.get, o, k, o);
				for (const f of [one, made(), made()]) for (let j = 0; j < 2; j++, n++) {
					const got = answer(f, o);
					if (!same(got, want)) log(k + ' of object ' + i % own.length + ', ' + (i / own.length | 0) + ' above it: ' + String(got) + ', not ' + String(want));
				}
			});
			for (const p of ['', 'abc', 1, 1.5, true, Symbol('s'), 2n]) {
				const want = answer(Reflect.get, Object(p), k, p);
				for (const f of [one, made()]) for (let j = 0; j < 2; j++, n++) {
					const got = answer(f, p);
					if (!same(got, want)) log(k + ' of ' + String(p) + ': ' + String(got) + ', not ' + String(want));
				}
			}
		}
		return n;
	})`
	for _, native := range []testSwitch{switchOn, switchOff} {
		r := newTestRuntime(t, Config{test: &testConfig{native: native}})
		r.SetEvaluator(captureEvaluator)
		r.defMethod(r.global, "log", 1, func(r *Runtime, _ Value, args []Value) (Value, error) {
			t.Error(r.strGo(args[0].String()))
			return Undefined, nil
		})
		for name, src := range map[string]string{
			"open":   "function sloppy() { return arguments } String((" + src + ")(log))",
			"closed": "function sloppy() { return arguments } String([log].map(" + src + ")[0])",
		} {
			var g EntryGuard
			r.EnterGuard(true, &g, nil)
			r.SayEntry(&g)
			v, err := r.Run(compileForTest(t, src))
			if err != nil {
				t.Fatal(name, err)
			}
			if got, want := r.strGo(v.String()), fmt.Sprint(14*(3*29*6+7*4)); got != want {
				t.Errorf("%s: %s reads, want %s", name, got, want)
			}
			// What no script reads by these ways: a string's length, which has an
			// operation of its own, and a name of the engine's.
			o := r.NewObject()
			r.objSetOwnRaw(o, atomHostSlot, True, propPrivate)
			for _, c := range []struct {
				v   Value
				key Atom
			}{{Str(r.NewString("abc")), atomLength}, {Obj(o), atomHostSlot}} {
				want, _ := r.getValueProp(c.v, c.key)
				below := r.below
				r.below = belowOpen
				got, err := r.siteValueProp(c.v, c.key)
				r.below = below
				if err != nil || !got.sameBits(want) {
					t.Errorf("%s: %s is %s (%v), want %s", name, r.atoms.name(c.key), r.describe(got), err, r.describe(want))
				}
			}
			g.Complete()
			g.Exit()
		}
	}
}

// While a function of the host's waits for another goroutine, whose script collects, the
// collection is made, and lets go of nothing that what called the function goes on with.
func TestWhatWaitsOpenLosesNothing(t *testing.T) {
	t.Parallel()
	for _, mode := range openWaitModes {
		if mode.test.native == switchOn && !regNativeBuilt {
			continue
		}
		for _, c := range openWaits {
			t.Run(mode.name+"/"+c.name, func(t *testing.T) {
				t.Parallel()
				w := newOpenWait(t, mode, !c.closed)
				w.same("function body(i) { "+strings.ReplaceAll(c.src, "SWEEP", openWaitSweep)+" }", 30, "body")
				if mode.compiled != nil && !mode.compiled(w.r) {
					countErrorf(t, "no code of the mode's ran: %+v", w.r.JITStats())
				}
			})
		}
	}
}
