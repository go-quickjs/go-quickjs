//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/heap"
)

// iterCallSetup's loops and patterns start, step and close iterators
// written in script, each object's methods closures of its own: ended,
// left by a break, a labelled continue, a return and a throw; patterns
// shorter and longer than what they take from; methods that assign what
// the loop captures; ones that throw, answer what is no object, are absent,
// built-in, bound or a getter's; ones that leave native code; and those of
// other iterables at the same site.
const iterCallSetup = `
	var closed = 0, started = 0;
	function it(n, ret) { let i = 0; const o = { next() { return { value: i++, done: i > n } } }; if (ret !== undefined) o.return = ret; return { [Symbol.iterator]() { started++; return o } } }
	function starts(n) { let s = 0; for (let k = 0; k < n; k++) for (const v of it(k % 4)) s += v + 1; return s }
	function breaks(n) { let s = 0, c = 0; for (let k = 0; k < n; k++) for (const v of it(5, () => { c++; return {} })) { if (v === 2) break; s += v } return s + ':' + c }
	function plain(n) { let s = 0; for (let k = 0; k < n; k++) for (const v of it(5)) { if (v === 3) break; s += v } return s }
	function labelled(n) { let s = 0, c = 0; out: for (let k = 0; k < n; k++) { for (const v of it(5, () => { c++; return {} })) { if (v === 1) continue out; s += v + 1 } } return s + ':' + c }
	function find(x) { for (const v of it(9, function () { closed++; return this })) if (v === x) return v; return -1 }
	function finds(n) { let s = 0, c = closed; for (let k = 0; k < n; k++) s += find(k % 12); return s + ':' + (closed - c) }
	function pats(n) { let s = 0, c = 0; for (let k = 0; k < n; k++) { const [a, b = 7, , d] = it(k % 6, () => { c++; return {} }); s += (a === undefined ? 0.5 : a) + b + (d === undefined ? 100 : d) } return s + ':' + c }
	function rests(n) { let s = 0; for (let k = 0; k < n; k++) { const [a, ...r] = it(k % 5); s += r.length * 10 + (a ?? 3) } return s }
	function captured(n) {
		let s = 0, seen = 0;
		const src = { [Symbol.iterator]() { seen += 1; return { next() { seen += 10; return { value: seen, done: false } }, return() { seen += 100; return {} } } } };
		for (let k = 0; k < n; k++) { seen = k; for (const v of src) { s += v + seen; break } s += seen; const [p] = src; s += p + seen }
		return s;
	}
	function throwsIn(n) { let s = 0, c = 0; for (let k = 0; k < n; k++) try { for (const v of it(5, () => { c++; return 1 })) { if (v === 2) throw new RangeError('body'); s += v } } catch (e) { s += e.message.length } return s + ':' + c }
	class Range { constructor(n) { this.n = n } [Symbol.iterator]() { let i = 0, n = this.n; return { next: () => ({ value: i, done: i++ >= n }), return() { closed++; return {} } } } }
	class Sub extends Range { [Symbol.iterator]() { return super[Symbol.iterator]() } }
	class Gen { constructor(n) { this.n = n } *[Symbol.iterator]() { for (let i = 0; i < this.n; i++) yield i } }
	class Arr extends Array { [Symbol.iterator]() { let i = this.length; return { next: () => ({ done: i-- <= 0, value: i }) } } }
	function mixed(n) {
		let s = 0;
		for (let k = 0; k < n; k++) {
			const src = [() => it(3), () => [1, 2, 3], () => new Range(4), () => new Gen(4), () => new Set([5, 6]), () => new Sub(3), () => Arr.of(1, 2, 3), () => '12',
				() => ({ get [Symbol.iterator]() { return () => new Range(2)[Symbol.iterator]() } }), () => new Proxy([4, 5], {}), () => ({ [Symbol.iterator]: Array.prototype.values.bind([7, 8]) })][k % 11]();
			for (const v of src) { s += +v; if (+v === 2) break }
			const [a, b, c, d, e] = src; s += +(a ?? 9) + (e === undefined ? 0.25 : 1);
		}
		return s;
	}
	const E = (n, m) => { throw new n(m) };
	const bads = [
		() => ({ [Symbol.iterator]() { return 7 } }),
		() => ({ [Symbol.iterator]() { return null } }),
		() => ({ [Symbol.iterator]() { E(RangeError, 'start') } }),
		() => ({ [Symbol.iterator]: 3 }),
		() => ({}),
		() => ({ [Symbol.iterator]() { return {} } }),
		() => ({ [Symbol.iterator]() { return { get next() { E(EvalError, 'next') } } } }),
		() => ({ [Symbol.iterator]() { return { get next() { return () => ({ value: 1 }) } } } }),
		() => ({ [Symbol.iterator]() { return { next() { return 1 } } } }),
		() => ({ [Symbol.iterator]() { return { next() { E(URIError, 'step') }, return() { closed += 1000 } } } }),
		() => it(3, () => 5), () => it(3, () => undefined), () => it(3, null), () => it(3, 4),
		() => it(3, () => E(RangeError, 'close')), () => it(3, async () => 1), () => it(3, class {}), () => it(3, Object), () => it(3, (() => 1).bind(0)),
		() => { const o = it(3)[Symbol.iterator](); Object.defineProperty(o, 'return', { get() { closed++; return () => ({}) } }); return { [Symbol.iterator]: () => o } },
	];
	function bad(n) {
		let s = '';
		for (let k = 0; k < n; k++) {
			const src = bads[k % bads.length];
			try { for (const v of src()) { s += v; break } s += '.' } catch (e) { s += e.constructor.name + (e.constructor === TypeError ? '' : e.message) }
			try { const [a] = src(); s += a } catch (e) { s += e.constructor.name }
		}
		return s;
	}
	function leaves(n) {
		let s = 0, c = 0, k = 0;
		const odd = m => { const q = k % 40 === m ? 'q' : 1; const w = q + 1; return typeof w === 'string' ? 1000 : w };
		for (; k < n; k++) {
			const src = { [Symbol.iterator]() { let i = odd(39); return { next() { i += odd(17); return { value: i, done: false } }, return() { c += odd(28); return {} } } } };
			for (const v of src) { s += v; break }
			const [a, b] = src; s += a + b;
		}
		return s + ':' + c;
	}`

