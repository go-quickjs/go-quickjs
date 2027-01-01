package vm

import (
	"fmt"
	"slices"
	"strings"
	"testing"
)

// farIndexSrc asks objects for a property of a large number: an index an atom
// carries, one past those (atomIndexTag), the last an array has, and two numbers
// that are no array's index. MADE has the objects, and OPS (farIndexOps) a
// function of its own for each object and each way to ask, which has asked many
// times, for small indices and for the large one, before the property is there.
//
// far(place, kind, hot, ways) puts the property on the object itself, on the
// prototype next to it or on Object.prototype, asks, in each of the ways, takes it
// off and asks again, and answers how many answers it had and those that were
// wrong: what the property is there, and what each way to ask makes of it, is
// known from where it was put. Of a function's own arguments it has the third
// place alone.
const farIndexSrc = `
class Sub extends Array {}
class C { constructor() { this.x = 1 } }
var told = 'none'
function strict() { 'use strict'; return arguments }
function indexed(n) { var o = {}; for (var i = 0; i < n; i++) o[3 * i + 1000] = i; return o }
var MADE = {
  list: [function () { return [1, 2, 3] }, Array.prototype],
  holes: [function () { return [1, , 3] }, Array.prototype],
  sub: [function () { return Sub.of(1, 2, 3) }, Sub.prototype],
  plain: [function () { return { x: 1 } }, null],
  indexed: [function () { return indexed(4) }, null],
  made: [function () { return new C() }, C.prototype],
  strict: [function () { return strict(1, 2, 3) }, null],
  typed: [function () { return new Uint8Array(3) }, Uint8Array.prototype],
  text: [function () { return 'abc' }, String.prototype],
  given: [function () { return 'a' }, null],
}
var KEYS = [3000000000, 2147483648, 4294967294, 4294967295, 4294967296, 2147483647]
var KINDS = {
  value: { value: 'there', writable: true, configurable: true },
  readonly: { value: 'there', configurable: true },
  accessor: { get: function () { return 'there' }, set: function (v) { told = 'set ' + v }, configurable: true },
}
// Arrays with keys of their own, some of a layout no other has, and another realm's.
var MORE = {
  pos: [function () { var a = [1, 2, 3]; a.pos = 1; a.end = 2; return a }, Array.prototype],
  lost: [function () { var a = [1, 2, 3]; a.pos = 1; a.end = 2; delete a.pos; return a }, Array.prototype],
  many: [function () { var a = [1, 2, 3]; for (var i = 0; i < 12; i++) a['k' + i] = i; return a }, Array.prototype],
  other: [function () { return otherArray() }, typeof otherArray == 'function' ? Object.getPrototypeOf(otherArray()) : null],
}
// The answer op has of o for the property k, which there says is its 'own', 'up' its
// chain or 'no' one's; a typed array has none of a number but its elements.
function right(op, o, k, kind, there) {
  if (ArrayBuffer.isView(o)) there = op.startsWith('st') ? 'never' : 'no'
  switch (op.split('_')[0]) {
  case 'has': return there != 'no'
  case 'own': return there == 'own'
  case 'pattern': return there == 'no' ? 'none' : 'there'
  case 'store': case 'strict':
    if (there == 'never') return 'none, no, ' + o.length
    if (kind == 'accessor' && there != 'no') return 'set 7, ' + there + ', ' + o.length
    if (Object(o) !== o || kind == 'readonly' && there != 'no') return (op.startsWith('strict') ? 'TypeError, ' : 'none, ') + there + ', ' + o.length
    return 'none, own 7, ' + (Array.isArray(o) && k === k >>> 0 && k < 4294967295 ? Math.max(o.length, k + 1) : o.length)
  }
  return there == 'no' ? undefined : 'there'
}
function ask(f, op, o, k) {
  told = 'none'
  try { var got = f(o, k, 7) } catch (e) { told = got = e.name }
  if (!op.startsWith('st')) return got
  var own = Object(o) === o && Object.getOwnPropertyDescriptor(o, k)
  return told + ', ' + (own ? own.value === 7 ? 'own 7' : 'own' : k in Object(o) ? 'up' : 'no') + ', ' + o.length
}
function far(place, kind, hot, ways) {
  var asked = 0, wrong = ''
  function check(id, k, when, there, kept) {
    var at = id.indexOf('_'), op = id.slice(at + 1), make = MADE[id.slice(0, at)][0]
    for (var j = 0; j < 3; j++) {
      var o = kept || make(), want = right(op, o, k, kind, there), got = ask(OPS[id], op, o, k)
      asked++
      if (got !== want) wrong += '\n' + [id, k, when + ':', got, 'for', want].join(' ')
    }
  }
  for (var k of KEYS) {
    var ids = [], ons = new Set()
    for (var id of Object.keys(OPS)) {
      var at = id.indexOf('_'), name = id.slice(0, at), op = id.slice(at + 1), make = MADE[name][0]
      var on = place == 'own' ? null : place == 'up' ? MADE[name][1] : Object.prototype
      if (!ways.test(op) || place == 'up' && !on || place == 'own' && typeof make() == 'string' || op == 'read_unsigned' && k !== (k | 0) >>> 0) continue
      for (var i = 0; i < hot; i++) for (var j of [0, 1, 3, k]) ask(OPS[id], op, make(), j)
      check(id, k, 'before', 'no')
      ids.push(id)
      if (on) ons.add(on)
    }
    for (on of ons) Object.defineProperty(on, k, KINDS[kind])
    for (id of ids) {
      if (place != 'own') check(id, k, 'there', place == 'top' && id.startsWith('other_') ? 'no' : 'up') // theirs is another
      else if (!id.startsWith('typed')) {
        var o = MADE[id.slice(0, id.indexOf('_'))][0]()
        Object.defineProperty(o, k, KINDS[kind])
        check(id, k, 'there', 'own', o)
        delete o[k]
        if (!/_st/.test(id)) check(id, k, 'off', 'no', o)
      }
    }
    for (on of ons) delete on[k]
    for (id of ids) check(id, k, 'after', 'no')
  }
  return asked + ' asked' + wrong
}
`

