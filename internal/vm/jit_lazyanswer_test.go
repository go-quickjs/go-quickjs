//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
	"github.com/go-quickjs/go-quickjs/internal/jit"
	"github.com/go-quickjs/go-quickjs/internal/jit/abi"
)

// The package's tests run with each answer Go finishes a call of native
// code with checked (jitAnswerCheck): a construction's is an object.
func init() {
	jitAnswerCheck = func(r *Runtime, c *regCode, rpc int, p jitGoPending) {
		if p.err == nil && r.stopped == nil && !p.v.IsObject() && rpc < len(c.rc.Code) && regAt(c.code, rpc).Op() == bytecode.RNewW {
			panic(fmt.Sprintf("vm: a construction at pc %d answered %v, no object", rpc, p.v))
		}
	}
	jitLazyCheck = func(r *Runtime, ctx *abi.Context) {
		if n, ok := lazyCompactMade.Load(r); ok && jitLazyConstructionCompact(r, ctx) {
			n.(*atomic.Uint64).Add(1)
		}
	}
}

// lazyCompactMade holds, for the runtimes of tests that count them, the
// count of the constructions left as jitLazyConstructionCompact says.
var lazyCompactMade sync.Map

// A native call that returned to its lazy prefix, its code invalid since it
// was made, gives Go the callee's return, of which the code past the call
// would have made the call's answer: of a generator a loop's step resumes,
// the step's, not an iterator's result -- Go had thrown that it was no
// object; of one a call of next resumes, a result object; of a constructor
// that returns no object, the one it made.
func TestJITLazyAnswers(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	const gen = `function* gen(x) { yield 1; brk(x); yield 2; return 3 } let s = 0; `
	for _, tt := range []struct {
		name, body string
		want       [3]string
	}{
		{"a loop's step", gen + `for (const v of gen(x)) { s += o.k; s += v } return s + o.k`, [3]string{"6", "204", "303"}},
		{"a loop's last step", `function* gen(x) { yield 1; brk(x) } let s = 0; for (const v of gen(x)) { s += o.k; s += v } return s + o.k`, [3]string{"3", "102", "201"}},
		{"a call of next", gen + `const g = gen(x); for (let i = 0; i < 4; i++) { s += o.k; const v = g.next(); s += v.done ? 10 : v.value } return s + o.k`, [3]string{"28", "325", "523"}},
		{"a construction that returns a number", `function K(x) { this.r = 3; brk(x); return 9 } let s = 0; for (let i = 0; i < 4; i++) { s += o.k; if (i == 1) s += new K(x).r } return s`, [3]string{"7", "205", "403"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			for _, warm := range []int{1, 2, 4, 8, 16} {
				interpreted, compiled := chainBreakRun(t, tt.body, warm, nil)
				if interpreted != tt.want || compiled != tt.want {
					t.Errorf("warm-up %d: compiled %v, interpreted %v, want %v", warm, compiled, interpreted, tt.want)
				}
			}
		})
	}
}

