package quickjs_test

import (
	"strings"
	"testing"

	quickjs "github.com/go-quickjs/go-quickjs"
)

// A call with a spread through a with object has the object as its
// receiver, as one without a spread does; a name the object does not
// have is called with none.
func TestWithSpreadCallReceiver(t *testing.T) {
	t.Parallel()
	checkEval(t, `var o = { v: 7, f(a, b) { return this.v + a + b } }
	  function g() { return this === globalThis }
	  var r = []
	  with (o) { r.push(f(...[1, 2]), f(1, ...[3]), g(...[])) }
	  r.join()`, "10,11,true")
	checkEval(t, `var o = { f() { "use strict"; return this === o } }
	  function h() { "use strict"; return this }
	  var r = []
	  with (o) { r.push(f(...[]), h(...[]) === undefined) }
	  r.join()`, "true,true")
}

// Inside a `with` body an unqualified name may resolve to a property of the
// object rather than to any binding, and which it is depends on what the object
// holds at the moment the name is evaluated. Nothing else in the language works
// that way, which is why it is forbidden in strict mode.
func TestWithStatement(t *testing.T) {
	t.Parallel()
	cases := []struct{ src, want string }{
		// The object shadows an outer binding, and only while it has the name.
		{`var o = {x: 1}; var x = 2; with (o) { var r = x } String(r)`, "1"},
		{`var x = 1; with ({}) { var r = x } String(r)`, "1"},
		{`var o = {x: 1}; var x = 2; with (o) { x = 5 } [o.x, x].join(",")`, "5,2"},
		{`var o = {}; var x = 2; with (o) { x = 5 } [o.x, x].join(",")`, ",5"},

		// Every form of access goes through the object.
		{`var o = {x: 1}; with (o) { var t = typeof x } t`, "number"},
		{`with ({}) { var t = typeof nowhere } t`, "undefined"},
		{`var o = {x: 1}; with (o) { var d = delete x } [d, o.x].join(",")`, "true,"},
		{`var o = {x: 1}; with (o) { x += 2 } String(o.x)`, "3"},
		{`var o = {x: 1}; with (o) { x++ } String(o.x)`, "2"},
		// A call through the object has the object as its receiver.
		{`var o = {f() { return this === o }}; with (o) { var r = f() } String(r)`, "true"},
		{`function f() { return this === undefined || this === globalThis }
		  with ({}) { var r = f() } String(r)`, "true"},

		// The object is consulted once per evaluation, not cached.
		{`var n = 0; var o = {get x() { n++; return 1 }};
		  with (o) { x; x; } String(n)`, "2"},
		// And a name can appear part-way through.
		{`var o = {}; var x = "outer";
		  with (o) { var a = x; o.x = "inner"; var b = x } [a, b].join(",")`,
			"outer,inner"},

		// A function written inside a body resolves its own names against the
		// objects too, and keeps them after the body is done.
		{`var o = {x: 1}; with (o) { var g = function () { return x } } String(g())`, "1"},
		{`var o = {x: 1}; var g; with (o) { g = () => x } o.x = 7; String(g())`, "7"},

		// Nesting: the innermost object wins.
		{`with ({x: 1}) { with ({x: 2}) { var r = x } } String(r)`, "2"},
		{`with ({x: 1}) { with ({y: 2}) { var r = x } } String(r)`, "1"},

		// Symbol.unscopables is how an object hides a name, which is what lets
		// the language keep adding array methods without breaking code that
		// uses the same name.
		{`var a = [1]; with (a) { var r = typeof values } r`, "undefined"},
		{`var values = 1; var a = [1]; with (a) { var r = values } String(r)`, "1"},
		{`var a = [1]; with (a) { var r = length } String(r)`, "1"},
		{`var a = [1]; with (a) { var r = typeof join } r`, "function"},
		{`var o = {x: 1, [Symbol.unscopables]: {x: true}}; var x = 9;
		  with (o) { var r = x } String(r)`, "9"},
		{`var o = {x: 1, [Symbol.unscopables]: {x: false}}; var x = 9;
		  with (o) { var r = x } String(r)`, "1"},

		// A primitive is boxed, as everywhere else properties are read.
		{`with ("abc") { var r = length } String(r)`, "3"},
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

	bad := []struct{ src, want string }{
		{`with (null) {}`, "TypeError"},
		{`with (undefined) {}`, "TypeError"},
		// Strict mode has no `with` at all.
		{`"use strict"; with ({}) {}`, "SyntaxError"},
		{`function f() { "use strict"; with ({}) {} }`, "SyntaxError"},
		{`class C { m() { with ({}) {} } }`, "SyntaxError"},
	}
	for _, tc := range bad {
		rt := quickjs.New()
		if _, err := rt.Eval(tc.src); err == nil {
			t.Errorf("%s: accepted, want %s", tc.src, tc.want)
		} else if !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: got %v, want %s", tc.src, err, tc.want)
		}
		rt.Close()
	}
}

