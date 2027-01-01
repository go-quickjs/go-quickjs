//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"strings"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
)

// oddKeyForms are the functions the tests of a site's odd keys run, by
// what is at the site: go(n, per) makes n accesses there, one in per of
// them by an odd key, rest standing for the additions after it -- in the
// loop itself, whose turns are one run of the function, and in a function
// the loop calls, each access a run of it.
var oddKeyForms = map[string]string{
	"loop": `
		function site(n, per) {
			"use strict"; var s = 0, j = 0;
			for (var i = 0; i < n; i++) { var k = i & 7; if (++j === per) { j = 0; k = odd[i % odd.length] } ACCESS; REST }
			return s | 0;
		}
		function go(n, per) { return site(n, per) }`,
	"call": `
		function site(k, i) { "use strict"; var s = i; ACCESS; REST return s | 0 }
		function go(n, per) {
			var t = 0, j = 0;
			for (var i = 0; i < n; i++) { var k = i & 7; if (++j === per) { j = 0; k = odd[i % odd.length] } t = (t + site(k, i)) | 0 }
			return t;
		}`,
}

// oddKeySites are the sites' accesses, each with what makes the Array a and
// its odd keys.
var oddKeySites = map[string]struct {
	op             bytecode.ROp
	access, before string
	// few says that the site's cache may hold its odd keys, whose stores
	// native code then makes itself: it need not learn them, nor leave.
	few bool
}{
	// Reads of a sparse Array's elements, of any kind and of numbers.
	"read": {op: bytecode.RGetIndex, access: `var v = a[k]; if (v === undefined) s = s + 1 | 0`, before: `
		var a = [{}, {}, {}, {}, {}, {}, {}, {}], odd = [];
		for (var i = 0; i < 8; i++) { odd.push(1e8 + 4096 * i); a[odd[i]] = {} }`},
	"number": {op: bytecode.RGetIndex, access: `s = s + a[k] | 0`, before: `
		var a = [1, 2, 3, 4, 5, 6, 7, 8], odd = [];
		for (var i = 0; i < 8; i++) { odd.push(1e8 + 4096 * i); a[odd[i]] = i }`},
	// Writes of an Array's properties by more names than a site's cache
	// holds, half of which it has, and symbols; and by a few.
	"write": {op: bytecode.RSetIndex, access: `a[k] = i`, before: `
		var a = [1, 2, 3, 4, 5, 6, 7, 8], odd = [];
		for (var i = 0; i < 64; i++) { odd.push(i % 8 == 7 ? Symbol('n' + i) : 'n' + i); if (i & 1) a[odd[i]] = i }`},
	"few": {op: bytecode.RSetIndex, access: `a[k] = i`, before: `
		var a = [1, 2, 3, 4, 5, 6, 7, 8], odd = ['x', 'y']; a.y = 1`, few: true},
}

// oddKeyRuntimes are a runtime with the JIT and one without that ran the
// form's functions with the site's access and rest additions after it.
func oddKeyRuntimes(t *testing.T, form, site string, rest int) jitBoth {
	t.Helper()
	x := oddKeySites[site]
	both := jitBothForTest(t, x.before+strings.NewReplacer("ACCESS", x.access, "REST", strings.Repeat("s = (s * 3 + i) | 0; ", rest)).Replace(oddKeyForms[form]))
	jitDefaultsForTest(both.jit)
	both.jit.SetJITBackground(false)
	return both
}

// oddKeyLearned reports whether the site in the function name of r's, its
// last instruction of op, is learned as one Go makes from native code.
func oddKeyLearned(r *Runtime, name string, op bytecode.ROp) bool {
	cl := jitGlobalClosureForTest(r, name)
	l := r.jit.regLearnedOf(r.jitRegKeyOf(cl))
	at := -1
	for pc, w := range cl.reg.rc.Code {
		if w.Op() == op {
			at = pc
		}
	}
	return jitListHas(l.keyedReads, int32(at)) || jitListHas(l.keyedWrites, int32(at))
}

