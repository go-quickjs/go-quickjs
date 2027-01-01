package quickjs_test

import (
	"context"
	"errors"
	"fmt"
	"os"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	quickjs "github.com/go-quickjs/go-quickjs"
	"github.com/go-quickjs/go-quickjs/internal/apitest"
	"github.com/go-quickjs/go-quickjs/internal/hostaccess"
	"github.com/go-quickjs/go-quickjs/internal/vm"
)

// A collection made by script that comes in from another goroutine reads that
// goroutine's stack and not the one of the call that waits. It may be made only
// where every call below that one is known to hold no reference in a variable of
// Go's; "open" is that, "held" is any other.

// Said and seen agree: wherever a test's script calls the host's code open, the
// calls under way are all of functions known to hold nothing.
func init() {
	vm.CheckHostCode = func(rt *vm.Runtime) {
		if who := rt.WhoHolds(); who != "" {
			panic("the host's code runs open over " + who)
		}
	}
}

// interpreterAgain reports whether opts ask for the JIT of a build that has none. What
// runs the script is the interpreter then, as where nothing asks: a test of both finds
// no more with them, and leaves them out.
func interpreterAgain(opts []quickjs.Option) bool {
	return opts != nil && vm.HostJITEnabled == nil
}

// waits is what an entry made on another goroutine finds, called by the host's
// code while it waits for the answer.
type waits struct {
	rt    *quickjs.Runtime
	asks  quickjs.Value
	noGC  int
	found []string
}

func newWaits(t testing.TB, rt *quickjs.Runtime) *waits {
	w := &waits{rt: rt}
	h := apitest.Heap(rt)
	if err := rt.Set("asks", func() { w.noGC = h.NoGC() }); err != nil {
		t.Fatal(err)
	}
	var err error
	if w.asks, err = rt.Eval("(function () { asks() })"); err != nil {
		t.Fatal(err)
	}
	return w
}

// see makes the entry and notes what it found.
func (w *waits) see() {
	done := make(chan error)
	go func() {
		_, err := w.asks.Call()
		done <- err
	}()
	if err := <-done; err != nil {
		w.found = append(w.found, err.Error())
	} else if w.noGC == 0 {
		w.found = append(w.found, "open")
	} else {
		w.found = append(w.found, "held")
	}
}

// ownFunction is a function of the engine's own, made as the host's are: it holds
// what it makes while it calls what it is given.
func ownFunction(rt *quickjs.Runtime) quickjs.Value {
	r := hostaccess.VM(rt)
	r.BeginUse()
	defer r.EndUse()
	return hostaccess.Wrap(rt, r.NewFunction("own", 1, func(r *vm.Runtime, _ vm.Value, args []vm.Value) (vm.Value, error) {
		o := r.NewObject()
		if len(args) != 0 {
			if _, err := r.Call(args[0], vm.Undefined, nil); err != nil {
				return vm.Undefined, err
			}
		}
		return vm.Obj(o), nil
	})).(quickjs.Value)
}