// A `with` object shadows the bindings outside it and not those inside it: a
// variable declared in the body, or anywhere in a function written there, wins.
func TestWithShadowing(t *testing.T) {
	t.Parallel()
	cases := []struct{ src, want string }{
		// A var hoists out of the body, so its initializer is an ordinary
		// assignment and goes to the object.
		{`var o = {value: "obj"}; with (o) { var value = "set" }
		  [o.value, value].join(",")`, "set,"},
		// In a nested function the var belongs to the function, which is
		// inside the body, so the object is not written to.
		{`var o = {value: "obj"};
		  with (o) { var f = function () { var value = "set"; return value } }
		  [f(), o.value].join(",")`, "set,obj"},
		// A let in the body is inside it too.
		{`var o = {x: "obj"}; var r;
		  with (o) { let x = "let"; r = x } [r, o.x].join(",")`, "let,obj"},
		// And a parameter of a function written in the body.
		{`var o = {x: "obj"}; var f;
		  with (o) { f = function (x) { return x } } f("param")`, "param"},

		// Between two objects, the inner one shadows a binding declared
		// between them and the outer one does not.
		{`var r; with ({x: "outer"}) { let x = "let"; with ({y: 1}) { r = x } } r`, "let"},
		{`var r; with ({x: "outer"}) { let x = "let"; with ({x: "inner"}) { r = x } } r`,
			"inner"},

		// A named function expression's own name is its own binding.
		{`var o = {f: 1}; var g = function f() { return typeof f };
		  with (o) { var r = g() } r`, "function"},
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
}

// A generator may suspend inside a with body, and when it resumes the body
// still has to resolve names against the object. The scope chain lives on the
// frame, which a suspension discards, so it has to be saved with everything
// else -- and until it was, resuming past the end of the body underflowed the
// chain and took the host down.
func TestWithSurvivesSuspension(t *testing.T) {
	t.Parallel()
	cases := []struct{ src, want string }{
		{`function* g() { var x = 1; yield x; with ({x: 2}) { yield x } yield x }
		  var it = g();
		  [it.next().value, it.next().value, it.next().value, it.next().done].join(",")`,
			"1,2,1,true"},
		// Two objects deep, and a yield in each.
		{`function* g() {
		    with ({x: 1}) { yield x; with ({x: 2}) { yield x } yield x }
		  }
		  var it = g(); [...it].join(",")`, "1,2,1"},
		// A generator created inside a with body sees the object from its
		// declaration, not from where it is driven.
		{`var g; with ({x: "obj"}) { g = function* () { yield x } }
		  g().next().value`, "obj"},
		// yield* delegating from inside a with body.
		{`function* g() { with ({x: [1, 2]}) { yield* x } }
		  [...g()].join(",")`, "1,2"},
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
}

// The same for an async function, whose awaits are suspensions of the same
// machinery.
func TestWithSurvivesAwait(t *testing.T) {
	t.Parallel()
	rt := quickjs.New()
	defer rt.Close()

	v, err := rt.Eval(`
	    var log = [];
	    async function a() {
	      with ({x: 1}) {
	        log.push(x);
	        await 0;
	        log.push(x);
	        with ({x: 2}) { await 0; log.push(x) }
	        log.push(x);
	      }
	    }
	    a();
	    log`)
	if err != nil {
		t.Fatal(err)
	}
	// The awaits resolve as the job queue drains, which Eval does before it
	// returns.
	if got := v.String(); got != "1,1,2,1" {
		t.Errorf("log = %q, want %q", got, "1,1,2,1")
	}
}

// TestWithReferenceResolvedOnce covers a compound assignment or an update
// inside a `with` body. The name is resolved once, and the write goes back to
// whatever the read found -- even if the read removed it.
func TestWithReferenceResolvedOnce(t *testing.T) {
	t.Parallel()
	cases := []struct{ src, want string }{
		// The getter deletes the property, so a second resolution would find
		// the function's own binding instead of the object.
		{`function t() {
		    var x = 0
		    var scope = {get x() { delete this.x; return 2 }}
		    with (scope) { x ^= 3 }
		    return scope.x + "," + x
		  }
		  t()`, "1,0"},
		{`function t() {
		    var x = 0
		    var scope = {get x() { delete this.x; return 2 }}
		    with (scope) { x++ }
		    return scope.x + "," + x
		  }
		  t()`, "3,0"},
		{`function t() {
		    var x = 0
		    var scope = {get x() { delete this.x; return 2 }}
		    with (scope) { x &&= 9 }
		    return scope.x + "," + x
		  }
		  t()`, "9,0"},

		// A strict reference to a binding the object no longer has is a
		// ReferenceError rather than a property being created.
		{`var scope = {get x() { delete this.x; return 2 }}
		  var caught = ""
		  with (scope) {
		    (function () {
		      "use strict"
		      try { x ^= 3 } catch (e) { caught = e.constructor.name }
		    })()
		  }
		  caught + "," + ("x" in scope)`, "ReferenceError,false"},

		// The ordinary cases still read and write the object.
		{`function t() {
		    var x = 5, s = {x: 1}
		    with (s) { x += 2 }
		    return s.x + "," + x
		  }
		  t()`, "3,5"},
		{`function t() {
		    var x = 5
		    with ({}) { x += 2; x++ }
		    return x
		  }
		  t()`, "8"},
		{`function t() {
		    var x = 0, s = {x: 1}
		    var post, pre
		    with (s) { post = x++; pre = ++x }
		    return [post, pre, s.x, x].join(",")
		  }
		  t()`, "1,3,3,0"},
		// The postfix result is the coerced value, not the original string.
		{`function t() {
		    var s = {x: "1"}
		    var r
		    with (s) { r = x++ }
		    return typeof r + "," + r + "," + s.x
		  }
		  t()`, "number,1,2"},
		// A const in the enclosing scope is still a const when no `with`
		// object answers.
		{`var caught = ""
		  function t() {
		    const x = 1
		    with ({}) { try { x += 1 } catch (e) { caught = e.constructor.name } }
		  }
		  t(); caught`, "TypeError"},
	}
	for _, tc := range cases {
		checkEval(t, tc.src, tc.want)
	}
}

// TestWithAssignmentResolvesFirst covers a plain assignment inside a `with`
// body. The name is resolved before the value is evaluated, so a value that
// removes the property still writes to the object the name named.
func TestWithAssignmentResolvesFirst(t *testing.T) {
	t.Parallel()
	cases := []struct{ src, want string }{
		{`function t() {
		    var x = 0
		    var scope = {x: 1}
		    with (scope) { x = (delete scope.x, 2) }
		    return scope.x + "," + x
		  }
		  t()`, "2,0"},
		{`function t() {
		    var x = 0, s = {x: 1}
		    with (s) { x = 5 }
		    return s.x + "," + x
		  }
		  t()`, "5,0"},
		// A name the object does not have still lands where it would have.
		{`function t() {
		    var x = 0, s = {}
		    with (s) { x = 5 }
		    return String(s.x) + "," + x
		  }
		  t()`, "undefined,5"},
		// A strict reference to a binding the object no longer has is a
		// ReferenceError.
		{`var scope = {x: 1}
		  var caught = ""
		  with (scope) {
		    (function () {
		      "use strict"
		      try { x = (delete scope.x, 2) } catch (e) { caught = e.constructor.name }
		    })()
		  }
		  caught + "," + ("x" in scope)`, "ReferenceError,false"},
	}
	for _, tc := range cases {
		checkEval(t, tc.src, tc.want)
	}
}

// A var whose initializer runs inside a `with` body assigns to the object when
// the object has that name. The store consumes its value either way: one that
// left it behind would push whatever the enclosing loop was holding off its
// own operands.
func TestWithVarStoreLeavesTheStackAlone(t *testing.T) {
	t.Parallel()
	cases := []struct{ name, src, want string }{
		{"assigns the object", `var o = {value: "v"}
		  with (o) { var value = "assigned" }
		  o.value + "," + typeof value`, "assigned,undefined"},
		{"loop keeps going", `var o = {p1: "a", value: "v"}
		  var seen = []
		  for (var prop in o) { with (o) { var value = "x"; seen.push(prop) } }
		  seen.join()`, "p1,value"},
		{"loop with the store last", `var o = {p1: "a", value: "v"}
		  var n = 0
		  for (var prop in o) { n++; with (o) { var value = "x" } }
		  String(n)`, "2"},
		{"a name the object lacks", `var o = {p1: "a"}
		  var seen = []
		  for (var prop in o) { with (o) { var q = 1; seen.push(prop) } }
		  seen.join() + "," + q`, "p1,1"},
		{"nested loops", `var o = {a: 1, b: 2}
		  var pairs = []
		  for (var i in o) { for (var j in o) { with (o) { var a = 9; pairs.push(i + j) } } }
		  pairs.join()`, "aa,ab,ba,bb"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) { checkEval(t, tc.src, tc.want) })
	}
}

// Deciding that a `with` object answers for a name runs user code -- the
// unscopables getter, or a proxy's traps -- so the read or write that follows
// asks again whether the binding is still there.
func TestWithRechecksTheBinding(t *testing.T) {
	t.Parallel()
	cases := []struct{ name, src, want string }{
		{"the order of a read", `var log = []
		  var env = {Object: 1}
		  var proxy = new Proxy(env, {
		    has: function (t, k) { log.push("has:" + String(k)); return Reflect.has(t, k) },
		    get: function (t, k, r) { log.push("get:" + String(k)); return Reflect.get(t, k, r) },
		  })
		  with (proxy) { Object }
		  log.join("|")`,
			"has:Object|get:Symbol(Symbol.unscopables)|has:Object|get:Object"},
		{"the order of a write", `var log = []
		  var env = {p: 1}
		  var proxy = new Proxy(env, {
		    has: function (t, k) { log.push("has:" + String(k)); return Reflect.has(t, k) },
		    get: function (t, k, r) { log.push("get:" + String(k)); return Reflect.get(t, k, r) },
		    set: function (t, k, v, r) { log.push("set:" + String(k)); return Reflect.set(t, k, v) },
		  })
		  with (proxy) { p = 2 }
		  log.join("|")`,
			"has:p|get:Symbol(Symbol.unscopables)|has:p|set:p"},
		// A binding that the unscopables getter removed is gone: strict code
		// says so, sloppy code reads undefined.
		{"deleted while looking", `var env = {binding: 0}
		  Object.defineProperty(env, Symbol.unscopables, {
		    get: function () { delete env.binding; return null }})
		  var out
		  with (env) {
		    out = (function () { "use strict"
		      try { return binding } catch (e) { return e.constructor.name } })()
		  }
		  out`, "ReferenceError"},
		{"deleted in sloppy code", `var env = {binding: 0}
		  Object.defineProperty(env, Symbol.unscopables, {
		    get: function () { delete env.binding; return null }})
		  var out
		  with (env) { out = String(binding) }
		  out`, "undefined"},
		// GetBindingValue asks HasProperty again once the getter has
		// run, and answers undefined without a Get where it says no.
		{"proxy installed while looking", `var log = [], env = {x: 1}
		  Object.defineProperty(env, Symbol.unscopables, {get() {
		    delete env.x
		    Object.setPrototypeOf(env, new Proxy({}, {
		      has(t, k) { log.push("has:" + k); return false },
		      get(t, k) { log.push("get:" + k); return 42 }
		    }))
		  }})
		  function read() { with (env) { return x } }
		  String(read()) + "|" + log.join()`, "undefined|has:x"},
		{"inherited getter installed while looking", `var env = {x: 1, y: 2}
		  Object.defineProperty(env, Symbol.unscopables, {get() {
		    delete env.x
		    Object.setPrototypeOf(env, {get x() { return this.y + 1 }})
		  }})
		  function read() { with (env) { return x } }
		  String(read())`, "3"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) { checkEval(t, tc.src, tc.want) })
	}
}

