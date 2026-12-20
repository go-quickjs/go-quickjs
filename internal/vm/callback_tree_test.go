package vm

import "testing"

// A callback a built-in calls for each element is called by callDirect,
// which enters its register code directly (regDirect): what an arrow
// captured -- its this, its new.target, the bindings it writes -- what it
// throws, and a recursion through tail calls under a built-in are as they
// are when it is run by runFD. Each callback has a local of its own, so
// that it is no pure body and is run as register code, not by pureCall.
// Map's and Set's forEach, Array.from's mapping, replace's function and
// JSON's replacer and reviver call theirs as the array methods do.
func TestCallbackTreeRest(t *testing.T) {
	t.Parallel()
	const src = `
		var out = [], last
		function sums(a) {
			var s = 0, seen = 0
			a.forEach((x) => { let _k = 0; s += x + _k })
			var f = a.find((x) => { let _k = 0; seen += x; return x === 3 + _k })
			var e = a.every((x) => { let _k = 1; seen += _k; return x < 10 })
			var r = a.reduce((acc, x) => { let _k = 0; seen++; return acc + x * 2 + _k }, 0)
			var m = a.map((x) => { let _k = 0; seen++; return x * 3 + _k })
			return [s, f, e, r, m.join(','), seen].join(' ')
		}
		for (var i = 0; i < 3; i++) out.push(sums([1, 2, 3, 4]))
		out.push(sums(new Int16Array([1, 2, 3, 4])))
		function keyed() {
			var s = '', n = 0
			new Map([['a', 1], ['b', 2]]).forEach((v, k) => { let _k = ''; s += k + v + _k })
			new Set([5, 6]).forEach((v, k, set) => { let _k = 0; n += v + k + set.size + _k })
			var from = Array.from([1, 2, 3], (x, i) => { let _k = 0; return x * 10 + i + _k })
			var rep = 'a-b-c'.replace(/-/g, (m) => { let _k = '+'; return _k + m })
			var json = JSON.stringify({ a: 1, b: [2] }, (k, v) => { let _k = 0; return typeof v === 'number' ? v + 100 + _k : v })
			var back = JSON.parse('{"a":1,"b":2}', (k, v) => { let _k = 0; return typeof v === 'number' ? v * 2 + _k : v })
			return [s, n, from.join(','), rep, json, back.a + back.b].join(' ')
		}
		for (var i = 0; i < 2; i++) out.push(keyed())
		class Tally {
			constructor() { this.sum = 0 }
			add(a) { a.forEach((x) => { let _k = 0; this.sum += x + _k }); return this.sum }
		}
		var t = new Tally()
		t.add([1, 2]); out.push(t.add(new Float64Array([0.5, 0.25])))
		function Made() { this.seen = []; [1, 2].forEach((x) => { let _k = 0; this.seen.push(typeof new.target + x + _k) }) }
		out.push(new Made().seen.join(','))
		function thrower(a) {
			try {
				a.forEach((x) => { let _k = 0; if (x === 2 + _k) throw new RangeError('at ' + x) })
			} catch (e) {
				return e.name + ' ' + e.message
			}
			return 'none'
		}
		out.push(thrower([1, 2, 3]), thrower(new Map([[1, 2]])), thrower([1, 2, 3]))
		var down = (n) => { 'use strict'; let _k = 0; return n === 0 ? 'bottom' + _k : down(n - 1) }
		out.push([3, 100000].map(down).join(','))
		function Outer() { this.v = 'outer'; this.f = () => { let _k = 0; return this.v + _k } }
		var o = new Outer()
		out.push([1, 2].map(o.f).join(','))
		last = (x) => { let _k = 0; return x + _k }
		;[1, 2].map(last)
		out.join(' | ')`
	// QuickJS and Node give the same, but for the recursion 100,000 deep,
	// which neither makes in tail position: at 1,000 deep they agree.
	const want = "10 3 true 20 3,6,9,12 18 | 10 3 true 20 3,6,9,12 18 | 10 3 true 20 3,6,9,12 18 | " +
		"10 3 true 20 3,6,9,12 18 | a1b2 26 10,21,32 a+-b+-c {\"a\":101,\"b\":[102]} 6 | " +
		"a1b2 26 10,21,32 a+-b+-c {\"a\":101,\"b\":[102]} 6 | 3.75 | function10,function20 | " +
		"RangeError at 2 | RangeError at 2 | RangeError at 2 | bottom0,bottom0 | outer0,outer0"
	r := newTestRuntime(t, Config{})
	v, err := r.Run(compileForTest(t, src))
	var planned bool
	if err == nil {
		g, gerr := r.Run(compileForTest(t, `last`))
		if gerr != nil {
			t.Fatal(gerr)
		}
		planned = g.Object().fn().regCall != nil
	}
	r.Close()
	if err != nil {
		t.Fatal(err)
	}
	if got := v.String().Go(); got != want {
		t.Errorf("got:\n%s\nwant\n%s", got, want)
	}
	if !planned {
		t.Errorf("the arrow a built-in called is not one callDirect runs on its tree (treeRest)")
	}
}

