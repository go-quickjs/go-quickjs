package vm

import (
	"fmt"
	"strings"
	"testing"
)

// chainStoresSrc has each way an array is given an element it has not, and what
// an index comes onto its chain by. Every store is of 7, at 3, of an array of 3
// elements or with a hole there.
//
//   - OPS (chainStoresOps): an append and a hole's fill, in sloppy and in strict code, an append
//     at a site that has met an object, and a push of one and of two; each with
//     the value a call's, a valueOf's, a getter's or a proxy's trap's.
//   - KINDS: what index 3 of a prototype is made, or what Array.prototype is
//     given for its own prototype.
//   - OWN: what is done to the array alone.
//
// f gives the value, and puts the index there as it does if it is armed.
const chainStoresSrc = `
var told = '', armed = null, E = '"use strict"'
function accessor(get, set) { return { get: get, set: set, configurable: true } }
function tell(v) { told += ', set ' + v }
function trap(t, k, v, to) { told += ', trap ' + k; return Reflect.set(t, k, v, to) }
var KINDS = {
  setter: function (h) { Object.defineProperty(h, 3, accessor(function () { return 'got' }, tell)) },
  getter: function (h) { Object.defineProperty(h, 3, accessor(function () { return 'got' })) },
  readonly: function (h) { Object.defineProperty(h, 3, { value: 'r', configurable: true }) },
  data: function (h) { h[3] = 'd' },
  proto: function (h) { Object.setPrototypeOf(h, { set 3(v) { tell(v) } }) },
  proxy: function (h) { Object.setPrototypeOf(h, new Proxy({}, { set: trap })) },
}
var OWN = {
  nothing: function (a) {},
  frozen: Object.freeze,
  sealed: Object.seal,
  closed: Object.preventExtensions,
  fixed: function (a) { Object.defineProperty(a, 'length', { writable: false }) },
  bare: function (a) { Object.setPrototypeOf(a, null) },
  indexed: function (a) { Object.setPrototypeOf(a, [4, 5, 6, 7, 8]) },
  setter: function (a) { Object.setPrototypeOf(a, { set 3(v) { tell(v) } }) },
  proxy: function (a) { Object.setPrototypeOf(a, new Proxy([], { set: trap })) },
  subclass: function (a) { class B extends Array { set 3(v) { tell(v) } } Object.setPrototypeOf(a, B.prototype) },
}
var push = Array.prototype.push
function f() { if (armed) { var put = armed; armed = null; put() } return 7 }
f.valueOf = f
Object.defineProperty(f, 'v', { get: f })
var p = new Proxy({}, { get: f })
class Sub extends Array {}
var ARRAYS = {
  plain: function () { return [0, 1, 2] },
  sub: function () { var a = new Sub(); a[0] = 0; a[1] = 1; a[2] = 2; return a },
  named: function () { var a = [0, 1, 2]; a.x = 1; return a },
}
function make(name, store) { var a = ARRAYS[name](); if (store.startsWith('hole')) a.length = 5; return a }
function warm(op, store, n) {
  for (var i = 0; i < n; i++) for (var name of Object.keys(ARRAYS)) op(make(name, store), f, p, push)
  if (store == 'mixed') { op({ length: 3 }, f, p, push); for (i = 0; i < n; i++) op(make('plain', store), f, p, push) }
  told = ''
}
function result(op, a) {
  var threw = ''; told = ''
  try { op(a, f, p, push) } catch (e) { threw = ' ' + e.name }
  var was = told; told = ''
  return (Object.hasOwn(a, 3) ? 'own ' + a[3] : 'none') + ', ' + a.length + threw + was
}
// before: the index is there before the store; each store, of each array.
function before(kind, holder, n) {
  var ops = {}, out = ''
  for (var s of STORES) warm(ops[s] = OPS[s][0], s, n)
  KINDS[kind](holder)
  for (s of STORES) for (var name of Object.keys(ARRAYS)) out += s + ': ' + result(ops[s], make(name, s)) + '\n'
  return out
}
// within: the value's making puts it there, the array at hand; then the next.
function within(kind, holder, store, value, n) {
  var op = OPS[store][value], out = '', a = make('plain', store)
  warm(op, store, n)
  armed = function () { KINDS[kind](holder) }
  out += store + ': ' + result(op, a) + '\n'
  for (var name of Object.keys(ARRAYS)) out += store + ': ' + result(op, make(name, store)) + '\n'
  return out
}
// midway: it comes at the turn at of a loop that stores at each.
function midway(holder, store, n, at) {
  var loop = LOOPS[store]
  loop(n, -1, f, p, push)
  armed = function () { KINDS.setter(holder) }
  var c = loop(n, at, f, p, push)
  return c + ': ' + (told.split('set').length - 1) + told.slice(0, 9)
}
// alone: the array alone is another.
function alone(n) {
  var out = ''
  for (var s of STORES) {
    var op = OPS[s][0]; warm(op, s, n)
    for (var way of Object.keys(OWN)) { var a = make('plain', s); OWN[way](a); out += way + ' ' + s + ': ' + result(op, a) + '\n' }
  }
  return out
}
// realms: an array of this realm and one of theirs, the index put onto one's.
function realms(kind, mine, n) {
  var out = '', ops = {}
  for (var s of STORES) {
    ops[s] = OPS[s][0]; warm(ops[s], s, n)
    for (var i = 0; i < n; i++) ops[s](theirs.array(), f, p, push)
  }
  KINDS[kind](mine ? Object.prototype : theirs.Object.prototype)
  for (s of STORES) {
    var a = theirs.array(), b = make('plain', s)
    if (s.startsWith('hole')) a.length = 5
    out += 'theirs ' + s + ': ' + result(ops[s], a) + '\n' + 'mine ' + s + ': ' + result(ops[s], b) + '\n'
  }
  return out
}
`

