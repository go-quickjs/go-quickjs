//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"slices"
	"strings"
	"testing"
)

var (
	newByCodeKinds = []string{"fn", "cls", "captures", "fields", "derived", "derivedAnew", "returns", "target"}
	newByCodeLive  = []int{1, 2, 4, 5, 13}
)

// newByCodeSetup makes constructors that are closures of one code for each
// kind, and constructs with them at sites of their own: run(kind, n,
// count) with n by turns, fresh_kind(count, per) with one made anew every
// per constructions.
func newByCodeSetup() string {
	var b strings.Builder
	b.WriteString(`
	class A { constructor(x) { this.a = x } }
	const kinds = {
		fn: k => function (x) { this.a = x; this.b = 1 },
		cls: k => class { constructor(x) { this.a = x; this.b = 1 } },
		captures: k => function (x) { this.a = x + k; this.b = k },
		fields: k => class { f = k; g = this.f + 1; constructor(x) { this.a = x } },
		derived: k => class extends A { constructor(x) { super(x); this.b = k } },
		derivedAnew: k => { const P = class { constructor(x) { this.p = x + k } }; return class extends P { constructor(x) { super(x); this.b = k } } },
		returns: k => function (x) { this.a = x; if (x % 5 === 0) return { r: k }; if (x % 5 === 1) return 7 },
		target: k => class T { constructor(x) { this.a = x; this.t = new.target === T; this.n = new.target.name } },
	};
	const show = o => Object.keys(o).map(k => k + o[k]).join();
	const hash = (h, s) => { for (let i = 0; i < s.length; i++) h = (h * 31 + s.charCodeAt(i)) | 0; return h };
	const live = {}, runs = {}, fresh = {};
	function run(kind, n, count) {
		return runs[kind + n](live[kind + n] ||= Array.from({ length: n }, (_, k) => kinds[kind](k)), count);
	}
`)
	loop := func(pick string) string {
		return `let h = 0, last;
		for (let i = 0; i < count; i++) {
			` + pick + `
			last = new F(i);
			if (Object.getPrototypeOf(last) !== F.prototype && last.r === undefined) return 'not of F at ' + i;
			if (i % 7 === 0) h = hash(h, show(last));
		}
		return h + show(last);`
	}
	for _, kind := range newByCodeKinds {
		for _, n := range newByCodeLive {
			fmt.Fprintf(&b, "runs.%s%d = function (Fs, count) { %s };\n", kind, n, loop("const F = Fs[i % Fs.length];"))
		}
		fmt.Fprintf(&b, "fresh.%s = function (count, per) { let F; const make = kinds.%s; %s };\n", kind, kind, loop("if (i % per === 0) F = make(i / per | 0);"))
	}
	b.WriteString(`
	// The prototype replaced: by another object, by one that is none, whose
	// constructions are of Object.prototype, and back.
	function replaced(count, per) {
		const made = Array.from({ length: 6 }, (_, k) => kinds.fn(k)), first = made.map(F => F.prototype);
		let h = 0;
		for (let i = 0; i < count; i++) {
			const F = made[i % 6];
			if (i % per === 0) F.prototype = [{ z: i }, 5, first[i % 6], null, { get a() { return 0 }, set a(v) { this.set = v } }][i / per % 5];
			const o = new F(i), p = Object.getPrototypeOf(o);
			h = hash(h, show(o) + (p === F.prototype) + (p === Object.prototype) + (p === first[i % 6]));
		}
		return h;
	}
	// Constructors whose objects differ in how many properties they come to.
	const wide = k => function (x) { this.a = x; for (let j = 0; j < k; j++) this['p' + j] = j };
	function widths(count) {
		const made = [0, 25, 3, 9, 1, 40].map(wide);
		let h = 0;
		for (let i = 0; i < count; i++) h = hash(h, show(new made[i % 6](i)));
		return h;
	}
	// One that throws, its stack naming it, and is left in its middle.
	const throws = k => function named(x) { this.a = x; if (x % 97 === 0) throw new RangeError('k' + k); this.b = x + '' };
	function thrown(count) {
		const made = Array.from({ length: 6 }, (_, k) => throws(k));
		let h = 0;
		for (let i = 0; i < count; i++) try { h = hash(h, show(new made[i % 6](i))) } catch (e) { h = hash(h, e.message + e.stack.split('\n')[1].trim().slice(0, 12)) }
		return h;
	}
	const adds = k => function (x, y) { this.s = x + y; this.k = k };
	function left(count) {
		const made = Array.from({ length: 6 }, (_, k) => adds(k));
		let h = 0;
		for (let i = 0; i < count; i++) h = hash(h, show(new made[i % 6](i, i > count / 2 && i % 50 === 0 ? 'x' : i % 3)));
		return h;
	}
	// Closures of one code between functions of codes of their own.
	class One { constructor(x) { this.o = x } }
	class Two extends A { }
	function mixed(count) {
		const made = [kinds.cls(0), One, kinds.cls(1), Two, kinds.cls(2), Array, kinds.cls(3), kinds.derived(1), kinds.cls(4), kinds.derived(2)];
		let h = 0;
		for (let i = 0; i < count; i++) h = hash(h, show(new made[(i / 60 | 0) % 10](i)));
		return h;
	}
	// A constructor that constructs with closures of its own code.
	const nests = k => class { constructor(x) { this.k = k; if (x > 0) this.in = new nested[(k + x) % 6](x - 1) } };
	const nested = Array.from({ length: 6 }, (_, k) => nests(k));
	function nesting(count) {
		let h = 0;
		for (let i = 0; i < count; i++) h = hash(h, JSON.stringify(new nested[i % 6](i % 9)));
		return h;
	}
	function reflected(count) {
		const made = Array.from({ length: 6 }, (_, k) => kinds.target(k));
		let h = 0;
		for (let i = 0; i < count; i++) {
			const F = made[i % 6], G = made[(i + 1) % 6], o = Reflect.construct(F, [i], G), p = new F(i);
			h = hash(h, show(o) + (Object.getPrototypeOf(o) === G.prototype) + show(p) + (Object.getPrototypeOf(p) === F.prototype));
		}
		return h;
	}
`)
	return b.String()
}

