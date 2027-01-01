package quickjs_test

import (
	"context"
	"errors"
	"testing"
	"time"

	quickjs "github.com/go-quickjs/go-quickjs"
)

// Nearly every Array.prototype method is generic: it works on anything with a
// length and numeric keys. That is what lets
// Array.prototype.map.call(arguments, f) work, and it is most of what test262
// exercises.
func TestArrayMethodsAreGeneric(t *testing.T) {
	t.Parallel()
	const obj = `var o = {length: 3, 0: "a", 1: "b", 2: "c"}; `
	const nums = `var o = {length: 3, 0: 1, 1: 2, 2: 3}; `

	cases := []struct{ src, want string }{
		{obj + `Array.prototype.map.call(o, x => x).join(",")`, "a,b,c"},
		{obj + `Array.prototype.filter.call(o, x => x > "a").join(",")`, "b,c"},
		{obj + `Array.prototype.join.call(o, "-")`, "a-b-c"},
		{obj + `Array.prototype.slice.call(o, 1).join(",")`, "b,c"},
		{obj + `String(Array.prototype.indexOf.call(o, "b"))`, "1"},
		{obj + `String(Array.prototype.lastIndexOf.call(o, "c"))`, "2"},
		{obj + `String(Array.prototype.includes.call(o, "c"))`, "true"},
		{obj + `Array.prototype.concat.call([], o).length + "," +
		        Array.prototype.concat.call([1], 2).join(",")`, "1,1,2"},
		// Only what is spread is asked for its length, the receiver too.
		{`var asked = 0, l = { get length() { asked++; return 2; }, 0: "a", 1: "b" }, r = [];
		  r.push(Array.prototype.concat.call(l, 9).length, asked);
		  l[Symbol.isConcatSpreadable] = true;
		  r.push(Array.prototype.concat.call(l, 9).join(""), asked);
		  r.push(Array.prototype.concat.call({ get length() { throw 1; } }).length); r.join()`, "2,0,ab9,1,1"},
		{nums + `String(Array.prototype.reduce.call(o, (a, b) => a + b))`, "6"},
		{nums + `String(Array.prototype.reduceRight.call(o, (a, b) => a + b))`, "6"},
		{nums + `String(Array.prototype.every.call(o, x => x > 0))`, "true"},
		{nums + `String(Array.prototype.some.call(o, x => x > 2))`, "true"},
		{nums + `String(Array.prototype.find.call(o, x => x > 1))`, "2"},
		{nums + `String(Array.prototype.findIndex.call(o, x => x > 1))`, "1"},
		{nums + `String(Array.prototype.findLast.call(o, x => x < 3))`, "2"},
		{nums + `var out = []; Array.prototype.forEach.call(o, x => out.push(x)); out.join(",")`,
			"1,2,3"},
		// The arguments object is the canonical array-like.
		{`function f() { return Array.prototype.map.call(arguments, x => x * 2).join(","); }
		  f(1, 2, 3)`, "2,4,6"},
		// A string is array-like too.
		{`Array.prototype.map.call("abc", c => c.toUpperCase()).join("")`, "ABC"},

		// The callback receives (value, index, object).
		{`var seen; [7].map(function (v, i, arr) { seen = [v, i, arr.length].join(":"); });
		  seen`, "7:0:1"},
		{`[1].map(function () { return this.x; }, {x: 9}).join(",")`, "9"},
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

// TestArrayHoles pins that an elision is an absent property rather than one
// holding undefined, which decides whether the iteration methods visit it and
// whether the prototype shows through.
func TestArrayHoles(t *testing.T) {
	t.Parallel()
	cases := []struct{ src, want string }{
		{`String(1 in [1, , 3])`, "false"},
		{`String(0 in [1, , 3])`, "true"},
		{`JSON.stringify(Object.keys([1, , 3]))`, `["0","2"]`},
		{`String([1, , 3].length)`, "3"},
		{`var n = 0; [1, , 3].forEach(() => n++); String(n)`, "2"},
		{`var n = 0; [1, , 3].map(() => n++); String(n)`, "2"},
		{`String([1, , 3].filter(() => true).length)`, "2"},
		// find visits holes, unlike forEach, because it is looking for a
		// position.
		{`var n = 0; [1, , 3].find(() => { n++; return false; }); String(n)`, "3"},
		// A hole falls through to the prototype.
		{`Array.prototype[1] = "proto"; [1, , 3].join("-")`, "1-proto-3"},
		{`Array.prototype[1] = "proto"; String([1, , 3].includes("proto"))`, "true"},
		// new Array(n) is all holes.
		{`var a = new Array(3); String(0 in a) + "," + a.length`, "false,3"},
		{`var a = []; a[2] = 1; JSON.stringify(Object.keys(a))`, `["2"]`},
		{`var a = [1, 2]; delete a[0]; String(0 in a)`, "false"},
		// A hole stays a hole through map and slice.
		{`String(1 in [1, , 3].map(x => x))`, "false"},
		{`String(0 in [1, , 3].slice(1))`, "false"},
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

// TestArrayHolesThroughTheChain pins what the array methods find at a hole,
// which is answered without a lookup where nothing up the chain has an index
// and looked up otherwise: an index on Array.prototype or Object.prototype,
// a getter there (called once), a proxy, a String wrapper and an array with
// elements as the prototype, no prototype, a sparse array, an accessor
// element, arguments, and holes past the elements.
func TestArrayHolesThroughTheChain(t *testing.T) {
	t.Parallel()
	const src = `var r = [];
	  function show(a) { return JSON.stringify(a) + ":" + a.length + ":" + Object.keys(a).join(",") }
	  var h = [1, , 3, , 5];
	  r.push(show(h.slice()), show(h.slice(1, 4)), h.indexOf(undefined), h.includes(undefined), show(h.concat([6])), show(h.map(x => x * 2)));
	  var cnt = 0; h.forEach(function () { cnt++ }); r.push(cnt);
	  Array.prototype[1] = "AP"; r.push(show(h.slice()), h.indexOf("AP"), show(h.filter(() => true))); delete Array.prototype[1];
	  Object.prototype[3] = "OP"; r.push(show(h.slice()), show(h.map(x => x))); delete Object.prototype[3];
	  var calls = []; Object.defineProperty(Array.prototype, 3, { get() { calls.push("get3"); return "G" }, configurable: true });
	  r.push(show(h.slice()), calls.join()); delete Array.prototype[3];
	  var p = [1, , 3]; Object.setPrototypeOf(p, new Proxy([], { has(t, k) { calls.push("has" + String(k)); return k === "1" }, get(t, k) { return k === "1" ? "PX" : undefined } }));
	  r.push(show(Array.prototype.slice.call(p)), calls.join());
	  var q = [1, , 3]; Object.setPrototypeOf(q, new String("abc")); r.push(show(Array.prototype.slice.call(q)));
	  var s = [1, , 3]; s[100000] = 4; r.push(show(s.slice(0, 4)));
	  var acc = [1, , 3]; Object.defineProperty(acc, 1, { get() { return "own" }, enumerable: true, configurable: true }); r.push(show(acc.slice()));
	  (function () { r.push(show(Array.prototype.slice.call(arguments))) })(1, 2, 3);
	  var t = [1, , 3]; Object.setPrototypeOf(t, null); r.push(show(Array.prototype.slice.call(t)));
	  var u = [ , , ]; Object.setPrototypeOf(u, [ , "in-proto-elems"]); r.push(show(Array.prototype.slice.call(u)));
	  var w = [1, , 3]; w.length = 5; r.push(show(w.slice()), 1 in w, 3 in w, w.lastIndexOf(undefined));
	  r.join(" | ")`
	const want = `[1,null,3,null,5]:5:0,2,4 | [null,3,null]:3:1 | -1 | true | [1,null,3,null,5,6]:6:0,2,4,5 | [2,null,6,null,10]:5:0,2,4 | 3` +
		` | [1,"AP",3,null,5]:5:0,1,2,4 | 1 | [1,"AP",3,5]:4:0,1,2,3 | [1,null,3,"OP",5]:5:0,2,3,4 | [1,null,3,"OP",5]:5:0,2,3,4` +
		` | [1,null,3,"G",5]:5:0,2,3,4 | get3 | [1,"PX",3]:3:0,1,2 | get3,has1 | [1,"b",3]:3:0,1,2 | [1,null,3,null]:4:0,2` +
		` | [1,"own",3]:3:0,1,2 | [1,2,3]:3:0,1,2 | [1,null,3]:3:0,2 | [null,"in-proto-elems"]:2:1 | [1,null,3,null,null]:5:0,2 | false | false | -1`
	checkEval(t, src, want)
}

// TestArrayIndexAccessor pins that an index redefined as an accessor is
// actually called. Dense storage cannot express one, so defining it has to
// vacate the slot.
func TestArrayIndexAccessor(t *testing.T) {
	t.Parallel()
	cases := []struct{ src, want string }{
		{`var a = [0, 1]; Object.defineProperty(a, 0, {get() { return 5; }});
		  String(a[0])`, "5"},
		{`var log = []; var a = [0, 1];
		  Object.defineProperty(a, 0, {get() { log.push("g"); return 5; }});
		  a.map(x => x).join(",") + "|" + log.length`, "5,1|1"},
		{`var a = [0]; Object.defineProperty(a, 0, {value: 7, writable: false});
		  a[0] = 9; String(a[0])`, "7"},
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

// TestHugeArrayLikeIsInterruptible pins that walking an array-like which claims
// an enormous length can still be stopped. Such a walk runs no bytecode, so
// without an explicit check it would be a hang the context bound could not
// reach -- the exact failure the bound exists to prevent.
func TestHugeArrayLikeIsInterruptible(t *testing.T) {
	for _, src := range []string{
		`Array.prototype.includes.call({length: 9007199254740991}, 1)`,
		`Array.prototype.indexOf.call({length: 9007199254740991}, 1)`,
		`Array.prototype.join.call({length: 9007199254740991})`,
	} {
		rt := quickjs.New()
		ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)

		done := make(chan error, 1)
		go func() {
			_, err := rt.EvalContext(ctx, src)
			done <- err
		}()

		select {
		case err := <-done:
			if !errors.Is(err, context.DeadlineExceeded) {
				t.Errorf("%s: got %v, want a deadline error", src, err)
			}
		case <-time.After(10 * time.Second):
			t.Errorf("%s: not interrupted", src)
		}
		cancel()
		rt.Close()
	}
}

// TestFunctionNameAndLength pins that a function's name and length behave like
// the own properties they are, even though they are synthesized on demand.
func TestFunctionNameAndLength(t *testing.T) {
	t.Parallel()
	cases := []struct{ src, want string }{
		{`var f = function foo(a, b) {}; f.name + "," + f.length`, "foo,2"},
		{`JSON.stringify(Object.getOwnPropertyDescriptor(function foo() {}, "name"))`,
			`{"value":"foo","writable":false,"enumerable":false,"configurable":true}`},
		{`JSON.stringify(Object.getOwnPropertyNames(function foo(a, b) {}))`,
			`["length","name","prototype","caller"]`},
		// Non-writable: assignment does nothing rather than shadowing it.
		{`var f = function foo() {}; f.name = "no"; f.name`, "foo"},
		// But configurable: defineProperty and delete both work.
		{`var f = function foo() {}; Object.defineProperty(f, "name", {value: "z"}); f.name`, "z"},
		{`var f = function foo() {}; delete f.name;
		  String(Object.getOwnPropertyDescriptor(f, "name"))`, "undefined"},
		// After deleting it, the read falls through to Function.prototype.
		{`var f = function foo() {}; delete f.name; f.name`, ""},
		{`var f = function foo(a, b) {}; delete f.length; String(f.length)`, "0"},
		{`Array.prototype.map.name + "," + Array.prototype.map.length`, "map,1"},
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

	// In strict mode the failed assignment throws instead of being ignored.
	rt := quickjs.New()
	defer rt.Close()
	if _, err := rt.Eval(`"use strict"; var f = function foo() {}; f.name = "x";`); err == nil {
		t.Error("assigning to a function's name in strict mode should throw")
	}
}

// Array.from over an async iterable produces an array of promises rather than a
// promise of an array, which is almost never what the caller wanted.
// Array.fromAsync awaits each value and resolves once.
func TestArrayFromAsync(t *testing.T) {
	t.Parallel()
	cases := []struct{ src, want string }{
		{`Array.fromAsync([1, 2, 3]).then(a => r = a.join(","))`, "1,2,3"},
		{`Array.fromAsync([Promise.resolve(1), 2]).then(a => r = a.join(","))`, "1,2"},
		{`async function* g() { yield 1; yield 2; }
		  Array.fromAsync(g()).then(a => r = a.join(","))`, "1,2"},
		{`Array.fromAsync([1, 2], x => x * 2).then(a => r = a.join(","))`, "2,4"},
		// The mapper may itself be async.
		{`Array.fromAsync([1, 2], async x => x * 3).then(a => r = a.join(","))`, "3,6"},
		// An array-like with no iterator is read by index.
		{`Array.fromAsync({length: 2, 0: "a", 1: "b"}).then(a => r = a.join(","))`, "a,b"},
		{`Array.fromAsync([1]).then(a => r = a instanceof Array)`, "true"},
		// A rejection anywhere rejects the whole thing.
		{`Array.fromAsync([Promise.reject(new Error("x"))]).catch(e => r = e.message)`, "x"},
		{`Array.fromAsync(null).catch(e => r = e.constructor.name)`, "TypeError"},
		{`Array.fromAsync([1], 1).catch(e => r = e.constructor.name)`, "TypeError"},
	}

	for _, tc := range cases {
		rt := quickjs.New()
		if _, err := rt.Eval("var r;" + tc.src); err != nil {
			t.Errorf("%s: %v", tc.src, err)
			rt.Close()
			continue
		}
		got, err := rt.Eval("String(r)")
		if err != nil {
			t.Errorf("%s: %v", tc.src, err)
		} else if got.String() != tc.want {
			t.Errorf("%s = %q, want %q", tc.src, got.String(), tc.want)
		}
		rt.Close()
	}
}

// Setting an array's length is defining it: the value is converted twice, in
// that order, and nothing else is decided until both conversions have run --
// which matters because a conversion can change the array.
func TestArrayLengthCoercionOrder(t *testing.T) {
	t.Parallel()
	cases := []struct{ name, src, want string }{
		// ToUint32 first, then ToNumber; a value that survives neither is not
		// a length, and that is a RangeError rather than a TypeError.
		{"invalid length", `try { Object.defineProperty([], "length", {value: -1}) }
		  catch (e) { e.constructor.name }`, "RangeError"},
		{"invalid length assigned", `try { [].length = -1 } catch (e) { e.constructor.name }`,
			"RangeError"},
		{"converted twice", `var log = []
		  var length = {valueOf: function () { log.push("valueOf"); return 0 }}
		  Object.defineProperty([1], "length", {value: length})
		  log.join(",")`, "valueOf,valueOf"},
		// The writability is read after the conversions, so a conversion that
		// takes it away is the one that decides.
		{"writability read last", `var a = [1, 2]
		  var calls = 0
		  var length = {valueOf: function () {
		    if (++calls !== 1) Object.defineProperty(a, "length", {writable: false})
		    return a.length
		  }}
		  var caught = ""
		  try { Object.defineProperty(a, "length", {value: length, writable: true}) }
		  catch (e) { caught = e.constructor.name }
		  caught + "," + calls`, "TypeError,2"},
		{"assignment sees it too", `var a = [1, 2, 3]
		  var hints = []
		  var length = {}
		  length[Symbol.toPrimitive] = function (hint) {
		    hints.push(hint)
		    Object.defineProperty(a, "length", {writable: false})
		    return 0
		  }
		  String(Reflect.set(a, "length", length)) + "," + hints.join(",") + "," + a.length`,
			"false,number,number,3"},
		// A length that cannot be redefined refuses a descriptor that would
		// change it, and accepts one that describes it as it is.
		{"frozen length", `var a = [1]
		  Object.defineProperty(a, "length", {writable: false});
		  [String(Reflect.defineProperty(a, "length", {writable: true})),
		   String(Reflect.defineProperty(a, "length", {value: 0})),
		   String(Reflect.defineProperty(a, "length", {value: 1})),
		   String(Reflect.defineProperty(a, "length", {}))].join(",")`,
			"false,false,true,true"},
		// A refused assignment reports as one.
		{"set refused", `var a = Object.freeze([1])
		  String(Reflect.set(a, "length", 0)) + "," + String(Reflect.set(a, "0", 9))`,
			"false,false"},
		{"set refused on a string", `var s = Object(" ")
		  String(Reflect.set(s, "length", 5)) + "," + String(Reflect.set(s, "0", "x"))`,
			"false,false"},
		{"set refused on a sealed object", `var o = Object.preventExtensions({})
		  String(Reflect.set(o, "x", 1))`, "false"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) { checkEval(t, tc.src, tc.want) })
	}
}

// An array index goes up to 2**32-2, which is more than fits beside the tag in
// an atom -- so the largest ones are spelled out. They address elements all the
// same: they extend the length, they sort with the other indices, and
// shortening the array removes them.
func TestLargeArrayIndices(t *testing.T) {
	t.Parallel()
	cases := []struct{ name, src, want string }{
		{"extends the length", `var a = []; a[4294967294] = 2; String(a.length)`, "4294967295"},
		{"reads back", `var a = []; a[4294967294] = 2; String(a[4294967294])`, "2"},
		{"just past the tag", `var a = []; a[2147483648] = 7
		  a.length + "," + a[2147483648] + "," + Object.keys(a).join()`,
			"2147483649,7,2147483648"},
		{"not truncated", `var a = []; a[3000000000] = 2; String(a.length)`, "3000000001"},
		// 2**32-1 is not an index: it is the one length an array cannot have,
		// so the key is an ordinary name.
		{"one past the last index", `var a = []; a[4294967295] = 7
		  a.length + "," + Object.keys(a).join()`, "0,4294967295"},
		{"sorts with the indices", `var a = [1]; a[4294967294] = 2; a[3] = 9
		  Object.keys(a).join("|")`, "0|3|4294967294"},
		{"before length", `var a = []; a[4294967294] = 2
		  Object.getOwnPropertyNames(a).join("|")`, "4294967294|length"},
		{"shortening removes it", `var a = []; a[4294967294] = 2; a.length = 0
		  String(a[4294967294]) + "," + a.length`, "undefined,0"},
		{"deletable", `var a = []; a[4294967294] = 2; delete a[4294967294]
		  String(a[4294967294]) + "," + a.length`, "undefined,4294967295"},
		{"searchable", `var a = []; a[4294967294] = 2; String(a.lastIndexOf(2))`, "4294967294"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) { checkEval(t, tc.src, tc.want) })
	}
}

// lastIndexOf reads the length before converting where to start from, and a
// starting point at or beyond the end means the whole array.
func TestLastIndexOfArguments(t *testing.T) {
	t.Parallel()
	cases := []struct{ name, src, want string }{
		{"empty answers first", `var fi = {valueOf: function () { throw new Error("read") }}
		  String([].lastIndexOf(2, fi))`, "-1"},
		{"infinite start", `String([1,2,1].lastIndexOf(1, Infinity))`, "2"},
		{"infinite string start", `String([1,2,1].lastIndexOf(1, "Infinity"))`, "2"},
		{"negative infinity", `String([1,2,1].lastIndexOf(1, -Infinity))`, "-1"},
		{"from the end", `String([1,2,1].lastIndexOf(1, -1))`, "2"},
		{"before the start", `String([1,2,1].lastIndexOf(1, -4))`, "-1"},
		{"within", `String([1,2,1].lastIndexOf(1, 1))`, "0"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) { checkEval(t, tc.src, tc.want) })
	}
}

// Reversing swaps what is there: two holes swapped are two holes, so neither
// end is written and neither is deleted.
func TestReverseLeavesHolesAlone(t *testing.T) {
	t.Parallel()
	cases := []struct{ src, want string }{
		{`var log = []
		  var o = {length: 4, 0: "a", 3: "d"}
		  var p = new Proxy(o, {
		    has: function (t, k) { log.push("has:" + String(k)); return Reflect.has(t, k) },
		    get: function (t, k, r) { log.push("get:" + String(k)); return Reflect.get(t, k, r) },
		    set: function (t, k, v, r) { log.push("set:" + String(k)); return Reflect.set(t, k, v, r) },
		    deleteProperty: function (t, k) {
		      log.push("delete:" + String(k))
		      return Reflect.deleteProperty(t, k)
		    }
		  })
		  Array.prototype.reverse.call(p)
		  log.filter(function (e) { return e.indexOf("delete") === 0 || e.indexOf("set") === 0 })
		    .join(",")`, "set:0,set:3"},
		// A hole against a value still moves: one is written and the other is
		// deleted.
		{`var a = [1, , 3, ,]
		  a.reverse();
		  [a.length, 0 in a, 1 in a, 2 in a, 3 in a, a[1], a[3]].join(",")`,
			"4,false,true,false,true,3,1"},
		{`[1, 2, 3].reverse().join(",")`, "3,2,1"},
		{`var a = [, ,]; a.reverse(); [a.length, 0 in a, 1 in a].join(",")`, "2,false,false"},
	}
	for _, tc := range cases {
		checkEval(t, tc.src, tc.want)
	}
}

// Array's and TypedArray's join and toLocaleString of an object whose own
// join is under way already are "", as V8, SpiderMonkey and JavaScriptCore
// all have it: an array that holds itself joins as "1," rather than
// recursing until the stack runs out, and an element that joins its array
// once more is written as "", not as that join, which the standard writes.
// The separator is written before the join begins, so a separator that joins
// the array is not a cycle, and a join that threw has ended.
func TestJoinCycle(t *testing.T) {
	t.Parallel()
	for src, want := range map[string]string{
		`var a = [1]; a.push(a); a.join()`:           "1,",
		`var a = [1]; a.push(a); String([a, 2])`:     "1,,2",
		`var a = [1]; a.push(a); a.toLocaleString()`: "1,",
		`var once = true, a = [1, {toString() { if (once) { once = false; return a.join("-") } return "x" }}];
		a.join()`: "1,",
		`var once = true, a = [1, {toLocaleString() { if (once) { once = false; return a.toLocaleString() } return "x" }}];
		a.toLocaleString()`: "1,",
		`var once = true, a = [1, {toString() { if (once) { once = false; return a.toLocaleString() } return "x" }}];
		a.join()`: "1,",
		`var once = true, o = {length: 2, 0: 1, 1: {toString() { if (once) { once = false; return Array.prototype.join.call(o) } return "x" }}};
		Array.prototype.join.call(o)`: "1,",
		`var once = true, t = new Uint8Array([1, 2]);
		Number.prototype.toLocaleString = function () { if (once) { once = false; return "<" + t.toLocaleString() + ">" } return "n" };
		t.toLocaleString()`: "<>,n",
		`var t = new Uint8Array([1, 2]); t.join({toString() { return t.join("+") }})`:                           "11+22",
		`var a = [1]; a.join({toString() { return a.join("+") + a.join() }})`:                                   "1",
		`var a = [1, {toString() { throw 0 }}]; try { a.join() } catch {} a.pop(); a.push(2); [a, a].join(";")`: "1,2;1,2",
	} {
		checkEval(t, src, want)
	}
}

// TestArrayFromFillsRoom has Array.from and Array.of define the elements of an
// array that has its length, and holes, before the first: each hole becomes an
// element, and an array that has something else at an index, or takes nothing
// new, is defined into as any object is.
func TestArrayFromFillsRoom(t *testing.T) {
	t.Parallel()
	const setup = `function show(a) {
		return a.length + ":" + Object.getOwnPropertyNames(a).map(k => {
			var d = Object.getOwnPropertyDescriptor(a, k);
			return k + "=" + ("value" in d ? String(d.value) : "accessor") + (d.writable ? "w" : "") + (d.enumerable ? "e" : "") + (d.configurable ? "c" : "");
		}).join();
	}
	var like = { length: 3, 0: "a", 1: "b", 2: "c" };
	function into(make, map) {
		try { return show(Array.from.call(function (n) { return make(n) }, like, map)) } catch (e) { return e.name }
	}
	`
	const plain = "3:0=awec,1=bwec,2=cwec,length=3w"
	for _, tc := range []struct{ src, want string }{
		{`show(Array.from(like))`, plain},
		{`show(Array.from({ length: 3, 1: "b" }))`, "3:0=undefinedwec,1=bwec,2=undefinedwec,length=3w"},
		{`into(n => new Array(n))`, plain},
		{`into(n => new Array(n + 2))`, plain},
		{`into(n => [, "old"])`, plain},
		{`var m = n => [, "old", ,]; for (var i = 0; i < 5; i++) into(m); show(m())`, "3:1=oldwec,length=3w"},
		{`into(n => new Array(5000))`, plain},
		{`into(n => { var a = new Array(n); Object.defineProperty(a, 1, { get() { return 9 }, configurable: true }); return a })`, plain},
		{`into(n => { var a = new Array(n); Object.defineProperty(a, 1, { value: 9, configurable: true }); return a })`, plain},
		{`into(n => { var a = new Array(n); Object.defineProperty(a, 1, { value: 9 }); return a })`, "TypeError"},
		{`into(n => Object.freeze(new Array(n)))`, "TypeError"},
		{`into(n => Object.preventExtensions(new Array(n)))`, "TypeError"},
		{`into(n => Object.defineProperty(new Array(n), "length", { writable: false }))`, "TypeError"},
		{`var out; into(n => out = new Array(n), (v, i) => { if (i === 1) out.length = 0; return v + i })`, "3:1=b1wec,2=c2wec,length=3w"},
		{`var out; into(n => out = new Array(n), (v, i) => { if (i === 1) Object.preventExtensions(out); return v })`, "TypeError"},
		{`var out; into(n => out = new Array(n), (v, i) => { if (i === 0) out[1] = "met"; return v })`, plain},
		{`var set = 0; Object.defineProperty(Array.prototype, 1, { set(v) { set++ }, configurable: true });
		  var s = show(Array.from(like)); delete Array.prototype[1]; s + set`, plain + "0"},
		{`class A extends Array {} var a = Array.from.call(A, like); show(a) + (a instanceof A)`, plain + "true"},
		{`show(Array.of.call(function (n) { return new Array(n) }, "a", "b", "c"))`, plain},
		{`var a = Array.from({ length: 3000 }, (_, i) => i), b = Array.from({ length: 70000 }, (_, i) => i);
		  [a.length, a[0], a[2999], Object.keys(a).length, b.length, b[69999], Object.keys(b).length].join()`, "3000,0,2999,3000,70000,69999,70000"},
	} {
		checkEval(t, setup+tc.src, tc.want)
	}
}
