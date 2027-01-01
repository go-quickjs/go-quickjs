package vm

import (
	"fmt"
	"runtime"
	"strings"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
	"github.com/go-quickjs/go-quickjs/internal/heap"
)

// regexpReuseTestSrc calls exec where its array and its pieces may be made
// again (regexpreuse.go) -- Octane's Exec, of patterns of 1 to 18
// elements, named groups, the d flag, global ones, subjects past ASCII and
// empty ones; Exec again from a valueOf of its sum while it still reads
// its array; a loop that reads a piece of the last match after the next;
// the array's index, input and a constant element, under let and const --
// and where they may not: arrays and pieces kept or returned. leaks gives
// a getter of Array.prototype and of Object.prototype, defined while an
// array is held, and a Proxy and an object of such a getter made
// Array.prototype's prototype, the arrays as their receiver, and calls the
// same sites after, while they are there and once they are gone. regexpReuseTestWant is Node's answer (v26.10.0).
const regexpReuseTestSrc = `function Exec(re, string) {
  var sum = 0
  re.lastIndex = 0
  var array = re.exec(string)
  if (array) {
    for (var i = 0; i < array.length; i++) {
      var substring = array[i]
      if (substring) sum += substring.length
    }
  }
  return sum
}
// The same, its sum an object whose valueOf makes the same call again,
// while the outer array is still being read.
function ExecDeep(re, string, depth) {
  var sum = depth > 0 ? { valueOf: function () { return ExecDeep(re, string.slice(1), depth - 1).length } } : 0
  re.lastIndex = 0
  var array = re.exec(string)
  var t = ''
  if (array) {
    for (var i = 0; i < array.length; i++) {
      var substring = array[i]
      if (substring) { sum += substring.length; t += substring.length + '.' }
    }
  }
  return sum + '/' + t
}
// Its pieces kept in a local across the loop's next match.
function carry(re, ss) {
  var n = '', sub
  for (var j = 0; j < ss.length; j++) {
    var m = re.exec(ss[j])
    if (sub) n += sub.length
    if (m) sub = m[2]
  }
  return n
}
// Its index, input, a constant element, and comparisons with null.
function fields(re, s) {
  var m = re.exec(s)
  if (m !== null) return m.index + ':' + m.input.length + ':' + (m[1] ? m[1].length : -1) + ':' + m.length
  return 'null'
}
function fieldsLet(re, s) {
  let r = 0
  for (let k = 0; k < 3; k++) {
    const m = re.exec(s)
    if (m != null) r += m[0].length + m.length
  }
  return r
}
// Arrays and pieces that do leave the function.
var kept = []
function keepArray(re, s) { var m = re.exec(s); kept.push(m); return m ? m.length : 0 }
function keepPiece(re, s) { var m = re.exec(s); if (m) kept.push(m[2]); return m ? m.length : 0 }
function retArray(re, s) { var m = re.exec(s); return m }
var pats = [/^ba/, /(((\w+):\/\/)([^\/:]*)(:(\d+))?)?([^#?]*)(\?([^#]*))?(#(.*))?/, /(a)|(b)/, /([a-z]+)(\d+)/, /(\d*)(\D*)/g,
  /(x)(y)?(z)?(w)?(v)?(u)?/, /(?<n>a)(b)/, /(a)(b)/d, /é(.)/, /()/, /(.)(.)(.)(.)(.)(.)(.)(.)(.)(.)(.)(.)(.)(.)(.)(.)(.)/, /qqqq|qqq|qq|q|ZZZZ|ZZZ|ZZ|Z/g, /(=)(.*)/]
var subjects = ['uggc://jjj.snprobbx.pbz/ybtva.cuc', 'bark', 'a1', 'zz99x', '528.9', 'xyz', 'xyzwvu', 'ab', 'éé', 'qqqq, ZZZ', 'k=v', 'abcdefghijklmnopqrstu', '', 'a'.repeat(3) + 'é' + '12']
function all() {
  var o = []
  for (var r = 0; r < 3; r++) {
    var t = 0
    for (var i = 0; i < pats.length; i++) for (var j = 0; j < subjects.length; j++) t = t * 31 + Exec(pats[i], subjects[j]) | 0
    o.push(t)
  }
  for (var i = 0; i < 4; i++) o.push(ExecDeep(pats[1], 'uggc://jjj.snprobbx.pbz/' + 'p'.repeat(i) + '?x#y', i))
  o.push(carry(/([a-z]+)(\d+)/, ['a1', 'x', 'bbbb22', 'y', 'cc3', 'q', 'dddddd4', 'zz']))
  o.push(carry(/(\w)(\w+)(\d)(\d)(\d)/, ['ab123', '--', 'cdefg456', '..', 'h12345', ',']))
  for (var j = 0; j < subjects.length; j++) o.push(fields(pats[1], subjects[j]) + ',' + fields(pats[3], subjects[j]) + ',' + fieldsLet(pats[5], subjects[j]))
  kept = []
  for (var j = 0; j < 6; j++) { keepArray(pats[1], subjects[j % 3]); keepPiece(pats[5], subjects[6 + j % 2]); keepPiece(pats[3], subjects[2 + j % 2]) }
  o.push(kept.map(function (k) { return k === null ? 'null' : typeof k == 'string' ? k : k.join('|') }).join(','))
  o.push(kept[0] === kept[6] ? 'same' : 'distinct')
  var a1 = retArray(pats[1], subjects[0]), a2 = retArray(pats[1], subjects[1])
  o.push(a1 === a2 ? 'same' : a1.join('|') + ';' + a2.join('|'))
  return o.join(' ')
}
// A getter of the array's prototypes, given the array as its receiver --
// defined while the array is held, by the call between the match and the
// read, or before the match -- and a Proxy made Array.prototype's
// prototype: the arrays they were given are left as they were by the
// matches after, while the getter is there and once it is gone.
var leaked = []
function nop() {}
function leakMid(re, s, f) { var m = re.exec(s); f(); return m ? (m[15] ? 1 : 0) + m.length : -1 }
function leakMid2(re, s, f) { var m = re.exec(s); f(); return m ? (m[15] === undefined ? 0 : 1) + m.length : -1 }
function getter(o) {
  return function () { Object.defineProperty(o, '15', { get: function () { leaked.push(this); return undefined }, configurable: true }) }
}
function many(f, k, g) { for (var i = 0; i < 6; i++) f(pats[1], 'uggc://' + k + i + '.pbz/k', g) }
function leaks() {
  var o = []
  for (var f of [leakMid, leakMid2]) {
    many(f, 'a', nop)
    f(pats[1], 'uggc://b.pbz/k', getter(Array.prototype))
    many(f, 'c', nop)
    delete Array.prototype[15]
    many(f, 'd', nop)
    f(pats[1], 'uggc://e.pbz/k', getter(Object.prototype))
    many(f, 'g', nop)
    delete Object.prototype[15]
    many(f, 'h', nop)
    var proto = Object.getPrototypeOf(Array.prototype)
    f(pats[1], 'uggc://i.pbz/k', function () {
      Object.setPrototypeOf(Array.prototype, new Proxy(proto, { get: function (t, k, rcv) { if (k === '15') leaked.push(rcv); return Reflect.get(t, k, rcv) } }))
    })
    many(f, 'j', nop)
    Object.setPrototypeOf(Array.prototype, proto)
    many(f, 'k', nop)
    f(pats[1], 'uggc://l.pbz/k', function () {
      Object.setPrototypeOf(Array.prototype, Object.create(proto, { 15: { get: function () { leaked.push(this); return undefined } } }))
    })
    many(f, 'm', nop)
    Object.setPrototypeOf(Array.prototype, proto)
    many(f, 'n', nop)
  }
  o.push(leaked.length)
  o.push(leaked.map(function (a) { return a[1] + '@' + a.index }).join(' '))
  return o.join(' ')
}
all() + ' # ' + all() + ' # ' + leaks()
`