func newByCodeRounds() []string {
	var rounds []string
	for range 2 {
		for _, kind := range newByCodeKinds {
			for _, n := range newByCodeLive {
				rounds = append(rounds, fmt.Sprintf(`run('%s', %d, 300)`, kind, n))
			}
			rounds = append(rounds, fmt.Sprintf(`fresh.%s(600, 30)`, kind), fmt.Sprintf(`fresh.%s(100, 1)`, kind))
		}
		rounds = append(rounds, `replaced(900, 50)`, `replaced(300, 7)`, `widths(900)`, `thrown(900)`, `left(900)`, `mixed(1800)`, `nesting(300)`, `reflected(300)`)
	}
	return rounds
}

// newByCodeExact are a few of newByCodeRounds' answers, Node's.
var newByCodeExact = []struct{ round, want string }{
	{`run('captures', 13, 13).slice(-7)`, "a24,b12"},
	{`run('fields', 13, 13).slice(-12)`, "f12,g13,a12"},
	{`run('derivedAnew', 5, 5).slice(-5)`, "p8,b4"},
	{`run('target', 5, 5).slice(-9)`, "ttrue,nT"},
}

// A construction known by its function's code gives what the interpreter
// does: closures of one code of every kind of constructor used by turns
// and made anew, each object of its own function's prototype, new.target
// and bindings; the prototype replaced between them; objects of few and
// many properties; one that throws, one whose code is left; closures of a
// code met among other functions; and one that constructs with others of
// its code.
func TestJITNewByCode(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	for _, marking := range jitMarkingModes() {
		for _, stress := range []jitStressConfig{{}, {threshold: true, budget: 3, deopt: 7}} {
			t.Run(fmt.Sprintf("marking=%v/deopt=%d", marking, stress.deopt), func(t *testing.T) {
				t.Parallel()
				if marking {
					jitMarkingForTest(t)
				}
				r := jitAgreesForTestWith(t, stress, newByCodeSetup(), newByCodeRounds()...)
				for _, c := range newByCodeExact {
					v, err := r.Run(compileForTest(t, c.round))
					if err != nil {
						t.Fatal(err)
					}
					if got := r.strGo(v.String()); !strings.HasSuffix(got, c.want) {
						t.Errorf("%s: %q, want %q at its end", c.round, got, c.want)
					}
				}
			})
		}
	}
}

