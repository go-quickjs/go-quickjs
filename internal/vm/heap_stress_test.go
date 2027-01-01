package vm

import (
	"fmt"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/heap"
)

// stressPrograms are scripts whose values only what is to be shown a root
// holds at a safepoint, each with its answer: one for each kind of place a
// root was missing at.
var stressPrograms = []struct{ name, src, want string }{
	// The one operand's primitive while the other's conversion runs script.
	{"operands", `
		function S(v) { return { [Symbol.toPrimitive]() { return churn(v) } } }
		function churn(v) { var t = []; for (var i = 0; i < 4; i++) t.push(v + '_' + i); return typeof v === 'bigint' ? v * 3n : t[2] }
		var big = 2n ** 90n, out = [];
		for (var i = 0; i < 6; i++) {
			var a = 'a' + i, b = 'b' + i;
			out.push(S(a) + S(b), S(a) < S(b), S(a) > S(b), S(a) <= S(b), S(a) >= S(b), S(a) == a + '_2', S(a) + b, a + S(b));
			out.push(S(big) + S(big), S(big) - S(big + 1n), S(big) * S(3n), S(big) / S(big), S(big) & S(big), S(big) < S(big + 1n), S(big) >> S(1n));
		}
		out.length + ':' + out.slice(0, 15).join() + ':' + out.slice(-2).join()`,
		"90:a0_2b0_2,true,false,true,false,true,a0_2b0,a0b0_2,7427640235712281649394745344,-3,33424381060705267422276354048,1,3713820117856140824697372672,true,464227514732017603087171584:true,464227514732017603087171584"},
	// Values a loop makes and holds alone, over the polls of its back edges.
	{"loop", `
		function f(x, n) {
			var s = '', t = '', o = null, a = [x], g = () => x, big = 1n;
			for (var i = 0; i < n; i++) {
				if (i & 1) t = s;
				s += x;
				o = { i, o: i % 5 ? o : null, s };
				a = [a.length, a[0], s];
				g = (h => () => h === g ? 0 : s.length)(g);
				big *= 5n;
			}
			return [s.length, t.length, o.i, o.o ? o.o.i : 0, a[2].length, g(), big % 1000007n].join();
		}
		var r = '';
		for (var k = 0; k < 6; k++) r += f('x' + k, 60 + k) + ';';
		r`, ""},
	// Results of calls, which a loop's compiled code keeps in cells of the
	// frame's, live at its polls and across other calls.
	{"kept", `
		function same(x) { var t = [x]; for (var i = 0; i < 2; i++) t.push(i); return t[0] }
		function make(i) { return { p: i, tag: 'T' + i } }
		function f(n) {
			var r = 0, last = make(0), c = make(1), s = 'r';
			for (var i = 0; i < n; i++) {
				var d = c, w = s + i;
				c = make(i); last = same(last); s = same(w).slice(-9);
				if (d.tag !== 'T' + (i ? i - 1 : 1) || same(d) !== d) return 'turn ' + i + ' ' + d.tag;
				// Made before the loop, whose polls and calls they live across.
				var o = { p: i }, l = [i, w], u = w + i + 'u', m = make(i);
				for (var j = 0; j < 3; j++) { r += last.p + d.p + w.length; same(j) }
				if (o.p + l[0] + m.p !== 3 * i || l[1] !== w || u !== w + i + 'u') return 'turn ' + i + ' ' + [o.p, l, u, m.tag];
			}
			return r + c.tag + last.tag + s;
		}
		// And read by the interpreter, which a call that throws has run on.
		function fails(j, n) { for (var i = 0; i < 2; i++) if (j === n) throw 'at ' + j; return j }
		function caught(n) {
			var x = make(n), y = same([n]), s = same('s' + n), r = 0;
			try {
				for (var j = 0; j < 100; j++) r += fails(j, n);
			} catch (e) {
				return x.tag + y[0] + s + r + e;
			}
		}
		var out = '';
		for (var k = 0; k < 8; k++) out += f(30 + k) + ';' + caught(20 + k) + ';';
		out`, ""},
	// What a realm keeps of its RegExps: the last match's subject, which
	// nothing else holds and RegExp.input does not say, and the built-ins'
	// properties, which the script replaces.
	{"regexp", `
		function churn(n) { var t = []; for (var i = 0; i < n; i++) t.push({ i, s: 's' + i }); return t.length }
		var re = /b+/, out = [];
		for (var i = 0; i < 4; i++) {
			re.test(['left' + i, 'bbb', 'right' + i].join(''));
			RegExp.input = 'other' + i;
			churn(8);
			out.push(RegExp.leftContext + RegExp.lastMatch + RegExp.rightContext + RegExp.input);
		}
		RegExp.prototype[Symbol.replace] = function (s, t) { return 'replaced' + churn(3) };
		out.push('abba'.replace(re, ''));
		delete RegExp.prototype[Symbol.replace];
		RegExp.prototype[Symbol.replace] = function (s, t) { return 'again' + churn(3) };
		RegExp.prototype.exec = function (s) { return null };
		for (var name of ['flags', 'global', 'sticky', 'unicode']) Object.defineProperty(RegExp.prototype, name, { get() { return '' } });
		Object.defineProperty(RegExp, Symbol.species, { get() { return RegExp } });
		churn(8);
		out.push('abba'.replace(re, ''), 'abba'.split(re).length, re.test('b'));
		out.join()`,
		"left0bbbright0other0,left1bbbright1other1,left2bbbright2other2,left3bbbright3other3,replaced3,again3,1,false"},
	// An object's keys, listed by a built-in or an operation that then runs
	// script for each: a getter or a trap that takes the keys away and makes
	// others before it puts them back.
	{"keys", `
		var made = 0;
		function churn(n) { var o = {}; for (var i = 0; i < n; i++) o['z' + made++] = i; return o }
		// The keys but the first taken away and put back, their names made again.
		function shake(t) {
			var ks = Reflect.ownKeys(t).slice(1), ds = ks.map(k => Object.getOwnPropertyDescriptor(t, k));
			ks.forEach(k => delete t[k]);
			churn(6);
			ks.forEach((k, i) => Object.defineProperty(t, k, ds[i]));
		}
		function plain(tag, v) {
			var o = {};
			Object.defineProperty(o, tag + '0', { enumerable: true, configurable: true, get() { shake(this); return v('g') } });
			for (var i = 1; i < 4; i++) o[tag + i] = v(i);
			return o;
		}
		function proxy(tag, more) {
			var o = {}, first = true;
			for (var i = 0; i < 4; i++) o[tag + i] = i;
			return new Proxy(o, Object.assign({
				ownKeys(t) { return Reflect.ownKeys(t) },
				getOwnPropertyDescriptor(t, k) { if (first) { first = false; shake(t) } return Reflect.getOwnPropertyDescriptor(t, k) },
			}, more));
		}
		var same = v => v, desc = v => ({ value: v, enumerable: true }), out = [], say = o => out.push(JSON.stringify(o));
		for (var n = 0; n < 2; n++) {
			say({ ...plain('sp' + n, same) });
			say({ ...proxy('sq' + n) });
			var { [('re' + n) + 2]: gone, ...rest } = plain('re' + n, same);
			say(rest);
			var { [{ toString() { churn(3); return 'rf' + n + 1 } }]: gone, [{ toString() { churn(3); return 'rf' + n + 2 } }]: gone2, ...rest } = proxy('rf' + n);
			say(rest);
			say(Object.assign({}, plain('as' + n, same)));
			say(Object.defineProperties({}, plain('dp' + n, desc)));
			say(Object.entries(plain('en' + n, same)));
			say(Object.values(proxy('va' + n)));
			say(Object.keys(proxy('ke' + n)));
			say(Object.getOwnPropertyDescriptors(proxy('de' + n)));
			var seen = [], fr = proxy('fr' + n, { getOwnPropertyDescriptor(t, k) {
				if (seen.push(k) % 4 === 1) { Reflect.ownKeys(t).slice(1).forEach(k => delete t[k]); churn(6) }
				return Reflect.getOwnPropertyDescriptor(t, k);
			} });
			say([Object.isFrozen(Object.freeze(fr)), fr, seen]);
			var ff = proxy('ff' + n, { isExtensible(t) { shake(t); return Reflect.isExtensible(t) } });
			say(Reflect.ownKeys(ff));
			var names = [];
			for (var k in proxy('fi' + n)) names.push(k);
			for (var k in Object.create(proxy('fj' + n), { [('own' + n)]: { enumerable: true, value: 1 } })) names.push(k);
			say(names);
			say(Iterator.zipKeyed(plain('zi' + n, v => [v])).next().value);
			var all, C = function (ex) { ex(v => { all = v }, e => { all = e }) };
			C.resolve = v => ({ then(f) { f(v) } });
			Promise.allKeyed.call(C, plain('pk' + n, same));
			say(all);
		}
		out.join('\n')`, ""},
	// What a Promise combinator has of the elements settled while one of them,
	// older, is still to be, and the capability's functions, which only it
	// holds: C's elements are settled as they are read.
	{"combinator", `
		function churn(n) { var t = []; for (var i = 0; i < n; i++) t.push({ i, s: 's' + i }); return t.length }
		var got, first, out = [];
		function C(ex) { ex(v => { got = v }, e => { got = ['rejected', e] }) }
		C.resolve = v => ({ then(f, g) {
			if (v === 0) { first = f; churn(8); return }
			f(['v', v, churn(1)].join('_')); churn(4);
		} });
		for (var i = 0; i < 3; i++) {
			Promise.all.call(C, [0, 1, 2, 3]);
			churn(8);
			first('first' + churn(3));
			out.push(got.join());
			first = null;
			Promise.allSettled.call(C, [1, 0, 2]);
			churn(8);
			first('last' + churn(3));
			out.push(JSON.stringify(got));
			first = null;
		}
		out.slice(-2).join()`,
		"first3,v_1_1,v_2_1,v_3_1," +
			`[{"status":"fulfilled","value":"v_1_1"},{"status":"fulfilled","value":"last3"},{"status":"fulfilled","value":"v_2_1"}]`},
}