const regexpReuseTestWant = `-384824464 -384824464 -384824464 85/28.23.7.4.16.1.2.1.2.1. 113/29.23.7.4.16.2.2.1.2.1. 116/30.23.7.4.16.3.2.1.2.1. 118/31.23.7.4.16.4.2.1.2.1. 1122111 11442 0:33:23:12,null,24 0:4:-1:12,null,0 0:2:-1:12,0:2:1:3,0 0:5:-1:12,0:5:2:3,24 0:5:-1:12,null,0 0:3:-1:12,null,30 0:6:-1:12,null,39 0:2:-1:12,null,0 0:2:-1:12,null,0 0:9:-1:12,null,0 0:3:-1:12,null,0 0:21:-1:12,null,0 0:0:-1:12,null,0 0:6:-1:12,null,0 uggc://jjj.snprobbx.pbz/ybtva.cuc|uggc://jjj.snprobbx.pbz|uggc://|uggc|jjj.snprobbx.pbz|||/ybtva.cuc||||,y,1,bark|||||||bark||||,99,a1|||||||a1||||,y,1,uggc://jjj.snprobbx.pbz/ybtva.cuc|uggc://jjj.snprobbx.pbz|uggc://|uggc|jjj.snprobbx.pbz|||/ybtva.cuc||||,99,bark|||||||bark||||,y,1,a1|||||||a1||||,99 distinct uggc://jjj.snprobbx.pbz/ybtva.cuc|uggc://jjj.snprobbx.pbz|uggc://|uggc|jjj.snprobbx.pbz|||/ybtva.cuc||||;bark|||||||bark|||| # -384824464 -384824464 -384824464 85/28.23.7.4.16.1.2.1.2.1. 113/29.23.7.4.16.2.2.1.2.1. 116/30.23.7.4.16.3.2.1.2.1. 118/31.23.7.4.16.4.2.1.2.1. 1122111 11442 0:33:23:12,null,24 0:4:-1:12,null,0 0:2:-1:12,0:2:1:3,0 0:5:-1:12,0:5:2:3,24 0:5:-1:12,null,0 0:3:-1:12,null,30 0:6:-1:12,null,39 0:2:-1:12,null,0 0:2:-1:12,null,0 0:9:-1:12,null,0 0:3:-1:12,null,0 0:21:-1:12,null,0 0:0:-1:12,null,0 0:6:-1:12,null,0 uggc://jjj.snprobbx.pbz/ybtva.cuc|uggc://jjj.snprobbx.pbz|uggc://|uggc|jjj.snprobbx.pbz|||/ybtva.cuc||||,y,1,bark|||||||bark||||,99,a1|||||||a1||||,y,1,uggc://jjj.snprobbx.pbz/ybtva.cuc|uggc://jjj.snprobbx.pbz|uggc://|uggc|jjj.snprobbx.pbz|||/ybtva.cuc||||,99,bark|||||||bark||||,y,1,a1|||||||a1||||,99 distinct uggc://jjj.snprobbx.pbz/ybtva.cuc|uggc://jjj.snprobbx.pbz|uggc://|uggc|jjj.snprobbx.pbz|||/ybtva.cuc||||;bark|||||||bark|||| # 56 uggc://b.pbz@0 uggc://c0.pbz@0 uggc://c1.pbz@0 uggc://c2.pbz@0 uggc://c3.pbz@0 uggc://c4.pbz@0 uggc://c5.pbz@0 uggc://e.pbz@0 uggc://g0.pbz@0 uggc://g1.pbz@0 uggc://g2.pbz@0 uggc://g3.pbz@0 uggc://g4.pbz@0 uggc://g5.pbz@0 uggc://i.pbz@0 uggc://j0.pbz@0 uggc://j1.pbz@0 uggc://j2.pbz@0 uggc://j3.pbz@0 uggc://j4.pbz@0 uggc://j5.pbz@0 uggc://l.pbz@0 uggc://m0.pbz@0 uggc://m1.pbz@0 uggc://m2.pbz@0 uggc://m3.pbz@0 uggc://m4.pbz@0 uggc://m5.pbz@0 uggc://b.pbz@0 uggc://c0.pbz@0 uggc://c1.pbz@0 uggc://c2.pbz@0 uggc://c3.pbz@0 uggc://c4.pbz@0 uggc://c5.pbz@0 uggc://e.pbz@0 uggc://g0.pbz@0 uggc://g1.pbz@0 uggc://g2.pbz@0 uggc://g3.pbz@0 uggc://g4.pbz@0 uggc://g5.pbz@0 uggc://i.pbz@0 uggc://j0.pbz@0 uggc://j1.pbz@0 uggc://j2.pbz@0 uggc://j3.pbz@0 uggc://j4.pbz@0 uggc://j5.pbz@0 uggc://l.pbz@0 uggc://m0.pbz@0 uggc://m1.pbz@0 uggc://m2.pbz@0 uggc://m3.pbz@0 uggc://m4.pbz@0 uggc://m5.pbz@0`