// farIndexOps is farIndexSrc's OPS.
func farIndexOps(names ...string) string {
	var b strings.Builder
	b.WriteString("var OPS = {\n")
	for _, name := range names {
		for _, op := range [][2]string{
			{"read", "return o[k]"},
			{"read_loop", "for (var i = 0, s; i < 3; i++) s = o[k]; return s"},
			{"read_double", "return o[k * 0.5 * 2]"},
			{"read_unsigned", "return o[(k | 0) >>> 0]"},
			{"read_const", "return k == 3000000000 ? o[3000000000] : k == 2147483648 ? o[2147483648] : o[k]"},
			{"pattern", "var { [k]: x = 'none' } = o; return x"},
			{"has", "return k in o"},
			{"own", "return Object.hasOwn(o, k)"},
			{"store", "o[k] = v"},
			{"strict", "'use strict'; o[k] = v"},
		} {
			if name == "text" && strings.HasPrefix(op[0], "has") {
				continue
			}
			fmt.Fprintf(&b, "%s_%s: function (o, k, v) { %s },\n", name, op[0], op[1])
		}
	}
	b.WriteString(`given_read: function (o, k, v) { return arguments[k] },
given_read_strict: function (o, k, v) { 'use strict'; return arguments[k] },
given_read_loop: function (o, k, v) { for (var i = 0, s; i < 3; i++) s = arguments[k]; return s },
}
`)
	return b.String()
}

// leftOutForced is whether a test of many answers in many modes leaves one out: with
// the JIT in a process that collects every heap at each turn (Forced), the interpreters'
// answers, which the build without the JIT is asked for in such a process, and those of a
// mode whose code the one of all tiers makes too.
func leftOutForced(t *testing.T) func(mode string) bool {
	forced := newTestRuntime(t, Config{}).heap.Forced() && !notBuilt(Config{JIT: true})
	return func(mode string) bool {
		return forced && (mode == "table" || mode == "native" || mode == "optimizing" || mode == "minors")
	}
}

