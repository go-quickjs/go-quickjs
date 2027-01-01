package vm

import (
	"strings"
	"testing"
)

// shortenSrc takes the last elements of an array off, by pop and by a shorter
// length, of each kind of array there is: what comes back, whether an error is
// thrown and what the array is after it.
const shortenSrc = `
function up(a, of) { return Object.setPrototypeOf(a, of) }
class Sub extends Array {}
var calls = ''
var lits = function () { return [1, 2, { at: 3 }] }
var MADE = {
  plain: function () { var a = []; a.push(1, 2, { at: 3 }); return a },
  literal: lits, // whose elements are the literal's own
  one: function () { return [{ at: 3 }] },
  none: function () { return [] },
  sub: function () { var a = new Sub(); a.push(1, 2, { at: 3 }); return a },
  keyed: function () { var a = lits(); a.x = 1; return a },
  frozen: function () { return Object.freeze(lits()) },
  sealed: function () { return Object.seal(lits()) },
  fixed: function () { return Object.preventExtensions(lits()) },
  readonly: function () { return Object.defineProperty(lits(), 'length', { writable: false }) },
  kept: function () { return Object.defineProperty([1, 2, { at: 3 }, 4], 1, { configurable: false }) },
  keptlast: function () { return Object.defineProperty(lits(), 2, { configurable: false }) },
  getter: function () { return Object.defineProperty(lits(), 2, { get: function () { calls += 'get'; return 'got' } }) },
  hole: function () { return [1, { at: 2 }, , ] },
  holeup: function () { return up([1, { at: 2 }, , ], up({ 2: 'above' }, Array.prototype)) },
  holegetter: function () { return up([1, { at: 2 }, , ], up({ get 2() { calls += 'above'; return 'got' } }, Array.prototype)) },
  sparse: function () { var a = lits(); a[9000] = 9; return a },
  args: function () { return (function () { 'use strict'; return arguments })(1, 2, { at: 3 }) },
  object: function () { return { length: 3, 0: 1, 1: 2, 2: { at: 3 } } },
  typed: function () { return new Uint8Array(3) },
}
function show(v) { return v === undefined ? '-' : v === null ? 'null' : typeof v == 'object' ? 'at' + v.at : String(v) }
function look(a) {
  var s = 'len ' + a.length + ' [', n = 0
  for (var i = 0; i < 5; i++) s += (i ? ' ' : '') + (Object.prototype.hasOwnProperty.call(a, i) ? show(a[i]) : '.')
  return s + ']'
}
var WAYS = {
  pop: function (a) { return Array.prototype.pop.call(a) },
  poppop: function (a) { var x = Array.prototype.pop.call(a); return show(x) + '+' + show(Array.prototype.pop.call(a)) },
  cut: function (a) { a.length = 1; return 'cut' },
  strictcut: function (a) { 'use strict'; a.length = 1; return 'cut' },
  clear: function (a) { a.length = 0; return 'cut' },
  same: function (a) { a.length = a.length; return 'same' },
  longer: function (a) { a.length = 1; a.length = 4; return 'longer' },
  again: function (a) { var x = a[2]; a.length = 1; Array.prototype.push.call(a, 7, 8); return show(x) },
}
function one(way, make) {
  var a = make(), r
  calls = ''
  try { r = show(way(a)) } catch (e) { r = e.constructor.name }
  return r + calls + ' ' + look(a)
}
function shorten(hot) {
  var out = []
  for (var m of Object.keys(MADE)) for (var w of Object.keys(WAYS)) {
    var first = one(WAYS[w], MADE[m])
    for (var i = 0; i < hot; i++) { var s = one(WAYS[w], MADE[m]); if (s !== first) return m + ' ' + w + ' turn ' + i + ': ' + s + ', not ' + first }
    out.push(m + ' ' + w + ': ' + first)
  }
  return out.join('\n')
}
`