// chainStores are the stores, V being the value, and chainValues its makings.
var (
	chainStores = []struct{ name, code string }{
		{"append", "a[a.length] = V"}, {"strict", "'use strict'; a[a.length] = V"}, {"mixed", "'use strict'; a[a.length] = V"},
		{"hole", "a[3] = V"}, {"holeStrict", "'use strict'; a[3] = V"},
		{"push", "push.call(a, V)"}, {"push2", "push.call(a, V, 8)"},
	}
	chainValues = []string{"f()", "+f", "f.v", "p.v"}
)

// chainStoresOps is chainStoresSrc's STORES, the stores' names; OPS, a function of each
// store with each value; and LOOPS, a loop of each.
func chainStoresOps() string {
	var names, ops, loops strings.Builder
	for _, s := range chainStores {
		fmt.Fprintf(&names, "'%s', ", s.name)
		fmt.Fprintf(&ops, "%s: [", s.name)
		for _, v := range chainValues {
			fmt.Fprintf(&ops, "function (a, f, p, push) { %s }, ", strings.Replace(s.code, "V", v, 1))
		}
		ops.WriteString("],\n")
		fmt.Fprintf(&loops, `%s: function (n, at, f, p, push) {
	var c = 0
	for (var i = 0; i < n; i++) { var a = [0, 1, 2]; if (i == at) f(); %s; c += Object.hasOwn(a, 3) ? 1 : 1000 }
	return c
},
`, s.name, strings.TrimPrefix(strings.Replace(s.code, "V", "i", 1), "'use strict'; "))
	}
	return fmt.Sprintf("var STORES = [%s], OPS = {\n%s}, LOOPS = {\n%s}\n", &names, &ops, &loops)
}

// chainStoresWant is what each store comes to with each kind of index up the
// chain: what is at 3 of the array, its length, the error, and what was called.
// A push sets the length whatever became of its elements, but where one throws.
const chainStoresWant = `
setter append: none, 3, set 7
setter strict: none, 3, set 7
setter mixed: none, 3, set 7
setter hole: none, 5, set 7
setter holeStrict: none, 5, set 7
setter push: none, 4, set 7
setter push2: none, 5, set 7
getter append: none, 3
getter strict: none, 3 TypeError
getter mixed: none, 3 TypeError
getter hole: none, 5
getter holeStrict: none, 5 TypeError
getter push: none, 3 TypeError
getter push2: none, 3 TypeError
readonly append: none, 3
readonly strict: none, 3 TypeError
readonly mixed: none, 3 TypeError
readonly hole: none, 5
readonly holeStrict: none, 5 TypeError
readonly push: none, 3 TypeError
readonly push2: none, 3 TypeError
data append: own 7, 4
data strict: own 7, 4
data mixed: own 7, 4
data hole: own 7, 5
data holeStrict: own 7, 5
data push: own 7, 4
data push2: own 7, 5
`