// TestJITIterCalls: a for...of's or a pattern's start calls its iterable's
// Symbol.iterator, a pattern's step its iterator's next and a close its
// return natively, each learned as a call learns its callee -- by its code,
// for closures made anew -- and what a method native code called throws, or
// answers wrong, or does having left native code, is the instruction's as
// the interpreter has it. Each start had been the register instruction
// run whole by Go, which called the method; each close an exit, so that a
// loop left by a break was judged slow and interpreted. Every answer is the
// interpreter's, with the collector idle and marking.
func TestJITIterCalls(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	for _, marking := range []bool{false, true} {
		t.Run(fmt.Sprintf("marking=%v", marking), func(t *testing.T) {
			t.Parallel()
			if marking {
				jitMarkingForTest(t)
			}
			rounds := []string{}
			for range 10 {
				rounds = append(rounds, `starts(60)`, `breaks(60)`, `plain(60)`, `labelled(60)`, `finds(60)`, `pats(60)`, `rests(60)`, `captured(60)`,
					`throwsIn(60)`, `mixed(66)`, `bad(60)`, `leaves(80)`, `closed + ':' + started`)
			}
			r := jitAgreesForTest(t, iterCallSetup, rounds...)
			r.SetJITReport(true)
			for _, c := range []struct{ run, want string }{
				{"starts(2000)", "5000"}, {"breaks(2000)", "2000:2000"}, {"plain(2000)", "6000"}, {"labelled(2000)", "2000:2000"},
				{"finds(2000)", "5506:1502"}, {"pats(2000)", "141573:666"}, {"captured(2000)", "10949000"},
			} {
				run := func() RegNativeStats {
					if v, err := r.Run(compileForTest(t, "''+"+c.run)); err != nil || r.strGo(v.String()) != c.want {
						t.Fatalf("%s = %s, %v; want %s", c.run, r.strGo(v.String()), err, c.want)
					}
					return r.RegNativeStats()
				}
				// Twice for the code to be compiled for what it met.
				run()
				before := run()
				st := run()
				if n := st.GoCalls - before.GoCalls; n > 20 || st.Hosts-before.Hosts > 2 || st.Guards != before.Guards {
					t.Errorf("%s: %d calls of Go, %d exits, %d guard failures; want hardly any: %v; exits before %v, after %v", c.run, n, st.Hosts-before.Hosts, st.Guards-before.Guards, st.GoCallOps, before.HostOps, st.HostOps)
				}
			}
		})
	}
}

