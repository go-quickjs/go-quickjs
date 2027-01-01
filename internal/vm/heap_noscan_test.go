package vm

import (
	"bytes"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
	"github.com/go-quickjs/go-quickjs/internal/heap"
)

// Tests of what Go code holds over a call that runs script, where a
// collection finds it on the goroutine's stack and where none reads that
// (nothingHeld).

func init() {
	holdsNothing["/internal/vm.runAsHost"] = true
	holdsNothing["/internal/vm.askMayCollect"] = true
}

// hostProgram is a program for runAsHost and what came of it: got is its
// value where that is a string.
type hostProgram struct {
	code *bytecode.Function
	got  string
	err  error
	done chan struct{}
}

// runAsHost runs a program and the jobs it queued as a host does: from code that
// has no reference of the runtime's, which a test's own function may.
func runAsHost(r *Runtime, fn *hostProgram) {
	defer close(fn.done)
	v, err := r.Run(fn.code)
	if err == nil {
		if v.IsString() {
			fn.got = r.strGo(v.String())
		}
		err = r.DrainJobs()
	}
	fn.err = err
}

// hostRun is runAsHost of src, on a goroutine of its own so that no function
// of a test is under way.
func hostRun(t *testing.T, r *Runtime, src string) (string, error) {
	t.Helper()
	fn := &hostProgram{code: compileForTest(t, src), done: make(chan struct{})}
	go runAsHost(r, fn)
	<-fn.done
	return fn.got, fn.err
}

// A built-in's call of its callback that collects before it is made, where nothing reads the
// goroutine's stack, lets go of nothing that it gives: an element that a getter made is in
// no array, and the function bound is the callback's alone.
func TestCollectionAtACallbackHasWhatItIsGiven(t *testing.T) {
	t.Parallel()
	for _, native := range []testSwitch{switchOff, switchOn} {
		if native == switchOn && !regNativeBuilt {
			continue
		}
		r := newTestRuntime(t, Config{test: &testConfig{native: native, noStackScan: true, heapChecks: &heap.Checks{Poison: true}}})
		defer r.Close()
		if err := r.SetProp(Obj(r.Global()), r.Intern("due"), r.NewFunction("due", 0, func(r *Runtime, _ Value, _ []Value) (Value, error) {
			r.heap.RequestMajorGC()
			r.interruptCounter = 1 // the next call's check
			return Undefined, nil
		})); err != nil {
			t.Fatal(err)
		}
		before := r.heap.MemoryStats().MajorGCs
		got, err := hostRun(t, r, `
			let out = "", list = [0, 0, 0];
			for (let i = 0; i < 3; i++) Object.defineProperty(list, i, { get() { let v = { v: "made" + i }; due(); return v } });
			for (let n = 0; n < 20; n++) { out = ""; list.forEach(function (x) { out += this.v + x.v + " " }, { v: "this " }) }
			out`)
		if want := "this made0 this made1 this made2 "; err != nil || got != want {
			t.Errorf("native handlers %v: %q, %v, want %q", native, got, err, want)
		}
		if n := r.heap.MemoryStats().MajorGCs - before; n < 57 {
			t.Errorf("native handlers %v: %d collections, want one at each of 57 calls, those of all lists but the first", native, n)
		}
	}
}

