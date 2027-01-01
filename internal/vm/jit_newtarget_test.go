//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"strings"
	"testing"
)

// new.target as a value native code reads (ssa's OpNewTarget): the
// function object in the level's header, which a construction and a super()
// give their callee's entry through the context, and which every call's
// entry finds none in.

// jitNewTargetForms is functions and classes that read their new.target,
// each called or constructed by the ways native code and Go have, k one of
// a loop's.
const jitNewTargetForms = `
	const nt = f => f === undefined ? 'u' : f.name
	function P(k) { this.a = k }
	function F(k) { const t = new.target; if (t === undefined) return 'c' + k; this.t = nt(t); this.a = k }
	function Guard(k) { if (!new.target) return new Guard(k + 1); this.a = k }
	class Abs { constructor(k) { if (new.target === Abs) throw new TypeError('abstract'); this.n = nt(new.target); this.a = k } }
	class Impl extends Abs { constructor(k) { super(k); this.m = nt(new.target) } }
	class Impl2 extends Impl {}
	class Twice { constructor(k) { this.b = new.target === Twice; const x = new P(k); this.c = new.target === Twice; this.a = x.a } }
	function Loop(k) { let c = 0; for (let j = 0; j < 4; j++) if (new.target === Loop) c++; return new.target ? { c } : c }
	function Dead(k) { new.target; this.a = k }
	function Last(k) { this.a = k; return new.target }
	const o = { m: F, get g() { return nt(new.target) } }
	const S = { F(k) { 'use strict'; return new.target === undefined ? k : -k } }
	function NT() {}
	function tail(f, k) { 'use strict'; return f(k) }
	function ctorTail(k) { 'use strict'; return tail(F, k) }
	function any(f, k) { return f.call(null, k) }
	function big(k) { let s = 0; for (let j = 0; j < 3; j++) s += j * k; return s }
	// new.target kept over calls, and a function too large to be inlined.
	function Wide(k) {
		const t = new.target
		let s = big(k) + big(k + 1) + big(k + 2) + big(k + 3)
		for (let j = 0; j < 3; j++) { s += big(j) + big(j + k); if (new.target !== t) s = NaN }
		try { if (k % 7 === 0) throw t; s++ } catch (e) { s += e === new.target ? 2 : NaN }
		this.s = nt(t) + nt(new.target) + s
		return this
	}
`

// TestJITNewTargetValues holds each form against the interpreter, the same
// function called and constructed in turn, under the stress settings, idle
// and marking.
func TestJITNewTargetValues(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	for name, body := range map[string]string{
		"guard":       `new Guard(i).a + ':' + Guard(i).a`,
		"construct":   `new F(i).t + Reflect.construct(F, [i], NT).t`,
		"mixed":       `(i & 1 ? new F(i).t : F(i)) + F(i) + new F(i).a`,
		"method":      `new F(i).t + o.m(i) + new F(i).t`,
		"tail":        `new F(i).t + ctorTail(i) + tail(S.F, i)`,
		"apply":       `new F(i).t + F.call(o, i) + F.apply(o, [i]) + any(F, i) + any(P, i)`,
		"getter":      `new F(i).t + o.g + new Twice(i).c + o.g`,
		"forEach":     `new F(i).t + [i, i + 1].map(F) + new F(i).t`,
		"super":       `new Impl(i).n + new Impl2(i).n + new Impl2(i).m + Reflect.construct(Impl, [i], NT).n`,
		"nested":      `new Twice(i).b + ':' + new Twice(i).c`,
		"loop":        `new Loop(i).c + Loop(i)`,
		"dead":        `new Dead(i).a`,
		"returned":    `(new Last(i) === Last) + nt(Reflect.construct(Last, [i], NT))`,
		"wide":        `new Wide(i).s + Reflect.construct(Wide, [i], NT).s + Wide.call({}, i).s`,
		"generic":     `[F, P, S.F, Guard, Loop, Wide][i % 6].call({}, i) + '' + new ([F, Twice, Impl, Dead, Loop, Wide, P][i % 7])(i).a`,
		"after throw": `(() => { try { return new Abs(i) } catch (e) { return e.message } })() + F(i) + new F(i).t`,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			jitLevelWordsAgree(t, jitNewTargetForms+`
				function run(n) { let s = ''; for (let i = 0; i < n; i++) s += `+body+` + ';'; return s.length + ':' + s.slice(-120) }`,
				`run(60)`, `run(400)`, `run(1500)`, `run(1500)`)
		})
	}
}