// waitShapes are the ways to a host's function, see, and what it finds; back calls
// what it is given.
var waitShapes = []struct{ src, want string }{
	{"see()", "open"},
	{"(() => see())()", "open"},
	{"(function () { see() })()", "open"},
	{"({ see }).see()", "open"},
	{"see.call(null)", "open"},
	{"(function () { see() }).call(1)", "open"},
	{"(function () { return see() })()", "open"},
	{"(function f(n) { n ? f(n - 1) : see() })(100)", "open"},
	{"(function () { 'use strict'; return (function f(n) { return n ? f(n - 1) : see() })(20) })()", "open"},
	{"(function () { eval(''); see() })()", "open"},
	{"(async () => { see(); await 1; see(); await 2; see() })()", "open open open"},
	{"(async function () { see(); await 1; see() })()", "open open"},
	{"(async function () { try { await Promise.reject(1) } catch { see() } })()", "open"},
	{"Promise.resolve().then(() => see())", "open"},
	{"queueMicrotask(() => see())", "open"},
	{"back(() => see())", "open"},
	{"back(() => back(() => see()))", "open"},
	{"back(() => { throw 1 }); see()", "open"},
	{"try { (function () { throw 1 })() } catch { see() }", "open"},
	{"[1].map(() => 1); see(); [1].map(() => see()); see()", "open held open"},
	{"try { [1].map(() => { throw 1 }) } catch { see() }", "open"},
	{"({ get a() { return 1 } }).a; ({ valueOf() { return 1 } }) + 1; see()", "open"},

	{"Promise.resolve().then(see)", "open"},
	{"Promise.reject().catch(see.bind(null, {}))", "open"},
	{"queueMicrotask(see)", "open"},
	{"see.bind(1, {}).bind(2, {})({})", "open"},
	{"see.bind().call()", "open"},
	{"(function () { see() }).bind({})(1, 2)", "open"},
	{"((a) => a).bind()(1); (() => 1).bind()(); see()", "open"},
	{"(async () => { await 1; see() }).call()", "open"},
	{"new (class { constructor() { see() } })", "open"},
	{"new (function () { this.x = 1; see(); this.y = 2 })", "open"},
	{"new (function () { 'use strict'; return see() })", "open"},
	{"function F() { see() } for (let i = 0; i < 3; i++) new F", "open open open"},
	{"for (let i = 0; i < 3; i++) new (class { constructor() { see() } })", "open open open"},
	{"new Promise(() => see())", "open"},
	{"new Promise(see)", "open"},
	{"new Promise(see.bind())", "open"},
	{"new Promise((a) => { see(); throw 1 }).catch(see); see()", "open open open"},
	{"[1, 2].forEach(() => see()); see()", "open open open"},
	{"({ get a() { see() } }).a", "open"},
	{"class A { get a() { see(); return this } } for (let o = new A, i = 0; i < 3; i++) o.a; see()", "open open open open"},
	{"Object.defineProperty({}, 'a', { get: see }).a", "open"},
	{"Object.defineProperty({}, 'a', { get: see.bind() }).a", "open"},
	{"({ get a() { return { get b() { see() } }.b } }).a", "open"},
	{"({ get a() { throw 1 }, get b() { try { this.a } catch { see() } } }).b; see()", "open open"},
	{"({ get a() { see(); return () => see() } }).a(); see()", "open open open"},
	{"(function (o, i) { o.charCodeAt(i) })({ get charCodeAt() { see(); return () => see() } }, 0); see()", "open held open"},
	{"class A { get a() { see() } } class B extends A {} class C extends B {} new (class extends C {})().a; see()", "open open"},
	{"Object.setPrototypeOf({ get a() { see() } }, null).a; see()", "open open"},
	{"({ get length() { see() } }).length; (function () { Object.defineProperty(arguments, 'length', { get: see }); arguments.length })(); see()", "open open open"},
	{"const { a } = { get a() { see() } }; (({ b }) => 1)({ get b() { see() } }); see()", "open open open"},
	{"for (let i = 0; i < 40; i++) { const o = { ['k' + i]: 1, get a() { if (i > 37) see() } }; o.a } see()", "open open open"},
	{"for (let i = 0; i < 40; i++) { const o = { ['k' + i]: 1, get a() { if (i > 37) see(); return () => 1 } }; o.a() } see()", "open open open"},
	{"for (const v of ['', 1, 1.5, true, Symbol(), 1n]) { const p = Object.getPrototypeOf(v); Object.defineProperty(p, 'aa', { get: see, configurable: true }); v.aa; delete p.aa } see()", "open open open open open open open"},
	{"Object.defineProperty(Object.prototype, 'aa', { get() { see(); return () => 1 }, configurable: true }); ''.aa; (1).aa(); delete Object.prototype.aa; see()", "open open open"},
	{"new (class extends Uint8Array { get a() { see() } })(1).a; see()", "open open"},
	{"Object.defineProperty([], 'a', { get: see }).a; Object.defineProperty(() => 1, 'name', { get: see }).name; see()", "open open open"},
	{"(function () { Object.defineProperty(arguments, 'a', { get: see }).a })(1); see()", "open open"},
	{"Object.defineProperty(globalThis, 'aa', { get() { see(); return 1 }, configurable: true }); aa; typeof aa; delete globalThis.aa; see()", "open open open"},
	{"[1].forEach(see)", "open"},
	{"[1].forEach(see.bind())", "open"},
	{"[1].forEach(function () { arguments[0] = 1; see() }, {})", "open"},
	{"Array.prototype.forEach.call('ab', () => see()); see()", "open open open"},
	{"try { [1].forEach(() => { throw 1 }) } catch { see() }", "open"},
	{"[1].forEach(() => [2].forEach(() => see()))", "open"},
	{"(function* () { see(); yield 1; see() })().next(); see()", "open open"},
	{"let g = (function* () { see(); yield 1; see() })(); g.next(); g.next(); g.next(); see()", "open open open"},
	{"for (const x of (function* () { see(); yield 1; see() })()) see(); see()", "open open open open"},
	{"let g = (function* () { try { for (const x of g) ; } catch { see() } })(); for (const x of g) ; see()", "open open"},
	{"let g = (function* () { yield 1; see() })(); for (const x of g) break; g.next(); see()", "open"},
	{"let g = (function* () { try { g.next() } catch { see() } })(); g.next(); see()", "open open"},

	// A holder in between, or innermost.
	{"(function (stdlib, foreign) { 'use asm'; var see = foreign.see; function f() { see() } return { f: f } })(globalThis, { see }).f()", "open"},
	{"back(see)", "open"},
	{"own(see)", "held"},
	{"own(() => see())", "held"},
	{"own(() => 1); see()", "open"},
	{"for (let i = 0; i < 3; i++) own(() => 1); see()", "open"},
	{"own(); own(see); see(); own(see)", "held open held"},
	{"equal({ valueOf() { see(); return 1 } }, 1); see()", "held open"},
	{"own(() => equal({ valueOf() { see(); return 1 } }, 1))", "held"},
	{"see.call()", "open"},
	{"see.bind()()", "open"},
	{"(() => see()).bind()()", "open"},
	{"see.apply(null, [1])", "held"},
	{"Reflect.apply(see, 1, [])", "held"},
	{"[1].map(() => see())", "held"},
	{"[1].map(see)", "held"},
	{"[1].map(() => [1].forEach(() => see()))", "held"},
	{"[1].forEach(() => [1].map(() => see())); see()", "held open"},
	{"[1].map(Array.prototype.forEach.bind([1], () => see())); see()", "held open"},
	{"[[1]].map((a) => a.forEach(see)); see()", "held open"},
	{"Reflect.apply([].forEach, [1], [() => see()]); see()", "held open"},
	{"[1].map(() => ({ get a() { see() } }).a); see()", "held open"},
	{"[1].map(() => { for (const x of (function* () { see(); yield 1 })()) ; }); see()", "held open"},
	{"for (const x of (function* () { yield* (function* () { see() })() })()) ; see()", "held open"},
	{"Reflect.get({ get a() { see() } }, 'a'); see()", "held open"},
	{"({ ...{ get a() { see() } } }); see()", "held open"},
	{"let p = new Proxy({ get a() { see() } }, { get: Reflect.get }); p.a; see()", "held open"},
	{"let o = { get a() { see() }, set a(x) {} }; o.a++; o.a += 1; o.a; see()", "held held open open"},
	{"class A { get a() { see() } get #b() { see() } b() { this.#b } } new A().b(); new (class extends A { f() { super.a } })().f(); see()", "held held open"},
	{"Object.create(new Proxy({ get a() { see() } }, {})).a; see()", "held open"},
	{"({ get a() { see() } })['a']; let k = 'a'; ({ get a() { see() } })[k]; see()", "held held open"},
	{"let g = (function* () { see() })(); ({ valueOf: () => g.next().done }) + 1; see()", "held open"},
	{"let g = (function* () { see() })(); [1].map(g.next.bind(g)); see()", "held open"},
	{"let g = (function* () { see() })(); g.return(); see()", "open"},
	{"own(() => new Promise(see)); see()", "held open"},
	{"Reflect.construct(Promise, [see]); see()", "held open"},
	{"new (class extends Promise {})(see); see()", "held open"},
	{"[1].map(() => new Promise(see)); see()", "held open"},
	{"new (class extends Object { constructor() { super(); see() } }); see()", "held open"},
	{"[1].map(() => new (class { constructor() { see() } })); see()", "held open"},
	{"[1].map(see.bind()); see()", "held open"},
	{"[1].map(() => (() => see())())", "held"},
	{"[1].map(() => back(() => see()))", "held"},
	{"back(() => [1].map(() => back(() => see())))", "held"},
	{"[2, 1].sort(() => { see(); return 1 })", "held"},
	{"'a'.replace('a', () => see())", "held"},
	{"JSON.parse('1', () => see())", "held"},
	{"JSON.stringify({ get a() { see() } })", "held"},
	{"({ set a(v) { see() } }).a = 1", "held"},
	{"({ valueOf() { see(); return 1 } }) + 1", "held"},
	{"`${{ toString() { see(); return 1 } }}`", "held"},
	{"for (const x of { [Symbol.iterator]() { return { next() { return { value: 1 } }, return() { see(); return {} } } } }) break", "held"},
	{"new Proxy(function () {}, { apply() { see() } })()", "held"},
	{"new Proxy(function () {}, { get apply() { see() } })()", "held"},
	{"new Proxy(see, {})()", "held"},
	{"eval('see()')", "held"},
	{"(0, eval)('see()')", "held"},
	{"[...(function* () { see() })()]", "held"},
	{"takes({ toString() { see(); return '' } })", "held"},

	// A call that is refused, and the same function called by a holder after it.
	{"(function () { function f() { see() } let d = 0; (function deep() { try { d++; deep() } catch {} })(); [1].map(f) })()", "held"},
	{"(function () { let left = 1; function f() { if (left) { left = 0; throw 1 } see(); return 1 } try { f() } catch {} ({ valueOf: f }) + 1; [1].map(f); f() })()", "held held open"},
	{"(function () { class C { constructor() { see() } } try { C() } catch {} [1].map(() => new C) })()", "held"},
	{"(function () { let p = new Proxy(see, { apply(f) { f() } }); see(); p(); see() })()", "open held open"},
}