// heldHelpers are what heldPrograms' expressions call: functions that
// allocate, so that a collection comes while the operator that called them
// waits, and values whose conversions, getters and iterators do.
const heldHelpers = `
	var keep = [];
	function W() { let a = []; for (let i = 0; i < 12; i++) a.push({ i, s: "fill" + i }); return a.length }
	function S(i) { W(); return "s" + i }
	function T(i) { return { toString() { W(); return "t" + i } } }
	function N(i) { return { valueOf() { W(); return i + 0.5 } } }
	function B(i) { return { valueOf() { W(); return BigInt(i + 1) << 70n } } }
	function H() {}
	function J(...a) { W(); return a.join() }
	function K(i) { return { ["t" + (i + 1)]: S(i) } }
	function O(i) { return { get x() { return S(i) }, set ["t" + i](v) { W(); keep.push(v) } } }
	function G(i) { return { get a() { return S(i) }, get b() { W(); return "g" + i }, c: S(i) } }
	function I(i) { let n = 0; return { [Symbol.iterator]() { return { next() { W(); return { get done() { W(); return n > 2 }, get value() { W(); return "it" + i + n++ } } } } } } }
	function P(o) { return new Proxy(o, {
		get(t, k, r) { W(); const v = Reflect.get(t, k, r); return typeof v == "string" ? v + S(1) : v },
		set(t, k, v, r) { W(); return Reflect.set(t, k, v) },
		has(t, k) { W(); return Reflect.has(t, k) },
		deleteProperty(t, k) { W(); return Reflect.deleteProperty(t, k) },
		apply(t, self, a) { W(); return Reflect.apply(t, self, a) + S(2) },
		construct(t, a, n) { W(); return Reflect.construct(t, a, n) },
		getPrototypeOf(t) { W(); return Reflect.getPrototypeOf(t) } }) }
`

