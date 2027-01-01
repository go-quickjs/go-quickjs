package vm

import (
	"fmt"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
)

// TestCallerMadeWhenAsked pins what a sloppy function's own caller costs in
// standards mode: nothing until caller itself is asked about or the
// function's keys are listed. Reading, defining or describing its name and
// length leaves caller out of the table and the prototype unbuilt; asking
// about caller puts it in without building the prototype; and the realm's
// functions share one getter and one setter.
func TestCallerMadeWhenAsked(t *testing.T) {
	t.Parallel()
	src := `
		function f() {}
		function g() {}
		function h() {}
		f.name; f.length;
		Object.defineProperty(f, "name", {value: "renamed"});
		Object.getOwnPropertyDescriptor(f, "length");
		f.hasOwnProperty("name");
		g.caller;
		Reflect.ownKeys(h);
		[f, g, h]`
	r := newTestRuntime(t, Config{})
	defer r.Close()
	v, err := r.Run(compileForTest(t, src))
	if err != nil {
		t.Fatal(err)
	}
	fns := r.objElems(v.Object())
	f, g, h := fns[0].Object(), fns[1].Object(), fns[2].Object()
	if fd := r.objFn(f); fd.callerMade || !fd.protoPending {
		t.Errorf("f: callerMade %v, protoPending %v after its name and length; want false, true",
			fd.callerMade, fd.protoPending)
	}
	if fd := r.objFn(g); !fd.callerMade || !fd.protoPending {
		t.Errorf("g: callerMade %v, protoPending %v after its caller; want true, true",
			fd.callerMade, fd.protoPending)
	}
	if fd := r.objFn(h); !fd.callerMade {
		t.Errorf("h: caller not made by listing its keys")
	}
	gc, hc := r.objGetOwn(g, atomCaller), r.objGetOwn(h, atomCaller)
	if !gc.ok() || !hc.ok() {
		t.Fatalf("caller in the tables: g %v, h %v", gc.ok(), hc.ok())
	}
	ga, ha := gc.getterSetter(), hc.getterSetter()
	if r.accessorGetter(ga) != r.accessorGetter(ha) || r.accessorSetter(ga) != r.accessorSetter(ha) || r.accessorGetter(ga) == 0 || r.accessorSetter(ga) == 0 {
		t.Errorf("the realm's functions do not share caller's getter and setter")
	}
}

