package quickjs_test

import (
	"testing"

	quickjs "github.com/go-quickjs/go-quickjs"
)

// Annex B is the legacy the specification keeps only because the web depends on
// it. None of this is a good idea in new code, but a host running existing code
// needs it to exist.
func TestAnnexB(t *testing.T) {
	t.Parallel()
	cases := []struct{ src, want string }{
		// escape predates encodeURIComponent and writes %uXXXX above Latin-1,
		// a form nothing else understands.
		{`escape("a b")`, "a%20b"},
		{`escape("ሴ")`, "%u1234"},
		{`escape("@*_+-./")`, "@*_+-./"},
		{`unescape("a%20b")`, "a b"},
		{`unescape("%u1234") === "ሴ" + ""`, "true"},
		{`unescape("%zz")`, "%zz"},
		{`unescape(escape("Ünïcødé ✓"))`, "Ünïcødé ✓"},

		{`"x".anchor("y")`, `<a name="y">x</a>`},
		// Only the quote is escaped, which is the whole of the specified
		// behaviour -- and why none of these should build markup from
		// untrusted input.
		{`"x".anchor('a"b')`, `<a name="a&quot;b">x</a>`},
		{`"x".link("u")`, `<a href="u">x</a>`},
		{`"x".bold()`, "<b>x</b>"},
		{`"x".fixed()`, "<tt>x</tt>"},
		{`"x".fontsize(3)`, `<font size="3">x</font>`},

		// getYear reports the year minus 1900, which is the bug that made the
		// year 2000 interesting.
		{`String(new Date(Date.UTC(1999, 0, 1)).getUTCFullYear() - 1900)`, "99"},
		{`var d = new Date(0); d.setYear(99); String(d.getFullYear())`, "1999"},
		{`var d = new Date(0); d.setYear(2005); String(d.getFullYear())`, "2005"},
		{`String(new Date(0).toGMTString() === new Date(0).toUTCString())`, "true"},

		// A function declared in a block is also assigned to a var-scoped
		// binding of the same name.
		{`(function () { { function f() {} } return typeof f; })()`, "function"},
		{`(function () { if (true) function f() {} return typeof f; })()`, "function"},
		{`(function () { { function f() { return 1; } } return f(); })() + ""`, "1"},
		// It is only assigned once the declaration is reached.
		{`(function () { var before = typeof f; { function f() {} } return before; })()`,
			"undefined"},
		{`{ function g() {} } typeof g`, "function"},

		// The alias exists only where it would be legal. Strict mode does not
		// grant it, an async or generator declaration never gets one, and a
		// lexical binding of the same name anywhere in between suppresses it.
		{`(function () { "use strict"; { function f() {} } return typeof f; })()`, "undefined"},
		{`(function () { { async function f() {} } return typeof f; })()`, "undefined"},
		{`(function () { { function* f() {} } return typeof f; })()`, "undefined"},
		{`(function () { { let f = 1; { function f() {} } } return typeof f; })()`, "undefined"},
		{`{ let f = 1; { function f() {} } } typeof f`, "undefined"},
		// A binding of a different name does not.
		{`(function () { for (let f of [1]) { function g() {} } return typeof g; })()`,
			"function"},
	}

	for _, tc := range cases {
		rt := quickjs.New()
		v, err := rt.Eval(tc.src)
		if err != nil {
			t.Errorf("%s: %v", tc.src, err)
		} else if got := v.String(); got != tc.want {
			t.Errorf("%s = %q, want %q", tc.src, got, tc.want)
		}
		rt.Close()
	}

	// Strict mode refuses a function declaration as a statement body.
	rt := quickjs.New()
	defer rt.Close()
	if _, err := rt.Eval(`"use strict"; if (true) function f() {}`); err == nil {
		t.Error("a function declaration as an if body should be a strict-mode error")
	}
}

// A function declared in a block at a script's top level is also assigned to
// the global var of the same name, and the copy the assignment consumes is not
// the one the block's own binding needs.
func TestBlockFunctionAliasKeepsItsBinding(t *testing.T) {
	t.Parallel()
	cases := []struct{ name, src, want string }{
		{"called in the block", `{ function ref(x) { return x + 1 } var r = ref(1) } String(r)`, "2"},
		{"called after the block", `{ function ref(x) { return x + 1 } } String(ref(1))`, "2"},
		{"with a lexical before it", `let c = 5
		  { function ref(x) { return x + c } var r = ref(1) }
		  String(r) + "," + c`, "6,5"},
		{"the global sees it", `{ function ref() { return 1 } }
		  String(typeof globalThis.ref)`, "function"},
		{"several in one block", `{ function a() { return 1 } function b() { return 2 }
		  var r = a() + b() } String(r)`, "3"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) { checkEval(t, tc.src, tc.want) })
	}
}