// TestJITIterOpenHoldsNothing: an iterator that native code opens is let go of as its loop
// ends, though Go looked its next up by a getter: nothing of it is held until the script
// has ended.
func TestJITIterOpenHoldsNothing(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	for name, loop := range map[string]string{
		"for...of":    `for (const v of from) s += v`,
		"destructure": `const [a, b] = from; s += a + b`,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := jitRuntimeForTest(t, Config{JIT: true})
			if _, err := r.Run(compileForTest(t, `
				const from = { [Symbol.iterator]() { let k = 0; const step = () => ({ done: k++ > 1, value: k }); return { get next() { return step } } } };
				function f(n) { let s = 0; for (let i = 0; i < n; i++) { `+loop+` } return s }`)); err != nil {
				t.Fatal(err)
			}
			for range 4 {
				was, _ := r.heap.HandleMarks()
				if v, err := r.Run(compileForTest(t, `f(200)`)); err != nil || v.Number() != 600 {
					t.Fatalf("%v, %v", v, err)
				}
				if n, _ := r.heap.HandleMarks(); n != was {
					t.Errorf("%d values are held by what has ended", n-was)
				}
			}
			if r.jit.goCalls == 0 {
				countErrorf(t, "native code opened no iterator")
			}
		})
	}
}

// A function that only native code calls, compiled before it met an iterator
// with a return method, is compiled again for it as a close Go makes finds
// that due, and closes natively from then on: its Go calls had not asked,
// so that it stayed as it was for good.
func TestJITIterCloseLearnedLate(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	const setup = `
		const make = (k, ret) => { const o = { next: () => ({ value: k++, done: false }) }; if (ret) o.return = function () { return this }; return { [Symbol.iterator]: () => o } };
		function first(x) { for (const v of x) return v; return -1 }
		function drive(n, ret) { let s = 0; for (let i = 0; i < n; i++) s += first(make(i & 7, ret)); return s }`
	r := jitAgreesForTest(t, setup, `drive(3000, false)`, `drive(3000, false)`, `drive(3000, true)`, `drive(3000, true)`, `drive(3000, true)`)
	r.SetJITReport(true)
	before := r.RegNativeStats()
	if v, err := r.Run(compileForTest(t, "''+drive(2000, true)")); err != nil || r.strGo(v.String()) != "7000" {
		t.Fatalf("%s, %v", r.strGo(v.String()), err)
	}
	st := r.RegNativeStats()
	if n := st.GoCalls - before.GoCalls; n > 20 || st.Hosts-before.Hosts > 4 {
		t.Errorf("%d calls of Go, %d exits; want hardly any: %v", n, st.Hosts-before.Hosts, st.GoCallOps)
	}
}

// TestJITTemplateObject: the strings object a tagged template hands its
// tag is a constant of the code: one a site for as long as the site's
// function lives, whichever closure of it runs, made before the site has
// run or by it. Each had been an exit, which had such a loop run three
// times as slow as interpreted.
func TestJITTemplateObject(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	const setup = `
		const met = new Set(), tag = (s, ...v) => { met.add(s); return s.raw[0].length + (s[0] === undefined ? 50 : 0) + v.length };
		const same = s => s;
		function tags(n) { let s = 0; for (let i = 0; i < n; i++) s += tag` + "`a${i}b`" + ` + tag` + "`a\\u`" + `; return s }
		function make() { return () => same` + "`x`" + ` }
		const first = make()();
		function ones(n) { let c = 0; for (let i = 0; i < n; i++) if (make()() === first) c++; return c }
		function late(n, on) { let s = 0; for (let i = 0; i < n; i++) if (on) s += tag` + "`late`" + `; return s }`
	rounds := []string{}
	for i := range 12 {
		rounds = append(rounds, "tags(60)", "ones(60)", fmt.Sprintf("late(60, %v)", i > 6), "met.size")
	}
	r := jitAgreesForTest(t, setup, rounds...)
	r.SetJITReport(true)
	run := func() RegNativeStats {
		v, err := r.Run(compileForTest(t, "tags(2000) + ':' + ones(2000) + ':' + late(2000, true) + ':' + met.size + ':' + [...met].every(Object.isFrozen)"))
		if err != nil || r.strGo(v.String()) != "110000:2000:8000:3:true" {
			t.Fatalf("%s, %v", r.strGo(v.String()), err)
		}
		return r.RegNativeStats()
	}
	run()
	before := run()
	st := run()
	if n := st.GoCalls - before.GoCalls; n > 20 || st.Hosts-before.Hosts > 4 {
		t.Errorf("%d calls of Go, %d exits; want hardly any: %v", n, st.Hosts-before.Hosts, st.GoCallOps)
	}
}

