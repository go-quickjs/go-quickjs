package vm

import (
	"strings"
	"testing"
)

// TestRegApplyArgs pins apply_args, f.apply(x, arguments) in a function
// whose arguments object is never made: RayTrace's Class.create
// constructor, called and constructed, with fewer and more arguments than
// it names, a mapped parameter assigned before the call, an apply that is
// not the built-in, and nested forwarding -- run as register code, the
// arguments passed on without an object.
func TestRegApplyArgs(t *testing.T) {
	const src = `
		var Class = { create: function () { return function () { this.initialize.apply(this, arguments) } } };
		var P = Class.create();
		P.prototype = { initialize: function (x, y, z) { this.s = [x, y, z, arguments.length].join() } };
		function mapped(a, b) { a = 7; return show.apply(null, arguments) + ";" + sum.apply(null, arguments) }
		function show() { return Array.prototype.join.call(arguments) }
		function sum() { var s = 0; for (var i = 0; i < arguments.length; i++) s += arguments[i]; return s }
		function strict(a) { "use strict"; a = 9; return sum.apply(null, arguments) }
		function fwd() { return sum.apply(this, arguments) }
		function fwd2() { return fwd.apply(null, arguments) * 2 }
		var odd = { apply: function (t, a) { return typeof a + ":" + a.length + ":" + a[1] } };
		function other() { return odd.apply(null, arguments) }
		function many() { var r = 0; for (var i = 0; i < 50; i++) r += fwd(i, 1, 2, 3, 4, 5, 6, 7, 8); return r }
		[new P(1, 2, 3).s, new P(1).s, new P(1, 2, 3, 4, 5).s, mapped(1, 2, 3), strict(1, 2), fwd(), fwd(1, 2, 3, 4),
		 fwd2(5, 6), other(4, 5, 6), many()].join(" | ")`
	const want = "1,2,3,3 | 1,,,1 | 1,2,3,5 | 7,2,3;12 | 3 | 0 | 10 | 22 | object:3:5 | 3025"
	fn := compileForTest(t, src)
	before := RegsBuilt()
	r := newTestRuntime(t, Config{})
	v, err := r.Run(fn)
	if err != nil {
		t.Fatal(err)
	}
	if got := r.strGo(v.String()); got != want {
		t.Errorf("got %s, want %s", got, want)
	}
	if built := RegsBuilt() - before; built < 8 {
		t.Errorf("only %d functions ran as register code", built)
	}
	// The forwarding functions' argument stack is given back.
	if n := len(r.argStack); n != 0 {
		t.Errorf("argument stack left at %d", n)
	}
	r.Close()
}

// applyMadeSrc are functions, sloppy and strict, that give their arguments
// to an apply of their own, which is given an object of them and changes it
// -- each way an object can come to differ from the arguments passed -- or
// keeps it to be changed later, and then to the built-in's: which hands on
// what the object holds then.
const applyMadeSrc = `
	function show() { return Array.prototype.join.call(arguments, ',') + '/' + arguments.length }
	var keeps = { apply: function (x, l) { return l } }
	var other = function (l) { l[1] = 'other'; l.length = 3 }
	var ways = {
		length: function (l) { l.length = 1 },
		longer: function (l) { l.length = 4 },
		noLength: function (l) { delete l.length },
		hole: function (l) { delete l[1] },
		getter: function (l) { Object.defineProperty(l, 1, { get: function () { return 'got' } }) },
		lengthGetter: function (l) { Object.defineProperty(l, 'length', { get: function () { return 1 } }) },
		past: function (l) { l[1] = 'past' },
		beyond: function (l) { l[3] = 'far'; l.length = 4 },
		named: function (l) { l[0] = 'named' },
		handed: function (l) { other(l) },
		frozen: function (l) { Object.freeze(l) },
		none: function (l) {},
	}
	var fns = {}
	for (var way in ways) {
		(function (change) {
			var own = { apply: function (x, l) { change(l); return l } }
			fns[way] = [
				function (a) { own.apply(null, arguments); var s = show.apply(null, arguments); return s },
				function (a) { 'use strict'; own.apply(null, arguments); var s = show.apply(null, arguments); return s },
				function (a) { own.apply(null, arguments); a = 'A'; var s = show.apply(null, arguments); return s + a },
				function (a) { 'use strict'; own.apply(null, arguments); a = 'A'; var s = show.apply(null, arguments); return s + a },
				function (a) { var o = keeps.apply(null, arguments), s = show.apply(null, arguments); change(o); s += ' ' + show.apply(null, arguments); return s },
				function (a) { 'use strict'; var o = keeps.apply(null, arguments), s = show.apply(null, arguments); change(o); s += ' ' + show.apply(null, arguments); return s },
				function (n) { var o = keeps.apply(null, arguments), s = ''; for (var i = 0; i < n + 20; i++) { if (i === n + 18) change(o); s = show.apply(null, arguments) } return s },
				function (n) { 'use strict'; var o = keeps.apply(null, arguments), s = ''; for (var i = 0; i < n + 20; i++) { if (i === n + 18) change(o); s = show.apply(null, arguments) } return s },
				function (n) { if (n % 2) own.apply(null, arguments); var s = show.apply(null, arguments); return s },
			]
		})(ways[way])
	}
	function made(n) {
		var s = []
		for (var way in fns) {
			var line = []
			for (var k = 0; k < fns[way].length; k++) for (var i = 0; i < n; i++) line[k] = fns[way][k](n - i, 2)
			s.push(way + ': ' + line.join(' | '))
		}
		return s.join('\n')
	}
`