// shortenWant is what shortenSrc gives. An element that cannot be deleted stops a
// shorter length there, and a pop before the length is written; a length that is
// read-only refuses a pop once the element is deleted; and the element a pop takes is
// read up the chain where the array has a hole.
const shortenWant = `plain pop: at3 len 2 [1 2 . . .]
plain poppop: at3+2 len 1 [1 . . . .]
plain cut: cut len 1 [1 . . . .]
plain strictcut: cut len 1 [1 . . . .]
plain clear: cut len 0 [. . . . .]
plain same: same len 3 [1 2 at3 . .]
plain longer: longer len 4 [1 . . . .]
plain again: at3 len 3 [1 7 8 . .]
literal pop: at3 len 2 [1 2 . . .]
literal poppop: at3+2 len 1 [1 . . . .]
literal cut: cut len 1 [1 . . . .]
literal strictcut: cut len 1 [1 . . . .]
literal clear: cut len 0 [. . . . .]
literal same: same len 3 [1 2 at3 . .]
literal longer: longer len 4 [1 . . . .]
literal again: at3 len 3 [1 7 8 . .]
one pop: at3 len 0 [. . . . .]
one poppop: at3+- len 0 [. . . . .]
one cut: cut len 1 [at3 . . . .]
one strictcut: cut len 1 [at3 . . . .]
one clear: cut len 0 [. . . . .]
one same: same len 1 [at3 . . . .]
one longer: longer len 4 [at3 . . . .]
one again: - len 3 [at3 7 8 . .]
none pop: - len 0 [. . . . .]
none poppop: -+- len 0 [. . . . .]
none cut: cut len 1 [. . . . .]
none strictcut: cut len 1 [. . . . .]
none clear: cut len 0 [. . . . .]
none same: same len 0 [. . . . .]
none longer: longer len 4 [. . . . .]
none again: - len 3 [. 7 8 . .]
sub pop: at3 len 2 [1 2 . . .]
sub poppop: at3+2 len 1 [1 . . . .]
sub cut: cut len 1 [1 . . . .]
sub strictcut: cut len 1 [1 . . . .]
sub clear: cut len 0 [. . . . .]
sub same: same len 3 [1 2 at3 . .]
sub longer: longer len 4 [1 . . . .]
sub again: at3 len 3 [1 7 8 . .]
keyed pop: at3 len 2 [1 2 . . .]
keyed poppop: at3+2 len 1 [1 . . . .]
keyed cut: cut len 1 [1 . . . .]
keyed strictcut: cut len 1 [1 . . . .]
keyed clear: cut len 0 [. . . . .]
keyed same: same len 3 [1 2 at3 . .]
keyed longer: longer len 4 [1 . . . .]
keyed again: at3 len 3 [1 7 8 . .]
frozen pop: TypeError len 3 [1 2 at3 . .]
frozen poppop: TypeError len 3 [1 2 at3 . .]
frozen cut: cut len 3 [1 2 at3 . .]
frozen strictcut: TypeError len 3 [1 2 at3 . .]
frozen clear: cut len 3 [1 2 at3 . .]
frozen same: same len 3 [1 2 at3 . .]
frozen longer: longer len 3 [1 2 at3 . .]
frozen again: TypeError len 3 [1 2 at3 . .]
sealed pop: TypeError len 3 [1 2 at3 . .]
sealed poppop: TypeError len 3 [1 2 at3 . .]
sealed cut: cut len 3 [1 2 at3 . .]
sealed strictcut: TypeError len 3 [1 2 at3 . .]
sealed clear: cut len 3 [1 2 at3 . .]
sealed same: same len 3 [1 2 at3 . .]
sealed longer: longer len 4 [1 2 at3 . .]
sealed again: TypeError len 3 [1 2 at3 . .]
fixed pop: at3 len 2 [1 2 . . .]
fixed poppop: at3+2 len 1 [1 . . . .]
fixed cut: cut len 1 [1 . . . .]
fixed strictcut: cut len 1 [1 . . . .]
fixed clear: cut len 0 [. . . . .]
fixed same: same len 3 [1 2 at3 . .]
fixed longer: longer len 4 [1 . . . .]
fixed again: TypeError len 1 [1 . . . .]
readonly pop: TypeError len 3 [1 2 . . .]
readonly poppop: TypeError len 3 [1 2 . . .]
readonly cut: cut len 3 [1 2 at3 . .]
readonly strictcut: TypeError len 3 [1 2 at3 . .]
readonly clear: cut len 3 [1 2 at3 . .]
readonly same: same len 3 [1 2 at3 . .]
readonly longer: longer len 3 [1 2 at3 . .]
readonly again: TypeError len 3 [1 2 at3 . .]
kept pop: 4 len 3 [1 2 at3 . .]
kept poppop: 4+at3 len 2 [1 2 . . .]
kept cut: cut len 2 [1 2 . . .]
kept strictcut: TypeError len 2 [1 2 . . .]
kept clear: cut len 2 [1 2 . . .]
kept same: same len 4 [1 2 at3 4 .]
kept longer: longer len 4 [1 2 . . .]
kept again: at3 len 4 [1 2 7 8 .]
keptlast pop: TypeError len 3 [1 2 at3 . .]
keptlast poppop: TypeError len 3 [1 2 at3 . .]
keptlast cut: cut len 3 [1 2 at3 . .]
keptlast strictcut: TypeError len 3 [1 2 at3 . .]
keptlast clear: cut len 3 [1 2 at3 . .]
keptlast same: same len 3 [1 2 at3 . .]
keptlast longer: longer len 4 [1 2 at3 . .]
keptlast again: at3 len 5 [1 2 at3 7 8]
getter pop: gotget len 2 [1 2 . . .]
getter poppop: got+2get len 1 [1 . . . .]
getter cut: cut len 1 [1 . . . .]
getter strictcut: cut len 1 [1 . . . .]
getter clear: cut len 0 [. . . . .]
getter same: same len 3 [1 2 got . .]
getter longer: longer len 4 [1 . . . .]
getter again: gotget len 3 [1 7 8 . .]
hole pop: - len 2 [1 at2 . . .]
hole poppop: -+at2 len 1 [1 . . . .]
hole cut: cut len 1 [1 . . . .]
hole strictcut: cut len 1 [1 . . . .]
hole clear: cut len 0 [. . . . .]
hole same: same len 3 [1 at2 . . .]
hole longer: longer len 4 [1 . . . .]
hole again: - len 3 [1 7 8 . .]
holeup pop: above len 2 [1 at2 . . .]
holeup poppop: above+at2 len 1 [1 . . . .]
holeup cut: cut len 1 [1 . . . .]
holeup strictcut: cut len 1 [1 . . . .]
holeup clear: cut len 0 [. . . . .]
holeup same: same len 3 [1 at2 . . .]
holeup longer: longer len 4 [1 . . . .]
holeup again: above len 3 [1 7 8 . .]
holegetter pop: gotabove len 2 [1 at2 . . .]
holegetter poppop: got+at2above len 1 [1 . . . .]
holegetter cut: cut len 1 [1 . . . .]
holegetter strictcut: cut len 1 [1 . . . .]
holegetter clear: cut len 0 [. . . . .]
holegetter same: same len 3 [1 at2 . . .]
holegetter longer: longer len 4 [1 . . . .]
holegetter again: TypeErrorabove len 2 [1 7 . . .]
sparse pop: 9 len 9000 [1 2 at3 . .]
sparse poppop: 9+- len 8999 [1 2 at3 . .]
sparse cut: cut len 1 [1 . . . .]
sparse strictcut: cut len 1 [1 . . . .]
sparse clear: cut len 0 [. . . . .]
sparse same: same len 9001 [1 2 at3 . .]
sparse longer: longer len 4 [1 . . . .]
sparse again: at3 len 3 [1 7 8 . .]
args pop: at3 len 2 [1 2 . . .]
args poppop: at3+2 len 1 [1 . . . .]
args cut: cut len 1 [1 2 at3 . .]
args strictcut: cut len 1 [1 2 at3 . .]
args clear: cut len 0 [1 2 at3 . .]
args same: same len 3 [1 2 at3 . .]
args longer: longer len 4 [1 2 at3 . .]
args again: at3 len 3 [1 7 8 . .]
object pop: at3 len 2 [1 2 . . .]
object poppop: at3+2 len 1 [1 . . . .]
object cut: cut len 1 [1 2 at3 . .]
object strictcut: cut len 1 [1 2 at3 . .]
object clear: cut len 0 [1 2 at3 . .]
object same: same len 3 [1 2 at3 . .]
object longer: longer len 4 [1 2 at3 . .]
object again: at3 len 3 [1 7 8 . .]
typed pop: TypeError len 3 [0 0 0 . .]
typed poppop: TypeError len 3 [0 0 0 . .]
typed cut: cut len 3 [0 0 0 . .]
typed strictcut: TypeError len 3 [0 0 0 . .]
typed clear: cut len 3 [0 0 0 . .]
typed same: same len 3 [0 0 0 . .]
typed longer: longer len 3 [0 0 0 . .]
typed again: TypeError len 3 [0 0 0 . .]`