// heldPrograms has an expression for each operation that Go does with script
// inside it: the operators' conversions, property access, the calls,
// iteration, classes, and a few built-ins. i is 0 to 5.
var heldPrograms = [][2]string{
	{"add", `T(i) + T(i+1)`},
	{"template", "`${T(i)}-${T(i+1)}`"},
	{"concat", `"" + T(i) + T(i+1) + T(i+2)`},
	{"arithmetic", `[N(i) * N(i+1), N(i) - N(i+1), N(i) / N(i+1), N(i) % N(i+1), N(i) ** N(2), N(i) | N(i+7), N(i) << N(1), N(i) >>> N(1)].join()`},
	{"bigint", `String(B(i) * B(i+1)) + String(B(i) - B(i+3)) + String(B(i+5) / B(i)) + String(-B(i)) + String(~B(i))`},
	{"index", `K(i)[T(i+1)]`},
	{"compare", `[T(i) < T(i+1), T(i) == "t" + i, N(i) <= N(i), B(i) >= B(i+1), T(i) != T(i)].join()`},
	{"increment", `(() => { const o = { [T(i)]: B(i) }; o[T(i)]++; const p = { v: B(i) }; --p.v; return String(o["t" + i]) + p.v })()`},
	{"setter", `(O(i)[T(i)] = S(i+1)) + O(i).x`},
	{"get and set", `(() => { const o = { get a() { W(); return S(i) }, set a(v) { W(); this.b = v + S(i) } }; o.a += T(i); o.a ??= 1; o.a &&= T(i); return o.b })()`},
	{"keyed update", `(() => { const o = { ["t" + i]: "v" }; o[T(i)] += S(i) + T(i+1); return JSON.stringify(o) })()`},
	{"array spread", `[...I(i), S(i), ...I(i+1)].join()`},
	{"call spread", `J(...I(i), S(i), ...I(i+1))`},
	{"new spread", `new (function F(...a) { W(); this.a = a.join() })(...I(i), S(i), ...I(i+1)).a`},
	{"object spread", `JSON.stringify({ ...G(i), z: S(i), ...G(i+1) })`},
	{"destructuring", `(() => { const { a, ...r } = G(i); const [p, q = S(i), ...s] = I(i); return a + JSON.stringify(r) + p + q + s })()`},
	{"destructuring keys", `(() => { const o = {}; [o[T(i)], o[T(i+1)]] = I(i); ({ [T(i)]: o[T(i+3)] } = { ["t" + i]: S(i) }); return JSON.stringify(o) })()`},
	{"destructured parameters", `(({ a, b = S(i) }, [c, ...d], e = T(i)) => a + b + c + d + e)(G(i), I(i))`},
	{"for of", `(() => { let s = ""; for (const x of I(i)) { s += x + S(i); if (s.length > 12) break } return s })()`},
	{"for in", `(() => { let s = ""; const o = G(i); for (const k in o) { W(); delete o.c; s += k + o[k] } return s })()`},
	{"in", `(T(i) in G(i)) + S(i) + ("a" in P(G(i)))`},
	{"instanceof", `(new (class { static [Symbol.hasInstance]() { W(); return true } }) instanceof H) + S(i) + (P({}) instanceof Object)`},
	{"delete", `(() => { const o = P({ ["t" + i]: 1, z: S(i) }); delete o[T(i)]; return Object.keys(o).join() + o.z })()`},
	{"class", `(() => { class A { constructor() { this.v = S(i) } } class B extends A { [T(i)] = S(i+2); constructor(...a) { super(...a) } } return JSON.stringify(new B(...I(i))) })()`},
	{"class elements", `(() => { class A { static [T(i)] = S(i); static #p = S(i+1); static { W(); this.q = this.#p + S(i) } get [T(i+1)]() { return S(i) } [T(i+2)]() { return S(i) } } const a = new A; return A["t" + i] + A.q + a["t" + (i + 1)] + a["t" + (i + 2)]() })()`},
	{"derived", `(() => { class A { x = S(i); constructor(a) { this.a = a + T(i) } } class B extends A { y = this.a + S(i+1) } class C extends B { constructor(...a) { W(); super(a + S(i)); this.z = T(i) + "" } } return JSON.stringify(new C(S(i))) })()`},
	{"super", `(() => { class A { get v() { W(); return this.q + S(i) } set v(x) { W(); this.q = x } m(a) { W(); return a + this.q } } class B extends A { t() { super.v = S(i+1); return super.v + super.m(T(i)) + super[T(i)] } } return new B().t() })()`},
	{"new", `new (function F(a, b) { this.s = a + b })(T(i), S(i)).s`},
	{"new of a proxy", `new (P(function F(a) { W(); this.s = a }))(S(i)).s`},
	{"accessors", `(() => { const o = { get [T(i)]() { return S(i) }, set [T(i)](v) {}, [T(i+1)]() { return 1 } }; return Object.keys(o).join() + o["t" + i] })()`},
	{"proxy", `(() => { const p = new Proxy({ a: S(i) }, { get(t, k, r) { W(); return Reflect.get(t, k, r) + S(i) }, ownKeys(t) { W(); return ["a", "b" + i] }, getOwnPropertyDescriptor(t, k) { W(); return { value: S(i), enumerable: true, configurable: true } } }); let s = p["q" + i] + p.a; for (const k in p) s += k; return s + JSON.stringify({ ...p }) })()`},
	{"calls", `J.call(T(i), S(i), S(i+1)) + J.apply(null, [S(i), ...I(i)]) + J.bind(null, S(i))(S(i+2)) + P(J)(S(i))`},
	{"arguments", `(function (a, b) { arguments[0] = S(i); W(); return a + b + arguments.length + [].join.call(arguments) })(T(i), S(i+1), S(i+2))`},
	{"default parameters", `((a, b = a + S(i), c = b + T(i)) => a + b + c)(S(i))`},
	{"tail call", `(function f(n, s) { "use strict"; return n ? f(n - 1, s + S(n)) : s + T(i) })(4, "")`},
	{"generator", `[...(function* () { const a = S(i); yield a + (yield T(i)); yield* I(i); })()].join()`},
	{"generator return", `(() => { const g = (function* () { try { yield S(i); yield T(i) } finally { W(); yield S(i+1) } })(); return g.next().value + g.return(S(i)).value + g.next().value })()`},
	{"tagged", "((s, ...v) => s.join() + v.map(String).join())`x${T(i)}y${S(i)}`"},
	{"eval", `eval("S(i) + T(i)")`},
	{"function", `new Function("a", "S", "return a + S(1)")(S(i), S)`},
	{"with", `(function () { with (P({ q: S(i), S })) { return q + S(i) } })()`},
	{"finally", `(() => { let s = ""; try { try { s += S(i); throw T(i) } finally { s += S(i+1) } } catch (e) { W(); s += e } return s })()`},
	{"date", `String(new Date(T(i)).getTime()) + S(i) + new Date(N(i), N(1), N(2)).getDate()`},
	{"array methods", `[3, 1, 2].map(x => S(x) + i).sort((a, b) => { W(); return a < b ? 1 : -1 }).reduce((a, x) => { W(); return a + x }, T(i)) + Array.from(I(i), x => { W(); return x + "f" }) + [T(i), T(i+1)].join() + [S(i)].concat([T(i)])`},
	{"string methods", `"abcabc".replace(/b(c)/g, (m, c) => { W(); return c + S(i) }).padStart(N(20), T(i)) + "a-b".split(T(i)) + "x".concat(T(i), T(i+1))`},
	{"json", `JSON.stringify({ a: { toJSON() { W(); return S(i) } }, b: [T(i)] }, (k, v) => { W(); return v }) + JSON.stringify(JSON.parse('{"a":[1,{"b":2}]}', (k, v) => { W(); return typeof v == "number" ? S(v) : v }))`},
	{"maps", `(() => { const m = new Map([[S(i), T(i)], ["k", S(1)]]); let s = ""; m.forEach((v, k) => { W(); s += k + v }); return s + [...new Set(I(i))].join() + JSON.stringify(Object.groupBy(I(i), x => { W(); return x[0] })) })()`},
	{"object statics", `JSON.stringify(Object.assign({}, G(i), P(G(i+1)))) + JSON.stringify(Object.fromEntries([[T(i), S(i)], [T(i+1), S(i+1)]])) + Object.entries(G(i))`},
	{"reflect", `Reflect.construct(function () { W(); this.a = S(i) + arguments[0] }, [T(i)]).a + Reflect.ownKeys(P(G(i))) + Reflect.get(G(i), T(i))`},
	{"regexp", `(() => { const r = /t(\d)/y; r.lastIndex = { valueOf() { W(); return 0 } }; const m = r.exec(T(i)); class R extends RegExp { exec(s) { W(); return super.exec(s) } } return m + "a1b2".replace(new R("\\d", "g"), x => S(x)) })()`},
	{"typed arrays", `new Float64Array([N(i), N(i+1)]).map(x => { W(); return x * 2 }).join() + Uint8Array.from(I(i), x => { W(); return x.length }) + new Int8Array([3, 1, 2]).sort((a, b) => { W(); return a - b })`},
}