// TestLabelledFunctionDeclarations covers sloppy code's `L: function f() {}`,
// which declares f as the unlabelled declaration would: hoisted with the list
// it is in, a script's, a function's or a block's, as in Node.
func TestLabelledFunctionDeclarations(t *testing.T) {
	t.Parallel()
	evalCases(t, []struct{ src, want string }{
		{`(function () { L: function f() { return 1 } return f() })()`, "1"},
		{`L: function gl() { return "gl" } gl()`, "gl"},
		{`(function () { var r = f(); L: M: function f() { return 2 } return r })()`, "2"},
		{`(function () { var r; { r = f(); L: function f() { return 3 } } return r + "," + typeof f })()`, "3,function"},
		{`(function () { switch (1) { case 1: L: function f() { return 4 } } return f() })()`, "4"},
		{`try { eval("{ L: function f() {} let f; }") } catch (e) { e.name }`, "SyntaxError"},
	})
}

// TestAnnexBAliasAtTheDeclaration pins when B.3.3 assigns a block function to
// its var: as the declaration is evaluated, with what the block's binding
// holds then, not as the block is entered, as in Node.
func TestAnnexBAliasAtTheDeclaration(t *testing.T) {
	t.Parallel()
	evalCases(t, []struct{ src, want string }{
		{`(function () { { f = 1; function f() {} } return typeof f })()`, "number"},
		{`(function () { var h = () => typeof g, x; { x = h(); function g() {} } return x + "," + typeof g })()`, "undefined,function"},
		{`(function () { var r = []; for (var i = 0; i < 2; i++) { r.push(typeof k); { function k() {} } } return r.join() })()`, "undefined,function"},
		{`(function () { { function m() { return 1 } m = 2; } return typeof m })()`, "function"},
		{`(function () { switch (2) { case 1: function s() {} } return typeof s })()`, "undefined"},
		{`{ q = 5; function q() {} } typeof q`, "number"},
		{`var t0 = typeof w; { function w() {} } t0 + "," + typeof w`, "undefined,function"},
	})
}

// TestAnnexBBlockFunctionHoisting pins where B.3.3 hoists a function declared
// in a block to a var of the same name: exactly where replacing the
// declaration with `var f` would be legal and f is not a parameter.
func TestAnnexBBlockFunctionHoisting(t *testing.T) {
	t.Parallel()
	evalCases(t, []struct{ src, want string }{
		// A let at the function's top level is in the way.
		{`(function () { let f = 1; { function f() {} } return f; })()`, "1"},
		{`let g1 = 1; { function g1() {} } g1`, "1"},
		// A top-level function of the same name is the var, and is updated.
		{`(function () { { function f() { return "inner"; } } var r = f(); function f() { return "outer"; } return r; })()`, "inner"},
		// A simple catch parameter is passed over; a destructured one is in
		// the way, and then no binding is made at all.
		{`(function () { try { throw 0; } catch (f) { { function f() {} } } return typeof f; })()`, "function"},
		{`(function () { try { f; } catch (e) { var r = e.name; } try { throw {}; } catch ({ f }) { { function f() {} } } return r; })()`, "ReferenceError"},
		{`try { throw 0; } catch (g2) { { function g2() {} } } typeof g2`, "function"},
		// Nothing is hoisted over a parameter.
		{`(function (f) { { function f() {} } return typeof f; })(1)`, "number"},
		// Eval code hoists into the caller's variable scope, parameters and
		// all, unless a lexical binding of the caller is in the way -- which
		// skips the hoist rather than failing the eval.
		{`(function (f) { eval("{ function f() {} }"); return typeof f; })(1)`, "function"},
		{`(function () { let f = 1; eval("{ function f() {} }"); return f; })()`, "1"},
		{`(function () { eval("try { throw 0; } catch (f) { { function f() {} } }"); return typeof f; })()`, "function"},
		{`(function () { let f = 1; try { eval("var f"); } catch (e) { return e.name; } })()`, "SyntaxError"},
		// Test262 against V8: the arguments object counts as a parameter, so
		// a block function named arguments leaves it alone. V8 replaces it,
		// as WithNodeQuirks does; see TestNodeQuirksLanguage.
		{`(function () { { function arguments() {} } return typeof arguments; })()`, "object"},
		{`(function (...a) { { function arguments() {} } return typeof arguments; })()`, "object"},
		// Test262 against V8: an enclosing block's function of the same name
		// is in the way of the inner one, which stays in its block. V8 hoists
		// the inner one, as WithNodeQuirks does.
		{`(function () { { function f() { return 1; } { function f() { return 2; } } } return f(); })()`, "1"},
		{`(function () { { function f() { return 1; } if (true) function f() { return 2; } } return f(); })()`, "1"},
	})
}

