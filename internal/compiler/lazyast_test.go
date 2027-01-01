package compiler

import (
	"reflect"
	"runtime"
	"testing"
	"unsafe"

	"github.com/go-quickjs/go-quickjs/internal/ast"
	"github.com/go-quickjs/go-quickjs/internal/bytecode"
	"github.com/go-quickjs/go-quickjs/internal/parser"
	weak "github.com/go-quickjs/go-quickjs/internal/weakref"
)

// compileText compiles src, a script, with its text, which a function whose
// AST is let go of parses again.
func compileText(t *testing.T, src string, debug bool) (*ast.Program, *bytecode.Function) {
	t.Helper()
	prog, err := parser.Parse(src, parser.Options{})
	if err != nil {
		t.Fatalf("%q: %v", src, err)
	}
	opts := Options{Source: "test", Text: src, Debug: debug}
	fn, err := Compile(prog, opts)
	if err != nil {
		t.Fatalf("%q: %v", src, err)
	}
	return prog, fn
}

// functionsOf is fn's functions, fn's own last, in an order two compiles of
// one text give alike.
func functionsOf(fn *bytecode.Function, out []*bytecode.Function) []*bytecode.Function {
	for _, c := range fn.Pool() {
		if c.Kind == bytecode.ConstFunction && c.Fn != nil {
			out = functionsOf(c.Fn, out)
		}
	}
	return append(out, fn)
}

// functionsOfText is the functions of src's compile, as functionsOf has them:
// a module's top-level declarations, which its Init makes, before the rest.
func functionsOfText(t *testing.T, src string, module bool) []*bytecode.Function {
	t.Helper()
	if !module {
		_, fn := compileText(t, src, false)
		return functionsOf(fn, nil)
	}
	prog, err := parser.Parse(src, parser.Options{Module: true})
	if err != nil {
		t.Fatalf("%q: %v", src, err)
	}
	fn, info, err := CompileModule(prog, Options{Source: "test", Text: src})
	if err != nil {
		t.Fatalf("%q: %v", src, err)
	}
	return functionsOf(fn, functionsOf(info.Init, nil))
}

// sameRegCode reports whether a and b are alike, the functions their
// constants make told apart by their starts.
func sameRegCode(a, b *bytecode.RegCode) bool {
	if a == nil || b == nil {
		return a == b
	}
	if len(a.Constants) != len(b.Constants) {
		return false
	}
	for i, ca := range a.Constants {
		cb := b.Constants[i]
		if (ca.Fn == nil) != (cb.Fn == nil) || ca.Fn != nil && ca.Fn.Start != cb.Fn.Start {
			return false
		}
		ca.Fn, cb.Fn = nil, nil
		if !reflect.DeepEqual(ca, cb) {
			return false
		}
	}
	ra, rb := *a, *b
	ra.Constants, rb.Constants = nil, nil
	return reflect.DeepEqual(ra, rb)
}