// heldRun is the program that evaluates an expression of heldPrograms for
// each i.
func heldRun(expr string) string {
	return heldHelpers + `let out = [];
		for (let i = 0; i < 6; i++) { try { out.push(` + expr + `) } catch (e) { out.push(String(e)) } }
		out.join("|")`
}

// TestHandlersHoldWhatTheyRead has the operators, the calls and the built-ins
// that have script run while they hold a value collect as often as they can,
// what is dead overwritten: where the goroutine's stack is read, that finds
// what they hold; where it is not, none is made for as long as one of them
// waits. The result is that of a run with no stress.
func TestHandlersHoldWhatTheyRead(t *testing.T) {
	t.Parallel()
	for _, p := range heldPrograms {
		t.Run(p[0], func(t *testing.T) {
			t.Parallel()
			run := func(c *testConfig, native bool) string {
				r := newTestRuntime(t, Config{test: c}.withNative(native))
				r.SetEvaluator(captureEvaluator)
				got, err := hostRun(t, r, heldRun(p[1]))
				if err != nil {
					t.Fatal(err)
				}
				return got
			}
			want := run(&testConfig{}, false)
			if strings.Contains(want, "Error") {
				t.Fatalf("the program throws: %s", want)
			}
			for _, noScan := range []bool{false, true} {
				for _, stress := range []heap.Stress{heap.StressMinor, heap.StressMajor} {
					for _, native := range nativeModes {
						got := run(&testConfig{
							noStackScan: noScan, heapChecks: &heap.Checks{Stress: stress, Poison: true},
						}, native)
						if got != want {
							t.Errorf("stack read %v, stress %v, native handlers %v:\ngot  %.300s\nwant %.300s", !noScan, stress, native, got, want)
						}
					}
				}
			}
		})
	}
}