// An assignment inside a `with` body resolves its name before it evaluates its
// value, so an initializer that removes the property still writes to the object
// the name named. A var's initializer is an assignment like any other.
func TestWithResolvesBeforeEvaluating(t *testing.T) {
	t.Parallel()
	cases := []struct{ src, want string }{
		{`var obj = {test262id: 1}
		  with (obj) { var test262id = delete obj.test262id }
		  [String(obj.test262id), String(test262id)].join(",")`, "true,undefined"},
		{`var obj = {x: 1}
		  var out
		  with (obj) { x = (delete obj.x, 2) }
		  [String(obj.x), String(globalThis.x)].join(",")`, "2,undefined"},
		// A name the object does not have is the binding outside it, still
		// resolved first.
		{`var y = 1
		  var obj = {}
		  with (obj) { y = (obj.y = 9, 2) }
		  [String(y), String(obj.y)].join(",")`, "2,9"},
		// The ordinary case is unchanged.
		{`var obj = {a: 1}
		  with (obj) { var a = 5 }
		  [String(obj.a), String(globalThis.a)].join(",")`, "5,undefined"},
		{`var obj = {}
		  with (obj) { var b = 5 }
		  [String(obj.b), String(b)].join(",")`, "undefined,5"},
	}
	for _, tc := range cases {
		checkEval(t, tc.src, tc.want)
	}
}