// An array exec makes where only a local of its function can reach it is
// made again in the memory of its site's last (regexpreuse.go): each
// answer is Node's, with the collector idle and running -- the arrays a
// valueOf's call of the same site made while the outer one was read, the
// pieces a loop read after the next match, and the arrays and pieces kept,
// returned or handed to a getter left as they were.
func TestRegExpReuse(t *testing.T) {
	for _, idle := range []bool{true, false} {
		release := func() {}
		if idle {
			runtime.GC()
			release = holdCollectorNow(t)
		}
		r := newTestRuntime(t, Config{})
		v, err := r.Run(compileForTest(t, regexpReuseTestSrc))
		r.Close()
		release()
		if err != nil {
			t.Fatal(err)
		}
		if got := r.strGo(v.String()); got != regexpReuseTestWant {
			t.Errorf("collector idle %v:\ngot  %s\nwant %s", idle, got, regexpReuseTestWant)
		}
	}
}

// regexpReuseSiteOf is the site the register compiler marks for the
// call of exec in function name of fn, a script, or nil: its bindings, by
// their indices in the function's locals.
func regexpReuseSiteOf(t *testing.T, fn *bytecode.Function, name string) *execReuseSite {
	t.Helper()
	for _, c := range fn.Pool() {
		if c.Kind != bytecode.ConstFunction || c.Fn == nil || c.Fn.Name != name {
			continue
		}
		rc := c.Fn.RegCode()
		if rc == nil {
			t.Fatalf("%s has no register code", name)
		}
		for pc, w := range rc.Code {
			if w.Op().MethodCall() && pc < len(rc.Marks) && rc.Marks[pc]&bytecode.RMarkReuse != 0 {
				l, s, strs := bytecode.ReuseAux(rc.Aux[pc])
				return &execReuseSite{l: l, s: s, strs: strs}
			}
		}
		return nil
	}
	t.Fatalf("no function %s", name)
	return nil
}