// chainStoresAlone is what comes of each store, in their order above, into an
// array that alone is another.
const chainStoresAlone = `
nothing: own 7, 4 | own 7, 4 | own 7, 4 | own 7, 5 | own 7, 5 | own 7, 4 | own 7, 5
frozen: none, 3 | none, 3 TypeError | none, 3 TypeError | none, 5 | none, 5 TypeError | none, 3 TypeError | none, 3 TypeError
sealed: none, 3 | none, 3 TypeError | none, 3 TypeError | none, 5 | none, 5 TypeError | none, 3 TypeError | none, 3 TypeError
closed: none, 3 | none, 3 TypeError | none, 3 TypeError | none, 5 | none, 5 TypeError | none, 3 TypeError | none, 3 TypeError
fixed: none, 3 | none, 3 TypeError | none, 3 TypeError | own 7, 5 | own 7, 5 | none, 3 TypeError | none, 3 TypeError
bare: own 7, 4 | own 7, 4 | own 7, 4 | own 7, 5 | own 7, 5 | own 7, 4 | own 7, 5
indexed: own 7, 4 | own 7, 4 | own 7, 4 | own 7, 5 | own 7, 5 | own 7, 4 | own 7, 5
setter: none, 3, set 7 | none, 3, set 7 | none, 3, set 7 | none, 5, set 7 | none, 5, set 7 | none, 4, set 7 | none, 5, set 7
proxy: own 7, 4, trap 3 | own 7, 4, trap 3 | own 7, 4, trap 3 | own 7, 5, trap 3 | own 7, 5, trap 3 | own 7, 4, trap 3 | own 7, 5, trap 3, trap 4
subclass: none, 3, set 7 | none, 3, set 7 | none, 3, set 7 | none, 5, set 7 | none, 5, set 7 | none, 4, set 7 | none, 5, set 7
`

// chainStoresWants is chainStoresWant's lines by kind and store. A prototype that
// has a setter is as the setter on either; a proxy's trap sees the store, and by
// its target adds the element.
func chainStoresWants() map[string]string {
	want := map[string]string{}
	for line := range strings.Lines(strings.TrimSpace(chainStoresWant)) {
		k, v, _ := strings.Cut(strings.TrimSpace(line), ": ")
		want[k] = v
		if s, ok := strings.CutPrefix(k, "setter "); ok {
			want["proto "+s] = v
		}
		if s, ok := strings.CutPrefix(k, "data "); ok {
			want["proxy "+s] = v + ", trap 3"
			if s == "push2" {
				want["proxy "+s] += ", trap 4"
			}
		}
	}
	return want
}