// TestJITTemplateOfAnotherRealm: a tagged template's strings objects, made
// for a compile in one realm of a function of another before the template has
// run, are held by the function's realm, which the minor collection after the
// compile is told of though the realm is not the one running. The compile had
// switched the realm by itself: the objects, which the code holds as
// constants, were freed.
func TestJITTemplateOfAnotherRealm(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	for _, how := range []string{"made", "compiled"} {
		t.Run(how, func(t *testing.T) {
			t.Parallel()
			setTestSwitch(t, func(c *testConfig) { c.heapChecks = &heap.Checks{Poison: true} })
			r := newTestRuntime(t, Config{JIT: true})
			jitDefaultsForTest(r)
			t.Cleanup(func() { r.Close(); r.ReleaseClosed() })
			run := func(src string) string {
				t.Helper()
				v, err := r.Run(compileForTest(t, src))
				if err != nil {
					t.Fatalf("%s: %v", src, err)
				}
				return r.strGo(v.String())
			}
			f, err := r.RunIn(r.NewRealm(), compileForTest(t, "(function f(tag, on) { return on ? tag`first${1}second` : 0 })"))
			if err != nil {
				t.Fatal(err)
			}
			r.objSetOwnRaw(r.global, r.atoms.intern("f"), f, propDefault)
			cl := r.objFn(f.Object()).closure
			run(`var met = [], tag = s => { met.push(s); return s.length };
				function hot(n, on) { var s = 0; for (var i = 0; i < n; i++) s += f(tag, on); return s } "" + f(tag, false)`)
			// What the realms were told of so far is looked at and done with.
			for range 3 {
				r.heap.CollectMinor()
			}
			if how == "compiled" {
				run(`"" + hot(20000, false)`)
				if r.RegNativeStats().Entries == 0 {
					t.Fatal("nothing was compiled")
				}
			} else if objects := r.templateObjects(cl); len(*objects) != 1 {
				t.Fatalf("%d objects of one template", len(*objects))
			}
			for range 3 {
				r.heap.CollectMinor()
				run(`var kept = []; for (var i = 0; i < 2000; i++) kept.push(["x" + i, i]); ""`)
			}
			if got, want := run(`[hot(20000, true), met.every(s => s === met[0]), met[0].join(), met[0].raw.join(), Object.isFrozen(met[0])].join(" ")`),
				"40000 true first,second first,second true"; got != want {
				t.Errorf("got %q, want %q", got, want)
			}
		})
	}
}

// TestJITTableElements: an array whose elements are in its property table --
// frozen, sealed, given attributes, or far apart -- is read natively, Go
// finding the element with native code going on, at a site that met such an
// array first, after a dense one, and among both. Each read had left native
// code. An element that is a getter, and one missing that a prototype has,
// are the interpreter's too.
func TestJITTableElements(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	const setup = `
		const frozen = Object.freeze([1, 2, 3, 'four', , 6]), dense = [6, 5, 4, 3, 2, 1], sealed = Object.seal([1.5, 2.5, 3.5]), far = [];
		far[0] = 1; far[1e6] = 2; far[3] = 3;
		const given = [1, 2, 3, 4]; Object.defineProperty(given, 1, { get() { return this.length * 100 }, configurable: true });
		function first(a, n) { let s = ''; for (let i = 0; i < n; i++) s = (s + a[i % 7]).slice(-9); return s }
		function either(n) { let s = 0; for (let i = 0; i < n; i++) s += +(i & 1 ? frozen : dense)[i % 3]; return s }
		function constant(a, n) { let s = 0; for (let i = 0; i < n; i++) s += a[1]; return s }
		function each(n) { const as = [frozen, dense, sealed, far, given]; let s = ''; for (let i = 0; i < n; i++) s = (s + as[i % 5][i % 8]).slice(-20); return s }
		function inherited(n) { Array.prototype[4] = 'P'; try { return first(frozen, n) } finally { delete Array.prototype[4] } }`
	rounds := []string{}
	for range 10 {
		rounds = append(rounds, "first(frozen, 60)", "first(far, 60)", "either(60)", "constant(frozen, 60)", "each(80)", "inherited(60)", "first(dense, 60)", "constant(given, 60)")
	}
	r := jitAgreesForTest(t, setup, rounds...)
	run := func() RegNativeStats {
		v, err := r.Run(compileForTest(t, "either(6000) + ':' + constant(frozen, 6000)"))
		if err != nil || r.strGo(v.String()) != "21000:12000" {
			t.Fatalf("%s, %v", r.strGo(v.String()), err)
		}
		return r.RegNativeStats()
	}
	run()
	before := run()
	if st := run(); st.Hosts-before.Hosts > 4 {
		t.Errorf("%d exits in 12,000 reads; want hardly any", st.Hosts-before.Hosts)
	}
}