// oddKeyRounds runs src in both, at most most times, until site has code and,
// where settled is set, a run of src leaves native code nowhere at op.
func oddKeyRounds(t *testing.T, both jitBoth, op bytecode.ROp, src string, most int, settled bool) {
	t.Helper()
	r := both.jit
	for range most {
		was := r.RegNativeStats().HostOps[op.String()]
		v, ok := jitViewForTest(r, jitGlobalClosureForTest(r, "site"))
		both.agree(t, src)
		if ok && v.code != nil && (!settled || r.RegNativeStats().HostOps[op.String()] == was) {
			return
		}
	}
}

// eachOddKeySite runs f, in parallel, for each access in each form with each
// number of additions after it.
func eachOddKeySite(t *testing.T, f func(t *testing.T, form, site string, rest int)) {
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	for form := range oddKeyForms {
		for site := range oddKeySites {
			for _, rest := range []int{0, 20, 100} {
				t.Run(fmt.Sprintf("%s/%s/%d", form, site, rest), func(t *testing.T) {
					t.Parallel()
					f(t, form, site, rest)
				})
			}
		}
	}
}

// A site that meets one odd key in a thousand is left as it was compiled:
// each odd key leaves native code, whose own way the others go, and nothing
// is learned however long it goes on (jitRegOddKeySeen).
func TestJITOddKeySeldom(t *testing.T) {
	t.Parallel()
	eachOddKeySite(t, func(t *testing.T, form, site string, rest int) {
		both := oddKeyRuntimes(t, form, site, rest)
		r, op := both.jit, oddKeySites[site].op
		oddKeyRounds(t, both, op, `go(2000, 0)`, 30, false)
		// Twice the exits an access is learned at, if often enough, and
		// then as many to count.
		both.agree(t, `go(20000, 1000)`, `go(20000, 1000)`)
		was := r.RegNativeStats()
		both.agree(t, `go(40000, 1000)`)
		if oddKeyLearned(r, "site", op) {
			t.Errorf("a site that met one odd key in a thousand is Go's")
		}
		now := r.RegNativeStats()
		if n := now.HostOps[op.String()] - was.HostOps[op.String()]; n > 42 || n < 38 && !oddKeySites[site].few {
			t.Errorf("%d exits for 40 odd keys: want one each", n)
		}
	})
}

// A site that meets odd keys often is learned as one Go makes from native
// code, after which nothing leaves there, in the code compiled for it and
// in the next: its code let go of, by any way (lengthLeft), what was learned
// is kept, and no exit teaches it again.
func TestJITOddKeyOften(t *testing.T) {
	t.Parallel()
	eachOddKeySite(t, func(t *testing.T, form, site string, rest int) {
		for _, per := range []int{1, 2, 20} {
			both := oddKeyRuntimes(t, form, site, rest)
			r, op := both.jit, oddKeySites[site].op
			oddKeyRounds(t, both, op, `go(2000, 0)`, 30, false)
			src := fmt.Sprintf(`go(5000, %d)`, per)
			oddKeyRounds(t, both, op, src, 20, true)
			if !oddKeyLearned(r, "site", op) && !oddKeySites[site].few {
				t.Errorf("1 in %d: not learned", per)
			}
			for _, again := range []bool{false, true} {
				if again {
					lengthLeft["let go"](t, r)
					oddKeyRounds(t, both, op, src, 30, true)
				}
				was := r.RegNativeStats()
				both.agree(t, src)
				now := r.RegNativeStats()
				if n := now.HostOps[op.String()] - was.HostOps[op.String()]; n != 0 {
					t.Errorf("1 in %d, compiled again %v: %d exits at the site", per, again, n)
				}
				if v, ok := jitViewForTest(r, jitGlobalClosureForTest(r, "site")); !ok || v.code == nil {
					t.Errorf("1 in %d, compiled again %v: no code", per, again)
				}
				if now.ElementsUnlearned != 0 {
					t.Errorf("1 in %d, compiled again %v: %d exits taught nothing", per, again, now.ElementsUnlearned)
				}
			}
		}
	})
}