const applyMadeWant = `length: 1/1 | 1/1 | A/1A | 1/1A | 1,2/2 1/1 | 1,2/2 1/1 | 1/1 | 1/1 | 1/1
longer: 1,2,,/4 | 1,2,,/4 | A,2,,/4A | 1,2,,/4A | 1,2/2 1,2,,/4 | 1,2/2 1,2,,/4 | 1,2,,/4 | 1,2,,/4 | 1,2,,/4
noLength: /0 | /0 | /0A | /0A | 1,2/2 /0 | 1,2/2 /0 | /0 | /0 | /0
hole: 1,/2 | 1,/2 | A,/2A | 1,/2A | 1,2/2 1,/2 | 1,2/2 1,/2 | 1,/2 | 1,/2 | 1,/2
getter: 1,got/2 | 1,got/2 | A,got/2A | 1,got/2A | 1,2/2 1,got/2 | 1,2/2 1,got/2 | 1,got/2 | 1,got/2 | 1,got/2
lengthGetter: 1/1 | 1/1 | A/1A | 1/1A | 1,2/2 1/1 | 1,2/2 1/1 | 1/1 | 1/1 | 1/1
past: 1,past/2 | 1,past/2 | A,past/2A | 1,past/2A | 1,2/2 1,past/2 | 1,2/2 1,past/2 | 1,past/2 | 1,past/2 | 1,past/2
beyond: 1,2,,far/4 | 1,2,,far/4 | A,2,,far/4A | 1,2,,far/4A | 1,2/2 1,2,,far/4 | 1,2/2 1,2,,far/4 | 1,2,,far/4 | 1,2,,far/4 | 1,2,,far/4
named: named,2/2 | named,2/2 | A,2/2A | named,2/2A | 1,2/2 named,2/2 | 1,2/2 named,2/2 | named,2/2 | named,2/2 | named,2/2
handed: 1,other,/3 | 1,other,/3 | A,other,/3A | 1,other,/3A | 1,2/2 1,other,/3 | 1,2/2 1,other,/3 | 1,other,/3 | 1,other,/3 | 1,other,/3
frozen: 1,2/2 | 1,2/2 | 1,2/2A | 1,2/2A | 1,2/2 1,2/2 | 1,2/2 1,2/2 | 1,2/2 | 1,2/2 | 1,2/2
none: 1,2/2 | 1,2/2 | A,2/2A | 1,2/2A | 1,2/2 1,2/2 | 1,2/2 1,2/2 | 1,2/2 | 1,2/2 | 1,2/2`

// TestApplyOfAChangedArgumentsObject pins that f.apply(x, arguments), once an
// apply of the program's own was given the object, hands on the object's
// elements as they are then, not the arguments as they were passed.
func TestApplyOfAChangedArgumentsObject(t *testing.T) {
	t.Parallel()
	// The native handler makes an apply itself where its this is an object.
	for _, this := range []string{"null", "own"} {
		r := newTestRuntime(t, Config{})
		v, err := r.Run(compileForTest(t, strings.ReplaceAll(applyMadeSrc, "show.apply(null,", "show.apply("+this+",")+"made(40)"))
		if err != nil {
			t.Fatal(err)
		}
		if got := r.strGo(v.String()); got != applyMadeWant {
			t.Errorf("this %s: got  %s\nwant %s", this, got, applyMadeWant)
		}
	}
}
