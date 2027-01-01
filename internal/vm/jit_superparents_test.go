//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"runtime"
	"strings"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
)

// superParentsSetup makes classes whose constructors are closures of one
// code, Der's, over the parents each round names, and run(kind, n, count),
// which constructs count objects with n of them by turns and gives what
// they were.
var superParentsSetup = superParentsMake() + `
	class A { constructor(x) { this.a = x } }
	class Z extends A { constructor(x) { super(x); this.z = 9 } }
	class N extends A { }
	class NN extends N { }
	function Plain(x) { this.a = x; this.q = 4 }
	class R { constructor(x) { this.a = x; if (x % 3 === 0) return { r: x } } }
	class T { constructor(x) { this.t = new.target.name + new.target.k } }
	class F { f = 3; g = 4 }
	class Rest { constructor(...r) { this.a = r.length * 10 + r[1] } }
	class Args { constructor() { this.a = arguments.length * 10 + arguments[1] } }
	class More { constructor(a, b, c) { this.a = c === undefined ? b : 0 } }
	const over = (B, k) => { class Der extends B { constructor(x) { super(x, 5); this.b = k + x } }; Der.k = k; return Der };
	const captures = k => class { constructor(x) { this.a = x + k } };
	const show = o => Object.keys(o).map(k => k + o[k]).join();
	const kinds = {
		one: k => over(A, k),
		captured: k => over(captures(k), k),
		coded: k => over(coded[k], k),
		mixed: k => over([A, Z, N, Plain, R, NN, Object, T, F, Array, Rest, Args, More][k % 13], k),
		back: k => over([Args, Rest, Array, NN, R, Z, Plain, N, T, A][k % 10], k),
		byDefault: k => { const P = captures(k); return over(class extends P { }, k) },
	};
	const live = {};
	function run(kind, n, count) {
		const id = kind + n;
		return sites[id](live[id] ||= Array.from({ length: n }, (_, k) => kinds[kind](k)), count);
	}
	// Four classes, each constructed at a site of its own.
	function apart(kind, count) {
		const id = kind + 'apart', [P, Q, R, S] = live[id] ||= Array.from({ length: 4 }, (_, k) => kinds[kind](k));
		let h = 0;
		for (let i = 0; i < count; i += 4) {
			for (const o of [new P(i), new Q(i + 1), new R(i + 2), new S(i + 3)]) h = (h * 31 + (o.a | 0) + (o.b | 0)) | 0;
		}
		return h;
	}
	// A parent made anew every per constructions.
	function fresh(kind, count, per) {
		let h = 0, F;
		for (let i = 0; i < count; i++) {
			if (i % per === 0) F = kinds[kind](i);
			const o = new F(i);
			h = (h * 31 + o.a + o.b) | 0;
		}
		return h;
	}
	// The parent replaced: by ones that construct, by none and by what is no
	// constructor.
	const parents = [A, Z, null, () => 1, N, Math.max, A, {}, Object, new Proxy(Z, {}), Z.bind(null), captures(3), captures(4)];
	class Moved extends A { constructor(x) { super(x); this.m = 1 } }
	function moved(count, per) {
		let h = 0;
		for (let i = 0; i < count; i++) {
			if (i % per === 0) Object.setPrototypeOf(Moved, parents[i / per % parents.length]);
			let s;
			try { s = show(new Moved(i)) } catch (e) { s = e.name + e.message }
			for (let j = 0; j < s.length; j++) h = (h * 31 + s.charCodeAt(j)) | 0;
		}
		return h;
	}
	// The class a skipped parent extends replaced.
	class Skipped extends A { }
	class OverSkipped extends Skipped { constructor(x) { super(x); this.o = 1 } }
	function skipped(count, per) {
		let s = '', n = 0;
		for (let i = 0; i < count; i++) {
			if (i % per === 0) Object.setPrototypeOf(Skipped, n++ & 1 ? Plain : A);
			const t = Object.keys(new OverSkipped(i)).join('');
			if (!s.endsWith(t)) s += ' ' + t;
		}
		return s;
	}
	// A parent that replaces itself while it runs.
	class Changes { constructor(x) { this.c = x; if (x % 2 === 0) Object.setPrototypeOf(Changed, Z) } }
	class Changed extends Changes { constructor(x) { super(x); if (x % 3 === 0) Object.setPrototypeOf(Changed, Changes) } }
	function changed(count) {
		let h = 0;
		for (let i = 0; i < count; i++) { const o = new Changed(i); h = (h * 31 + (o.c | 0) + (o.z | 0)) | 0 }
		return h;
	}
	// A second super(), after one that returned, by classes of one code over
	// parents of two.
	const twice = B => class extends B { constructor(x) { super(x); if (x % 7 === 0) super(x + 1); this.b = 1 } };
	const Twices = [twice(A), twice(Z), twice(A)];
	function second(count) {
		let errors = '', n = 0;
		for (let i = 0; i < count; i++) try { new Twices[i % 3](i); n++ } catch (e) { if (!errors.includes(e.name)) errors += e.name }
		return errors + n;
	}
`