// TestNodeQuirksLanguage pins where WithNodeQuirks follows V8 rather than the
// standard in the language itself, each case with the answer standards mode
// gives beside Node's.
func TestNodeQuirksLanguage(t *testing.T) {
	t.Parallel()
	cases := []struct{ src, standard, node string }{
		// Strict code may assign to a call: the call is made, and then the
		// assignment is a ReferenceError.
		{`var r = []; function f() { r.push("f"); return {}; }
		try { eval("'use strict'; f() = (r.push('rhs'), 1)"); } catch (e) { r.push(e.name); }
		r.join()`, "SyntaxError", "f,ReferenceError"},
		{`var r = []; function f() { r.push("f"); return {}; }
		try { eval("'use strict'; for (f() of [1]) ;"); } catch (e) { r.push(e.name); }
		r.join()`, "SyntaxError", "f,ReferenceError"},
		{`try { new Function("'use strict'; if (false) f()++;"); "parsed" } catch (e) { e.name }`, "SyntaxError", "parsed"},
		// Neither mode lets a logical assignment or a pattern hold a call.
		{`try { new Function("'use strict'; f() &&= 1"); "parsed" } catch (e) { e.name }`, "SyntaxError", "SyntaxError"},
		{`try { new Function("[f()] = []"); "parsed" } catch (e) { e.name }`, "SyntaxError", "SyntaxError"},
		// A block-level function named arguments replaces the arguments object.
		{`(function (x) { var a = typeof arguments; { function arguments() {} } return a + "," + typeof arguments; })(1)`,
			"object,object", "object,function"},
		{`(function (...x) { { function arguments() {} } return typeof arguments; })()`, "object", "function"},
		{`(function (...x) { { function arguments() {} } return arguments.length; })(5, 6)`, "2", "0"},
		{`(function (x) { if (1) function arguments() {} return typeof arguments[0]; })(5)`, "number", "undefined"},
		{`(function (x) { { function arguments() {} } return Math.max.apply(null, arguments); })(5)`, "5", "-Infinity"},
		// A parameter of the name still stops the hoist.
		{`(function (arguments) { { function arguments() {} } return typeof arguments; })(1)`, "number", "number"},
		// A function nested in a block that already declares one of its name
		// is hoisted too, as deep as it is.
		{`(function () { { function h() { return 1; } { function h() { return 2; } } var x = h(); } return x + "," + h(); })()`,
			"1,1", "1,2"},
		{`(function () { { function h() { return 1; } { { function h() { return 3; } } } } return h(); })()`, "1", "3"},
		{`{ function g1() { return 1; } { function g1() { return 2; } } } g1()`, "1", "2"},
		// A script's functions are created before its vars, and V8 creates
		// them in the order they are written.
		{`var v1; function fn1() {} var v2; function fn2() {}
Object.keys(globalThis).filter(k => /^(v|fn)[0-9]$/.test(k)).join()`, "fn1,fn2,v1,v2", "v1,fn1,v2,fn2"},
		// Annex B's for-in initializer resolves its name before its value
		// is made (B.3.5); V8 resolves it after, so that under a with
		// statement an initializer that deletes the property writes the
		// var (KI-87). Each turn's store resolves the name anew in both.
		{`var o = {d: 0}; with (o) { for (var d = (delete o.d, 5) in {}) ; } o.d + " " + typeof d`,
			"5 undefined", "undefined number"},
		{`var o = {d: 0}; with (o) { for (var d = 5 in {k: 1}) ; } o.d + " " + typeof d`, "k undefined", "k undefined"},
		{`function g() { eval("for (var c = 3 in {}) ;"); return c } g()`, "3", "3"},
		// A class checks what it extends and reads its prototype before it
		// evaluates a computed key (15.7.14); V8 evaluates every key first.
		{`var r = []; var k = s => (r.push(s), s);
		try { (class extends (k("heritage"), 1) { [k("a")]() {} static [k("b")] = 1; [k("c")] = 1 }) } catch (e) { r.push(e.name); }
		r.join()`, "heritage,TypeError", "heritage,a,b,c,TypeError"},
		{`var r = []; var k = s => (r.push(s), s);
		var P = function () {}.bind(); Object.defineProperty(P, "prototype", {get() { r.push("prototype"); return null }});
		var C = class X extends P { static [k("a")]() { return X } get [k("b")]() {} static s = r.push("static"); };
		r.join() + " " + (C.a() === C) + (Object.getPrototypeOf(C) === P) + Object.getPrototypeOf(C.prototype)`,
			"prototype,a,b,static truetruenull", "a,b,prototype,static truetruenull"},
		{`var r = []; var k = s => (r.push(s), s);
		try { (class extends (k("heritage"), 1) { static [k("prototype")]() {} [k("b")]() {} }) } catch (e) { r.push(e.name); }
		r.join()`, "heritage,TypeError", "heritage,prototype,TypeError"},
		{`var r = []; class P { constructor() { r.push("P") } m() { return "P.m" } static s() { return "P.s" } }
		class C extends P { ["m"]() { return super.m() + "C" } static ["s"]() { return super.s() + "C" } ["f"] = r.push("f") }
		r.push(new C().m(), C.s()); r.join()`, "P,f,P.mC,P.sC", "P,f,P.mC,P.sC"},
		// So does a var statement's (test262's
		// statements/variable/binding-resolution.js has the standard's).
		{`var o = {k: 0}; with (o) { var k = (delete o.k, 5); } o.k + " " + typeof k`, "5 undefined", "undefined number"},
		{`function g() { var o = {k: 0}; with (o) { var k = (delete o.k, 5); } return o.k + " " + k } g()`,
			"5 undefined", "undefined 5"},
		{`var o = {k: 0}; with (o) { var k = 6; } o.k + " " + typeof k`, "6 undefined", "6 undefined"},
		{`function g() { eval("var e = (delete e, 7)"); return e } var e = 1; g()`, "7", "7"},
		{`function g() { var c; with ({c: 0}) { for (var c = (log = typeof c, 4) in {}) ; } return log + " " + c } var log; g()`,
			"number undefined", "number undefined"},
		// Strict code assigning to a global asks a proxy on the global
		// object's chain whether it has the name; V8 asks it nothing (KI-34).
		{`Object.setPrototypeOf(globalThis, new Proxy(Object.getPrototypeOf(globalThis), {has(t, k) {
			if (k === "unasked") throw "asked"; return Reflect.has(t, k) }}));
		try { (0, eval)("'use strict'; unasked = 1; 'stored'") } catch (e) { e }`, "asked", "stored"},
		// The standard refuses a finite take or drop count past 2^53 - 1;
		// V8 takes it (KI-45). Both refuse NaN and negatives, with V8's
		// message.
		{`const e = (f) => { try { return f() } catch (x) { return x.name + ": " + x.message } };
		const it = () => [1, 2, 3].values();
		[e(() => it().take(2 ** 53).toArray().join()), e(() => it().drop(1e300).toArray().length),
		 e(() => it().take(Infinity).toArray().join()), e(() => it().take(-1)), e(() => it().drop(NaN))].join(" | ")`,
			"RangeError: 9007199254740992 must be at most 2^53 - 1 | RangeError: 1e+300 must be at most 2^53 - 1 | 1,2,3 | " +
				"RangeError: -1 must be positive | RangeError: NaN must be positive",
			"1,2,3 | 0 | 1,2,3 | RangeError: -1 must be positive | RangeError: NaN must be positive"},
		// setYear reads the time value before it converts the year; V8
		// reads it after, so a valueOf that invalidates the date leaves
		// setYear starting from the epoch.
		{`var d = new Date(2000, 5, 15); d.setYear({ valueOf() { d.setTime(NaN); return 1 } });
		[d.getFullYear(), d.getMonth(), d.getDate()].join()`, "1901,5,15", "1901,0,1"},
		// Anything else in the enclosing block still stops it.
		{`(function () { { let h = 1; { function h() {} } } return typeof h; })()`, "undefined", "undefined"},
		{`(function () { { async function h() {} { function h() {} } } return typeof h; })()`, "undefined", "undefined"},
	}
	for _, mode := range []struct {
		name string
		opts []quickjs.Option
		want func(standard, node string) string
	}{
		{"standard", nil, func(s, _ string) string { return s }},
		{"node", []quickjs.Option{quickjs.WithNodeQuirks()}, func(_, n string) string { return n }},
	} {
		t.Run(mode.name, func(t *testing.T) {
			for _, tc := range cases {
				rt := quickjs.New(mode.opts...)
				v, err := rt.Eval(tc.src)
				want := mode.want(tc.standard, tc.node)
				if err != nil {
					t.Errorf("%s: %v", tc.src, err)
				} else if got := v.String(); got != want {
					t.Errorf("%s = %q, want %q", tc.src, got, want)
				}
				rt.Close()
			}
		})
	}

	// A module is strict code, and takes the quirk too.
	for _, quirks := range []bool{false, true} {
		var opts []quickjs.Option
		if quirks {
			opts = append(opts, quickjs.WithNodeQuirks())
		}
		rt := quickjs.New(opts...)
		_, err := rt.EvalModule("m.js", `function f() {} if (false) f() = 1;`)
		if (err == nil) != quirks {
			t.Errorf("module assigning to a call with quirks=%v: %v", quirks, err)
		}
		rt.Close()
	}
}