// A function whose AST is let go of before its first call
// (bytecode.RegLater.DropAST, as regcomp.AgeASTs does) compiles from its
// text parsed again, the bodies of the functions written in it skipped, to
// the register code its AST gives: the record of the compile's walk finds
// the nodes of the new parse by their positions. An arrow's parameters,
// numbered as the code around it is; an append's operand; a const's
// literal; a finally clause; a class field's arrow, which the text after
// it does not continue; a module's <!--, which is no comment there; and a
// source behind a byte order mark.
func TestReparsedFunctionsCompileAlike(t *testing.T) {
	t.Parallel()
	cases := []struct {
		src    string
		module bool
	}{
		{src: `function f(a, b = a + 1, ...r) { var s = ""; s = "x" + s; s = s + a; s += b; return [s, r] }`},
		{src: `const g = (x, {y = x}, [z] = [y]) => x + y + z; const h = async (a) => await a; const k = x => y => x + y;`},
		{src: `function outer() {
			function inner(q) { return q * 2 }
			class C { m() { return () => this } get v() { return 1 } static s = () => 2; #p = 3; static { this.t = 1 } }
			return [inner, C, function named() { return named }, { o() { return function () {} } }]
		}`},
		{src: `function t(o) { try { return o.a } finally { o.b = () => 1 } }`},
		{src: `function c() { const K = 4, S = "s"; return () => K + S }`},
		{src: `function* gen(a) { yield a; yield* [1, 2] } async function* ag() { for await (const x of []) yield x }`},
		{src: "\ufefffunction bom(a) { return () => a }"},
		{src: `function w(o) { with (o) { return x } } function e(s) { return eval(s) } function args(a) { arguments[0] = 2; return a }`},
		{src: "function h(a, b) { return a <!-- b\n }"},
		{src: "export function h(a, b) { return a <!-- b\n }\nexport const z = async (q) => q", module: true},
		{src: "class F { x = () => { return 1 }\n[\"y\"] = function () { return 2 } }"},
		{src: `function sloppy() { var yield = 1, let = 2; return yield + let } function strict() { "use strict"; return () => this }`},
		{src: "var C = class { #f = 1; #m() { return 2 } static #s = 3\n" +
			"  method() { let a = () => this.#f + this.#m(); function g(o) { return #f in o ? o.#f : C.#s } return [a, g] } }"},
		// What the code around a function decides of its text: super and
		// new.target, arguments in a field, strictness inherited or not,
		// await and yield as names or as operators, a module's goal.
		{src: `class B { m() { return 1 } }
			class D extends B {
				constructor() { const f = () => super(); f(); this.g = () => super.m() }
				m() { return [() => super.m(), () => super.x] }
			}
			function nt() { return () => new.target }`},
		// A base class of literal fields alone, which its constructor makes
		// (literalFields): of every kind of literal, and with parameters
		// that shadow what a field without a value reads.
		{src: `function literals() { return class { a; b = 1; c = -1.5; "d e" = "s"; 3 = null; #p = true; #q
				f = [1, , "x", [void 0]]; g = { a: 1, "b": { c: [] }, 4: 5 }
				constructor(undefined, a = 2) { this.h = [this.a, this.#q, a] }
				p() { return this.#p } } }
			function implicit() { return class { a = 1; #b = 2; b() { return this.#b } } }`},
		{src: `class F { x = () => this; y = function () { return arguments }; z = () => () => this }
			function args() { return () => arguments }`},
		{src: `function outer() { "use strict"; return [function inner(a, b) { return a + b }, () => this] }
			class K { m() { return function (o) { return delete o.p } } }`},
		{src: `function sloppy() { return function (a, a) { with ({}) { return 010 + a + "\08" } } }
			function names() { var let = 1, implements = 2, static = 3, yield = 4; delete let; return () => let + implements + static + yield }`},
		{src: `async function af() { const g = () => 1; function h() { var await = 2; return await } return [g, h] }
			async function af2(x) { return [async (a = 1) => await a, (b) => b] }
			async function* ag2() { return () => function* () { yield 1 } }`},
		{src: `function* gen() { const g = (a) => a; function h() { var yield = 3; return yield } yield [g, h] }`},
		{src: "export async function m() { return () => 1 }\nconst t = await 1;\nexport const k = () => t;\nexport function n() { return (a = 2) => a }", module: true},
		// What a module exports by default begins after `default`.
		{src: "export default function (a) { return () => a }", module: true},
		{src: "export default function* d(a) { yield () => a }", module: true},
		{src: "export default async function (a) { return await a }", module: true},
		{src: "export default async function d(a) { return async () => await a }", module: true},
		{src: "export default async function* (a) { yield await a }", module: true},
		{src: "export default async function* d(a) { yield* a }", module: true},
		{src: "export default async (a) => () => a", module: true},
		// Methods, accessors and constructors, parsed again from their
		// parameters: a computed key before them, with functions in it,
		// is the code's around them.
		{src: `({ [(() => "k")()](a, b = () => a) { return [() => b, arguments, this] }, async *[Symbol.iterator]() { yield* await x },
			get ["g" + function () { return 1 }()]() { return () => super.g }, set s({v}) { this.v = v }, async am(p) { await p; return async () => await p },
			*gen(yields) { yield yields }, m(a, a2) { "use strict"; return () => a + a2 }, sloppy(o) { with (o) { return 010 + x } }, "q"() {}, 12() { return () => 12 } })`},
		{src: `class A extends B { static async #p(x) { return #p in x } constructor(a, {b} = {}) { const s = () => super(a, b); s(); this.c = new.target }
			static [(function () { return "k" })()]() { return super.k } yield() { return () => this.#q } await(a = 1) { return a } #q = () => 1
			get constructor2() { return class { constructor() { this.x = 1 } } } "constructor3"() { return super.m } }`},
		{src: `class C2 { "constructor"(a) { this.a = a; return () => a } } var o = { constructor() { return 1 }, get() { return 2 }, set(v) { return v }, async() { return 3 }, static() {} }`},
		{src: "export class M { async m() { return await (async () => 1)() } static n(a = async () => await a) { return a } }", module: true},
		{src: `class S { static { const f = () => this; function g() { var await = 1; return await } this.r = [f, g] } }`},
	}
	for _, tc := range cases {
		fa, dropped := functionsOfText(t, tc.src, tc.module), 0
		var fb []*bytecode.Function
		for try := 0; dropped == 0 && try < 100; try++ {
			// Again where a collection has let go of them all before.
			fb = functionsOfText(t, tc.src, tc.module)
			for _, f := range fb {
				if f.Reg.DropAST() != 0 {
					dropped++
				}
			}
		}
		if dropped == 0 {
			t.Errorf("%q: no function let go of its AST", tc.src)
		}
		for i, f := range fa {
			if !sameRegCode(f.RegCode(), fb[i].RegCode()) {
				t.Errorf("%q: %s compiles otherwise from its text parsed again:\n%v\n%v", tc.src, f.Name, f.RegCode(), fb[i].RegCode())
			}
		}
	}
}