// A primitive has nowhere of its own to put a property, but a setter on the
// chain its wrapper inherits runs, with the primitive itself as the receiver.
func TestAssigningThroughAPrimitive(t *testing.T) {
	t.Parallel()
	cases := []struct{ src, want string }{
		{`var n = 0
		  Object.defineProperty(Number.prototype, "p", {set: function () { n++ }})
		  ;(0).p = 1
		  String(n)`, "1"},
		// The receiver is the primitive itself, which a strict setter sees
		// unboxed as a sloppy one would not.
		{`var seen
		  Object.defineProperty(String.prototype, "p", {
		    set: function (v) { "use strict"; seen = typeof this + ":" + this + ":" + v }
		  })
		  "x".p = 1
		  seen`, "string:x:1"},
		{`var n = 0
		  var spy = new Proxy({}, {set: function () { n++; return true }})
		  Object.setPrototypeOf(Number.prototype, spy)
		  ;(0).zz = 1
		  String(n)`, "1"},
		// With nothing on the chain to take it, the assignment fails: silently
		// in sloppy mode and with a TypeError in strict.
		{`(function () { (0).nowhere = 1; return "ok" })()`, "ok"},
		{`(function () { "use strict"
		   try { (0).nowhere = 1; return "no throw" } catch (e) { return e.constructor.name } })()`,
			"TypeError"},
		// A read-only own property of the wrapper refuses too.
		{`(function () { "use strict"
		   try { "ab".length = 5; return "no throw" } catch (e) { return e.constructor.name } })()`,
			"TypeError"},
		{`"ab".length = 5; "ab".length`, "2"},
	}
	for _, tc := range cases {
		checkEval(t, tc.src, tc.want)
	}
}