// compiledEntries is how often rt's compiled code has been entered, by Go and by the
// handlers, baseline code's entries not among them, which holds no more than they do.
func compiledEntries(rt *quickjs.Runtime) uint64 {
	r := hostaccess.VM(rt)
	byHandlers, _, _ := r.JITBridgeCounts()
	return r.JITStats().Entries + byHandlers
}

func TestWhatWaitsBelow(t *testing.T) {
	t.Parallel()
	for name, opts := range map[string][]quickjs.Option{"interpreter": nil, "jit": jitOnTheSpot} {
		if interpreterAgain(opts) {
			continue
		}
		runs := 5
		if opts == nil {
			runs = 2 // the call sites cold, and with what the first run left in them
		}
		for _, c := range waitShapes {
			t.Run(name+"/"+c.src, func(t *testing.T) {
				t.Parallel()
				rt := quickjs.New(opts...)
				defer rt.Close()
				w := newWaits(t, rt)
				for name, fn := range map[string]any{
					"see":   w.see,
					"takes": func(string) {},
					"back":  func(f quickjs.Value) { f.Call() },
					"own":   ownFunction(rt),
					"equal": func(a, b quickjs.Value) (bool, error) { return a.Equal(b) },
				} {
					if err := rt.Set(name, fn); err != nil {
						t.Fatal(err)
					}
				}
				p, err := rt.Compile("shape.js", "(function () { "+c.src+" })()")
				if err != nil {
					t.Fatal(err)
				}
				judged := 0
				for i := range runs {
					w.found = nil
					before := compiledEntries(rt)
					if _, err := rt.RunProgram(p); err != nil {
						t.Fatal(err)
					}
					// Compiled code is a holder, and typed code is from its first call.
					if name == "jit" && (compiledEntries(rt) != before || strings.Contains(c.src, "use asm")) {
						continue
					}
					judged++
					if got := strings.Join(w.found, " "); got != c.want {
						t.Fatalf("run %d: %s, want %s", i, got, c.want)
					}
				}
				// Only QJS_JIT_STRESS's threshold compiles what runs the first time.
				if judged < 2 && !strings.Contains(c.src, "use asm") && !strings.Contains(os.Getenv("QJS_JIT_STRESS"), "threshold") {
					t.Errorf("%d of %d runs entered no compiled code, want 2 or more", judged, runs)
				}
			})
		}
	}
}