// TestAnnexBBuiltins pins the web-compat built-ins Annex B describes.
func TestAnnexBBuiltins(t *testing.T) {
	t.Parallel()
	evalCases(t, []struct{ src, want string }{
		// A class escape as a range's upper end makes the range three
		// alternatives: the lower end, the hyphen, and the class.
		{`var re = /[a-\s]/; [re.test("a"), re.test("-"), re.test(" "), re.test("b")].join()`, "true,true,true,false"},
		// substr clamps an infinite length rather than overflowing it.
		{`JSON.stringify(["abc".substr(1, Infinity), "abc".substr(-Infinity, 2), "abc".substr(1, -Infinity)])`, `["bc","ab",""]`},
		// setYear truncates before asking whether the year is two digits.
		{`var d = new Date(2000, 0, 1), e = new Date(2000, 0, 1); d.setYear(99.7); e.setYear(-0.5); [d.getFullYear(), e.getFullYear()].join()`, "1999,1900"},
		{`Date.prototype.toGMTString === Date.prototype.toUTCString`, "true"},
	})
}

// TestAnnexBHTMLComments pins the comments scripts keep from pages that hid
// them from old browsers: <!-- anywhere, and --> where only whitespace and
// comments precede it on its line.
func TestAnnexBHTMLComments(t *testing.T) {
	t.Parallel()
	evalCases(t, []struct{ src, want string }{
		{"var x = 1; <!-- x = 2\n x", "1"},
		{"var y = 1;\n--> y = 2\ny", "1"},
		{"/* c */ --> z\n 3", "3"},
		{"var a = 1; /* one\n two */ --> a = 2\na", "1"},
		// Elsewhere --> is a decrement and a comparison.
		{"var w = 5; w-->0; w", "4"},
	})
	// A module has neither.
	rt := quickjs.New()
	defer rt.Close()
	if _, err := rt.EvalModule("m.js", "<!-- x\n"); err == nil {
		t.Fatal("<!-- in a module: no error")
	}
}