// A code's sites that leave are kept sorted, one each, in whatever order
// they first left, so that an exit finds its own by halves: a hundred reads
// of a function, the last the first to leave.
func TestJITOddKeySites(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	const sites, exits = 100, jitOddExits - 1
	var reads strings.Builder
	for i := range sites {
		fmt.Fprintf(&reads, "if (n === %d) return a[k]; ", i)
	}
	both := jitBothForTest(t, `
		var a = [1, 2, 3, 4, 5, 6, 7, 8]; a[1e8] = 9;
		function site(n, k) { "use strict"; `+reads.String()+`return 0 }
		function go(from, to, by, k) { var s = 0; for (var n = from; n !== to; n += by) s += site(n, k); return s }`)
	r := both.jit
	jitDefaultsForTest(r)
	r.SetJITBackground(false)
	for range 60 {
		both.agree(t, fmt.Sprintf(`go(0, %d, 1, 3)`, sites))
	}
	for range exits {
		both.agree(t, fmt.Sprintf(`go(%d, -1, -1, 1e8)`, sites-1))
	}
	v, ok := jitViewNamedForTest(r, "site")
	if !ok {
		t.Fatal("no code")
	}
	odd := v.reg.odd
	if len(odd) != sites {
		t.Fatalf("%d sites kept of %d that left", len(odd), sites)
	}
	for i, s := range odd {
		if s.exits != exits {
			t.Errorf("site %d: %d exits counted of %d", i, s.exits, exits)
		}
		if i > 0 && s.pc <= odd[i-1].pc {
			t.Errorf("site %d: pc %d after %d", i, s.pc, odd[i-1].pc)
		}
	}
}

// What leaves at the same place in a function's second code as in its
// first, with nothing to learn of it, is counted (RegNativeStats'
// ElementsUnlearned): elements a getter up the prototype chain answers,
// which Go reads after an exit.
func TestJITOddKeyUnlearnedCounted(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	both := jitBothForTest(t, `
		var a = [1, , 3], b = [4, 5, 6], calls = 0;
		Object.defineProperty(Array.prototype, 1, { get() { calls++; return 7 }, configurable: true });
		function site(x, i) { "use strict"; return x[i] }
		function go(n) { var s = 0; for (var i = 0; i < n; i++) s += site(i & 1 ? a : b, i % 3); return s + ":" + calls }`)
	r := both.jit
	jitDefaultsForTest(r)
	r.SetJITBackground(false)
	for range 20 {
		both.agree(t, `go(600)`)
	}
	if n := r.RegNativeStats().ElementsUnlearned; n != 0 {
		t.Errorf("%d counted in the function's first code", n)
	}
	lengthLeft["let go"](t, r)
	for range 40 {
		both.agree(t, `go(600)`)
	}
	if n := r.RegNativeStats().ElementsUnlearned; n == 0 {
		t.Errorf("none counted in the function's second code")
	}
}

// oddKeyModes are the ways the tests of odd keys' answers run them: by the
// native handlers, by the Go table, in baseline code alone and in
// optimized code.
var oddKeyModes = map[string]func() Config{
	"handlers": func() Config { return Config{}.withNative(true) },
	"table":    func() Config { return Config{}.withNative(false) },
	"baseline": func() Config {
		cfg := Config{JIT: true}.withNative(true)
		cfg.test.jit.baselineFirst, cfg.test.jit.baselineOnly = true, true
		return cfg
	},
	"optimized": func() Config { return Config{JIT: true}.withNative(true) },
}

// oddKeyAnswers runs setup, then learn, and then each of rounds, a script
// and its answer, in each of oddKeyModes; in optimized code the site of
// site, whose last instruction of op it is, is Go's by then, and has code.
func oddKeyAnswers(t *testing.T, setup, learn, site string, op bytecode.ROp, rounds [][2]string) {
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	for name, cfg := range oddKeyModes {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newTestRuntime(t, cfg())
			t.Cleanup(func() { r.Close(); r.ReleaseClosed() })
			r.jitStress = jitStressConfig{}
			r.SetJITBackground(false)
			if name == "optimized" {
				jitDefaultsForTest(r)
			}
			run := func(src string) string {
				t.Helper()
				v, err := r.Run(compileForTest(t, src))
				if err != nil {
					t.Fatalf("%s: %v", src, err)
				}
				s, err := r.ToString(v)
				if err != nil {
					t.Fatal(err)
				}
				return r.strGo(s)
			}
			run(setup)
			for range 20 {
				run(learn)
			}
			if name == "optimized" {
				if !oddKeyLearned(r, site, op) {
					t.Errorf("%s's site is not learned", site)
				}
				if jitCodeNamedForTest(t, r, site).code == nil {
					t.Errorf("%s has no code", site)
				}
			}
			for _, x := range rounds {
				if got := run(x[0]); got != x[1] {
					t.Errorf("%s: %s, want %s", x[0], got, x[1])
				}
			}
		})
	}
}