// Where a call's arrays may be made again, and its pieces' Strings too, is
// what its function's code says it reads of them; and register code makes
// Exec's again, as many as the patterns' numbers of elements, the same
// arrays on another run.
func TestRegExpReuseSites(t *testing.T) {
	t.Parallel()
	fn := compileForTest(t, regexpReuseTestSrc)
	cases := []struct {
		name       string
		reused     bool
		strs, kept bool
	}{
		{"Exec", true, true, true},
		{"ExecDeep", true, true, true},
		{"carry", true, true, true},
		{"fields", true, true, false},
		{"fieldsLet", true, true, false},
		{"leakMid", true, true, false},
		{"leakMid2", true, false, false},
		{"keepPiece", true, false, false},
		{"keepArray", false, false, false},
		{"retArray", false, false, false},
	}
	for _, c := range cases {
		site := regexpReuseSiteOf(t, fn, c.name)
		if (site != nil) != c.reused {
			t.Errorf("%s: site %+v, want one %v", c.name, site, c.reused)
			continue
		}
		if site == nil {
			continue
		}
		if site.strs != c.strs || (site.s >= 0) != c.kept {
			t.Errorf("%s: site %+v, want strs %v and a local of the pieces %v", c.name, site, c.strs, c.kept)
		}
	}
	r := newTestRuntime(t, Config{})
	noGoCycles(t, r) // a major collection lets go of the arrays, which are held weakly
	defer r.Close()
	src := strings.TrimSpace(regexpReuseTestSrc)
	if _, err := r.Run(compileForTest(t, src[:strings.LastIndex(src, "\n")]+"\nall()")); err != nil {
		t.Fatal(err)
	}
	tb := execReuseLeaf[struct{}](r).reuseTable
	if tb == nil {
		t.Fatal("no array made again")
	}
	type key struct {
		site *execReuseSite
		n    int
	}
	arrays := map[key]Object{}
	for _, e := range tb.e {
		if e.arr != 0 {
			arrays[key{e.site, e.n}] = e.arr
		}
	}
	if len(arrays) < 5 {
		countFatalf(t, "%d arrays kept to make again, want 5 or more", len(arrays))
	}
	// Exec's arrays, taken from a run of Exec's calls alone: what all()'s
	// other sites made after Exec's is not Exec's to keep, the table
	// holding each site's arrays where its slot puts them (execReuseAt).
	exec := "for (var i = 0; i < 10; i++) Exec(pats[1], subjects[i % 3]) + Exec(pats[3], subjects[2]) + Exec(pats[5], subjects[6])"
	if _, err := r.Run(compileForTest(t, exec)); err != nil {
		t.Fatal(err)
	}
	clear(arrays)
	for _, e := range tb.e {
		if e.arr != 0 {
			arrays[key{e.site, e.n}] = e.arr
		}
	}
	if _, err := r.Run(compileForTest(t, exec)); err != nil {
		t.Fatal(err)
	}
	same := 0
	for _, e := range tb.e {
		if a, ok := arrays[key{e.site, e.n}]; ok && e.arr != 0 && (e.n == 12 || e.n == 3 || e.n == 7) {
			if a != e.arr {
				countErrorf(t, "an array of %d elements made anew", e.n)
			}
			same++
		}
	}
	if same < 3 {
		countErrorf(t, "%d of Exec's arrays made again, want 3", same)
	}
}

