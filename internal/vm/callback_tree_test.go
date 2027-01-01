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
	var got string
	var planned bool
	if err == nil {
		got = r.strCopyGo(v.String())
		g, gerr := r.Run(compileForTest(t, `last`))
		if gerr != nil {
			t.Fatal(gerr)
		}
		planned = r.objFn(g.Object()).regCall != nil
	}
	r.Close()
	if err != nil {
		t.Fatal(err)
	}
	if got != want {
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
		if got := r.strGo(v.String()); got != want {
			t.Fatalf("jit %v: got %q, want %q", jit, got, want)
		}
		if len(r.argStack) != 0 {
			t.Fatalf("jit %v: kept %d arguments after a throw", jit, len(r.argStack))
		}
		for _, name := range []string{"outer", "nested"} {
			cb := r.regCallbackOf(r.objGetOwn(r.global, r.atoms.intern(name)).value(), Undefined)
			if cb == nil || !cb.c.args {
				t.Fatalf("jit %v: %s was not kept with its arguments", jit, name)
			}
			cb.end()
		}
	}
}

// What a built-in enters script by -- a generator it steps, a disposer, a
// callback it keeps ready with its arguments -- has the frames an ordinary
// call would have: in Error's stack, to a sloppy function's caller, and in
// how deep the recursion goes before the frames' RangeError, the same in
// every tier, an array method optimized code has inlined with its callback
// included.
func TestBuiltinEntryFrames(t *testing.T) {
	t.Parallel()
	const src = `
		var seen;
		function note() {
			var at = new Error("at").stack.split("\n").slice(2, 5).map(l => /at (?:new )?([\w.]*)/.exec(l)[1]);
			seen = at.join(">") + "/" + note.caller.name;
		}
		function* gen(n) { for (var i = 0; i < n; i++) yield i; note() }
		function from() { Array.from(gen(2)) }
		function typed() { Uint8Array.from(gen(40)) }
		function set() { new Set(gen(2)) }
		function dispose() { using a = {[Symbol.dispose]: function close() { note() }} }
		function keep() { [1, 2].map(function kept(x) { if (arguments[1]) note() }) }
		function rest() { [1, 2].forEach(function kept(...r) { if (r[1]) note() }) }
		function run(fs) {
			var out = new Set;
			for (var i = 0; i < 60; i++)
				for (var j = 0; j < fs.length; j++) { var f = fs[j]; f(); out.add(seen) }
			return [...out].join();
		}
		// How many calls of f nest, each of which calls the next.
		function depth(f) {
			var n = 0;
			function next() { n++; f(next) }
			try { next() } catch (e) {
				while (e instanceof SuppressedError) e = e.error;
				if (!(e instanceof RangeError)) throw e;
			}
			return n;
		}
		function viaGen(k) { Array.from(function* () { yield 1; k() }()) }
		function viaDispose(k) { using a = {[Symbol.dispose]: k} }
		function viaKept(k) { [1].map(function () { arguments; k() }) }`
	const entries = "gen>gen.next>Array.from/gen,gen>gen.next>Uint8Array.from/gen,gen>gen.next>Set/gen," +
		"Object.close>dispose>run/close"
	const kept = "kept>Array.map>keep/kept,kept>Array.forEach>rest/kept"
	eval := func(r *Runtime, src string) string {
		t.Helper()
		v, err := r.Run(compileForTest(t, src))
		if err != nil {
			t.Fatal(err)
		}
		return r.strGo(v.String())
	}
	var depths string
	for i, cfg := range []Config{nativeConfig(true), nativeConfig(false), {JIT: true}} {
		if cfg.JIT && !jitBuilt {
			continue
		}
		r := newTestRuntime(t, cfg)
		defer r.Close()
		eval(r, src+"\n''")
		if got := eval(r, "run([from, typed, set, dispose])"); got != entries {
			t.Errorf("tier %d: got %s\nwant %s", i, got, entries)
		}
		if got := eval(r, "run([keep, rest])"); got != kept {
			t.Errorf("tier %d: got %s\nwant %s", i, got, kept)
		}
		for range 3 {
			got := eval(r, "[depth(viaGen), depth(viaDispose), depth(viaKept)].join()")
			if depths == "" {
				depths = got
			}
			if got != depths {
				t.Errorf("tier %d: depths %s, the interpreter's %s", i, got, depths)
			}
		}
	}
}