// TestCollectsWithoutTheScan counts the collections of programs that call no
// built-in but forEach, whose functions are all known to hold nothing: where no
// collection reads the goroutine's stack, these are what keeps a script's
// memory bounded.
func TestCollectsWithoutTheScan(t *testing.T) {
	t.Parallel()
	const work = `function W() { let a; for (let i = 0; i < 10; i++) a = { i }; return a.i }`
	for _, p := range [][2]string{
		{"loop", `for (let i = 0; i < 300; i++) ({ i })`},
		{"calls", `for (let i = 0; i < 30; i++) W()`},
		{"deep calls", `function f(n) { return n ? f(n - 1) + W() : 0 } f(30)`},
		{"deep calls of Go", `(function f(n) { [n].forEach(n => { W(); if (n) f(n - 1) }) })(80)`}, // some hundreds under way
		{"closures", `(() => { let k = 0; const g = () => { k += W() }; for (let i = 0; i < 30; i++) g(); return k })()`},
		{"methods", `class A { m() { return W() } static s() { return new A().m() } } for (let i = 0; i < 30; i++) A.s()`},
		{"constructors", `class A { constructor() { this.x = W() } } for (let i = 0; i < 30; i++) new A`},
		{"fields", `class A { x = W(); #y = W() } for (let i = 0; i < 15; i++) new A`},
		{"rest parameters", `function v(...a) { W(); return a.length + arguments.length } for (let i = 0; i < 30; i++) v(1, {}, [], 4)`},
		{"bound", `const v = (function () { return W() }).bind({}); for (let i = 0; i < 30; i++) v(1)`},
		{"exceptions", `for (let i = 0; i < 15; i++) try { W(); throw {} } catch (e) { W() }`},
		{"asm.js", `const m = (function (g, f) { "use asm"; var w = f.w;
			function inner(n) { n = n | 0; while (n) { w(); n = (n - 1) | 0 } }
			function run(n) { n = n | 0; while (n) { inner(3); w(); n = (n - 1) | 0 } }
			return { run: run } })(globalThis, { w: W }); m.run(10)`},
		{"async", `(async () => { for (let i = 0; i < 30; i++) { W(); await i } })()`},
		{"jobs", `let n = 0; (function f() { W(); if (++n < 30) Promise.resolve().then(f) })()`},
	} {
		t.Run(p[0], func(t *testing.T) {
			t.Parallel()
			for _, native := range nativeModes {
				r := newTestRuntime(t, Config{test: &testConfig{
					noStackScan: true, heapChecks: &heap.Checks{Stress: heap.StressMajor, Poison: true},
				}}.withNative(native))
				before := r.heap.MemoryStats().MajorGCs
				if _, err := hostRun(t, r, work+p[1]); err != nil {
					t.Fatal(err)
				}
				if n := r.heap.MemoryStats().MajorGCs - before; n < 200 {
					t.Errorf("native handlers %v: %d collections, want 200 and more", native, n)
				}
			}
		})
	}
}