// TestArraysShortened: a pop and a shorter length give what the standard says of every
// kind of array, whichever way does it, while the heap collects at each object made too.
func TestArraysShortened(t *testing.T) {
	t.Parallel()
	type mode struct {
		name, heap string
		cfg        Config
		set        func(r *Runtime)
	}
	var modes []mode
	for _, m := range arrayWalkModes {
		modes = append(modes, mode{m.name, "plain", m.cfg, m.set})
	}
	tiers, native := arrayWalkModes[4], arrayWalkModes[1]
	for _, h := range []string{"minors", "majors", "steps"} {
		modes = append(modes, mode{"tiers/" + h, h, tiers.cfg, tiers.set}, mode{"native/" + h, h, native.cfg, native.set})
	}
	for _, m := range modes {
		if notBuilt(m.cfg) {
			continue
		}
		t.Run(m.name, func(t *testing.T) {
			t.Parallel()
			arraysShortened(t, m.cfg, m.set, m.heap)
		})
	}
}

// arraysShortened runs shortenSrc in a runtime of cfg and set with the heap
// cursorHeaps names.
func arraysShortened(t *testing.T, cfg Config, set func(r *Runtime), heap string) {
	test := testConfig{}
	if cfg.test != nil {
		test = *cfg.test
	}
	test.heapChecks, test.heapSteps = cursorHeaps[heap].heapChecks, cursorHeaps[heap].heapSteps
	cfg.test = &test
	r := newTestRuntime(t, cfg)
	if set != nil {
		set(r)
	}
	v, err := r.Run(compileForTest(t, shortenSrc+"\nshorten(5)"))
	if err != nil {
		t.Fatal(err)
	}
	got := strings.Split(r.strGo(v.String()), "\n")
	for i, want := range strings.Split(shortenWant, "\n") {
		if i >= len(got) || got[i] != want {
			t.Errorf("line %d of %d: %s\nwant %s", i, len(got), strings.Join(got[min(i, len(got)):min(i+1, len(got))], ""), want)
		}
	}
}