// A reducer sees the original index in either direction. A reducer that
// keeps its arguments gets all four even with only two parameters.
func TestReduceCallbackArguments(t *testing.T) {
	t.Parallel()
	const src = `
		function check(a, method) {
			const saved = [];
			const byIndex = a[method]((s, x, i, receiver) =>
				s + (receiver === a ? x + i : -1), "");
			a[method](function(s, x) {
				saved.push(arguments);
				return s + x;
			}, 0);
			return byIndex + "/" + saved.map(args =>
				[args.length, args[0], args[1], args[2], args[3] === a].join(":")).join(",");
		}
		const out = [];
		for (const a of [[2, 5], new Uint8Array([2, 5])]) {
			out.push(check(a, "reduce"), check(a, "reduceRight"));
		}
		out.join("|")`
	const pair = "26/4:0:2:0:true,4:2:5:1:true|62/4:0:5:1:true,4:5:2:0:true"
	for _, native := range []bool{false, true} {
		if _, got := regGoTableRuntime(t, src, native); got != pair+"|"+pair {
			t.Fatalf("native %v: got %q, want %q", native, got, pair+"|"+pair)
		}
	}
}

// The list a callback keeps is its own even when another callback runs
// inside it. The mapped parameters belong to that call after it returns.
func TestRetainedCallbackArguments(t *testing.T) {
	t.Parallel()
	const src = `
		var a = [3, 5], saved = [];
		function nested(x, ...rest) {
			return x + rest[0] + rest[1].length;
		}
		function outer(x) {
			var i = arguments[1];
			saved.push([arguments, () => x]);
			x += [10, 20].map(nested)[i];
			if (i === 1) throw new RangeError("stop");
			return arguments[0];
		}
		var result = [];
		for (var j = 0; j < 3; j++) {
			try { a.map(outer); } catch (e) { result.push(e.name); }
		}
		saved[0][0][0] = 99;
		result.push(saved.map(([v, get]) =>
			[v.length, v[0], get(), v[1], v[2] === a].join(":")).join(","));
		result.join("|")
	`
	const pair = "3:15:15:0:true,3:28:28:1:true"
	const want = "RangeError|RangeError|RangeError|3:99:99:0:true,3:28:28:1:true," + pair + "," + pair
	for _, jit := range []bool{false, jitBuilt} {
		r := newTestRuntime(t, Config{JIT: jit})
		defer r.Close()
		v, err := r.Run(compileForTest(t, src))
		if err != nil {
			t.Fatal(err)
		}
		if got := v.String().Go(); got != want {
			t.Fatalf("jit %v: got %q, want %q", jit, got, want)
		}
		if len(r.argStack) != 0 {
			t.Fatalf("jit %v: kept %d arguments after a throw", jit, len(r.argStack))
		}
		for _, name := range []string{"outer", "nested"} {
			cb := r.regCallbackOf(r.global.getOwn(r.atoms.intern(name)).value(), Undefined)
			if cb == nil || !cb.c.args {
				t.Fatalf("jit %v: %s was not kept with its arguments", jit, name)
			}
			cb.end()
		}
	}
}