// TestUnknownFunctionHoldsCollections has a Go function that nothing is
// known of keep an object in a variable over a call of script: where no
// collection reads the goroutine's stack none is made until it has returned, however
// many calls are under way above it.
func TestUnknownFunctionHoldsCollections(t *testing.T) {
	t.Parallel()
	for _, noScan := range []bool{false, true} {
		for _, native := range nativeModes {
			r := newTestRuntime(t, Config{test: &testConfig{
				noStackScan: noScan, heapChecks: &heap.Checks{Stress: heap.StressMajor, Poison: true},
			}}.withNative(native))
			majors := func() uint64 { return uint64(r.heap.MemoryStats().MajorGCs) }
			var during uint64
			hold := r.NewFunction("hold", 1, func(r *Runtime, _ Value, args []Value) (Value, error) {
				s := r.NewString("held by a variable alone")
				before := majors()
				if _, err := r.call(args[0], Undefined, nil); err != nil {
					return Undefined, err
				}
				r.GC()
				during += majors() - before
				return Str(s), nil
			})
			if err := r.SetProp(Obj(r.Global()), r.Intern("hold"), hold); err != nil {
				t.Fatal(err)
			}
			before := majors()
			got, err := hostRun(t, r, `
				function churn() { let a; for (let i = 0; i < 300; i++) a = [{ i }, "s" + i]; return a.length }
				function deep(n) { [n].forEach(n => { for (let i = 0; i < 3; i++) ({ i }); if (n) deep(n - 1) }) }
				const kept = hold(churn);
				churn();
				kept + hold(() => deep(80))`)
			if err != nil {
				t.Fatal(err)
			}
			if got != strings.Repeat("held by a variable alone", 2) {
				t.Errorf("stack read %v, native handlers %v: got %q", !noScan, native, got)
			}
			if noScan && during != 0 {
				t.Errorf("native handlers %v: %d collections while a function nothing is known of was under way", native, during)
			}
			if !noScan && during == 0 {
				t.Errorf("native handlers %v: no collection in the function's call, where the stack is read", native)
			}
			if all := majors() - before; all < during+200 {
				t.Errorf("stack read %v, native handlers %v: %d collections, %d of them in the function's call; want 200 and more after it", !noScan, native, all, during)
			}
		}
	}
}

// TestEntryOfAnotherGoroutineHolds asks on a goroutine that has not made the
// entry under way, whose own calls say nothing of the entry's.
func TestEntryOfAnotherGoroutineHolds(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{test: &testConfig{noStackScan: true}})
	ask := func() bool {
		may := make(chan bool)
		go askMayCollect(r, may)
		return <-may
	}
	if !ask() {
		t.Error("no collection with nothing under way")
	}
	g := r.EnterEntry(true, nil)
	if ask() {
		t.Error("a collection on another goroutine than the entry's")
	}
	g.Complete()
	g.Exit()
	if !ask() {
		t.Error("no collection once the entry has ended")
	}
}

func askMayCollect(r *Runtime, may chan<- bool) { may <- r.mayCollect() }

// TestHoldsNothingNamesFunctions looks for each function holdsNothing names in
// the source, under the name Go gives it: one that was renamed would hold
// collections off and no other test say so. And it asks Go what it names the
// closure of a host's function.
func TestHoldsNothingNamesFunctions(t *testing.T) {
	t.Parallel()
	if name := strings.TrimPrefix(goFuncName(hostFunc[struct{}](nil)), enginePath); !holdsNothing[name] {
		t.Errorf("%s is the closure of a host's function and is not known to hold nothing", name)
	}
	declared, kept := map[string]bool{}, map[string]bool{} // kept: as functions of their own
	for dir, prefix := range map[string]string{".": "/internal/vm.", "../..": "."} {
		// What does not parse is a newer Go's (buffers_go127.go).
		pkgs, _ := parser.ParseDir(token.NewFileSet(), dir, func(fs.FileInfo) bool { return true }, parser.SkipObjectResolution|parser.ParseComments)
		for _, pkg := range pkgs {
			for _, file := range pkg.Files {
				for _, d := range file.Decls {
					if fn, ok := d.(*ast.FuncDecl); ok {
						name := prefix + goName(fn)
						declared[name] = true
						if fn.Doc != nil && slices.ContainsFunc(fn.Doc.List, func(c *ast.Comment) bool { return c.Text == "//go:noinline" }) {
							kept[name] = true
						}
					}
				}
			}
		}
	}
	list, err := os.ReadFile("heap_noscan.go")
	if err != nil {
		t.Fatal(err)
	}
	closure := regexp.MustCompile(`(\.func\d+|\.\d+)+$`)
	inlined := regexp.MustCompile(`^(/internal/vm\.)\w+\.`)
	for name := range holdsNothing {
		// A closure has the name of the function it is in, and one of a
		// function inlined there both.
		outer := closure.ReplaceAllString(name, "")
		if !declared[outer] && !(outer != name && (declared[inlined.ReplaceAllString(outer, "$1")] || strings.HasPrefix(name, "/internal/vm.init."))) {
			t.Errorf("%s: no such function in %s", name, path.Join(enginePath, "internal/vm"))
		}
		// Inlined, a function gives its closures other names, by the version of
		// Go. Those listed by their value (listHoldsNothing) have the name that
		// Go gives them, whatever that is.
		if outer != name && bytes.Contains(list, []byte(strconv.Quote(name))) && !kept[outer] {
			t.Errorf("%s: %s is not marked go:noinline, without which its closure may have another name", name, outer)
		}
	}
}