// What cannot be parsed again as it was keeps its AST: code compiled for
// a debugger, a function the walk made (a class's default constructor, its
// field initializers and static blocks), and an asm.js module's functions,
// whose typed code compiles from the AST too.
func TestFunctionsThatKeepTheirAST(t *testing.T) {
	t.Parallel()
	cases := []struct {
		src   string
		debug bool
		keep  []string // the functions that keep their ASTs
	}{
		{src: `function f() { return () => 1 }`, debug: true, keep: []string{"f", ""}},
		{src: `class C { x = 1; static { } m() { } }`, keep: []string{"C"}},
		{src: `function M(stdlib, foreign, heap) { "use asm"; function add(a, b) { a = a | 0; b = b | 0; return (a + b) | 0 } return { add: add } }`,
			keep: []string{"add"}},
	}
	for _, tc := range cases {
		_, main := compileText(t, tc.src, tc.debug)
		for _, f := range functionsOf(main, nil) {
			for _, name := range tc.keep {
				if f.Name != name || f == main {
					continue
				}
				if name == "add" && !f.HasRegTyped() {
					t.Errorf("%q: add is not an asm.js module's function", tc.src)
				}
				if f.Reg.DropAST() != 0 {
					t.Errorf("%q: %q let go of its AST", tc.src, f.Name)
				}
			}
		}
	}
}