// TestJITNewTargetLeft has code that read new.target leave native code
// after it -- at a shape and a type it had not met, in a throw -- called
// and constructed: the frame Go makes of its level has the new.target the
// code read, and its stack trace says how it was called; and a call after
// a construction that left has none.
func TestJITNewTargetLeft(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	jitLevelWordsAgree(t, jitNewTargetForms+`
		function L(x, k) { const t = new.target; const v = x.v + 1; if (v === 'e1') throw new Error('left'); this.r = nt(t) + nt(new.target) + v }
		class LC { constructor(x, k) { const v = x.v + 1; this.r = nt(new.target) + v } }
		class LD extends LC { constructor(x, k) { super(x, k); this.w = nt(new.target) + x.v } }
		const odd = [{ v: 1.5 }, { w: 0, v: 's' }, { v: 7n, z: 1 }, { get v() { return o.g } }, { y: 1, v: 'e' }]
		function at(k) { return k % 97 === 0 ? odd[k % 5] : { v: k } }
		function one(f, k) {
			const x = at(k), h = {}
			let s = ''
			for (const way of [() => new L(x, k).r, () => (L.call(h, x, k), h.r), () => Reflect.construct(L, [x], NT).r, () => new LC(x, k).r, () => { const d = new LD(x, k); return d.r + d.w }])
				try { s += way() } catch (e) { s += e.message + (e.stack || '').split('\n').slice(0, 2).join() }
			return s + F(k)
		}
		function run(from, n) { let s = ''; for (let i = from; i < from + n; i++) s += one(L, i) + ';'; let h = 0; for (let i = 0; i < s.length; i++) h = h * 31 + s.charCodeAt(i) | 0; return s.length + ':' + h + s.slice(-60) }`,
		`run(1, 90)`, `run(1, 90)`, `run(1, 400)`, `run(1, 1000)`, `run(500, 1000)`)
}

// TestJITNewTargetOutOfStack has constructions of functions that read
// new.target nested until there is no room for the next, which Go then
// refuses: a call after it has no new.target, and a construction its own. Once
// for the end of the stack and once for the deepest call, each near: a
// recursion to where a runtime has them by default took a hundred times as
// long and met nothing else.
func TestJITNewTargetOutOfStack(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	for _, c := range []struct {
		name string
		cfg  Config
	}{{"stack", Config{StackSize: 1 << 13}}, {"depth", Config{MaxCallDepth: 200}}} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			regBothMarkingParallel(t, func(t *testing.T) {
				for _, stress := range jitLevelWordsStress {
					r := jitAgreesForTestIn(t, c.cfg, stress, jitNewTargetForms+`
					function R(k) { let j = 0; for (let i = 0; i < 3; i++) j += i * k; if (new.target === undefined) return 'c' + j; this.a = k; if (k !== 0) this.r = new R(k - 1) }
					class Q { constructor(k) { this.a = nt(new.target); if (k !== 0) this.r = new Q2(k - 1) } }
					class Q2 extends Q { constructor(k) { super(k); this.b = nt(new.target) } }
					function plain(k) { return R(k) + ' ' }
					function run(k) {
						let s = ''
						for (let i = 0; i < 40; i++) s = plain(1)
						s = ''
						for (const f of [R, Q, Q2]) {
							try { new f(k); s += 'made ' } catch (e) { s += e.name + ' ' }
							s += plain(1)
						}
						return s + F(2) + new F(3).t + Loop(4) + new Q2(0).a + R(5)
					}`, `run(50)`, `run(50)`, `run(50)`, `run(50)`, `run(1e6)`, `run(50)`, `run(1e6)`, `run(1e6)`)
					for src, want := range map[string]string{`run(50)`: "made c3 made c3 made c3 ", `run(1e6)`: "RangeError c3 RangeError c3 RangeError c3 "} {
						v, err := r.Run(compileForTest(t, src))
						if err != nil {
							t.Fatal(err)
						}
						if got := r.strGo(v.String()); !strings.HasPrefix(got, want) {
							t.Fatalf("%+v %s: got %q, want %q first", stress, src, got, want)
						}
					}
				}
			})
		})
	}
}