// TestStoresBesideAnIndexUpTheChain: a store of an element an array has not finds the
// index its chain has -- a setter, a getter, a value that is read-only or is not, a
// prototype's or a proxy's -- whether that was there before, comes as the value stored is
// made, with the array at hand, or midway through a loop, and on whichever of the two
// prototypes; and finds none where the index is another realm's, or the array alone is
// another: the stores are made as the standard has them, by every interpreter and tier, in
// code that has made many before. The answers are Node's.
func TestStoresBesideAnIndexUpTheChain(t *testing.T) {
	t.Parallel()
	want := chainStoresWants()
	holders := []string{"Array.prototype", "Object.prototype"}
	type chain struct{ kind, holder string }
	var chains []chain
	for _, kind := range []string{"setter", "getter", "readonly", "data", "proto", "proxy"} {
		for _, h := range holders {
			if h == "Array.prototype" || kind != "proto" && kind != "proxy" {
				chains = append(chains, chain{kind, h})
			}
		}
	}
	// What a call answers, and whether the realm's prototypes are watched after it.
	type run struct {
		call    string
		want    func(line string) string
		watched bool
	}
	ofKind := func(kind string) func(string) string { return func(line string) string { return want[kind+" "+line] } }
	const hot = 8
	var runs []run
	for _, c := range chains {
		runs = append(runs, run{fmt.Sprintf("before('%s', %s, %d)", c.kind, c.holder, hot), ofKind(c.kind), false})
	}
	// Every store with every way to make its value; the chains in turn.
	for i, s := range chainStores {
		for v := range 4 {
			c := chains[(3*i+v)%len(chains)]
			runs = append(runs, run{fmt.Sprintf("within('%s', %s, '%s', %d, %d)", c.kind, c.holder, s.name, v, hot), ofKind(c.kind), false})
		}
	}
	for _, h := range holders {
		for _, s := range []string{"append", "push"} {
			runs = append(runs, run{fmt.Sprintf("midway(%s, '%s', 300, 150)", h, s), func(found string) string { return map[string]string{"150150": "150, set 150"}[found] }, false})
		}
	}
	for _, mine := range []bool{true, false} {
		for _, kind := range []string{"setter", "readonly"} {
			runs = append(runs, run{fmt.Sprintf("realms('%s', %v, %d)", kind, mine, hot), func(line string) string {
				whose, s, _ := strings.Cut(line, " ")
				if (whose == "mine") == mine {
					return want[kind+" "+s]
				}
				return want["data "+s]
			}, !mine})
		}
	}
	alone := map[string]string{}
	for line := range strings.Lines(strings.TrimSpace(chainStoresAlone)) {
		way, all, _ := strings.Cut(strings.TrimSpace(line), ": ")
		for i, v := range strings.Split(all, " | ") {
			alone[way+" "+chainStores[i].name] = v
		}
	}
	runs = append(runs, run{fmt.Sprintf("alone(%d)", hot), func(line string) string { return alone[line] }, true})

	src, array := compileForTest(t, chainStoresOps()+chainStoresSrc), compileForTest(t, "function array() { return [0, 1, 2] }")
	for _, m := range arrayWalkModes {
		if notBuilt(m.cfg) {
			continue
		}
		t.Run(m.name, func(t *testing.T) {
			t.Parallel()
			for _, c := range runs {
				r := newTestRuntime(t, m.cfg)
				if m.set != nil {
					m.set(r)
				}
				theirs := keepRealm(t, r)
				r.objSetOwnRaw(r.global, r.atoms.intern("theirs"), Obj(theirs.global), propDefault)
				if _, err := r.RunIn(theirs, array); err != nil {
					t.Fatal(err)
				}
				if _, err := r.Run(src); err != nil {
					t.Fatal(err)
				}
				if !elemsWatched(r) {
					t.Fatal("a new realm's prototypes are not watched")
				}
				v, err := r.Run(compileForTest(t, c.call))
				if err != nil {
					t.Fatalf("%s: %v", c.call, err)
				}
				lines := 0
				for line := range strings.Lines(strings.TrimSpace(r.strGo(v.String()))) {
					k, got, _ := strings.Cut(strings.TrimSuffix(line, "\n"), ": ")
					if w := c.want(k); got != w || w == "" {
						t.Errorf("%s: %s: %q, want %q", c.call, k, got, w)
					}
					lines++
				}
				if lines == 0 || elemsWatched(r) != c.watched {
					t.Errorf("%s: %d lines, and the prototypes are watched: %v, want %v", c.call, lines, elemsWatched(r), c.watched)
				}
				r.Close()
			}
		})
	}
}

// elemsWatched reports whether both of the realm's prototypes are watched.
func elemsWatched(r *Runtime) bool {
	return r.objFlags(r.proto.array)&r.objFlags(r.proto.object)&objElemsWatched != 0
}