// lazyAnswerCalls are calls a function may be left at as they return, its
// code broken meanwhile: each a function's declarations and an expression
// that is i where the call answers what it must. hook(i) is i, and breaks
// the code of the function that makes the call at the turns it is told
// (lazyAnswerScript). new says the call is a construction native code makes,
// whose frame Go must have found entered with its parameters alone.
var lazyAnswerCalls = []struct {
	name, decl, call string
	new              bool
}{
	{"a function", `function K(i) { this.a = i; hook(i) }`, `is(new K(i))`, true},
	{"a function that returns a number", `function K(i) { this.a = i; hook(i); return 9 }`, `is(new K(i))`, true},
	{"a function that returns null", `function K(i) { this.a = i; hook(i); return null }`, `is(new K(i))`, true},
	{"a function that returns an object", `function K(i) { hook(i); return Object.assign(Object.create(K.prototype), {a: i}) }`, `is(new K(i))`, true},
	{"a function of six arguments", `function K(a, b, c, d, e, i) { this.a = i; this.b = a + b + c + d + e; hook(i) }`, `is(new K(1, 2, 3, 4, 5, i))`, true},
	{"a function given fewer arguments", `function K(i, a, b, c) { this.a = a === undefined && c === undefined ? i : -1000; hook(i) }`, `is(new K(i))`, true},
	{"a function given more arguments", `function K(i) { this.a = i; hook(i) }`, `is(new K(i, 1, 2, 3))`, true},
	{"a function that reads its arguments", `function K() { this.a = arguments[1]; hook(arguments.length) }`, `is(new K(0, i))`, true},
	{"a function that reads new.target", `function K(i) { hook(i); this.a = new.target === K ? i : -1000 }`, `is(new K(i))`, false},
	{"a class", `class K { constructor(i) { this.a = i; hook(i) } }`, `is(new K(i))`, true},
	{"a class of a field alone", `let at; class K { a = hook(at) }`, `(at = i, is(new K()))`, false},
	{"a derived class", `class P { constructor(i) { this.a = i; hook(i) } } class K extends P { constructor(i) { super(i); this.b = 1 } }`, `is(new K(i))`, true},
	{"a derived class that breaks after super", `class P { constructor(i) { this.a = i } } class K extends P { constructor(i) { super(i); hook(i) } }`, `is(new K(i))`, true},
	{"a derived class that breaks before super", `class P { constructor(i) { this.a = i } } class K extends P { constructor(i) { hook(i); super(i) } }`, `is(new K(i))`, true},
	{"a derived class whose parent returns a number", `function P(i) { this.a = i; hook(i); return 9 } class K extends P { constructor(i) { super(i); this.b = 1 } }`, `is(new K(i))`, true},
	{"a derived class whose parent returns an object", `class P { constructor(i) { hook(i); return Object.assign(Object.create(new.target.prototype), {a: i}) } } class K extends P { constructor(i) { super(i); this.b = 1 } }`, `is(new K(i))`, true},
	{"a class with no constructor", `class P { constructor(i) { this.a = i; hook(i) } } class K extends P {}`, `is(new K(i))`, true},
	{"a class with no constructor, twice", `class P { constructor(i) { this.a = i; hook(i) } } class Q extends P {} class K extends Q {}`, `is(new K(i))`, true},
	{"a class with no constructor of a derived one", `class P { constructor(i) { this.a = i; hook(i) } } class Q extends P { constructor(i) { super(i); this.b = 1 } } class K extends Q {}`, `is(new K(i))`, true},
	{"super in broken code", `class P { constructor(i) { this.a = i; hook(i) } } class K extends P { constructor(i) { LOCALS super(i); this.b = new C().b; this.a += SUM } }`, `is(new K(i))`, false},
	{"super in broken code, the parent returning a number", `function P(i) { this.a = i; hook(i); return 9 } class K extends P { constructor(i) { LOCALS super(i); this.b = new C().b; this.a += SUM } }`, `is(new K(i))`, false},
	{"a construction in a constructor", `class P { constructor(i) { this.a = i; hook(i) } } class K { constructor(i) { LOCALS const p = new P(i); this.a = p.a + new C().b - 1 + SUM } }`, `is(new K(i))`, true},
	{"Reflect.construct", `class K { constructor(i) { this.a = i; hook(i) } }`, `is(Reflect.construct(K, [i]))`, false},
	{"Reflect.construct with a new.target", `class K {} function P(i) { this.a = new.target === K ? i : -1000; hook(i) }`, `is(Reflect.construct(P, [i], K))`, false},
	{"a construction with a spread", `class K { constructor(i) { this.a = i; hook(i) } }`, `is(new K(...[i]))`, false},
	{"a plain call", `function K() {} function g(i) { hook(i); return i }`, `g(i)`, false},
	{"a call in tail position", `function K() {} function g(i) { hook(i); return i } function h(i) { "use strict"; LOCALS if (new C().b + SUM !== 1) return -1000; return g(i) }`, `h(i)`, false},
	{"a method an accessor gives", `function K() {} const m = {v: 1, get g() { hook(0); return function(i) { return this === m ? i : -1000 } }}`, `m.g(i)`, false},
	{"a getter", `function K() {} const m = {v: 0, get g() { return hook(this.v) }}`, `(m.v = i, m.g)`, false},
	{"a setter", `function K() {} const m = {v: 0, set g(i) { this.v = hook(i); return 7 }}`, `((m.g = i) + m.v) / 2`, false},
	{"a loop's step of a generator", `function K() {} function* g(i) { yield i; hook(i); yield 1; hook(i) } function h(i) { LOCALS let s = 0; for (const v of g(i)) s += v + new C().b; return s - 3 + SUM }`, `h(i)`, false},
	{"a generator's next", `function K() {} function* g(i) { yield i; hook(i); yield 1; hook(i); return 2 } function h(i) { LOCALS const t = g(i); let s = 0; for (let k = 0; k < 4; k++) { const v = t.next(); s += (v.done ? 0 : v.value) + new C().b } return s - 5 + SUM }`, `h(i)`, false},
	{"a loop's step of a script's iterator", `function K() {} function it(i) { let n = 0; return {[Symbol.iterator]() { return this }, next() { hook(i); return n++ < 2 ? {done: false, value: i} : {done: true, value: 9} }} } function h(i) { LOCALS let s = 0; for (const v of it(i)) s += v + new C().b; return s / 2 - 1 + SUM }`, `h(i)`, false},
	{"an async function", `function K() {} async function g(i) { hook(i); return i }`, `(g(i) instanceof Promise ? i : -1000)`, false},
	{"an async function that waits", `function K() {} async function g(i) { hook(i); await null; return i }`, `(g(i) instanceof Promise ? i : -1000)`, false},
	{"a callback", `function K() {} function g(i) { hook(i); return i }`, `[i, i].map(v => g(v))[1]`, false},
	{"a conversion", `function K() {} const o = {v: 0, valueOf() { return hook(this.v) }}`, `(o.v = i, o * 1)`, false},
	{"instanceof", `function K() {} class T { static [Symbol.hasInstance](i) { hook(i); return i } }`, `(i instanceof T === (i !== 0) ? i : -1000)`, false},
	{"Function.prototype.call", `function K() {} function g(i) { hook(i); return this.k + i }`, `g.call({k: 0}, i)`, false},
	{"a function's arguments handed on", `function K() {} function g(i) { hook(i); return i } function h() { return g.apply(this, arguments) }`, `h(i)`, false},
}