// TestJITNewTargetOfNoCode has native code construct with functions that
// read new.target and have no code of their own yet, of more operands than
// the context of a call of Go holds, and then call another that has code:
// that call has no new.target, not the function constructed before it.
func TestJITNewTargetOfNoCode(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	src := `function B(k) { return new.target === undefined ? k : new.target.name }
		for (let i = 0; i < 20000; i++) B(i)
		const made = [`
	const n = 24
	for i := range n {
		src += fmt.Sprintf(`(() => { function A%d(k) { this.a = new.target === A%[1]d ? k : -1 }
			new A%[1]d(0)
			return m => { let s = 0; for (let i = 0; i < m; i++) { if (i > m - 4) s += new A%[1]d(i, 1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 16, 17, 18, 19).a; const b = B(i); if (b !== i) return 'called with new.target ' + b; s += b } return s } })(),`, i)
	}
	src += `]
		const got = made.map(f => f(20000)); [...new Set(got)].join()`
	r := jitRuntimeForTest(t, Config{JIT: true})
	v, err := r.Run(compileForTest(t, src))
	if err != nil {
		t.Fatal(err)
	}
	if got, want := r.strGo(v.String()), "200049994"; got != want {
		t.Errorf("got %s, want %s", got, want)
	}
}

// TestJITNewTargetNative has functions that read new.target constructed
// and called natively with no call of Go for it: a construction that Go
// made, and a new_target instruction that Go ran on the callee's level, had
// been a call of Go each.
func TestJITNewTargetNative(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	for name, body := range map[string]string{
		"function":  `s += new Fn(i).a`,
		"guard":     `s += new Guard(i).a`,
		"class":     `s += new Twice(i).a`,
		"super":     `s += new Sub(i).a`,
		"wide":      `s += new Large(i).s`,
		"called":    `s += Loop(i)`,
		"method":    `s += o2.m(i)`,
		"wide call": `s += Large.call(o2, i).s`,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := jitRuntimeForTest(t, Config{JIT: true})
			src := jitNewTargetForms + `
				const o2 = { m(k) { return new.target === undefined ? k : -1 }, s: 0 }
				function Fn(k) { this.a = new.target === Fn ? k : 0 }
				class Base { constructor(k) { this.a = new.target === Sub ? k : 0 } }
				class Sub extends Base { constructor(k) { super(k); this.b = new.target === Sub } }
				function Large(k) {
					let s = big(k) + big(k + 1) + big(k + 2) + big(k + 3)
					for (let j = 0; j < 3; j++) { s += big(j) + big(j + k); if (new.target === undefined) s++ }
					this.s = new.target === Large ? s : -s
					return this
				}
				function run(n) { let s = 0; for (let i = 0; i < n; i++) ` + body + `; return s }`
			if _, err := r.Run(compileForTest(t, src)); err != nil {
				t.Fatal(err)
			}
			for range 12 {
				if _, err := r.Run(compileForTest(t, `run(3000)`)); err != nil {
					t.Fatal(err)
				}
			}
			ops, hosts, calls := r.jit.recordFrameOps, r.jit.hosts, r.jit.goCalls
			if _, err := r.Run(compileForTest(t, `run(3000)`)); err != nil {
				t.Fatal(err)
			}
			ops, hosts, calls = r.jit.recordFrameOps-ops, r.jit.hosts-hosts, r.jit.goCalls-calls
			t.Logf("%d operations of Go on a callee's level, %d host exits, %d calls of Go", ops, hosts, calls)
			// What is left is the pools' fills, a few for many constructions.
			if ops != 0 || hosts > 3 || calls > 300 {
				t.Errorf("3000 rounds made %d operations of Go on a callee's level, %d host exits, %d calls of Go", ops, hosts, calls)
			}
		})
	}
}