// goName is the name of fn in a list of calls, without its package.
func goName(fn *ast.FuncDecl) string {
	name := fn.Name.Name
	if fn.Type.TypeParams != nil {
		name += "[...]"
	}
	if fn.Recv == nil {
		return name
	}
	switch t := fn.Recv.List[0].Type.(type) {
	case *ast.StarExpr:
		if id, ok := t.X.(*ast.Ident); ok {
			return "(*" + id.Name + ")." + name
		}
	case *ast.Ident:
		return t.Name + "." + name
	}
	return name
}

// TestEntryAllocatesNothingWithoutTheScan: an entry where no stack is read asks which
// function of the public API makes it, of Go once for each place of a call.
func TestEntryAllocatesNothingWithoutTheScan(t *testing.T) {
	// Serial: counts the process's allocations (testing.AllocsPerRun), Go's alone: the
	// names are of Go's functions. No entry makes a collection, whatever the process's
	// settings: one allocates.
	checks := heapChecksDefault
	checks.Stress, checks.Every = 0, 0
	r := newTestRuntime(t, Config{test: &testConfig{noStackScan: true, heapChecks: &checks, heapSteps: &heap.StepMode{On: true}}})
	enter := func() {
		var g EntryGuard
		r.EnterGuard(true, &g, nil)
		defer g.Exit()
		g.Complete()
	}
	if n := testing.AllocsPerRun(100, enter); n != 0 {
		t.Errorf("an entry makes %v objects on Go's heap, want none", n)
	}
	outer := r.EnterEntry(true, nil)
	defer outer.Exit()
	if n := testing.AllocsPerRun(100, enter); n != 0 {
		t.Errorf("one inside another makes %v objects on Go's heap, want none", n)
	}
	outer.Complete()
}

// TestHostCallCollectsWithoutTheScan: a host's function that makes values, and calls
// script, for as long as it likes. Every function of the engine's between an entry
// and the collection, and those that end one, are to be known to hold nothing: where
// one is not, collections are held off until the host's function returns.
func TestHostCallCollectsWithoutTheScan(t *testing.T) {
	t.Parallel()
	for _, native := range nativeModes {
		r := newTestRuntime(t, Config{test: &testConfig{
			noStackScan: true, heapChecks: &heap.Checks{Stress: heap.StressMajor, Poison: true},
		}}.withNative(native))
		majors := func() uint64 { return uint64(r.heap.MemoryStats().MajorGCs) }
		var values, calls uint64
		host := r.NewHostFunction("host", 1, func(r *Runtime, _ Value, args []Value, open bool) (Value, error) {
			r.HostCode(open)
			defer r.HostBack(open)
			from := majors()
			for range 20 {
				makeAsHost(r)
			}
			values = majors() - from
			from = majors()
			for range 20 {
				if err := callAsHost(r, args[0]); err != nil {
					return Undefined, err
				}
			}
			calls = majors() - from
			return Undefined, nil
		})
		if err := r.SetProp(Obj(r.Global()), r.Intern("host"), host); err != nil {
			t.Fatal(err)
		}
		for _, src := range []string{
			"host(() => { [1]; [2] })",
			"(function () { return host(() => { [1]; [2] }) })()",
			"(async () => { await 1; host(() => { [1]; [2] }) })()",
		} {
			values, calls = 0, 0
			if err := runProgramAsHost(r, compileForTest(t, src)); err != nil {
				t.Fatal(err)
			}
			if values < 20 || calls < 40 {
				t.Errorf("native handlers %v, %s: %d collections for 20 values and %d for 20 calls, want one and two for each", native, src, values, calls)
			}
		}
	}
}