// lazyAnswerScript is a script of f, which makes call c, of locals more
// variables, read after the call if live and only before it if not, called
// as the level says, whose run(n) is what 40 rounds of it answer where hook
// breaks its code at every nth turn: 15 at each, 0 to 5 added.
func lazyAnswerScript(decl, call, level string, locals int, live bool) string {
	var let, sum strings.Builder
	for i := range locals {
		fmt.Fprintf(&let, "const l%d = i + %d; ", i, i)
		fmt.Fprintf(&sum, " + l%d", i)
	}
	give := fmt.Sprintf("(0%s - %d * i - %d)", sum.String(), locals, locals*(locals-1)/2)
	if !live {
		// A frame of many registers, few of them kept by native code.
		fmt.Fprintf(&let, "const l = %s; ", give)
		give = "l"
	}
	fill := strings.NewReplacer("LOCALS", let.String(), "SUM", give)
	return `
		let C = class { b = 1 };
		let every = 0, seen = 0, keep = null;
		function broken() { if (++seen % every === 0) C = class { b = 1 }; return 1 }
		function hook(i) { JSON.parse("1", broken); for (let k = 0; k < 4; k++) keep = [k, i]; return i }
		` + fill.Replace(decl) + `
		function is(o) { return o instanceof K ? o.a : -1000 }
		var f = function f(i) { ` + let.String() + `const x = ` + call + `; return x + new C().b - 1 + ` + give + ` };
		` + level + `
		function run(n) {
			every = n;
			const out = new Set();
			for (let j = 0; j < 40; j++) { let s = 0; for (let i = 0; i < 6; i++) s += f(i); out.add(s) }
			return [...out].join();
		}`
}

