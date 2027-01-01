package quickjs_test

import (
	"errors"
	"fmt"
	"strings"
	"testing"

	quickjs "github.com/go-quickjs/go-quickjs"
)

// What a host's call of a function answers does not depend on whether it is one
// that is entered at once or one that the general call takes: each kind once.
func TestHostCallsEveryKind(t *testing.T) {
	t.Parallel()
	for _, c := range []struct{ fn, want string }{
		{"(function (a, b) { 'use strict'; return [this, a, b, arguments.length, new.target].join() })", ",1,,1,"},
		{"(function (a) { return this === globalThis })", "true"},
		{"((a, ...r) => [a, r.length].join())", "1,0"},
		{"(function () { return (a) => [this.x, a, typeof new.target].join() }).call({ x: 7 })", "7,1,undefined"},
		{"new (function F() { this.f = () => new.target === F })().f", "true"},
		{"(() => { let f; class A {}; class B extends A { constructor() { f = () => this; try { f() } catch {} ; super() } } ; new B; return f })()", "[object Object]"},
		{"(() => { let f; class A {}; class B extends A { constructor() { f = () => this; return {} } } ; new B; return f })()", "ReferenceError"},
		{"(class {})", "TypeError"},
		{"(function* () { yield 1 })", "[object Generator]"},
		{"(async function () {})", "[object Promise]"},
		{"(function (a) { return [this.y, a].join() }).bind({ y: 3 }, 4)", "3,4"},
		{"new Proxy(function () {}, { apply(t, th, args) { return 'trap' + args } })", "trap1"},
		{"Math.abs", "1"},
		{"(function (a) { return eval('a + 1') })", "2"},
		{"(function () { with ({ z: 5 }) return (function () { return z })})()", "5"},
		{"(function f(n) { return f(n + 1) })", "RangeError"},
		{"(function () { throw new TypeError('own') })", "TypeError"},
		{"({})", "not a function"},
	} {
		rt := quickjs.New()
		inside := ""
		show := func(v quickjs.Value, err error) string {
			var js *quickjs.Error
			switch {
			case errors.As(err, &js):
				return js.Error()
			case err != nil:
				return err.Error()
			}
			return v.String()
		}
		if err := rt.Set("host", func(f quickjs.Value) { inside = show(f.Call(1)) }); err != nil {
			t.Fatal(err)
		}
		f, err := rt.Eval(c.fn)
		if err != nil {
			t.Fatalf("%s: %v", c.fn, err)
		}
		outside := show(f.Call(1))
		if err := rt.Set("f", f); err != nil {
			t.Fatal(err)
		}
		for round := range 3 {
			if _, err := rt.Eval("(function () { for (let i = 0; i < 3; i++) host(f) })()"); err != nil {
				t.Fatalf("%s: round %d: %v", c.fn, round, err)
			}
		}
		for where, got := range map[string]string{"with no script under way": outside, "in a host's function": inside} {
			if got != c.want && !strings.Contains(got, c.want) {
				t.Errorf("%s called %s: %q, want %q", c.fn, where, got, c.want)
			}
		}
		rt.Close()
	}
}

// A host's function called by a script gets its arguments, its frame and its
// errors through whatever the site has learned: the first call, one it knows, one
// through Function.prototype.call, as a method, and after the site has seen others.
func TestHostFunctionsCalledEveryWay(t *testing.T) {
	t.Parallel()
	rt := quickjs.New()
	defer rt.Close()
	if err := rt.Set("add", func(a, b int) (int, error) {
		if b < 0 {
			return 0, fmt.Errorf("b is %d", b)
		}
		return a + b, nil
	}); err != nil {
		t.Fatal(err)
	}
	v, err := rt.Eval(`(function () {
		"use strict";
		let out = [], o = { add }, js = (a, b) => a * b;
		function site(f, a, b) { return f(a, b) }
		for (let i = 0; i < 4; i++) out.push(add(i, 1), o.add(i, 2), add.call(null, i, 3), site(i & 1 ? js : add, i, 4), site(Math.max, i, 2));
		try { add(1, -1) } catch (e) { out.push(e.message) }
		try { (function f(n) { return n ? f(n - 1) + add(1, 1) : add(1, -2) })(5) } catch (e) { out.push(e.message, /at f/.test(e.stack)) }
		function deep() { try { return deep() } catch (e) { return add(20, 22) } }
		out.push(deep());
		return out.join();
	})()`)
	if err != nil {
		t.Fatal(err)
	}
	const want = "1,2,3,4,2,2,3,4,4,2,3,4,5,6,2,4,5,6,12,3,b is -1,b is -2,true,42"
	if v.String() != want {
		t.Errorf("got %s\nwant %s", v.String(), want)
	}
}