// TestPrototypesWatched: a realm's Array.prototype and Object.prototype are watched, in every
// build, from its making until either gets an element, an index, a longer length or another
// prototype, whatever else they get or lose, and neither is after.
func TestPrototypesWatched(t *testing.T) {
	t.Parallel()
	for change, watched := range map[string]bool{
		"0": true,
		"Array.prototype.more = 1; Object.prototype.more = 2; delete Array.prototype.push":             true,
		"for (let i = 0; i < 90; i++) { Array.prototype['k' + i] = i; Object.prototype['k' + i] = i }": true,
		"Object.defineProperty(Array.prototype, 'more', { get() {}, set() {} })":                       true,
		"Object.setPrototypeOf(Array.prototype, Object.prototype)":                                     true,
		"Array.prototype.length = 0": true,
		"Object.freeze(Array.prototype); Object.freeze(Object.prototype); try { [][0] = 1 } catch {}":          true,
		"try { Array.prototype[-1] = 1; Object.prototype[1.5] = 1; Array.prototype[4294967295] = 1 } catch {}": true,
		"Array.prototype[0] = 1":       false,
		"Object.prototype[0] = 1":      false,
		"Array.prototype.push(1)":      false,
		"Array.prototype.length = 1":   false,
		"Array.prototype.length = 1e9": false,
		"Object.prototype[1e9] = 1":    false,
		"Array.prototype[1e9] = 1":     false,
		// No array has an element there: a longer one is sparse.
		"Object.defineProperty(Object.prototype, 4294967294, { get() {} })": true,
		"Object.defineProperty(Object.prototype, 2147483647, { get() {} })": false,
		"Object.defineProperty(Array.prototype, 0, { value: 1 })":           false,
		"Object.assign(Object.prototype, { 0: 1, 1: 2 })":                   false,
		"Object.assign(Object.prototype, [1, 2])":                           false,
		"Object.setPrototypeOf(Array.prototype, null)":                      false,
		"Object.setPrototypeOf(Array.prototype, {})":                        false,
		"Array.prototype[0] = 1; Array.prototype.length = 0":                false,
		"Object.prototype[0] = 1; delete Object.prototype[0]":               false,
		"Array.prototype.splice(0, 0, 1)":                                   false,
		"Array.prototype.unshift(1)":                                        false,
		"Array.prototype.concat.call([], 1).__proto__[0] = 1":               false,
	} {
		for _, native := range []bool{false, true} {
			cfg := Config{}.withNative(native)
			if notBuilt(cfg) {
				continue
			}
			r := newTestRuntime(t, cfg)
			if _, err := r.Run(compileForTest(t, change)); err != nil {
				t.Fatalf("%s: %v", change, err)
			}
			ap, op := r.objFlags(r.proto.array)&objElemsWatched != 0, r.objFlags(r.proto.object)&objElemsWatched != 0
			if ap != watched || op != watched {
				t.Errorf("after %s the prototypes are watched: %v, %v, want %v", change, ap, op, watched)
			}
			r.Close()
		}
	}
}

// TestAppendedIsKept: an object appended to an array a major collection has found old, or
// put into a hole of it, where its storage has room, lives through a minor one.
func TestAppendedIsKept(t *testing.T) {
	t.Parallel()
	const src = `
var a = [], given = [], holes = new Array(200), o = { 0: 0, length: 1 }
for (var i = 0; i < 100; i++) { a.push(i); given.push(i); holes[i] = i }
a.length = given.length = 90
function put(i) { a[a.length] = { at: i }; given.push({ at: i }); holes[i + 50] = { at: i }; o[o.length++] = { at: i } }
function look() { var s = ''; for (var i = 90; i < 100; i++) s += [a[i].at, given[i].at, holes[i + 10].at].join('') + ' '; return s + a.length + ' ' + given.length + ' ' + o.length }`
	const want = "505050 515151 525252 535353 545454 555555 565656 575757 585858 595959 100 100 11"
	for _, m := range arrayWalkModes {
		if notBuilt(m.cfg) {
			continue
		}
		t.Run(m.name, func(t *testing.T) {
			t.Parallel()
			r := newTestRuntime(t, m.cfg)
			if m.set != nil {
				m.set(r)
			}
			run := func(src string) string {
				v, err := r.Run(compileForTest(t, src))
				if err != nil {
					t.Fatal(err)
				}
				return r.strGo(v.String())
			}
			run(src + "\n''")
			r.heap.CollectMajor()
			run("for (i = 50; i < 60; i++) put(i); ''")
			r.heap.CollectMinor()
			run("for (i = 0, s = []; i < 1e4; i++) s[i & 7] = { no: i }; var s; ''")
			if got := run("look()"); got != want {
				t.Errorf("%s, want %s", got, want)
			}
			r.Close()
		})
	}
}