// TestAnnexBForInInitializer pins that sloppy code may give a for-in's var an
// initializer, assigned once before the object is evaluated, and that nothing
// else may.
func TestAnnexBForInInitializer(t *testing.T) {
	t.Parallel()
	evalCases(t, []struct{ src, want string }{
		{`var log = []; for (var a = (log.push("init"), 0) in (log.push("obj"), {k: 1})) log.push(a); log.join() + " " + a`, "init,obj,k k"},
		{`for (var b = 7 in {}) ; b`, "7"},
		{`var errs = [];
		for (var src of ["for (a = 0 in {}) ;", "'use strict'; for (var a = 0 in {}) ;", "for (let a = 0 in {}) ;",
			"for (var [a] = 0 in {}) ;", "for (var a = 0 of []) ;"]) {
			try { new Function(src); errs.push("ok") } catch (e) { errs.push(e.constructor.name) }
		}
		errs.join()`, "SyntaxError,SyntaxError,SyntaxError,SyntaxError,SyntaxError"},
		// Under a with statement and in eval code, where an object or the
		// eval's variables may answer the name, the initializer and each
		// turn's store are two writes of one name (KI-87).
		{`with ({}) { for (var c = 1 in {}) ; } c`, "1"},
		{`new Function("with ({}) { for (var c = 2 in {}) ; } return c")()`, "2"},
		{`function g() { eval("for (var c = 3 in {}) ;"); return c } g()`, "3"},
		{`function g() { eval("for (var c = 3 in {k: 1}) ;"); return c } g()`, "k"},
		{`function g() { var c; with ({c: 0}) { for (var c = 4 in {k: 1}) ; } return c } String(g())`, "undefined"},
		// The initializer writes through the object its reference named
		// before the value was made, deleted or not (B.3.5's ResolveBinding
		// before the Initializer, as test262's
		// statements/variable/binding-resolution.js has it of a var
		// statement; Node writes the var, "undefined number"); each turn
		// resolves the name anew.
		{`var o = {d: 0}; with (o) { for (var d = (delete o.d, 5) in {}) ; } o.d + " " + typeof d`, "5 undefined"},
		{`var p = {e: 0}; with (p) { for (var e = 6 in {k: 1, l: 1}) delete p.e; } p.e + " " + e`, "undefined l"},
	})
}