var (
	superParentsKinds = []string{"one", "captured", "coded", "mixed", "back", "byDefault"}
	superParentsLive  = []int{1, 2, 4, 5, 13}
)

// superParentsMake is what superParentsSetup's run constructs at, a site of
// its own for each kind and number of classes, and coded, parents of codes
// of their own.
func superParentsMake() string {
	var b strings.Builder
	b.WriteString("const coded = [")
	for k := range 13 {
		fmt.Fprintf(&b, "class { constructor(x) { this.a = x; this.p%[1]d = %[1]d } },", k)
	}
	b.WriteString("], sites = {")
	for _, kind := range superParentsKinds {
		for _, n := range superParentsLive {
			fmt.Fprintf(&b, `%s%d(Fs, count) {
				let h = 0, last;
				for (let i = 0; i < count; i++) {
					const F = Fs[i %% Fs.length];
					last = new F(i);
					if (!(last instanceof F) && last.r === undefined) return "not of F";
					if (i %% 7 === 0) { const s = show(last); for (let j = 0; j < s.length; j++) h = (h * 31 + s.charCodeAt(j)) | 0 }
				}
				return h + show(last);
			},`, kind, n)
		}
	}
	b.WriteString("};")
	return b.String()
}

func superParentsRounds() []string {
	var rounds []string
	for range 2 {
		for _, kind := range superParentsKinds {
			for _, n := range superParentsLive {
				rounds = append(rounds, fmt.Sprintf(`run('%s', %d, 300)`, kind, n))
			}
			rounds = append(rounds, fmt.Sprintf(`apart('%s', 300)`, kind))
		}
		rounds = append(rounds, `fresh('one', 600, 20)`, `fresh('captured', 600, 20)`, `fresh('captured', 100, 1)`, `fresh('byDefault', 600, 20)`,
			`moved(1300, 50)`, `moved(300, 1)`, `skipped(600, 100)`, `changed(300)`, `second(300)`)
	}
	return rounds
}

// superParentsExact are a few of superParentsRounds' answers, Node's.
var superParentsExact = []struct{ round, want string }{
	{`skipped(600, 100)`, " ao aqo ao aqo ao aqo"},
	{`second(300)`, "ReferenceError257"},
	{`run('mixed', 13, 13).slice(-11)`, "a5,b24"},
	{`run('coded', 4, 4).slice(-12)`, "a3,p33,b6"},
}