// Closures of one code cost a site that constructs with them no call of Go
// a construction, however many there are and made anew or not: the site had
// been Go's for good from the second. One made anew costs a few, for its first
// object.
func TestJITNewByCodeNative(t *testing.T) {
	// Serial: counts calls of Go.
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	const loop = `
		function byTurns(Fs, count) { let s = 0; for (let i = 0, j = 0; i < count; i++) { const F = Fs[j]; if (++j === Fs.length) j = 0; s += new F(i).a | 0 } return s }
		function anew(make, count, per) { let s = 0, F; for (let i = 0; i < count; i++) { if (i % per === 0) F = make(i); s += new F(i).a | 0 } return s }
		const many = (kind, n) => Array.from({ length: n }, (_, k) => kinds[kind](k));
	`
	for _, marking := range []bool{false, true} {
		for _, kind := range []string{"fn", "cls", "captures", "derived"} {
			for _, c := range []struct {
				form, warm, round string
				most              int
			}{
				{"2 live", "const Fs = many('" + kind + "', 2); byTurns(Fs, 30000)", "byTurns(Fs, 10000)", 200},
				{"5 live", "const Fs = many('" + kind + "', 5); byTurns(Fs, 30000)", "byTurns(Fs, 10000)", 200},
				{"16 live", "const Fs = many('" + kind + "', 16); byTurns(Fs, 30000)", "byTurns(Fs, 10000)", 200},
				{"anew", "anew(kinds." + kind + ", 30000, 100)", "anew(kinds." + kind + ", 10000, 100)", 1500},
			} {
				t.Run(fmt.Sprintf("marking=%v/%s/%s", marking, kind, c.form), func(t *testing.T) {
					// Serial: counts calls of Go.
					if marking {
						jitMarkingForTest(t)
					}
					r := jitRuntimeForTest(t, Config{JIT: true})
					r.jitStress = jitStressConfig{}
					for _, src := range []string{newByCodeSetup(), loop, c.warm} {
						if _, err := r.Run(compileForTest(t, src)); err != nil {
							t.Fatal(err)
						}
					}
					if _, n := jitCountGoCalls(t, r, c.round); n > c.most {
						countErrorf(t, "%s: %d calls of Go for 10000 constructions, want %d at most", c.round, n, c.most)
					}
				})
			}
		}
	}
}

// newByCodeLearned is how many constructions known by their code the
// functions of r learned.
func newByCodeLearned(r *Runtime) int {
	n := 0
	for _, x := range r.jit.regLearned {
		for i := range x.nativeCalls {
			if y := &x.nativeCalls[i]; y.pool != nil && y.byCode {
				n++
			}
		}
	}
	return n
}

// A site knows the one closure of a code it meets by its object, whose
// construction it may inline, and the code from the second on.
// One of a code whose closures construct one object each never does, for
// whose objects Go makes no layouts -- but one that thirteen kept by turns
// each constructed a first object at does, once one constructs a second.
func TestJITNewByCodeLearned(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	for _, c := range []struct {
		round string
		want  int
	}{
		{`run('fn', 1, 3000)`, 0}, {`run('fn', 2, 3000)`, 1}, {`run('fn', 4, 3000)`, 1}, {`run('fn', 5, 3000)`, 1}, {`run('fn', 13, 3000)`, 1},
		{`fresh.fn(3000, 100)`, 1}, {`fresh.fn(3000, 1)`, 0}, {`mixed(3000)`, 2}, // of the classes, and of the derived ones
	} {
		t.Run(c.round, func(t *testing.T) {
			t.Parallel()
			r := jitRuntimeForTest(t, Config{JIT: true})
			r.jitStress = jitStressConfig{}
			for _, src := range []string{newByCodeSetup(), c.round, c.round, c.round} {
				if _, err := r.Run(compileForTest(t, src)); err != nil {
					t.Fatal(err)
				}
			}
			if n := newByCodeLearned(r); n != c.want {
				countErrorf(t, "%d constructions known by their code, want %d", n, c.want)
			}
		})
	}
}