// TestAnnexBCallAssignmentTarget pins that sloppy code may assign to a call:
// the call is made, and then the assignment throws a ReferenceError without
// evaluating the value. Strict code, logical assignment and super() and
// import() calls keep the SyntaxError.
func TestAnnexBCallAssignmentTarget(t *testing.T) {
	t.Parallel()
	evalCases(t, []struct{ src, want string }{
		{`var r, out = [];
		function f() { r.push("f"); return {}; }
		for (var src of ["f() = (r.push('rhs'), 1)", "f() += 1", "f()++", "--f()",
			"for (f() in {x: 1}) ;", "for (f() of [1]) ;", "for (f() in {}) ;", "[f() = 1]"]) {
			r = [];
			try { eval(src); r.push("ok") } catch (e) { r.push(e.constructor.name) }
			out.push(r.join());
		}
		out.join(" ")`, "f,ReferenceError f,ReferenceError f,ReferenceError f,ReferenceError f,ReferenceError f,ReferenceError ok f,ReferenceError"},
		{`var errs = [];
		for (var src of ["f() &&= 1", "f() ??= 1", "'use strict'; f() = 1", "'use strict'; f()++",
			"'use strict'; for (f() in {}) ;", "[f()] = []", "({a: f()} = {})", "import('x') = 1"]) {
			try { new Function(src); errs.push("ok") } catch (e) { errs.push(e.constructor.name) }
		}
		errs.join()`, "SyntaxError,SyntaxError,SyntaxError,SyntaxError,SyntaxError,SyntaxError,SyntaxError,SyntaxError"},
	})
}

// TestNodeQuirksTemporalRange pins the one difference in formatting Temporal
// plain values at the ends of their range: the standard, as test262's
// temporal-objects-no-time-clip tests have it, formats them; V8 refuses a
// plain date whose midnight, or a plain date-time, past the instants a Date
// can hold (KI-55).
func TestNodeQuirksTemporalRange(t *testing.T) {
	t.Parallel()
	src := `const t = (f) => { try { return f() } catch (e) { return e.name + ": " + e.message } };
		const dtf = new Intl.DateTimeFormat("en", {timeZone: "UTC"});
		[new Temporal.PlainDate(-271821, 4, 19), new Temporal.PlainDate(-271821, 4, 20),
		 new Temporal.PlainDate(275760, 9, 13), new Temporal.PlainDateTime(275760, 9, 13, 23, 59),
		 new Temporal.PlainDateTime(-271821, 4, 20)].map((v) => t(() => dtf.format(v))).join(" | ")`
	for _, c := range []struct {
		quirks bool
		want   string
	}{
		{false, "4/19/271822 | 4/20/271822 | 9/13/275760 | 9/13/275760, 11:59:00 PM | 4/20/271822, 12:00:00 AM"},
		{true, "RangeError: Temporal error: Instant nanoseconds are not within a valid epoch range. | 4/20/271822 | " +
			"9/13/275760 | RangeError: Temporal error: Instant nanoseconds are not within a valid epoch range. | " +
			"4/20/271822, 12:00:00 AM"},
	} {
		var opts []quickjs.Option
		if c.quirks {
			opts = append(opts, quickjs.WithNodeQuirks())
		}
		rt := quickjs.New(opts...)
		v, err := rt.Eval(src)
		if err != nil || v.String() != c.want {
			t.Errorf("quirks %v:\n got %v, %v\nwant %s", c.quirks, v, err, c.want)
		}
		rt.Close()
	}
}
