package quickjs_test

import (
	"strings"
	"testing"

	quickjs "github.com/go-quickjs/go-quickjs"
)

// slice, map, filter, concat and splice all build a new array, and all five ask
// the receiver what kind of array that should be. A subclass gets back an
// instance of itself.
func TestArraySpecies(t *testing.T) {
	t.Parallel()
	cases := []struct{ src, want string }{
		{`class A extends Array {} String(new A(1, 2).slice(0) instanceof A)`, "true"},
		{`class A extends Array {} String(new A(1, 2).map(x => x) instanceof A)`, "true"},
		{`class A extends Array {} String(new A(1, 2).filter(() => true) instanceof A)`, "true"},
		{`class A extends Array {} String(new A(1, 2).concat([3]) instanceof A)`, "true"},
		{`class A extends Array {} String(new A(1, 2).splice(0, 1) instanceof A)`, "true"},
		{`class A extends Array {} new A(1, 2, 3).slice(1).join(",")`, "2,3"},

		// A species of null means a plain array, which is how a subclass opts
		// out of having its methods return instances of itself.
		{`class A extends Array { static get [Symbol.species]() { return null; } }
		  var r = new A(1, 2).map(x => x);
		  [r instanceof A, Array.isArray(r)].join(",")`, "false,true"},
		// And any constructor at all may be named.
		{`function C(n) { this.n = n; }
		  var a = [1, 2]; a.constructor = {[Symbol.species]: C};
		  var r = a.map(x => x * 2);
		  [r instanceof C, r.n, r[0], r[1]].join(",")`, "true,2,2,4"},
		// The result is filled through the property protocol, so a setter on
		// the species' prototype sees each element.
		{`var seen = [];
		  function C() {}
		  Object.defineProperty(C.prototype, "0", {set(v) { seen.push(v); }});
		  var a = [7]; a.constructor = {[Symbol.species]: C};
		  a.map(x => x); seen.length + ""`, "0"},

		// A length beyond what a length may hold is refused before anything is
		// copied, rather than after memory has run out.
		{`var o = {length: 4294967296, slice: Array.prototype.slice};
		  try { o.slice(0, 4294967296) } catch (e) { e.constructor.name }`, "RangeError"},
		{`var o = {length: 4294967296, map: Array.prototype.map};
		  try { o.map(x => x) } catch (e) { e.constructor.name }`, "RangeError"},
		{`try { new Array(4294967296) } catch (e) { e.constructor.name }`, "RangeError"},

		// concat asks each argument whether it should be flattened, so an
		// array-like can join in and an array can opt out.
		{`var a = [1]; a[Symbol.isConcatSpreadable] = false; String([].concat(a).length)`, "1"},
		{`var o = {length: 2, 0: "a", 1: "b", [Symbol.isConcatSpreadable]: true};
		  [].concat(o).join(",")`, "a,b"},

		// The ordinary behaviour is unchanged.
		{`[1, 2, 3].slice(1).join(",")`, "2,3"},
		{`[1, 2, 3].map(x => x * 2).join(",")`, "2,4,6"},
		{`[1, 2, 3].filter(x => x > 1).join(",")`, "2,3"},
		{`[1, 2].concat([3, 4], 5).join(",")`, "1,2,3,4,5"},
		{`String([1, 2].concat([, 3]).length)`, "4"},
		// A hole stays a hole rather than becoming an undefined element.
		{`String([, 1].map(x => x).hasOwnProperty(0))`, "false"},
		{`String([, 1].slice(0).hasOwnProperty(0))`, "false"},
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

	bad := []string{
		`var a = [1]; a.constructor = {[Symbol.species]: 1}; a.map(x => x)`,
		`var a = [1]; a.constructor = {[Symbol.species]: {}}; a.slice(0)`,
		`var a = [1]; a.constructor = 1; a.map(x => x)`,
	}
	for _, src := range bad {
		rt := quickjs.New()
		if _, err := rt.Eval(src); err == nil {
			t.Errorf("%s: accepted, want TypeError", src)
		} else if !strings.Contains(err.Error(), "TypeError") {
			t.Errorf("%s: got %v, want TypeError", src, err)
		}
		rt.Close()
	}
}

// splice and copyWithin work through the property protocol rather than the
// dense element slice, so they apply to an array-like, to a sparse array and to
// one whose elements have moved out of dense storage.
func TestSpliceAndCopyWithin(t *testing.T) {
	t.Parallel()
	cases := []struct{ src, want string }{
		{`var a = [1, 2, 3, 4]; var r = a.splice(1, 2, "x");
		  a.join(",") + "|" + r.join(",")`, "1,x,4|2,3"},
		{`var a = [1, 2, 3]; a.splice(1, 0, "x", "y"); a.join(",")`, "1,x,y,2,3"},
		{`var a = [1, 2, 3]; a.splice(1); a.join(",")`, "1"},
		// With no arguments at all nothing is removed, which differs from
		// removing zero.
		{`var a = [1, 2, 3]; a.splice(); a.join(",")`, "1,2,3"},
		{`var a = [1, 2, 3]; a.splice(-1).join(",")`, "3"},
		{`var a = [1, 2, 3]; a.splice(0, 99).join(",") + "|" + a.length`, "1,2,3|0"},

		{`var o = {0: "a", 1: "b", length: 2};
		  Array.prototype.splice.call(o, 0, 1).join(",") + "|" + o.length`, "a|1"},
		{`var a = [1, 2, 3]; Object.freeze(a);
		  try { a.splice(0, 1) } catch (e) { e.constructor.name }`, "TypeError"},

		{`[1, 2, 3, 4, 5].copyWithin(0, 3).join(",")`, "4,5,3,4,5"},
		{`[1, 2, 3, 4, 5].copyWithin(1, 3, 4).join(",")`, "1,4,3,4,5"},
		{`[1, 2, 3, 4, 5].copyWithin(0, -2, -1).join(",")`, "4,2,3,4,5"},
		// Overlapping the other way has to copy backwards, or an element would
		// be overwritten before it was read.
		{`[1, 2, 3, 4, 5].copyWithin(2, 0).join(",")`, "1,2,1,2,3"},
		{`var o = {0: "a", 1: "b", 2: "c", length: 3};
		  Array.prototype.copyWithin.call(o, 0, 1);
		  [o[0], o[1], o[2]].join(",")`, "b,c,c"},
		{`var a = [1, 2, 3]; Object.freeze(a);
		  try { a.copyWithin(0, 1) } catch (e) { e.constructor.name }`, "TypeError"},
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

// An array's length is a number rather than a count of what is present: setting
// it beyond the highest index does not materialize anything, and it cannot be
// derived back from the keys.
func TestSparseArrayLength(t *testing.T) {
	t.Parallel()
	cases := []struct{ src, want string }{
		{`var a = []; a.length = 4294967295; String(a.length)`, "4294967295"},
		{`String(new Array(4294967295).length)`, "4294967295"},
		{`var a = [1]; a.length = 100000; String(a.length)`, "100000"},
		{`var a = [1]; a.length = 100000; String(a.hasOwnProperty(50000))`, "false"},
		{`var a = []; a[1000000] = 1; String(a.length)`, "1000001"},
		{`var a = [1, 2, 3]; delete a[2]; String(a.length)`, "3"},
		{`var a = [1, 2, 3]; a.length = 1; a.join(",")`, "1"},
		{`var a = []; a.length = 5; a.length = 0; String(a.length)`, "0"},
		{`var a = []; a.length = 5; String(Object.keys(a).length)`, "0"},
		// Freezing moves the elements out of dense storage, which must not
		// change the length.
		{`var a = [1, 2]; Object.freeze(a); String(a.length)`, "2"},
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

// A combinator resolves each element as it arrives rather than draining the
// iterable first, because a resolve that throws has to stop the iteration --
// an iterator that never finishes on its own would otherwise be walked forever.
func TestPromiseCombinatorStopsOnError(t *testing.T) {
	t.Parallel()
	rt := quickjs.New()
	defer rt.Close()

	v, err := rt.Eval(`
		var closed = 0;
		var endless = {
		  [Symbol.iterator]: () => ({
		    next: () => ({value: null, done: false}),
		    return() { closed++; return {}; },
		  }),
		};
		Promise.resolve = function () { throw new TypeError("no"); };
		Promise.all(endless);
		String(closed);
	`)
	if err != nil {
		t.Fatal(err)
	}
	if v.String() != "1" {
		t.Errorf("the iterator should have been closed once, got %s", v.String())
	}
}

// push, pop, shift and unshift work through the property protocol, so they
// apply to an array-like and honour a frozen array's refusal to be written.
func TestArrayMutatorsOnArrayLikes(t *testing.T) {
	t.Parallel()
	cases := []struct{ src, want string }{
		{`var o = {length: 0}; Array.prototype.push.call(o, "x");
		  [o.length, o[0]].join(",")`, "1,x"},
		{`var o = {length: 2}; String(Array.prototype.pop.call(o)) + "," + o.length`,
			"undefined,1"},
		{`var o = {0: "a", length: 1};
		  Array.prototype.shift.call(o) + "," + o.length`, "a,0"},
		{`var o = {0: "a", length: 1}; Array.prototype.unshift.call(o, "z");
		  [o[0], o[1], o.length].join(",")`, "z,a,2"},

		// A length is a number, so it can reach the point where nothing more
		// can be counted.
		{`var o = {length: 2 ** 53 - 1};
		  try { Array.prototype.push.call(o, "x") } catch (e) { e.constructor.name }`,
			"TypeError"},

		{`var a = [1, 2]; Object.freeze(a);
		  try { a.push(3) } catch (e) { e.constructor.name }`, "TypeError"},
		{`var a = [1, 2]; Object.freeze(a);
		  try { a.pop() } catch (e) { e.constructor.name }`, "TypeError"},

		// The ordinary behaviour is unchanged.
		{`var a = [1, 2, 3]; a.push(4) + "," + a.join(",")`, "4,1,2,3,4"},
		{`var a = [1, 2, 3]; a.pop() + "," + a.join(",")`, "3,1,2"},
		{`var a = [1, 2, 3]; a.shift() + "," + a.join(",")`, "1,2,3"},
		{`var a = [1, 2, 3]; a.unshift(0) + "," + a.join(",")`, "4,0,1,2,3"},
		{`var a = [1, 2, 3]; a.length = 0; a.push(9); a.join(",")`, "9"},
		{`String([].pop())`, "undefined"},
		{`String([].shift())`, "undefined"},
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

// The change-by-copy methods leave the receiver alone and answer a plain array
// -- deliberately plain, since a species that did something else would defeat
// the point of them.
func TestArrayChangeByCopy(t *testing.T) {
	t.Parallel()
	cases := []struct{ src, want string }{
		{`[1, 2, 3].toReversed().join(",")`, "3,2,1"},
		{`[3, 1, 2].toSorted().join(",")`, "1,2,3"},
		{`[3, 1, 2].toSorted((a, b) => b - a).join(",")`, "3,2,1"},
		{`[1, 2, 3].with(1, "x").join(",")`, "1,x,3"},
		{`[1, 2, 3].toSpliced(1, 1, "x").join(",")`, "1,x,3"},
		{`[1, 2, 3].toSpliced(1).join(",")`, "1"},
		{`[1, 2, 3].toSpliced().join(",")`, "1,2,3"},
		{`[1, 2, 3].toSpliced(1, 0, "x", "y").join(",")`, "1,x,y,2,3"},
		{`[1, 2, 3].toSpliced(-1, 1).join(",")`, "1,2"},

		{`var a = [1, 2]; a.toReversed(); a.join(",")`, "1,2"},
		{`var a = [1, 2]; a.toSpliced(0, 1); a.join(",")`, "1,2"},
		// A hole reads as undefined rather than staying a hole, since the
		// result is built rather than copied.
		{`String([, 1].toReversed()[1])`, "undefined"},
		{`String([, 1].toReversed().hasOwnProperty(1))`, "true"},

		{`var o = {0: "a", 1: "b", length: 2};
		  Array.prototype.toSpliced.call(o, 0, 1).join(",")`, "b"},
		{`var o = {0: "a", length: 1};
		  Array.prototype.toReversed.call(o).join(",")`, "a"},

		{`class A extends Array {} String(new A(1, 2).toReversed() instanceof A)`, "false"},
		{`String([1, 2].toSpliced(0, 1) instanceof Array)`, "true"},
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

	bad := []string{
		`[1].toSorted(1)`,
		`[1].with(5, 1)`,
		`[1].with(-5, 1)`,
		`Array.prototype.toReversed.call(null)`,
	}
	for _, src := range bad {
		rt := quickjs.New()
		if _, err := rt.Eval(src); err == nil {
			t.Errorf("%s: accepted, want an error", src)
		}
		rt.Close()
	}
}

// A descriptor that says nothing about the value defines one holding undefined,
// which is not the same as holding zero.
func TestDefinePropertyValueDefault(t *testing.T) {
	t.Parallel()
	cases := []struct{ src, want string }{
		{`var o = {}; Object.defineProperty(o, "p", {writable: true});
		  [o.hasOwnProperty("p"), typeof o.p].join(",")`, "true,undefined"},
		{`var o = {}; Object.defineProperty(o, "p", {});
		  [o.hasOwnProperty("p"), typeof o.p].join(",")`, "true,undefined"},
		{`var o = {}; Object.defineProperty(o, "p", {enumerable: true});
		  String(o.p)`, "undefined"},
		// Redefining only the writability leaves the value alone.
		{`var o = {}; Object.defineProperty(o, "p", {value: 1, configurable: true});
		  Object.defineProperty(o, "p", {writable: true}); String(o.p)`, "1"},
		{`var o = {}; Object.defineProperty(o, "p", {writable: false, configurable: true});
		  Object.defineProperty(o, "p", {writable: true});
		  var d = Object.getOwnPropertyDescriptor(o, "p");
		  [String(d.value), d.writable, d.enumerable, d.configurable].join(",")`,
			"undefined,true,false,true"},
		{`var o = Object.create(null, {p: {}}); String(o.p)`, "undefined"},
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

// A comparison's arguments stay what they were for whoever keeps them, whatever
// kind of function is given them: the engine has one list of them for the sort.
func TestSortArgumentsKept(t *testing.T) {
	t.Parallel()
	const setup = `
		var said = [], kept = [];
		// f is given a comparison's arguments, and keeps what get reads later.
		function keep(x, y, get) { said.push(x + "," + y); kept.push(get); return x - y }
		function list() { "use strict"; const a = arguments; return keep(a[0], a[1], () => a[0] + "," + a[1]) }
		function mapped(x, y) { const a = arguments; return keep(x, y, () => a[0] + "," + a[1] + (a.length == 2 ? "" : "!")) }
		function lazily(P) { P.valueOf = function () { kept.push(() => this.next().value); return 0 } }
	`
	for _, tc := range []struct{ name, cmp string }{
		{"arguments", `list.bind()`},
		{"mapped arguments", `mapped.bind()`},
		{"rest", `((...a) => keep(a[0], a[1], () => a.join())).bind()`},
		{"parameters", `((x, y) => keep(x, y, () => x + "," + y)).bind()`},
		{"bound twice", `list.bind().bind()`},
		{"bound arguments", `(function (p, x, y) { const a = arguments; return keep(x, y, () => a[1] + "," + a[2]) }).bind(null, 0)`},
		{"generator", `(() => {
			function* g(x, y, z = said.push(x + "," + y)) { yield x + "," + y }
			lazily(g.prototype); return g })()`},
		{"bound generator's arguments", `(() => {
			function* g(x, y, z = said.push(x + "," + y)) { yield arguments[0] + "," + arguments[1] }
			lazily(g.prototype); return g.bind() })()`},
		{"async", `async function (x, y) {
			const i = kept.length; keep(x, y, () => "not run"); await null
			const s = arguments[0] + "," + y; kept[i] = () => s }`},
		{"bound async arrow", `(async (x, ...y) => {
			const i = kept.length; keep(x, y[0], () => "not run"); await null
			const s = x + "," + y; kept[i] = () => s }).bind()`},
		{"proxy's trap", `new Proxy(() => 0, { apply(f, self, a) { return keep(a[0], a[1], () => a.join()) } })`},
		{"proxy of no trap", `new Proxy(list, {})`},
		{"call", `Function.prototype.call.bind(function (y) { "use strict"; const a = arguments; return keep(this, y, () => this + "," + a[0]) })`},
		{"apply within", `(function () { return list.apply(null, arguments) }).bind()`},
		{"Reflect.apply within", `(function () { return Reflect.apply(list, null, arguments) }).bind()`},
		{"Promise.try", `Promise.try.bind(Promise, list)`},
		{"host", `host`},
		{"bound host", `host.bind()`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			rt := quickjs.New()
			defer rt.Close()
			var lists [][]quickjs.Value
			if err := rt.Set("host", func(a ...quickjs.Value) float64 {
				lists = append(lists, a)
				return a[0].Float() - a[1].Float()
			}); err != nil {
				t.Fatal(err)
			}
			mustEval(t, rt, setup)
			mustEval(t, rt, `[5, 3, 9, 1, 7, 2, 8].sort(`+tc.cmp+`)`)
			if strings.Contains(tc.name, "host") {
				// Each comparison is of two values not compared before.
				pairs := map[string]bool{}
				for _, a := range lists {
					pairs[a[0].String()+","+a[1].String()] = true
				}
				if len(lists) < 6 || len(pairs) != len(lists) {
					t.Errorf("%d comparisons left %d pairs", len(lists), len(pairs))
				}
				return
			}
			said, kept := evalString(t, rt, `said.join(" ")`), evalString(t, rt, `kept.map(f => f()).join(" ")`)
			if said != kept {
				t.Errorf("compared %s\nkept     %s", said, kept)
			}
			if n := len(strings.Fields(said)); n < 6 {
				t.Errorf("%d comparisons: %s", n, said)
			}
		})
	}
}

// sort takes the elements out, sorts them and puts them back, because a
// comparator is arbitrary code: it may shorten the array, replace its elements
// or throw, and none of that may corrupt what is being sorted.
func TestArraySort(t *testing.T) {
	t.Parallel()
	cases := []struct{ src, want string }{
		{`[3, 1, 2].sort().join(",")`, "1,2,3"},
		{`[3, 1, 2].sort((x, y) => x - y).join(",")`, "1,2,3"},
		// The default comparison is by the string form.
		{`[10, 9].sort().join(",")`, "10,9"},
		{`var a = [2, 1]; String(a.sort() === a)`, "true"},

		// Holes end up at the end and stay holes; undefined sorts after
		// everything without the comparator being asked.
		{`var a = [, 1, undefined, 2]; a.sort();
		  [a.length, String(a[0]), String(a[2]), a.hasOwnProperty(3)].join(",")`,
			"4,1,undefined,false"},
		{`var seen = 0; [undefined, 1].sort((x, y) => { seen++; return 0; });
		  String(seen)`, "0"},

		// Coercing the result may itself call script or throw.
		{`[undefined, 3, 1, 2].sort((a, b) => {
		    if (a === undefined || b === undefined) throw 1;
		    return {valueOf() { return a - b }};
		  }).join()`, "1,2,3,"},
		{`var hits = 0, marker = {};
		  try {
		    new BigInt64Array([3n, 2n, 1n]).sort((a, b) => ({
		      valueOf() { hits++; throw marker }
		    }));
		  } catch (e) { [e === marker, hits].join() }`, "true,1"},

		// It works on an array-like.
		{`var o = {0: "b", 1: "a", length: 2};
		  Array.prototype.sort.call(o); [o[0], o[1]].join(",")`, "a,b"},

		// A comparator that mutates the array cannot reach what is being
		// sorted, because it is no longer there.
		{`var a = [1, 2, 3]; a.sort((x, y) => { a.length = 1; return x - y; });
		  String(a.length)`, "3"},
		{`var a = [3, 1, 2];
		  try { a.sort(() => { throw new Error("x"); }) } catch (e) { }
		  String(a.length)`, "3"},
		// Stability: equal elements keep their order.
		{`[{k: 1, i: 0}, {k: 0, i: 1}, {k: 1, i: 2}, {k: 0, i: 3}]
		    .sort((x, y) => x.k - y.k).map(o => o.i).join(",")`, "1,3,0,2"},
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

	bad := []string{
		// The comparator is checked before the receiver is even coerced.
		`[1, 2].sort(1)`,
		`[1, 2].sort(null)`,
		`[1, 2].sort({})`,
		`Array.prototype.sort.call(null, undefined)`,
		// A frozen array cannot be written, which sorting it does.
		`var a = [2, 1]; Object.freeze(a); a.sort()`,
	}
	for _, src := range bad {
		rt := quickjs.New()
		if _, err := rt.Eval(src); err == nil {
			t.Errorf("%s: accepted, want TypeError", src)
		} else if !strings.Contains(err.Error(), "TypeError") {
			t.Errorf("%s: got %v, want TypeError", src, err)
		}
		rt.Close()
	}
}

// flat and flatMap read through the view and answer through the species, like
// every other array method that builds a new array.
func TestFlatAndFlatMap(t *testing.T) {
	t.Parallel()
	cases := []struct{ src, want string }{
		{`[1, [2, [3, [4]]]].flat(Infinity).join(",")`, "1,2,3,4"},
		{`[1, [2, [3]]].flat().join(",")`, "1,2,3"},
		{`[1, [2]].flat(0).join(",")`, "1,2"},
		{`[[1, 2], [3]].flatMap(x => x).join(",")`, "1,2,3"},
		{`[1, 2].flatMap(x => [x, x * 2]).join(",")`, "1,2,2,4"},
		// A hole contributes nothing at any depth.
		{`String([, 1].flat().length)`, "1"},

		{`var o = {0: 1, 1: [2], length: 2};
		  Array.prototype.flat.call(o).join(",")`, "1,2"},
		{`var o = {0: 9, 1: 8, length: 2};
		  Array.prototype.flatMap.call(o, x => x).join(",")`, "9,8"},

		{`class A extends Array {} String(new A(1, 2).flat() instanceof A)`, "true"},
		{`class A extends Array {} String(new A(1, 2).flatMap(x => x) instanceof A)`, "true"},

		// A proxy of an array is an array, and is flattened as one.
		{`[new Proxy([1, 2], {})].flat().join(",")`, "1,2"},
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

	for _, src := range []string{`[1].flatMap(1)`, `[1].flatMap()`,
		`Array.prototype.flat.call(null)`} {
		rt := quickjs.New()
		if _, err := rt.Eval(src); err == nil {
			t.Errorf("%s: accepted, want TypeError", src)
		}
		rt.Close()
	}
}

// Object.prototype.toString asks what something behaves like, not what it
// literally is: a proxy of an array is an array, and a proxy of a function is
// callable.
func TestObjectToStringTags(t *testing.T) {
	t.Parallel()
	cases := []struct{ src, want string }{
		{`Object.prototype.toString.call(new Proxy([], {}))`, "[object Array]"},
		{`Object.prototype.toString.call(new Proxy(function () {}, {}))`, "[object Function]"},
		{`Object.prototype.toString.call(Math)`, "[object Math]"},
		{`Object.prototype.toString.call(JSON)`, "[object JSON]"},
		{`Object.prototype.toString.call(null)`, "[object Null]"},
		{`Object.prototype.toString.call(undefined)`, "[object Undefined]"},
		{`Object.prototype.toString.call(1)`, "[object Number]"},
		{`Object.prototype.toString.call("s")`, "[object String]"},
		{`Object.prototype.toString.call([])`, "[object Array]"},
		{`Object.prototype.toString.call(new Error())`, "[object Error]"},
		{`Object.prototype.toString.call(new Date())`, "[object Date]"},
		{`Object.prototype.toString.call(/a/)`, "[object RegExp]"},
		{`(function () { return Object.prototype.toString.call(arguments) })()`,
			"[object Arguments]"},
		// A toStringTag overrides the built-in one, but only when it is a
		// string: anything else is ignored rather than coerced.
		{`var o = {[Symbol.toStringTag]: "X"}; Object.prototype.toString.call(o)`, "[object X]"},
		{`var o = {[Symbol.toStringTag]: 1}; Object.prototype.toString.call(o)`, "[object Object]"},
		{`var a = []; a[Symbol.toStringTag] = "X"; Object.prototype.toString.call(a)`,
			"[object X]"},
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

// toLocaleString asks each element how it would like to be written, which is
// the only difference from join -- and the whole point, since what a number or
// a date looks like is a per-element question.
func TestArrayToLocaleString(t *testing.T) {
	t.Parallel()
	cases := []struct{ src, want string }{
		{`var n = 0; Number.prototype.toLocaleString = function () { n++; return "N" };
		  [1, 2].toLocaleString() + "," + n`, "N,N,2"},
		{`var n = 0; Number.prototype.toLocaleString = function () { n++; return "N" };
		  new Uint8Array([1, 2]).toLocaleString() + "," + n`, "N,N,2"},
		// null and undefined, and a hole, contribute nothing but still separate.
		{`[1, undefined, 2].toLocaleString()`, "1,,2"},
		{`[1, null, 2].toLocaleString()`, "1,,2"},
		{`[, 1].toLocaleString()`, ",1"},
		{`[].toLocaleString()`, ""},
		{`new Uint8Array([1, 2, 3]).toLocaleString()`, "1,2,3"},
		{`var o = {0: 1, length: 1}; Array.prototype.toLocaleString.call(o)`, "1"},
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

	for _, src := range []string{
		`[{toLocaleString: 1}].toLocaleString()`,
		`Array.prototype.toLocaleString.call(null)`,
		// The typed array form validates its buffer, where the generic one is
		// happy with anything array-like.
		`Uint8Array.prototype.toLocaleString.call({length: 1})`,
	} {
		rt := quickjs.New()
		if _, err := rt.Eval(src); err == nil {
			t.Errorf("%s: accepted, want TypeError", src)
		}
		rt.Close()
	}
}