// oddReadSetup reads elements at one site of a dense Array and of a sparse
// one. all is the answer, once, of what every one of 40 reads gives.
const oddReadSetup = `
	var dense = ['d0', 'd1', 'd2', 'd3'], sparse = ['s0', , 's2'], holes = ['h0', , 'h2', , ];
	sparse[100000] = 'far'; sparse[4000000] = 'farther';
	function get(a, i) { "use strict"; return a[i] }
	function learn() { var n = 0; for (var i = 0; i < 4000; i++) { if (get(i & 1 ? sparse : dense, i & 1 ? 100000 : i & 3) !== undefined) n++ } return n }
	function all(a, i) { var v = String(get(a, i)); for (var j = 0; j < 40; j++) { var w = String(get(a, i)); if (w !== v) return v + ' then ' + w } return v }
	function each(a) { return [0, 1, 2, 3, 7, 100000, 4000000, 4294967294, 4294967295, -1, 1.5, '1', '100000', 'length'].map(i => all(a, i)).join() }
	class Sub extends Array {}
	var sub = new Sub(); sub.push('u0', 'u1'); sub[200000] = 'subfar';`

// The elements of a sparse Array, a dense one's and one's with holes, read
// at a site learned as one Go reads for: a hole answers what the prototypes
// have there now, and a getter there is called with the Array, at every
// read, whenever the prototypes were given either (Node's answers).
func TestJITOddReadAnswers(t *testing.T) {
	t.Parallel()
	none := `s0,undefined,s2,undefined,undefined,far,farther,undefined,undefined,undefined,undefined,undefined,far,4000001`
	oddKeyAnswers(t, oddReadSetup, `learn()`, "get", bytecode.RGetIndex, [][2]string{
		{`learn()`, `4000`},
		{`each(sparse)`, none},
		{`each(dense)`, `d0,d1,d2,d3,undefined,undefined,undefined,undefined,undefined,undefined,undefined,d1,undefined,4`},
		{`each(holes)`, `h0,undefined,h2,undefined,undefined,undefined,undefined,undefined,undefined,undefined,undefined,undefined,undefined,4`},
		{`each(sub)`, `u0,u1,undefined,undefined,undefined,undefined,undefined,undefined,undefined,undefined,undefined,u1,undefined,200001`},
		{`all(sub, 200000)`, `subfar`},
		{`Array.prototype[1] = 'p1'; Object.prototype[7] = 'o7'; each(sparse)`,
			`s0,p1,s2,undefined,o7,far,farther,undefined,undefined,undefined,undefined,p1,far,4000001`},
		{`each(holes)`, `h0,p1,h2,undefined,o7,undefined,undefined,undefined,undefined,undefined,undefined,p1,undefined,4`},
		{`each(sub)`, `u0,u1,undefined,undefined,o7,undefined,undefined,undefined,undefined,undefined,undefined,u1,undefined,200001`},
		{`delete Array.prototype[1]; delete Object.prototype[7]; each(sparse)`, none},
		{`var calls = 0, self = true;
		  Object.defineProperty(Array.prototype, 3, { get() { calls++; self = self && this === want; return 'g' + this.length }, configurable: true });
		  var want = sparse; [all(sparse, 3), calls, self].join()`, `g4000001,41,true`},
		{`want = holes; [all(holes, 3), calls, self].join()`, `g4,82,true`},
		{`want = sub; [all(sub, 3), calls, self].join()`, `g200001,123,true`},
		{`all(dense, 3) + calls`, `d3123`},
		{`delete Array.prototype[3]; each(sparse)`, none},
		{`Object.defineProperty(sparse, 5, { get() { return 'own' + this.length }, configurable: true }); all(sparse, 5)`, `own4000001`},
		{`delete sparse[5]; delete sparse[100000]; [all(sparse, 5), all(sparse, 100000)].join()`, `undefined,undefined`},
		{`Object.freeze(sparse); each(sparse)`, `s0,undefined,s2,undefined,undefined,undefined,farther,undefined,undefined,undefined,undefined,undefined,undefined,4000001`},
		{`learn()`, `2000`},
	})
}