// stressModes are the ways a runtime runs its code that the programs run by:
// a build with the JIT adds its own.
var stressModes = []struct {
	name string
	cfg  func(Config) Config
	made func(*Runtime)
}{
	{"native", func(c Config) Config { return c }, nil},
	{"table", func(c Config) Config { c.test = &testConfig{native: switchOff}; return c }, nil},
}

func init() {
	if !regNativeBuilt { // the first runs as the second does
		stressModes = stressModes[1:]
	}
}

// TestStressedPrograms runs each of stressPrograms with a collection at
// every safepoint, of either kind, and what is dead overwritten, and so with
// the blocks filled in the gaps between their objects (heap.Checks.Gaps),
// where young objects lie on the lines of old ones. Under checkptr a program
// has each kind of collection once in each mode, one of the two with the gaps
// filled, by turns: what a pointer is made of does not hang on both.
func TestStressedPrograms(t *testing.T) {
	t.Parallel()
	for i, p := range stressPrograms {
		want := p.want
		if want == "" {
			want = stressRun(t, newTestRuntime(t, Config{}), p.src)
		}
		for j, m := range stressModes {
			for k, stress := range []heap.Stress{heap.StressMinor, heap.StressMajor} {
				for _, gaps := range []bool{false, true} {
					if builtWithCheckptr() && gaps != ((i+j+k)%2 == 1) {
						continue
					}
					t.Run(fmt.Sprintf("%s/%s/%d/gaps=%v", p.name, m.name, stress, gaps), func(t *testing.T) {
						t.Parallel()
						r := newTestRuntime(t, m.cfg(Config{}))
						if m.made != nil {
							m.made(r)
						}
						r.heap.SetChecks(heap.Checks{Stress: stress, VerifyHeap: true, VerifyMinor: gaps, Gaps: gaps})
						r.atoms.keepDead = true
						if got := stressRun(t, r, p.src); got != want {
							t.Errorf("%s\nwant %s", got, want)
						}
						// Whatever the runtime keeps, what is dead is none of it.
						r.ApartHeap()
					})
				}
			}
		}
	}
}

func stressRun(t *testing.T, r *Runtime, src string) string {
	t.Helper()
	v, err := r.Run(compileForTest(t, src))
	if err != nil {
		t.Fatal(err)
	}
	return r.strGo(v.String())
}

// TestStressEveryCountsCallsWithLoops verifies that SafepointAfter counts
// expired interruptCounter calls even when back edges also ran before the
// safepoint.
func TestStressEveryCountsCallsWithLoops(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{test: &testConfig{heapChecks: &heap.Checks{Stress: heap.StressMinor, Every: 40}}})
	before := r.Heap().MemoryStats().MinorGCs
	got := stressRun(t, r, `
		function id(x) { with ({}) {} return x }
		var s = 0;
		for (var i = 0; i < 200; i++) {
			s += id(1) + id(1) + id(1) + id(1);
		}
		String(s);
	`)
	if got != "800" {
		t.Fatalf("got %q, want 800", got)
	}
	if minors := r.Heap().MemoryStats().MinorGCs - before; minors < 15 {
		t.Fatalf("minor GCs = %d with Every=40 across 800 calls and 200 back edges, want >= 15", minors)
	}
}