// TestLegacyArgumentsOfCalls pins f.arguments, under WithNodeQuirks, for
// each way a call through call or apply is made: the arguments passed, a
// parameter's as it is now; and that the calls of a strict function and of
// one with an arguments object of its own, which the call's cache enters in
// its caller's window (legacyKept), pass what they were given.
func TestLegacyArgumentsOfCalls(t *testing.T) {
	t.Parallel()
	const src = `
		var o = {}, out = []
		function show(a) { return a ? a.length + ':' + Array.prototype.join.call(a) : String(a) }
		function args(f) { try { return show(f.arguments) } catch (e) { return e.name } }
		function g(p, q) { return args(g) }
		function set(p, q) { q = 'q'; return args(set) }
		function own(p) { return args(own) + '/' + show(arguments) }
		function strict(p, q) { 'use strict'; return args(strict) + '/' + p + q + (this ? this.n : '') }
		o.n = 7
		function call(f, a, b) { return f.call(o, a) + ' ' + f.call(o, a, b, 3) }
		function apply(f, a, b) { return f.apply(o, [a]) }
		function forward(f) { return function () { return f.apply(o, arguments) } }
		var arrow = (p, q) => args(arrow) + '/' + p + q, none = () => args(none)
		function* gen(p, q) { yield args(gen) + '/' + p + q }
		async function async(p, q) { return args(async) }
		class C { constructor(p) { this.p = p } }
		function kinds(a, b, c) {
			var r = [], fc = forward(C), fg = forward(gen)
			r.push(arrow.call(o, a), arrow.call(o, a, b, c), arrow.apply(o, arguments), none.call(o), none.call(o, a))
			r.push(gen.call(o, a).next().value, gen.apply(o, arguments).next().value, fg(a, b).next().value)
			r.push(async.call(o, a) instanceof Promise, async.apply(o, arguments) instanceof Promise)
			for (var h of [() => C.call(o, a), () => C.apply(o, [a]), () => fc(a), () => Reflect.apply(C, o, [a])])
				try { r.push(h()) } catch (e) { r.push(e.name) }
			return r.join(' ')
		}
		for (var i = 0; i < 3; i++) out[0] = kinds(1, 2, 3)
		out.push(out[0])
		for (var f of [g, set, own, strict]) {
			var fw = forward(f)
			for (var i = 0; i < 3; i++) f(1, 'x', 'y', 'z'), out[0] = call(f, 1, 2) + ' ' + apply(f, 1, 2) + ' ' + fw(1) + ' ' + fw(1, 2, 3)
			out.push(out[0])
		}
		out.slice(1).join('|')`
	const want = "TypeError/1undefined TypeError/12 TypeError/12 TypeError TypeError" +
		" TypeError/1undefined TypeError/12 TypeError/12 true true TypeError TypeError TypeError TypeError" +
		"|1:1 3:1,2,3 1:1 1:1 3:1,2,3" +
		"|1:1 3:1,q,3 1:1 1:1 3:1,q,3" +
		"|1:1/1:1 3:1,2,3/3:1,2,3 1:1/1:1 1:1/1:1 3:1,2,3/3:1,2,3" +
		"|TypeError/1undefined7 TypeError/127 TypeError/1undefined7 TypeError/1undefined7 TypeError/127"
	for _, native := range []bool{true, false} {
		r := newTestRuntime(t, Config{NodeQuirks: true, test: &testConfig{native: switchOf(native)}})
		defer r.Close()
		v, err := r.Run(compileForTest(t, src))
		if err != nil {
			t.Fatal(err)
		}
		if got := r.strGo(v.String()); got != want {
			t.Errorf("native %v:\ngot  %s\nwant %s", native, got, want)
		}
	}
}

// TestLegacyKeptByGo holds that a function Go calls through regRunFD has its
// arguments kept for f.arguments, while it runs, exactly where legacyKept
// says so (regScopedLegacy). The
// kinds of function are those the call's other ways are tested with, and
// ones only regRunFD's frames serve.
func TestLegacyKeptByGo(t *testing.T) {
	t.Parallel()
	kinds := []struct {
		name, src string
		kept      bool // WithNodeQuirks
	}{
		{"sloppy", "function g(p) { probe(g) } g", true},
		{"noParameter", "function g() { probe(g) } g", true},
		{"readsItself", "function g(p, q) { try { g.arguments } catch {} probe(g) } g", true},
		{"assigned", "function g(p, q) { q = 1; probe(g) } g", true},
		{"captured", "function g(p, q) { var c = () => q; probe(g); return c } g", true},
		{"defaults", "function g(p, q = 2) { probe(g) } g", true},
		{"rest", "function g(...p) { probe(g) } g", false},
		{"arguments", "function g(p) { probe(g); return arguments[0] } g", false},
		{"argumentsLength", "function g(p) { probe(g); return arguments.length } g", false},
		{"strict", "function g(p) { 'use strict'; probe(g) } g", false},
		{"strictArguments", "function g(p) { 'use strict'; probe(g); return arguments[0] } g", false},
		{"arrow", "var g = (p, q) => { probe(g) }; g", false},
		{"strictArrow", "'use strict'; var g = p => { probe(g) }; g", false},
		{"method", "var o = { g(p) { probe(o.g) } }; o.g", false},
		{"with", "var g; with ({ w: 1 }) { g = function (p) { probe(g); return w } } g", true},
		{"class", "class C { static g(p) { probe(C.g) } } C.g", false},
	}
	for _, quirks := range []bool{false, true} {
		r := newTestRuntime(t, Config{NodeQuirks: quirks})
		defer r.Close()
		var fn *bytecode.Function
		var rc *regCode
		var kept, seen bool
		r.objSetOwnRaw(r.global, r.atoms.intern("probe"), Obj(r.newNativeFunc("probe", 1, func(r *Runtime, _ Value, args []Value) (Value, error) {
			i := r.activationOf(args[0].Object())
			if i < 0 {
				t.Fatal("no frame of the function")
			}
			f := r.frameAt(i)
			fn, rc, seen = f.cl.fn, f.cl.reg, true
			kept = i < len(r.regExtras) && r.regExtras[i].all && r.regExtras[i].base == f.base && r.regExtras[i].callee == f.callee
			return Undefined, nil
		})), propWritable|propConfigurable)
		for _, k := range kinds {
			v, err := r.Run(compileForTest(t, k.src))
			if err != nil {
				t.Fatalf("%s: %v", k.name, err)
			}
			o := v.Object()
			seen = false
			if _, err, ok := r.regRunFD(r.objFn(o).closure, Undefined, []Value{Int(1), Int(2), Int(3)}, Undefined, o, r.objFn(o)); err != nil || !ok || !seen {
				t.Fatalf("%s: ran %v, probed %v, error %v", k.name, ok, seen, err)
			}
			if rule := legacyKept(quirks, fn, rc); kept != rule || kept != (quirks && k.kept) {
				t.Errorf("quirks %v, %s: regRunFD kept %v, legacyKept %v, want %v", quirks, k.name, kept, rule, quirks && k.kept)
			}
		}
	}
}