// oddWriteSetup writes at one site of Arrays, by indices and by names. all
// writes 41 times and answers the property and what the Array's own keys
// are then, or what a write threw.
const oddWriteSetup = `
	var a = [0, 1, 2, 3], sym = Symbol('s'), names = ['x', 'y', sym, 'constructor'], Arr = Array;
	function put(a, k, v) { "use strict"; a[k] = v }
	function learn() { var b = [0, 1, 2, 3]; for (var i = 0; i < 4000; i++) put(b, i & 1 ? names[i >> 1 & 3] : i >> 1 & 3, i); return show(b) }
	function show(a) { return Reflect.ownKeys(a).map(k => String(k) + '=' + String(a[k])).join() + ';' + a.length }
	function all(a, k, v) { try { for (var j = 0; j < 41; j++) put(a, k, v) } catch (e) { return j + ' ' + e.constructor.name + ';' + show(a) } return String(a[k]) + ';' + show(a) }
	class Sub extends Array { set named(v) { calls++; self = self && this === want; this.kept = v } get fixed() { return 'f' } }
	var calls = 0, self = true, want;`

// The properties an Array is given by names, at a site learned as one Go
// stores for: its length, an index a string spells and one past what an
// index's atom carries go where they do from a store in the interpreter, a
// setter of the prototypes is called with the Array, and what is not to be
// written throws, whenever the prototypes were given it (Node's answers).
func TestJITOddWriteAnswers(t *testing.T) {
	t.Parallel()
	oddKeyAnswers(t, oddWriteSetup, `learn()`, "put", bytecode.RSetIndex, [][2]string{
		{`learn()`, `0=3992,1=3994,2=3996,3=3998,length=4,x=3993,y=3995,constructor=3999,Symbol(s)=3997;4`},
		{`all([1, 2, 3], 'length', 1)`, `1;0=1,length=1;1`},
		{`all([1], 'length', 5)`, `5;0=1,length=5;5`},
		{`all([1], 'length', -1)`, `0 RangeError;0=1,length=1;1`},
		{`all([1, 2], '1', 'i')`, `i;0=1,1=i,length=2;2`},
		{`all([1, 2], '3', 'i')`, `i;0=1,1=2,3=i,length=4;4`},
		{`all([1], '01', 'i')`, `i;0=1,length=1,01=i;1`},
		{`all([1], '-1', 'i')`, `i;0=1,length=1,-1=i;1`},
		{`all([1], '1.5', 'i')`, `i;0=1,length=1,1.5=i;1`},
		{`all([1], '4294967294', 'i')`, `i;0=1,4294967294=i,length=4294967295;4294967295`},
		{`all([1], '4294967295', 'i')`, `i;0=1,length=1,4294967295=i;1`},
		{`all([1], '2147483648', 'i')`, `i;0=1,2147483648=i,length=2147483649;2147483649`},
		{`all([1], sym, 'i')`, `i;0=1,length=1,Symbol(s)=i;1`},
		{`all([1], 'push', 'i')`, `i;0=1,length=1,push=i;1`},
		{`all([1], 'n', 7)`, `7;0=1,length=1,n=7;1`},
		{`all(Object.freeze([1]), 'x', 'i')`, `0 TypeError;0=1,length=1;1`},
		{`all(Object.freeze(Object.assign([1], { x: 2 })), 'x', 'i')`, `0 TypeError;0=1,length=1,x=2;1`},
		{`all(Object.preventExtensions([1]), 'x', 'i')`, `0 TypeError;0=1,length=1;1`},
		{`all(Object.preventExtensions(Object.assign([1], { x: 2 })), 'x', 'i')`, `i;0=1,length=1,x=i;1`},
		{`all(Object.defineProperty([1], 'x', { value: 2, writable: false, configurable: true }), 'x', 'i')`, `0 TypeError;0=1,length=1,x=2;1`},
		{`all(Object.defineProperty([1], 'x', { get() { return 9 }, set(v) { calls++ }, enumerable: true }), 'x', 'i') + calls`, `9;0=1,length=1,x=9;141`},
		{`calls = 0; want = new Sub(); [all(want, 'named', 'v'), calls, self].join()`, `undefined;length=0,kept=v;0,41,true`},
		{`all(new Sub(), 'fixed', 'v')`, `0 TypeError;length=0;0`},
		{`all(new Sub(), 'plain', 'v')`, `v;length=0,plain=v;0`},
		{`Object.defineProperty(Object.prototype, 'late', { set(v) { calls++; self = self && this === want }, get() { return 'l' }, configurable: true });
		  calls = 0; want = [1]; [all(want, 'late', 'v'), calls, self].join()`, `l;0=1,length=1;1,41,true`},
		{`Object.defineProperty(Array.prototype, 'late', { value: 'ro', writable: false, configurable: true }); all([1], 'late', 'v')`, `0 TypeError;0=1,length=1;1`},
		{`Object.defineProperty(Array.prototype, sym, { value: 'ro', writable: false, configurable: true }); all([1], sym, 'v')`, `0 TypeError;0=1,length=1;1`},
		{`delete Array.prototype.late; delete Array.prototype[sym]; delete Object.prototype.late; all([1], 'late', 'v') + all([1], sym, 'v')`,
			`v;0=1,length=1,late=v;1v;0=1,length=1,Symbol(s)=v;1`},
		{`all(Object.setPrototypeOf([1], null), '__proto__', 'v')`, `v;0=1,length=1,__proto__=v;1`},
		{`var p = [1]; put(p, '__proto__', Sub.prototype); [p instanceof Sub, show(p)].join()`, `true,0=1,length=1;1`},
		{`all(Object.setPrototypeOf([1], new Proxy({}, { set(t, k, v, r) { calls++; return Reflect.defineProperty(r, k, { value: 'trap', writable: true, configurable: true, enumerable: true }) } })), 'x', 'v')`,
			`v;0=1,length=1,x=v;1`},
		{`calls + ':' + learn()`, `42:0=3992,1=3994,2=3996,3=3998,length=4,x=3993,y=3995,constructor=3999,Symbol(s)=3997;4`},
	})
}