// A destructuring target is resolved before the value it receives is read,
// which nothing can see unless a `with` object is asked about the name.
func TestDestructuringResolvesTargetsFirst(t *testing.T) {
	t.Parallel()
	cases := []struct{ src, want string }{
		{`var log = []
		  var sourceKey = {toString: function () { log.push("sourceKey"); return "p" }}
		  var source = {get p() { log.push("get source"); return undefined }}
		  var env = new Proxy({}, {
		    has: function (t, pk) { log.push("binding::" + String(pk)); return false }
		  })
		  var defaultValue = 0
		  var varTarget
		  with (env) { var {[sourceKey]: varTarget = defaultValue} = source }
		  log.join(",")`,
			"binding::source,binding::sourceKey,sourceKey,binding::varTarget," +
				"get source,binding::defaultValue"},
		// The target is written to whatever the name resolved to.
		{`var o = {x: 1}
		  var x = "outer"
		  with (o) { var {p: x} = {p: 5} }
		  [o.x, globalThis.x].join(",")`, "5,outer"},
		// An array pattern resolves its targets the same way.
		{`var log = []
		  var env = new Proxy({}, {has: function (t, k) { log.push(String(k)); return false }})
		  with (env) { var [a1, b1] = [1, 2] }
		  [log.join(","), a1, b1].join("|")`, "a1,b1|1|2"},
		// And the ordinary patterns are unchanged.
		{`var {a: x1, b: y1} = {a: 1, b: 2}; [x1, y1].join(",")`, "1,2"},
		{`var [p, q = 7] = [1]; [p, q].join(",")`, "1,7"},
		{`var {m: {n} = {n: 3}} = {}; String(n)`, "3"},
		{`var o = {}
		  ;({x: o.p = 5} = {});
		  String(o.p)`, "5"},
	}
	for _, tc := range cases {
		checkEval(t, tc.src, tc.want)
	}
}