// TestPollCollectsWhereACollectionMayBeMade: a poll makes the collection that is due, also
// of a heap that is spent, but where no collection reads the goroutine's stack none while a
// function is under way that may hold a reference in a variable.
func TestPollCollectsWhereACollectionMayBeMade(t *testing.T) {
	t.Parallel()
	for _, noScan := range []bool{false, true} {
		t.Run(fmt.Sprintf("stack read=%t", !noScan), func(t *testing.T) {
			t.Parallel()
			r := newTestRuntime(t, Config{HeapHooks: &heap.ReserveHooks{MaxCageBytes: 16 << 20}, test: &testConfig{
				noStackScan: noScan, heapSteps: &heap.StepMode{}, heapChecks: &heap.Checks{Poison: true},
			}})
			spend := func() {
				for !r.heap.Spent() {
					r.NewString(strings.Repeat("s", 1000))
				}
			}
			var due, spent int
			hold := r.NewFunction("hold", 0, func(r *Runtime, _ Value, _ []Value) (Value, error) {
				s := r.NewString("held by a variable alone")
				r.heap.RequestMajorGC()
				due = pollCollects(r)
				spend()
				spent = pollCollects(r)
				if noScan && due+spent != 0 {
					return Undefined, nil // s is gone
				}
				return Str(s), nil
			})
			if err := r.SetProp(Obj(r.Global()), r.Intern("hold"), hold); err != nil {
				t.Fatal(err)
			}
			got, err := hostRun(t, r, "hold()")
			if err != nil {
				t.Fatal(err)
			}
			if got != "held by a variable alone" {
				t.Errorf("got %q, want what the function held", got)
			}
			want := 1
			if noScan {
				want = 0
			}
			if due != want || spent != want {
				t.Errorf("under a function that holds something: %d collections where one was due and %d where the heap was spent, want %d of each", due, spent, want)
			}
			r.GC()
			due = pollAsHost(r, r.heap.RequestMajorGC)
			spent = pollAsHost(r, spend)
			if due != 1 || spent != 1 || r.heap.Spent() {
				t.Errorf("under nothing: %d collections where one was due and %d where the heap was spent, want one of each", due, spent)
			}
		})
	}
}

// pollCollects is how many collections a poll makes.
func pollCollects(r *Runtime) int {
	before := r.heap.MemoryStats().MajorGCs
	r.PollGoGC()
	return int(r.heap.MemoryStats().MajorGCs - before)
}

// Entries as the public API makes them, each a function with a name (enteredBy).

// pollAsHost is how many collections a poll makes in an entry of the host's, in which asks
// is called first and nothing of the engine's is under way but the entry and the poll.
func pollAsHost(r *Runtime, asks func()) int {
	var g EntryGuard
	r.EnterGuard(true, &g, nil)
	defer g.Exit()
	asks()
	before := r.heap.MemoryStats().MajorGCs
	r.PollGoGC()
	n := r.heap.MemoryStats().MajorGCs - before
	g.Complete()
	return int(n)
}

func makeAsHost(r *Runtime) {
	var g EntryGuard
	r.EnterGuard(true, &g, nil)
	defer g.Exit()
	r.NewObject()
	g.Complete()
}

func callAsHost(r *Runtime, fn Value) error {
	var g EntryGuard
	r.EnterGuard(true, &g, nil)
	defer g.Exit()
	r.SayEntry(&g)
	_, err := r.Call(fn, Undefined, nil)
	g.Complete()
	return err
}

func runProgramAsHost(r *Runtime, fn *bytecode.Function) error {
	var g EntryGuard
	r.EnterGuard(true, &g, nil)
	defer g.Exit()
	r.SayEntry(&g)
	_, err := r.Run(fn)
	if err == nil {
		r.SayEntry(&g)
		err = r.DrainJobs()
	}
	g.Complete()
	return err
}