// The bodies of modules, by the ways their graph is run.
func TestWhatWaitsBelowModules(t *testing.T) {
	t.Parallel()
	for _, c := range []struct{ src, want string }{
		// The module that comes in later is evaluated by a job of the engine's own.
		{"/* later */ await import('one'); see()", "held open"},
		{"/* later */ import 'one'; see()", "open open"},
		{"see()", "open"},
		{"await 1; see(); await 2; see()", "open open"},
		{"import 'one'; see()", "open open"},
		{"import 'awaits'; see()", "open held"},
		{"await import('one'); see()", "held open"},
		{"import defer * as ns from 'one'; ns.x; see()", "held open"},
		{"required('one')", "held"},
	} {
		t.Run(c.src, func(t *testing.T) {
			t.Parallel()
			rt := quickjs.New()
			defer rt.Close()
			rt.SetModuleLoader(func(specifier, _ string) (string, string, error) {
				return map[string]string{"one": "see(); export let x = 1", "awaits": "await 1; see()"}[specifier], specifier, nil
			})
			if strings.HasPrefix(c.src, "/* later */") {
				rt.SetAsyncModuleLoader(func(_ context.Context, _ quickjs.ModuleRequest, done func(quickjs.LoadedModule, error)) {
					done(quickjs.LoadedModule{Source: "see(); export let x = 1"}, nil)
				})
			}
			w := newWaits(t, rt)
			for name, fn := range map[string]any{
				"see":      w.see,
				"required": func(name string) error { _, err := rt.RequireModule(name, ""); return err },
			} {
				if err := rt.Set(name, fn); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := rt.EvalModule("main", c.src); err != nil {
				t.Fatal(err)
			}
			if err := rt.RunJobs(); err != nil {
				t.Fatal(err)
			}
			if got := strings.Join(w.found, " "); got != c.want {
				t.Errorf("%s, want %s", got, c.want)
			}
		})
	}
}

// The jobs that RunJobs runs, of what the host settled outside of any call.
func TestWhatWaitsBelowRunJobs(t *testing.T) {
	t.Parallel()
	rt := quickjs.New()
	defer rt.Close()
	w := newWaits(t, rt)
	p := rt.NewPromise()
	for name, v := range map[string]any{"see": w.see, "p": p.Value()} {
		if err := rt.Set(name, v); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := rt.Eval("p.then(() => see()); (async () => { await p; see() })()"); err != nil {
		t.Fatal(err)
	}
	if err := p.Resolve(1); err != nil {
		t.Fatal(err)
	}
	if len(w.found) != 0 {
		t.Fatalf("the jobs ran before RunJobs: %v", w.found)
	}
	if err := rt.RunJobs(); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(w.found, " "); got != "open open" {
		t.Errorf("%s, want open open", got)
	}
}

// Compiled code is a holder. Where it runs what is below is found held, or as the
// interpreter has it, but never open over a holder: a construction and a call that
// the handlers make themselves are none, though they were at first.
func TestWhatWaitsBelowCompiled(t *testing.T) {
	t.Parallel()
	if interpreterAgain(jitOnTheSpot) {
		t.Skip("the build has no JIT, and TestWhatWaitsBelow has the interpreter")
	}
	for _, c := range waitShapes {
		t.Run(c.src, func(t *testing.T) {
			t.Parallel()
			rt := quickjs.New(jitOnTheSpot...)
			defer rt.Close()
			w := newWaits(t, rt)
			on := false
			for name, fn := range map[string]any{
				"see": func() {
					if on {
						w.see()
					}
				},
				"takes": func(string) {},
				"back":  func(f quickjs.Value) { f.Call() },
				"own":   ownFunction(rt),
				"equal": func(a, b quickjs.Value) (bool, error) { return a.Equal(b) },
			} {
				if err := rt.Set(name, fn); err != nil {
					t.Fatal(err)
				}
			}
			f, err := rt.Eval("(function (n) { for (let i = 0; i < n; i++) (function () { " + c.src + " })() })")
			if err != nil {
				t.Fatal(err)
			}
			n := 3000
			if strings.Contains(c.src, "deep") {
				n = 3
			}
			for range 2 {
				if _, err := f.Call(n); err != nil {
					t.Fatal(err)
				}
			}
			if err := rt.RunJobs(); err != nil {
				t.Fatal(err)
			}
			on = true
			if _, err := f.Call(20); err != nil {
				t.Fatal(err)
			}
			if err := rt.RunJobs(); err != nil {
				t.Fatal(err)
			}
			want := strings.Split(c.want, " ")
			if !strings.Contains(c.src, "await") && !strings.Contains(c.src, "Promise") && !strings.Contains(c.src, "queueMicrotask") {
				for i, got := range w.found {
					if got == "open" && want[i%len(want)] == "held" && !strings.Contains(c.src, "new (class") {
						t.Fatalf("call %d of see: %s, want held", i, got)
					}
				}
			}
			if len(w.found) != 20*len(want) {
				t.Errorf("see was called %d times, want %d", len(w.found), 20*len(want))
			}
			t.Logf("%d of %d open", strings.Count(fmt.Sprint(w.found), "open"), len(w.found))
		})
	}
}

// Of the ways the engine calls the host's code these find the calls below open: a
// function that script calls, one that was posted and one that was queued. Every other
// says nothing, and is held.
func TestWhatWaitsBelowCallbacks(t *testing.T) {
	t.Parallel()
	open := map[string]bool{"Runtime.Set": true, "AsyncWork.Post": true, "AsyncWork.Complete": true, "Runtime.EnqueueJob": true}
	for _, c := range callbacks {
		t.Run(c.of, func(t *testing.T) {
			t.Parallel()
			var w *waits
			cb := func() {
				if w != nil && len(w.found) == 0 {
					w.found = []string{"under way"}
					w.see()
				}
			}
			rt := quickjs.New(quickjs.WithSourceMaps(func(string, string) ([]byte, string, error) {
				cb()
				return nil, "", errors.New("no map")
			}))
			defer rt.Close()
			w = newWaits(t, rt)
			err := rt.Set("on", func() {})
			if c.direct != nil {
				err = c.direct(rt, cb)
			} else {
				if c.install != nil {
					if err = c.install(rt, cb); err != nil {
						t.Fatal(err)
					}
				}
				if _, err = rt.Eval(c.src); err == nil {
					err = rt.RunJobs()
				}
			}
			if len(w.found) != 2 {
				t.Fatalf("the callback was not called: %v", err)
			}
			if (w.found[1] == "open") != open[c.of] {
				t.Errorf("found %s, want open %v", w.found[1], open[c.of])
			}
		})
	}
}

// waitBodies are functions of i that have made values nothing but the calls under
// way has, in every place that code keeps one, while collect is called and the
// values of others take the room of what a collection let go.
var waitBodies = []string{
	"let o = { x: 'x' + i }, s = 's' + i; collect(); return o.x + s",
	"return ['a' + i, collect(), { y: 'y' + i }.y].join()",
	"return `${'t' + i}${collect()}${'u' + i}`",
	"let o = { a: 'a' + i, b: collect(), c: ['c' + i] }; return o.a + o.b + o.c",
	"function f(a, b, c) { return a.v + b + c.v } return f({ v: 'v' + i }, collect(), { v: 'w' + i })",
	"let g = (a) => { let b = 'b' + a; return () => b + collect() + a }; return g('g' + i)()",
	"class A { constructor(x) { this.x = 'c' + x } m(y) { return this.x + collect() + y } } return new A(i).m('m' + i)",
	"let out = ''; for (const x of ['f' + i, 'g' + i]) { collect(); out += x } return out",
	"let out = ''; for (const k in { ['k' + i]: 1, ['l' + i]: 2 }) { collect(); out += k } return out",
	"try { throw { e: 'e' + i } } catch (e) { collect(); return e.e }",
	"try { return 'r' + i } finally { collect() }",
	"let n = 12345678901234567890n * BigInt(i + 1); collect(); return String(n)",
	"let { p, ...r } = { p: 'p' + i, q: 'q' + i }; collect(); return p + r.q",
	"return (function (...a) { collect(); return a.join() + arguments.length })('1' + i, {}, '3' + i)",
	"return back(() => { let h = { h: 'h' + i }; collect(); return h.h }) + 'z' + i",
	"return (function f(n, s) { return n ? f(n - 1, s + n) + n : (collect(), s) })(20, 'd' + i)",
	"let d = 0.5 + i, o = { d }; collect(); return o.d + d",
	"return (() => { 'use strict'; return collect.call({ t: 't' + i }, 'u' + i) })() + i",
	// What a register has read before the wait is another value after it, and the one
	// read is let go of.
	"let o = { x: 'x' + i }, s = o.x; later = () => { o.x = 'y' + i; o = { x: o.x + 'z', w: o } }; collect(); return o.x + o.w.x + s",
	"let a = ['a' + i, { b: 'b' + i }], b = a[1]; later = () => { a.length = 0; a.push('c' + i, { b: 'd' + i }); b.b = 'e' + i }; collect(); return a[0] + a[1].b + b.b",
	"let s = 0; for (let j = 0; j < 4; j++) { let k = { j }; s += k.j; later = () => { k = { j: 10 + j }; s += 100 }; collect(); s += k.j } return s",
	"glob = { v: 'g' + i }; let g = glob, v = g.v; later = () => { glob = { v: 'h' + i }; delete g.v }; collect(); return glob.v + g.v + v",
	"return [3, 1, 2].map((x) => ({ m: 'm' + x + collect() + i })).map((o) => o.m).join()",
	// The ways a built-in, a bound function and a construction have to the wait.
	"let f = function (a, b) { collect(); return this.t + a.v + b.v + arguments.length }; return f.bind({ t: 't' + i }, { v: 'v' + i })({ v: 'w' + i }, {})",
	"return (function (a) { collect(); return this.t + a.v }).bind({ t: 't' + i }, { v: 'v' + i }).bind().call({}, 1)",
	"return (() => { collect.call(); return 'c' + i })()",
	"return (function () { this.x = 'x' + i; collect(); this.y = 'y' + i; return new (function () { this.z = 'z' + i; collect() })().z + this.x + this.y }).call({})",
	"let o = new (class { a = { a: 'a' + i }; constructor(x) { this.x = x; collect(); this.b = { b: 'b' + i } } })({ x: 'x' + i }); return o.a.a + o.x.x + o.b.b",
	"let o = new (function () { 'use strict'; this.a = 'a' + i; return collect() }); collect(); return o.a + Object.keys(o)",
	"let out = ''; ['a' + i, { toString() { return 'b' + i } }].forEach(function (x, j, all) { collect(); out += x + j + all.length + this.t }, { t: 't' + i }); return out",
	"let out = ''; Array.prototype.forEach.call('p' + i, (c, j, s) => { collect(); out += c + s[j] }); return out",
	"let out = ''; [['n' + i], ['o' + i]].forEach((a) => a.forEach((x) => { collect(); out += x })); return out",
	"let out = []; [{ v: 'f' + i }].forEach(function () { collect(); out.push(arguments[0].v, arguments[2].length) }); return out.join()",
	"let g = (function* (a) { let b = { b: 'b' + i }; collect(); let c = yield a.a + b.b; collect(); return c.c + b.b })({ a: 'a' + i }); return g.next().value + g.next({ c: 'c' + i }).value",
	"return (function* () { let d = { d: 'd' + i }; collect(); yield d })().next().value.d",
	"let o = { v: 'v' + i, get a() { let b = { b: 'b' + i }; collect(); return this.v + b.b } }; return o.a + { get a() { collect(); return 'c' + i } }.a + o.a",
	"let out = ''; for (const x of (function* (a) { for (let j = 0; j < 2; j++) { let b = { b: 'b' + j }; collect(); yield a.a + b.b } })({ a: 'a' + i })) { collect(); out += x } return out",
	"let o = new (function (a) { let b = [a], c = { b: 'b' + i }; collect(); c.c = b; collect() })({}); o.z = 'z' + i; collect(); return o.z + Object.keys(o)",
	"function d(n) { 'use strict'; if (!n) { collect(); return 1 } return d(n - 1) } let o = new (function () { 'use strict'; this.a = 'a' + i; return d(50) }); o.b = { b: 'b' + i }; collect(); return o.a + o.b.b",
	"let out; new Promise((ok, no) => { let e = { e: 'e' + i }; collect(); ok(e); no(1); out = e.e }); return out",
	"let p = new Promise(function (ok) { collect(); this; ok({ v: 'v' + i }) }); collect(); return String(p) + i",
	"new Promise(() => { collect(); throw { e: 'e' + i } }).catch((e) => e.e); return 'u' + i",
}

// waitTiers are what runs the script.
var waitTiers = []struct {
	name     string
	opts     []quickjs.Option
	baseline bool  // baseline code at each function's first run, and no other
	stress   int32 // which of its instructions go to their handlers
}{
	{"interpreter", nil, false, 0},
	{"baseline", jitOnTheSpot, true, 0},
	{"baseline, every third left", jitOnTheSpot, true, 3},
	{"baseline, every one left", jitOnTheSpot, true, 1},
	{"optimized", append(slices.Clone(jitOnTheSpot), quickjs.WithJITBaseline(false)), false, 0},
	{"both tiers", jitOnTheSpot, false, 0},
}

// A collection made on another goroutine while the host's function waits lets go
// of nothing the calls below it have, whatever runs them.
func TestCollectionFromElsewhereKeepsWhatWaits(t *testing.T) {
	t.Parallel()
	for _, tier := range waitTiers {
		if interpreterAgain(tier.opts) {
			continue
		}
		rounds := 6
		if tier.opts == nil {
			rounds = 3
		}
		for _, body := range waitBodies {
			t.Run(tier.name+"/"+body, func(t *testing.T) {
				t.Parallel()
				rt := quickjs.New(tier.opts...)
				defer rt.Close()
				if tier.baseline {
					hostaccess.VM(rt).SetJITBaselineFirst(true)
				}
				if tier.stress != 0 {
					hostaccess.VM(rt).SetJITBaselineStress(tier.stress)
				}
				// What the body has done meanwhile, whoever runs it: later is a
				// function of its.
				after, err := rt.Eval("var later; (function () { let f = later; later = null; if (f) f() })")
				if err != nil {
					t.Fatal(err)
				}
				fill, err := rt.Eval("(function () { let a = []; for (let i = 0; i < 50; i++) a.push('z' + i, { z: i }); return a.length })")
				if err != nil {
					t.Fatal(err)
				}
				on, asked, inBaseline := false, 0, 0
				for name, fn := range map[string]any{
					"back": func(f quickjs.Value) (quickjs.Value, error) { return f.Call() },
					"collect": func() (string, error) {
						if !on {
							_, err := after.Call()
							return "", err
						}
						asked++
						if n, _ := hostaccess.VM(rt).BaselineFrames(); tier.baseline && n != 0 {
							inBaseline++
						}
						done := make(chan error)
						go func() {
							rt.GC()
							_, err := after.Call()
							if err == nil {
								_, err = fill.Call()
							}
							rt.GC()
							done <- err
						}()
						return "", <-done
					},
				} {
					if err := rt.Set(name, fn); err != nil {
						t.Fatal(err)
					}
				}
				f, err := rt.Eval("(function () { function body(i) { " + body + " } return (from, to) => { let out = []; for (let i = from; i < to; i++) out.push(body(i)); return out.join('|') } })()")
				if err != nil {
					t.Fatal(err)
				}
				h, made := apitest.Heap(rt), uint64(0)
				for from := range rounds {
					n := 10
					if from > 1 && tier.opts != nil {
						n = 1000 // for the JIT to compile
					}
					on = false
					want, err := f.Call(from, from+n)
					if err != nil {
						t.Fatal(err)
					}
					on = true
					before := h.MemoryStats().MajorGCs
					got, err := f.Call(from, from+5)
					made += h.MemoryStats().MajorGCs - before
					if err != nil {
						t.Fatal(err)
					}
					if g, w := got.String(), want.String(); g != strings.Join(strings.Split(w, "|")[:5], "|") {
						t.Fatalf("round %d: %s\nwant the first five of %.200s", from, g, w)
					}
				}
				// Two for each wait, but under a holder: a built-in, and the loop that
				// makes a deep stack's tail calls where no native handler does.
				holder := strings.Contains(body, ".map(") || strings.Contains(body, "return d(50)")
				if (tier.opts == nil || tier.baseline) && made < uint64(2*asked) && !holder {
					t.Errorf("%d collections in %d waits, want two in each", made, asked)
				}
				if _, can := hostaccess.VM(rt).BaselineFrames(); tier.baseline && can && inBaseline != asked {
					t.Errorf("%d of %d waits over a frame that has baseline code", inBaseline, asked)
				}
				t.Logf("%d collections in %d waits", made, asked)
			})
		}
	}
}

// handOvers are the ways for the goroutine that waits in the host's function to have
// another run f and to go on after it: whatever orders the two for Go orders what the
// runtime is told of them.
var handOvers = map[string]func(f func()){
	"a channel": func(f func()) {
		done := make(chan struct{})
		go func() {
			defer close(done)
			f()
		}()
		<-done
	},
	"a mutex": func(f func()) {
		var mu sync.Mutex
		turn := 0
		go func() {
			for {
				mu.Lock()
				if turn == 1 {
					f()
					turn = 2
					mu.Unlock()
					return
				}
				mu.Unlock()
				runtime.Gosched()
			}
		}()
		mu.Lock()
		turn = 1
		mu.Unlock()
		for {
			mu.Lock()
			t := turn
			mu.Unlock()
			if t == 2 {
				return
			}
			runtime.Gosched()
		}
	},
	"an atomic": func(f func()) {
		var turn atomic.Int32
		go func() {
			for turn.Load() != 1 {
				runtime.Gosched()
			}
			f()
			turn.Store(2)
		}()
		turn.Store(1)
		for turn.Load() != 2 {
			runtime.Gosched()
		}
	},
}

// A program that is one call of a host's function, which waits for as long as it runs,
// and whose work all comes in from other goroutines meanwhile, a server's: what that
// leaves is collected as it goes on, as if nothing waited. Where a holder is among the
// calls that wait no collection is made before they end, and then one is.
func TestWorkWhileTheProgramWaits(t *testing.T) {
	t.Parallel()
	for _, tier := range waitTiers {
		if tier.stress != 0 || interpreterAgain(tier.opts) {
			continue
		}
		for how, handOver := range handOvers {
			for _, c := range []struct {
				src  string
				open bool
			}{
				{"serve()", true},
				{"function main() { let port = { n: 80 }; serve(); return port.n } main()", true},
				{"(async () => { await null; serve() })()", true},
				{"({ set a(v) { serve() } }).a = 1", false},
				{"for (const x of { [Symbol.iterator]() { return { next() { return { value: 1 } }, return() { serve(); return {} } } } }) break", false},
				{"new Proxy({}, { get() { serve() } }).x", false},
				{"takes({ toString() { serve(); return '' } })", false},
			} {
				t.Run(tier.name+"/"+how+"/"+c.src, func(t *testing.T) {
					t.Parallel()
					rt := quickjs.New(tier.opts...)
					defer rt.Close()
					if tier.baseline {
						hostaccess.VM(rt).SetJITBaselineFirst(true)
					}
					apitest.CollectSeldom(rt, 5000)
					h, held, most := apitest.Heap(rt), 0, uint64(0)
					work, err := rt.Eval(`var sessions = []; (function (i) {
						let made = [];
						for (let j = 0; j < 400; j++) made.push({ i, j, text: 'request ' + j });
						sessions[i % 10] = made;
						asks();
						return made.length
					})`)
					if err != nil {
						t.Fatal(err)
					}
					turns, collections := 1200, uint64(0)
					if !c.open {
						turns = 100
					}
					for name, fn := range map[string]any{
						"takes": func(string) {},
						"asks": func() {
							if h.NoGC() != 0 {
								held++
							}
						},
						"serve": func() error {
							was := h.MemoryStats()
							for i := range turns {
								var err error
								handOver(func() { _, err = work.Call(i) })
								if err != nil {
									return err
								}
								most = max(most, h.MemoryStats().CommittedHeapBytes)
							}
							is := h.MemoryStats()
							collections = is.MinorGCs + is.MajorGCs - was.MinorGCs - was.MajorGCs
							return nil
						},
					} {
						if err := rt.Set(name, fn); err != nil {
							t.Fatal(err)
						}
					}
					if _, err := rt.Eval(c.src); err != nil {
						t.Fatal(err)
					}
					t.Logf("%d collections in %d turns, %d held, %d KB of the heap at most", collections, turns, held, most>>10)
					if !c.open {
						if held != turns || collections != 0 {
							t.Errorf("%d of %d turns held, %d collections made", held, turns, collections)
						}
						return
					}
					if held != 0 || collections < 3 {
						t.Errorf("%d of %d turns held, %d collections made", held, turns, collections)
					}
					if most > 16<<20 {
						t.Errorf("the heap came to %d MB", most>>20)
					}
				})
			}
		}
	}
}

// Values that another goroutine makes meanwhile, with no script, come to a collection
// too, as an entry of that goroutine's ends. How many come, and what each lets go of, is
// by when Go's collector tells that the host has dropped them.
func TestValuesMadeWhileTheProgramWaits(t *testing.T) {
	t.Parallel()
	for src, open := range map[string]bool{
		"serve()": true,
		"(async () => { await null; serve() })()": true,
		"new Proxy({}, { get() { serve() } }).x":  false,
	} {
		t.Run(src, func(t *testing.T) {
			t.Parallel()
			rt := quickjs.New()
			defer rt.Close()
			apitest.CollectSeldom(rt, 5000)
			h, collections := apitest.Heap(rt), uint64(0)
			if err := rt.Set("serve", func() (err error) {
				before := h.MemoryStats()
				handOvers["a channel"](func() {
					for i := 0; i < 100_000 && err == nil; i++ {
						err = rt.NewObject().Set("i", i)
					}
				})
				after := h.MemoryStats()
				collections = after.MinorGCs + after.MajorGCs - before.MinorGCs - before.MajorGCs
				return err
			}); err != nil {
				t.Fatal(err)
			}
			if _, err := rt.Eval(src); err != nil {
				t.Fatal(err)
			}
			if open != (collections != 0) {
				t.Errorf("%d collections", collections)
			}
		})
	}
}