// A super() native code makes constructs with the prototype of the class
// whose constructor runs, whichever closure of its code that is, checked by
// the object or by the code it runs: classes of one code over parents of
// one code, of codes of their own, of every kind of constructor, made anew
// and by turns; the parent replaced between constructions and by the parent
// itself; and a second super(). Every answer is the interpreter's.
func TestJITSuperParents(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	for _, marking := range []bool{false, true} {
		for _, stress := range []jitStressConfig{{}, {threshold: true, budget: 3, deopt: 7}} {
			t.Run(fmt.Sprintf("marking=%v/deopt=%d", marking, stress.deopt), func(t *testing.T) {
				t.Parallel()
				if marking {
					jitMarkingForTest(t)
				}
				r := jitAgreesForTestWith(t, stress, superParentsSetup, superParentsRounds()...)
				for _, c := range superParentsExact {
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

// jitSuperParentCalls is how many native calls the parents of
// superParentsSetup's Der have had.
func jitSuperParentCalls(r *Runtime) (n uint64) {
	for k, x := range r.jit.regLearned {
		if fn := k.Value(); fn != nil && fn.Name != "Der" && (fn.Kind == bytecode.KindConstructor || fn.Name == "Plain") {
			n += jitDerivedCalls(x)
		}
	}
	return n
}

// jitSuperLeft is how often the code of Der, superParentsSetup's class, was
// left for Go: its calls of Go, those it made as a native callee, and its
// exits; 0 before it has any.
func jitSuperLeft(r *Runtime) uint64 {
	for k, x := range r.jit.regLearned {
		if fn := k.Value(); fn != nil && fn.Name == "Der" {
			s := &x.ssaStats
			return s.goCalls + s.nestedGoCalls + s.calleeGoCalls + s.hosts + s.guards
		}
	}
	return 0
}

// The super() of classes of one code, each constructed at a site of its own,
// is a native call of each one's parent: up to jitCallTargets parents of
// codes of their own, or of one code. Compiled for one class, the code had
// left at every other's super(), and was judged slow for it.
func TestJITSuperOfLiveClasses(t *testing.T) {
	// Serial: counts exits and calls of Go.
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	for _, marking := range []bool{false, true} {
		for _, c := range []struct {
			round  string
			native uint64 // native calls of the parents, at the least
		}{
			{`apart('one', 2000)`, 15900}, {`apart('coded', 2000)`, 15900}, {`apart('captured', 2000)`, 15900}, {`apart('mixed', 2000)`, 15900},
			{`apart('byDefault', 2000)`, 0}, {`run('one', 13, 2000)`, 0}, {`run('captured', 13, 2000)`, 0}, {`fresh('captured', 2000, 100)`, 0},
		} {
			if marking {
				jitMarkingForTest(t)
			}
			r := jitRuntimeForTest(t, Config{JIT: true})
			r.jitStress = jitStressConfig{}
			if _, err := r.Run(compileForTest(t, superParentsSetup)); err != nil {
				t.Fatal(err)
			}
			var left uint64
			for range 8 {
				before := jitSuperLeft(r)
				if _, err := r.Run(compileForTest(t, c.round)); err != nil {
					t.Fatal(err)
				}
				// A compile meanwhile counts afresh.
				if left = jitSuperLeft(r); left >= before {
					left -= before
				}
			}
			if left != 0 {
				t.Errorf("marking=%v, %s: the last 2000 constructions left the class's code %d times", marking, c.round, left)
			}
			if n := jitSuperParentCalls(r); n < c.native {
				t.Errorf("marking=%v, %s: %d of 16000 parents were native calls, want %d at least", marking, c.round, n, c.native)
			}
		}
	}
}

// A super() that has met more parents than it can hold is Go's at each of
// the others and learns nothing more: Go asks nothing of what the class's
// function learned for one no super() learned, and makes the class's frame
// with no allocation, its this in the runtime's cell for the frame's depth
// and the arguments on the stack. Each construction had looked the
// function up and made a binding and a slice.
func TestJITSuperMissedCosts(t *testing.T) {
	// Serial: counts allocations.
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	r := jitRuntimeForTest(t, Config{JIT: true})
	r.jitStress = jitStressConfig{}
	setup := superParentsSetup + `
		const Missed = Array.from({ length: 13 }, (_, k) => kinds.coded(k));
		function missed(count) { let s = 0; for (let i = 0; i < count; i++) s += new Missed[i % 13](i).b; return s }
		for (let i = 0; i < 8; i++) missed(3000)`
	if _, err := r.Run(compileForTest(t, setup)); err != nil {
		t.Fatal(err)
	}
	var der jitKey
	learned := 0
	for k, l := range r.jit.regLearned {
		if fn := k.Value(); fn != nil && fn.Name == "Der" {
			der = k
			for i := range l.nativeCalls {
				if l.nativeCalls[i].super {
					learned++
				}
			}
		}
	}
	if learned != jitCallTargets {
		countFatalf(t, "the super() learned %d parents, want %d", learned, jitCallTargets)
	}
	round := compileForTest(t, `''+missed(13000)`)
	defer holdCollectorNow(t)()
	// Gone from the runtime's table, what the function learned is put back by
	// the first that looks it up there.
	l := r.jit.regLearned[der]
	delete(r.jit.regLearned, der)
	left := l.ssaStats.goCalls + l.ssaStats.nestedGoCalls + l.ssaStats.calleeGoCalls
	// Go's alone: what a call of Go allocates, its binding and its slice; the
	// objects the script makes are the engine's.
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	v, err := r.Run(round)
	runtime.ReadMemStats(&after)
	if err != nil || r.strGo(v.String()) != "84571500" {
		t.Fatalf("missed(13000) = %v, %v, want 84571500", v, err)
	}
	if n := l.ssaStats.goCalls + l.ssaStats.nestedGoCalls + l.ssaStats.calleeGoCalls - left; n < 8900 {
		countErrorf(t, "%d calls of Go of the class's code, want the 9,000 of the super()'s other parents", n)
	}
	if r.jit.regLearned[der] != nil {
		t.Error("what the class's function learned was looked up")
	}
	r.jit.regLearned[der] = l
	if n := after.Mallocs - before.Mallocs; n > 14500 {
		countErrorf(t, "%d allocations for 13,000 objects, want 14,500 at most", n)
	}
}

// Classes of one code over classes of one code, each super() past what it
// can hold: Go makes the frames of both levels at once, each with a this of
// its own, and of constructors that keep theirs past the frame -- an arrow
// that has it, made after super() -- one that is not the runtime's. What
// parents throw, a super() made again after it, and a collection at each
// turn change nothing.
func TestJITSuperMissedLevels(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	const setup = `
		const bases = [` + `
			class { constructor(x) { this.a = x } }, class { constructor(x) { this.a = x; this.b = 1 } }, class { constructor(x) { this.c = x } },
			class { constructor(x) { if (x % 5 === 0) throw new Error('t' + x); this.a = x } }, class { f = 1; constructor(x) { this.d = x } },
			function (x) { this.a = -x }, class { constructor(x) { this.e = [x] } }, class extends Object { constructor(x) { super(); this.g = x } },
			class { constructor(x) { if (x % 4 === 1) return { r: x }; this.h = x } },
		];
		const inner = B => class extends B { constructor(x) { super(x + 1); this.i = x } };
		const outer = B => class extends B { constructor(x) { super(x + 1); this.o = x } };
		const keeps = B => class extends B { constructor(x) { super(x + 1); this.self = () => this } };
		const again = B => class extends B { constructor(x) { try { super(x) } catch (e) { super(x + 1); this.t = e.message } this.n = x } };
		const chains = {
			two: B => outer(inner(B)), kept: B => outer(keeps(inner(B))), again: B => outer(again(inner(B))), deep: B => inner(outer(inner(outer(B)))),
		};
		const sites = {
			two(Fs, n, h) { for (let i = 0; i < n; i++) h = add(h, () => new Fs[i % 9](i)); return h },
			kept(Fs, n, h) { for (let i = 0; i < n; i++) h = add(h, () => new Fs[i % 9](i)); return h },
			again(Fs, n, h) { for (let i = 0; i < n; i++) h = add(h, () => new Fs[i % 9](i)); return h },
			deep(Fs, n, h) { for (let i = 0; i < n; i++) h = add(h, () => new Fs[i % 9](i)); return h },
		};
		const live = {};
		function add(h, f) {
			let s;
			try { const o = f(); s = Object.keys(o).map(k => k + (k === 'self' ? o.self() === o : o[k])).join() } catch (e) { s = e.message }
			for (let j = 0; j < s.length; j++) h = (h * 31 + s.charCodeAt(j)) | 0;
			return h;
		}
		const run = (kind, n) => sites[kind](live[kind] ||= bases.map(chains[kind]), n, 7);
	`
	var rounds []string
	for range 6 {
		rounds = append(rounds, `run('two', 700)`, `run('kept', 700)`, `run('again', 700)`, `run('deep', 700)`)
	}
	for _, marking := range jitMarkingModes() {
		for _, stress := range []jitStressConfig{{}, {threshold: true, budget: 3, deopt: 7}} {
			t.Run(fmt.Sprintf("marking=%v/deopt=%d", marking, stress.deopt), func(t *testing.T) {
				t.Parallel()
				if marking {
					jitMarkingForTest(t)
				}
				jitAgreesForTestWith(t, stress, setup, rounds...)
			})
		}
	}
}