// reuseCollideSrc's a and b each call exec where its array may be made
// again (regexpreuse.go), a's of na elements and b's of nb.
const reuseCollideSrc = `function a(re, s) { var m = re.exec(s), t = 0; if (m) for (var i = 0; i < m.length; i++) t += m[i].length; return t }
function b(re, s) { var m = re.exec(s), t = 0; if (m) for (var i = 0; i < m.length; i++) t += m[i].length; return t }
function pat(n) { return new RegExp("x" + "(x)".repeat(n - 1)) }
`

// regexpReuseSlotOf is the slot of the reuse site of function name of fn
// (regReuseSlot).
func regexpReuseSlotOf(t *testing.T, fn *bytecode.Function, name string) uint8 {
	t.Helper()
	for _, c := range fn.Pool() {
		if c.Kind != bytecode.ConstFunction || c.Fn == nil || c.Fn.Name != name {
			continue
		}
		rc := c.Fn.RegCode()
		for pc, w := range rc.Code {
			if w.Op().MethodCall() && pc < len(rc.Marks) && rc.Marks[pc]&bytecode.RMarkReuse != 0 {
				return regReuseSlot(rc, pc)
			}
		}
	}
	t.Fatalf("no reuse site in %s", name)
	return 0
}

// TestRegExpReuseCollide has two sites whose arrays the table keeps in one
// entry -- a's of na elements and b's of nb, their slots' (execReuseAt) --
// call exec in turn, twice each: b's array takes the entry, and a's next
// is made anew;
// the same in every run, the collector run between the calls or not, the
// entry given by the program alone. Taken from the sites' addresses, which
// sites met in an entry had depended on where the allocator put them.
func TestRegExpReuseCollide(t *testing.T) {
	// Serial: forces collections (runtime.GC), each a cycle over the
	// whole process's heap, which beside the parallel tests scans
	// theirs too and stalls them.
	fn := compileForTest(t, reuseCollideSrc)
	sa, sb := regexpReuseSlotOf(t, fn, "a"), regexpReuseSlotOf(t, fn, "b")
	na, nb := 0, 0
	// Arrays of no more elements than are made again (matchBlockMax).
	for n := 1; n <= matchBlockMax && nb == 0; n++ {
		if m := int((uint(sa) ^ uint(n) ^ uint(sb)) % 32); m >= 1 && m <= matchBlockMax {
			na, nb = n, m
		}
	}
	if nb == 0 {
		t.Fatalf("no sizes put a's and b's arrays in one entry (slots %d, %d)", sa, sb)
	}
	call := func(f string, n int) string {
		return fmt.Sprintf("%s(pat(%d), %q)", f, n, strings.Repeat("x", n))
	}
	for run := 0; run < 6; run++ {
		r := newTestRuntime(t, Config{})
		if _, err := r.Run(compileForTest(t, reuseCollideSrc)); err != nil {
			t.Fatal(err)
		}
		arrayOf := func(n int, slot uint8) Object {
			tb := execReuseLeaf[struct{}](r).reuseTable
			if tb == nil {
				return 0
			}
			for _, e := range tb.e {
				if e.site != nil && e.site.slot == slot && e.n == n {
					return e.arr
				}
			}
			return 0
		}
		for _, src := range []string{call("a", na), call("a", na)} {
			if _, err := r.Run(compileForTest(t, src)); err != nil {
				t.Fatal(err)
			}
		}
		kept := arrayOf(na, sa)
		if kept == 0 {
			t.Fatalf("run %d: a's array of %d elements not kept to make again", run, na)
		}
		// Held, so that the array made anew cannot lie where this one did: a
		// collection between two runs reads no variable of the test's.
		r.heap.PinValue(Obj(kept).HeapValue())
		if run%2 == 1 {
			runtime.GC()
		}
		for range 2 {
			if _, err := r.Run(compileForTest(t, call("b", nb))); err != nil {
				t.Fatal(err)
			}
		}
		if run%2 == 1 {
			runtime.GC()
		}
		if arrayOf(na, sa) != 0 || arrayOf(nb, sb) == 0 {
			t.Errorf("run %d: b's array of %d elements did not take a's entry (slots %d, %d)", run, nb, sa, sb)
		}
		if _, err := r.Run(compileForTest(t, call("a", na))); err != nil {
			t.Fatal(err)
		}
		if a := arrayOf(na, sa); a == 0 || a == kept {
			t.Errorf("run %d: a's array not made anew after b's took its entry (%#x, before it %#x)", run, a, kept)
		}
		r.Close()
	}
}

// A match's array that is made again is an old one as soon as a collection has
// come, and is given new pieces: it tells of them, each time.
func TestRegExpReuseTells(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{test: &testConfig{heapChecks: &heap.Checks{Remembered: 1, Poison: true}}})
	collectToldForTest(t, r)
	got := stressRun(t, r, `
		function many(re, s) {
			let r = 0
			for (let k = 0; k < 40; k++) {
				const m = re.exec(s.slice(k))
				collect()
				if (m != null) r += m[0].length + m.length + m.index
				collect()
			}
			return r
		}
		var a = "xy12-ab-é34 zz9-".repeat(9);
		[many(/(\w)(\d+)|(q)/, a), many(/(?:\w)(\W+)(?<name>.)/, a), many(/^.*$/, a)].join()`)
	if want := "337,311,5020"; got != want {
		t.Errorf("got %s, want %s", got, want)
	}
	if tb := execReuseLeaf[struct{}](r).reuseTable; tb == nil {
		t.Error("no array made again")
	}
}