// legacyHintForms are operators and comparisons that convert an object by a
// sloppy function, with what its f.arguments is there under WithNodeQuirks:
// the hint Symbol.toPrimitive is given, and nothing for valueOf and
// toString.
var legacyHintForms = []struct{ name, src, want string }{
	{"hintAdd", "hinted + 1", "1:default"},
	{"hintLess", "hinted < 1 ? 1 : 2", "1:number"},
	{"hintNegate", "-hinted", "1:number"},
	{"hintEqual", "hinted == 1 ? 1 : 2", "1:default"},
	{"hintLessValue", "hinted < 1", "1:number"},
	{"hintLoop", "(() => { for (var i = 0; i < hinted; i++); })()", "1:number"},
	{"hintSecond", "2 - hinted", "1:number"},
	{"hintInherited", "heir + 1", "1:default"},
	{"valueAdd", "valued + 1", "0:undefined"},
	{"valueLess", "valued < 1 ? 1 : 2", "0:undefined"},
	{"valueNegate", "-valued", "0:undefined"},
	{"textAdd", "texted + 1", "0:undefined"},
	{"textLess", "texted < 1 ? 1 : 2", "0:undefined"},
	{"textNegate", "-texted", "0:undefined"},
	{"valueThenHint", "valued - hinted", "1:number"},
	{"hintThenValue", "hinted - valued", "0:undefined"},
}

// legacyHintForTest runs the form src of legacyHintForms runs times in r and
// gives the answers it had, in the order they came, each once: one alone
// where the form's compiled code answers as the interpreter does.
func legacyHintForTest(t *testing.T, r *Runtime, src string, runs int) string {
	t.Helper()
	v, err := r.Run(compileForTest(t, fmt.Sprintf(`
		var last, seen = []
		function method(h) { last = method.arguments.length + ':' + method.arguments[0]; return 1 }
		var hinted = { [Symbol.toPrimitive]: method }, heir = Object.create(hinted), valued = { valueOf: method }, texted = { toString: method }
		function form() { return %s }
		for (var i = 0; i < %d; i++) { last = ''; form(); if (seen.indexOf(last) < 0) seen.push(last) }
		seen.join()`, src, runs)))
	if err != nil {
		t.Fatal(err)
	}
	return r.StrCopyGo(v.String())
}

// TestLegacyArgumentsOfConversions holds f.arguments of a function an
// operator converts its operand by to legacyHintForms.
func TestLegacyArgumentsOfConversions(t *testing.T) {
	t.Parallel()
	for _, c := range legacyHintForms {
		if got := legacyHintForTest(t, newTestRuntime(t, Config{NodeQuirks: true}), c.src, 3); got != c.want {
			t.Errorf("%s: %s: %s, want %s", c.name, c.src, got, c.want)
		}
	}
}