// TestIndicesPastAnAtoms: a property whose name is a large index, or a number that is
// none, is found, or not, where it is: on the object, on a prototype of its or on none, by
// every way to read, to ask for and to store it, before it is put there, while it is and
// after it is taken off, in code that has asked many times before. 2^31 is the first index
// that is no atom of an index (atomIndexTag), and neither an object's look for an index
// among its keys nor the watch over the realm's prototypes (objElemsWatched) tells of one.
// The script finds the answers wrong or not by itself, as it does in Node, with as many.
func TestIndicesPastAnAtoms(t *testing.T) {
	t.Parallel()
	type run struct{ call, want string }
	runs := []run{
		{"far('own', 'value', 6, /^[^s]/)", "4230 asked"},
		{"far('up', 'accessor', 6, /^[^s]/)", "2484 asked"},
		{"far('top', 'readonly', 6, /^[^s]/)", "3915 asked"},
		// The string's prototype the last of its chain.
		{"Object.setPrototypeOf(String.prototype, null); far('up', 'value', 6, /^read/)", "1566 asked"},
	}
	for _, kind := range []string{"value", "readonly", "accessor"} {
		for place, want := range map[string]string{"own": "828 asked", "up": "648 asked", "top": "972 asked"} {
			runs = append(runs, run{fmt.Sprintf("far('%s', '%s', 6, /^st/)", place, kind), want})
		}
	}
	src := compileForTest(t, farIndexOps("list", "holes", "sub", "plain", "indexed", "made", "strict", "typed", "text")+farIndexSrc)
	leftOut := leftOutForced(t)
	for _, m := range arrayWalkModes {
		if notBuilt(m.cfg) || leftOut(m.name) {
			continue
		}
		t.Run(m.name, func(t *testing.T) {
			t.Parallel()
			for _, c := range runs {
				r := newTestRuntime(t, m.cfg)
				if m.set != nil {
					m.set(r)
				}
				if _, err := r.Run(src); err != nil {
					t.Fatal(err)
				}
				v, err := r.Run(compileForTest(t, c.call))
				if err != nil {
					t.Fatalf("%s: %v", c.call, err)
				}
				if got := r.strGo(v.String()); got != c.want {
					t.Errorf("%s: %.2000s\nwant %s", c.call, got, c.want)
				}
				r.Close()
			}
		})
	}
}

// TestNumbersThatAreNoIndex is TestIndicesPastAnAtoms of numbers that are no index at all,
// read mostly of arrays: with keys of their own, of a layout that is theirs alone, and of
// another realm, whose prototypes have or lack the property where this one's do not. What
// a layout is known to have no such name by (shapeNumberless) outlives no change to its
// keys, with the compiler in the background and with the heap collected all the while.
func TestNumbersThatAreNoIndex(t *testing.T) {
	t.Parallel()
	type mode = struct {
		name string
		cfg  Config
		set  func(r *Runtime)
	}
	jit := Config{JIT: true}.withNative(true)
	modes := append(slices.Clone(arrayWalkModes),
		mode{"background", jit, func(r *Runtime) { r.SetJITWarmUp(3, 1); r.SetJITBackground(true) }},
		mode{"minors", jit, func(r *Runtime) { r.SetJITWarmUp(3, 1) }},
		mode{"steps", jit, func(r *Runtime) { r.SetJITWarmUp(3, 1) }})
	src := compileForTest(t, farIndexOps("list", "pos", "lost", "many", "other", "sub", "typed")+farIndexSrc+
		"Object.assign(MADE, MORE); KEYS = [-1, 1.5, 1e21, NaN]")
	array := compileForTest(t, "function otherArray() { return [1, 2, 3] }")
	leftOut := leftOutForced(t)
	for _, m := range modes {
		if notBuilt(m.cfg) || leftOut(m.name) {
			continue
		}
		t.Run(m.name, func(t *testing.T) {
			t.Parallel()
			cfg := m.cfg
			if checks, ok := cursorHeaps[m.name]; ok {
				test := testConfig{}
				if cfg.test != nil {
					test = *cfg.test
				}
				test.heapChecks, test.heapSteps = checks.heapChecks, checks.heapSteps
				cfg.test = &test
			}
			for _, c := range [][2]string{
				{"far('own', 'value', 4, /^/)", "2664 asked"},
				{"far('up', 'value', 4, /^/)", "2268 asked"},
				{"far('up', 'accessor', 4, /^/)", "2268 asked"},
				{"far('top', 'readonly', 4, /^/)", "2376 asked"},
				{"far('top', 'accessor', 4, /^/)", "2376 asked"},
				// The guard of the prototypes' elements broken.
				{"Object.prototype[9] = 1; delete Object.prototype[9]; far('top', 'value', 4, /^/)", "2376 asked"},
			} {
				r := newTestRuntime(t, cfg)
				if m.set != nil {
					m.set(r)
				}
				theirs := keepRealm(t, r)
				if _, err := r.RunIn(theirs, array); err != nil {
					t.Fatal(err)
				}
				f, err := r.GetProp(Obj(theirs.global), r.Intern("otherArray"))
				if err != nil {
					t.Fatal(err)
				}
				r.objSetOwnRaw(r.global, r.atoms.intern("otherArray"), f, propDefault)
				if _, err := r.Run(src); err != nil {
					t.Fatal(err)
				}
				v, err := r.Run(compileForTest(t, c[0]))
				if err != nil {
					t.Fatalf("%s: %v", c[0], err)
				}
				if got := r.strGo(v.String()); got != c[1] {
					t.Errorf("%s: %.2000s\nwant %s", c[0], got, c[1])
				}
				r.Close()
			}
		})
	}
}