// A call whose function's code is broken while the callee is under way
// answers what it answers otherwise, finished by Go from the call's lazy
// exit: a construction the object it made, whatever the constructor
// returns, and each of the rest its own. The function's frame has few
// registers and many; it is called by the handlers and by native code, deep
// in a recursion and inlined, and its code broken once or time after time.
// Where a native call had entered the frame with its parameters alone, Go
// wrote the frame's other registers over the callee's window before it read
// the object made there: the construction answered undefined.
func TestJITLazyAnswersOfCalls(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	levels := []struct{ name, src string }{
		{"called by the handlers", ``},
		{"called natively", `const f0 = f; f = i => { let s = 0; for (let j = 0; j < 2; j++) s += f0(i + j); return s - f0(i + 1) }`},
		{"deep", `const f1 = f; function down(n, i) { return n === 0 ? f1(i) : down(n - 1, i) + 1 } f = i => down(6, i) - 6`},
	}
	modes := []struct {
		name string
		cfg  Config
		set  func(t *testing.T)
	}{
		{"interpreter", Config{}, func(*testing.T) {}},
		{"both tiers", Config{JIT: true}, func(*testing.T) {}},
		{"no inlining", Config{JIT: true}, regNoInline},
		{"no baseline, marking", Config{JIT: true, JITNoBaseline: true}, func(t *testing.T) { jitMarkingForTest(t) }},
	}
	// Broken at every few turns and at every many: one of each a subtest, all
	// of them for each call, level and mode between them, and with
	// QUICKJS_JIT_FULL all in each. The interpreter, whose code nothing
	// breaks, has one.
	often, seldom := []int{1, 2, 5, 17}, []int{41, 97, 131, 173}
	for ci, c := range lazyAnswerCalls {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			// made counts the constructions left so in a frame entered with
			// its parameters alone.
			var made atomic.Uint64
			if c.new {
				t.Cleanup(func() {
					if made.Load() == 0 && !t.Failed() {
						countErrorf(t, "no construction was left at a lazy exit in a frame a native call entered with its parameters alone")
					}
				})
			}
			for li, l := range levels {
				for xi, x := range []struct {
					locals int
					live   bool
				}{{0, true}, {12, false}, {40, false}, {40, true}} {
					for mi, m := range modes {
						at := (ci + li + xi + mi) % 4
						every := []int{seldom[at]}
						switch {
						case jitFullTests:
							every = slices.Concat(often, seldom)
						case m.cfg.JIT:
							every = append(every, often[at])
						}
						t.Run(fmt.Sprintf("%s/%d locals, live %v/%s", l.name, x.locals, x.live, m.name), func(t *testing.T) {
							t.Parallel()
							m.set(t)
							for _, n := range every {
								r := callStateRuntime(t, m.cfg)
								lazyCompactMade.Store(r, &made)
								v, err := r.Run(compileForTest(t, lazyAnswerScript(c.decl, c.call, l.src, x.locals, x.live)+fmt.Sprintf("\nrun(%d)", n)))
								lazyCompactMade.Delete(r)
								if err != nil {
									t.Fatalf("broken at every %d: %v", n, err)
								}
								if got := r.strGo(v.String()); got != "15" {
									t.Fatalf("broken at every %d: %s, want 15", n, got)
								}
							}
						})
					}
				}
			}
		})
	}
}

// jitLazyConstructionCompact reports whether the level in ctx left at its
// lazy exit from a construction of its own code, its frame one a native
// call entered with its parameters alone.
func jitLazyConstructionCompact(r *Runtime, ctx *abi.Context) bool {
	e, cl := r.jit.regSelves[ctx.CodeID()], r.jitCtxClosure(ctx)
	if e == nil || cl == nil || ctx.ExitKind != abi.ExitLazy {
		return false
	}
	if ins, _ := jit.CallInlines(ctx); len(ins) != 0 {
		return false
	}
	rpc, _ := jit.CallPC(ctx)
	return regAt(cl.reg.code, int(rpc)).Op() == bytecode.RNewW && jit.Compact(e.code.Frame(), ctx.Locals, ctx.Stack)
}

// The same of plain scripts as an embedder runs them, the JIT's settings
// its own, compiles made on the spot and in the background: classes with no
// constructor of their own, in a loop, a class the loop constructs with
// assigned anew by a callback of what the constructor calls.
func TestJITLazyConstructionByDefault(t *testing.T) {
	t.Parallel()
	const src = `
		let keep = null, seen = 0, every = %d;
		function again() { if (++seen %% every === 0) C = class { b = 1 }; return 1 }
		function act(i) { JSON.parse("1", again); for (let k = 0; k < 8; k++) keep = [k, {v: k}]; return i }
		class A { constructor(i) { this.a = act(i) } }
		class B extends A {}
		class C { b = 1 }
		class D extends B {}
		function f(n) { let s = 0; for (let i = 0; i < n; i++) s += i & 1 ? new B(i).a + new C().b : new D(i).a + 1; return s }
		const out = new Set();
		for (let j = 0; j < 1500; j++) out.add(f(40));
		[...out].join()`
	for _, background := range []bool{false, true} {
		for _, every := range []int{576, 1000, 1500, 2000, 3000, 4500, 6000} {
			t.Run(fmt.Sprintf("background %v/%d", background, every), func(t *testing.T) {
				t.Parallel()
				r := newTestRuntime(t, Config{JIT: true})
				if background {
					r.SetJITBackgroundAuto()
				} else {
					r.SetJITBackground(false)
				}
				v, err := r.Run(compileForTest(t, fmt.Sprintf(src, every)))
				if err != nil {
					t.Fatal(err)
				}
				if got := r.strGo(v.String()); got != "820" {
					t.Errorf("%s, want 820", got)
				}
			})
		}
	}
}