// The objects of a function a construction knows by its code settle on the
// room its first ones used, as those Go makes do: here one of the eleven
// properties its body names.
func TestJITNewByCodeRoom(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	r := jitRuntimeForTest(t, Config{JIT: true})
	r.jitStress = jitStressConfig{}
	v, err := r.Run(compileForTest(t, `
		const make = () => function (x) {
			if (x < 0) { this.a = this.b = this.c = this.d = this.e = this.f = this.g = this.h = this.i = this.j = 0 }
			this.x = x;
		};
		const Fs = [make(), make(), make(), make(), make()];
		function run(count) { let o; for (let i = 0; i < count; i++) o = new Fs[i % 5](i); return o }
		run(3000); run(3000); run(3000)`))
	if err != nil {
		t.Fatal(err)
	}
	if n := newByCodeLearned(r); n != 1 {
		countSkipf(t, "%d constructions known by their code, want 1", n)
	}
	if n, room := r.objValn(v.Object()), r.objValc(v.Object()); n != 1 || room > 3 {
		countErrorf(t, "an object of %d properties with room for %d, want 1 and at most 3", n, room)
	}

}

// A construction that met a second closure of a code before it was compiled, and
// was then forgotten by a collection, knows the code from the next closure it
// constructs with. It had been left to Go for good.
func TestJITNewByCodeForgotten(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	r := jitRuntimeForTest(t, Config{JIT: true})
	jitDefaultsForTest(r) // not compiled at once
	run := func(src string) {
		t.Helper()
		if _, err := r.Run(compileForTest(t, src)); err != nil {
			t.Fatal(err)
		}
	}
	run(`const made = [1, 2, 3].map(k => class { constructor(x) { this.a = x; this.k = k } });
		function run(count) { let s = 0; for (let i = 0; i < count; i++) s += new made[i % 3](i).k; return s }`)
	cl := jitGlobalClosureForTest(r, "run")
	met := func() bool {
		return slices.ContainsFunc(cl.jitCallFB, func(s jitCallFeed) bool { return s.flags&jitFeedNewMet != 0 })
	}
	// A collection between two constructions empties the site's cache, and where one
	// comes at each call that can fall between any two of a run.
	for i := 0; i < 20 && !met(); i++ {
		run(`run(6)`)
	}
	if !met() {
		t.Fatal("the site did not note a second constructor of its code")
	}
	collectApart(r)
	for i := range cl.regCalls {
		if cl.regCalls[i].callee != 0 {
			t.Fatal("the site was not forgotten: the test tests nothing")
		}
	}
	// As a compile asked for now would.
	l := r.jit.regLearnedOf(r.jitRegKeyOf(cl))
	r.jitRegNewsMet(cl, cl.reg, l)
	if len(l.genericCalls) != 0 {
		t.Errorf("the construction is Go's, as those at %v", l.genericCalls)
	}
	for range 4 {
		run(`run(3000)`)
	}
	if n := newByCodeLearned(r); n != 1 {
		countErrorf(t, "%d constructions known by their code, want 1", n)
	}
}

// TestJITNewByCodeInlined constructs with functions of one code, made anew,
// from a callback that its caller inlines: a class, and the callback itself,
// which its frame's register holds. The first construction of each closure is
// Go's, which makes the frames the construction is made from, the callback's
// among them, by the call's state. The state names the slots the call saves
// its registers to, and the way to Go's call left before they were stored: Go
// made the callback's frame of what an earlier call had saved there, or of
// nothing at all, and at times read that as an object. The compiles' own check
// has every way store them (mir's checkWays), and jitCheckRecorded finds the
// word of a slot that none has.
func TestJITNewByCodeInlined(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	for _, c := range []struct{ name, setup string }{
		{"a class", `
			function each(n, f) { let s = 0; for (let i = 0; i < n; i++) s += f(i); return s }
			function run(n) {
				class Pair { constructor(a, b) { this.a = a; this.b = b; this.at = here() } }
				let seen = 0
				function here() { return ++seen }
				return each(n, function one(i) {
					const k = i * 3 + 1, p = new Pair(k, one)
					return p.b === one && p.a === k ? p.at + k : -1e9
				})
			}
			function times(n) { let out = 0; for (let i = 0; i < n; i++) out += run(2 + i % 3); return out }`},
		{"itself", `
			var G, made = 0
			function run(a, id) {
				var r = a.map(function own(x, p) {
					if (x === -1) return id
					if (x > 1) { made += new own(-1, -1) instanceof own ? 1 : 1e6; G = own }
					return p
				})
				return G(-1, -1) === id ? r.length : -1e9
			}
			function times(n) { var out = 0; for (var i = 0; i < n; i++) out += run([1, 2, 3], i); return out + ' ' + made }`},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			jitAgreesForTestWith(t, jitStressConfig{threshold: true}, c.setup, "times(60)", "times(300)", "times(3000)")
		})
	}
}