// A name stored by Go from native code is seen by what the same code does
// next with the Array: an iterator and a constructor of its own, by a
// for...of, a spread and a map (Node's answers).
func TestJITOddWriteSeen(t *testing.T) {
	t.Parallel()
	oddKeyAnswers(t, `
		class Sub extends Array {}
		var twice = function () { var a = this, i = 0; return { next() { return i < 2 ? { value: 'it' + i++, done: false } : { value: undefined, done: true } } } };
		function use(a, k, v) {
			"use strict"; var s = 0;
			for (var i = 0; i < 4; i++) s += a[i];
			a[k] = v;
			for (var x of a) s += x;
			s += [...a].length + ':' + (a.map(y => y) instanceof Sub) + ':' + a.length;
			for (var i = 0; i < 4; i++) s += a[i];
			return s;
		}
		function learn() { var s = ''; for (var i = 0; i < 1000; i++) s = use([1, 2, 3, 4], i & 1 ? 'x' + (i & 63) : i >> 1 & 3, 5); return s }
		function all(k, v) { var s = use([1, 2, 3, 4], k, v); for (var j = 0; j < 40; j++) if (use([1, 2, 3, 4], k, v) !== s) return 'differs'; return s }`,
		`learn()`, "use", bytecode.RSetIndex, [][2]string{
			{`learn()`, `204:false:41234`},
			{`all('x', 1)`, `204:false:41234`},
			{`all(Symbol.iterator, twice)`, `10it0it12:false:41234`},
			{`all('constructor', { [Symbol.species]: Sub })`, `204:true:41234`},
			{`all('length', 2)`, `132:false:212undefinedundefined`},
			{`all('1', 7)`, `254:false:41734`},
		})
}