// A compile's functions not called let go of their ASTs once the
// collector has run regcomp.ASTAge times: an AST nothing else holds is
// then collected, and a function compiles from its text parsed again. The
// records of the compile's walk keep no node of an AST: not an append's
// operand, a finally clause's statement, nor a const's literal, which a
// function written after it reads. What keeps its AST -- a class's field
// initializer and static block -- keeps its own nodes alone, which the
// parser puts in blocks of their own: not the nodes of the functions around
// it, a method's of the same class among them.
func TestUncalledFunctionsLetGoOfTheirASTs(t *testing.T) {
	// Serial: runs the collector, which ages every compile's ASTs.
	src := `function big(a) {
			var s = ""
			for (var i = 0; i < a; i++) { s = "x" + s }
			try { return () => s } finally { s = "" }
		}
		function lits() { const K = 4; return () => K }
		function called(b) { return b + 1 }
		function classes() {
			class C { m() { return "in a method" } f = [this, "in a field"]; static { this.s = "in a static block" } }
			return [C, { o() { return "in an object's method" } }]
		}`
	_, fresh := compileText(t, src, false)
	want := findNamed(fresh, "big").RegCode()
	prog, main := compileText(t, src, false)
	if findNamed(main, "called").RegCode() == nil {
		t.Fatal("called: no register code")
	}
	held := map[string]weak.Pointer[byte]{}
	hold := func(what string, p unsafe.Pointer) {
		if p == nil {
			t.Fatalf("no %s in the AST", what)
		}
		held[what] = weak.Make((*byte)(p))
	}
	hold("big", unsafe.Pointer(prog.Body[0].(*ast.FuncDecl).Fn))
	hold("the append's operand", unsafe.Pointer(findNode[*ast.StringLit](prog, func(n *ast.StringLit) bool { return n.Value == "x" })))
	hold("the finally clause", unsafe.Pointer(findNode[*ast.TryStmt](prog, func(*ast.TryStmt) bool { return true }).Finally[0].(*ast.ExprStmt)))
	for _, text := range []string{"in a method", "in an object's method"} {
		hold(text, unsafe.Pointer(findNode[*ast.StringLit](prog, func(n *ast.StringLit) bool { return n.Value == text })))
	}
	hold("the const's literal", unsafe.Pointer(findNode[*ast.NumberLit](prog, func(n *ast.NumberLit) bool { return n.Value == 4 })))
	kept := map[string]weak.Pointer[byte]{}
	for _, text := range []string{"in a field", "in a static block"} {
		n := findNode[*ast.StringLit](prog, func(n *ast.StringLit) bool { return n.Value == text })
		if n == nil {
			t.Fatalf("no %q in the AST", text)
		}
		kept[text] = weak.Make((*byte)(unsafe.Pointer(n)))
	}
	prog = nil
	for i := 0; i < 100; i++ {
		runtime.GC()
		kept := 0
		for _, p := range held {
			if p.Value() != nil {
				kept++
			}
		}
		if kept == 0 {
			break
		}
	}
	for what, p := range held {
		if p.Value() != nil {
			t.Errorf("%s is kept after 100 collections", what)
		}
	}
	for text, p := range kept {
		if p.Value() == nil {
			t.Errorf("the node of %q, whose function keeps its AST, is collected", text)
		}
	}
	if !sameRegCode(want, findNamed(main, "big").RegCode()) {
		t.Error("big compiles otherwise from its text parsed again")
	}
	runtime.KeepAlive(main)
}

// findNode is the first node of type T in n that ok takes, or nil.
func findNode[T any](n any, ok func(T) bool) T {
	var zero, found T
	done := false
	seen := map[uintptr]bool{}
	var walk func(v reflect.Value)
	walk = func(v reflect.Value) {
		if done || !v.IsValid() {
			return
		}
		switch v.Kind() {
		case reflect.Pointer:
			if v.IsNil() || seen[v.Pointer()] {
				return
			}
			seen[v.Pointer()] = true
			if x, is := v.Interface().(T); is && ok(x) {
				found, done = x, true
				return
			}
			walk(v.Elem())
		case reflect.Interface:
			walk(v.Elem())
		case reflect.Slice:
			for i := range v.Len() {
				walk(v.Index(i))
			}
		case reflect.Struct:
			for i := range v.NumField() {
				if v.Type().Field(i).IsExported() {
					walk(v.Field(i))
				}
			}
		}
	}
	walk(reflect.ValueOf(n))
	if !done {
		return zero
	}
	return found
}