// TestWithTypeofAsksOnce covers typeof of a binding inside a with body: the
// with objects are asked about the name once, as for any other read, and
// the binding is read past the probe without asking them again.
func TestWithTypeofAsksOnce(t *testing.T) {
	t.Parallel()
	checkEval(t, `var log = []
	  var p = new Proxy({}, { has(t, k) { log.push(String(k)); return false } })
	  function f() { var x = 1; with (p) { return typeof x } }
	  f() + ":" + log.join()`, "number:x")
}

func TestWithScopeOutlivesFrame(t *testing.T) {
	t.Parallel()
	for name, opts := range map[string][]quickjs.Option{"interpreter": nil, "jit": {quickjs.WithJIT()}} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := quickjs.New(opts...)
			defer r.Close()
			got := evalString(t, r, `
 function make(a, b) {
   var fs = [];
   with (a) {
     fs.push(() => x, eval("() => x"));
     with (b) fs.push(() => x + y);
     fs.push(() => x);
   }
   with (b) fs.push(eval("() => x"));
   return fs;
 }
 function* delayed(a) {
   with (a) { yield () => x; return x; }
 }
 var a = {x: 1, y: 2}, b = {x: 3};
 var fs = make(a,b), g = delayed(a);
 fs.push(g.next().value);
 for (var i=0; i<100; i++) make({x:i},{x:-i});
 a.x = 4; b.x = 5;
 fs.map(f => f()).join() + "," + g.next().value
 `)
			if got != "4,4,7,4,5,4,4" {
				t.Fatalf("captured scopes: %s", got)
			}
		})
	}
}

// A remembered miss must stop at a proxy, and must cease to be a miss
// when a prototype gains the name or is replaced.
func TestWithMissingName(t *testing.T) {
	t.Parallel()
	checkEval(t, `
		var parent = {}, obj = Object.create(parent), calls = 0;
		for (var i = 0; i < 32; i++) parent["p" + i] = i;
		function read(o, x) { with (o) { return x } }
		var a = [read(obj, 1), read(obj, 2)];
		parent.x = 3;
		a.push(read(obj, 4));
		delete parent.x;
		a.push(read(obj, 5));
		Object.setPrototypeOf(parent, new Proxy({x: 6}, {
			has(t, k) { calls++; return Reflect.has(t, k) }
		}));
		a.push(read(obj, 7), calls);
		a.join()`, "1,2,3,5,6,2")
}

// Both the binding and its visibility can come from prototypes. Reading
// the visibility flag can change the binding before the call takes it.
func TestWithInheritedVisibility(t *testing.T) {
	t.Parallel()
	checkEval(t, `
		var flags = { f: false }, mask = Object.create(flags);
		var parent = { f() { return this.x }, [Symbol.unscopables]: mask };
		var scope = Object.create(parent);
		scope.x = 7;
		function f() { return "outer" }
		function read() { with (scope) { return f() } }
		var values = [read()];
		flags.f = true;
		values.push(read());
		var calls = 0;
		Object.defineProperty(flags, "f", { get() {
			calls++;
			scope.f = function () { return this.x + 1 };
			return false;
		}});
		values.push(read(), calls);
		values.join() `, "7,outer,8,1")
}
