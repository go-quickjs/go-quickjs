//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"testing"
)

// Private accessors in every way the JIT runs them (privateAccessorCheck,
// privateAccessorEdgeCheck):
// the optimizing tier's code, compiled at the first call and at its own
// thresholds, on the spot and in the background, over the baseline tier's,
// over the Go handlers, under budgets and forced deoptimizations; native
// code seeing the collector idle and marking.
func TestJITPrivateAccessors(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	for _, m := range []struct {
		name                          string
		baseline, only, goHandlers    bool
		background, ordinaryThreshold bool
		stress                        jitStressConfig
	}{
		{name: "optimized"},
		{name: "ordinary thresholds", ordinaryThreshold: true},
		{name: "baseline first", baseline: true},
		{name: "baseline alone", baseline: true, only: true},
		{name: "Go handlers", goHandlers: true},
		{name: "background", background: true, baseline: true},
		{name: "deoptimized", stress: jitStressConfig{budget: 3, deopt: 7}},
	} {
		for _, marking := range jitMarkingModes() {
			for _, c := range []struct {
				name  string
				check func(*testing.T, *Runtime, int)
			}{{"answers", privateAccessorCheck}, {"edges", privateAccessorEdgeCheck}} {
				t.Run(fmt.Sprintf("%s, %s, marking=%v", m.name, c.name, marking), func(t *testing.T) {
					t.Parallel()
					if m.baseline {
						setTestSwitch(t, func(c *testConfig) {
							c.jit.baselineTier, c.jit.baselineFirst, c.jit.baselineOnly = true, true, m.only
						})
					}
					if marking {
						jitMarkingForTest(t)
					}
					r := newTestRuntime(t, Config{JIT: true}.withNative(!m.goHandlers))
					t.Cleanup(func() { r.Close(); r.ReleaseClosed() })
					jitDefaultsForTest(r)
					r.jitStress = m.stress
					if !m.ordinaryThreshold {
						r.SetJITWarmUp(1, 1)
					}
					r.SetJITBackground(m.background)
					c.check(t, r, 60)
					if r.jit.backendPanics != 0 {
						t.Errorf("%d compiles refused for a backend panic", r.jit.backendPanics)
					}
				})
			}
		}
	}
}

// What a private accessor's read or write asks of Go once its site has
// learned: nothing where its function is one the site met, of a layout it
// met, whether the function is inlined or called; one call where the key is
// another evaluation's of the class than the site's or the layouts are more
// than a site remembers; and native code left for none of them. Each starts
// on a class of its own, whose site first met what warm asks of it.
func TestJITPrivateAccessorCalls(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	const n = 1000
	for _, c := range []struct {
		name, warm, src string
		want            string
		calls           int
	}{
		{"getter", "", "count(A.read, [a], 1000)", "1000", 0},
		{"setter", "", "count(A.write, [a], 1000)", "499500", 0},
		{"getter too large to inline", "", "count(A.big, [a], 1000)", "4000", 0},
		{"getter that may throw", "", "count(A.bad, [a], 1000)", "1000", 0},
		{"setter and getter", "", "count(A.setBad, [a], 1000)", "499500", 0},
		{"static", "", "stats(1000)", "3000", 0},
		{"two layouts", "", "count(A.read, [a, b], 1000)", "1000", 0},
		{"met another layout first", "count(A.read, [b], 1000)", "count(A.read, [a], 1000)", "1000", 0},
		{"another evaluation's", "count(A.read, [a], 1000)", "count(A2.read, [a2], 1000)", "1000", n},
		{"given up", "count(A.read, many, 1000)", "count(A.read, many, 1000)", "1000", n},
	} {
		for _, marking := range jitMarkingModes() {
			t.Run(fmt.Sprintf("%s, marking=%v", c.name, marking), func(t *testing.T) {
				t.Parallel()
				if marking {
					jitMarkingForTest(t)
				}
				calls := 0
				jitTestSwitch(t, func(jc *jitTestConfig) { jc.goCallWork = func() { calls++ } })
				r := jitRuntimeForTest(t, Config{JIT: true})
				r.jitStress.background = false
				run := func(src string) string {
					v, err := r.Run(compileForTest(t, src))
					if err != nil {
						t.Fatal(err)
					}
					return r.strGo(v.String())
				}
				run(privateAccessorSrc + "; var a, a2, b; function fresh() { a = new A(); b = new B(); a2 = new A2(); return '' }; function stats(n) { var c = 0; for (var i = 0; i < n; i++) c += A.stat(3); return c }; ''")
				if c.warm != "" {
					for range 6 {
						run("fresh() + " + c.warm)
					}
				}
				for range 12 {
					run("fresh() + " + c.src)
				}
				run("fresh()")
				calls = 0
				hosts, ran := r.jit.hosts, jitRanForTest(t, r)
				if got := run("'' + " + c.src); got != c.want {
					t.Errorf("%s is %s, want %s", c.src, got, c.want)
				}
				ran()
				// A few more are the call's own, whatever n.
				if calls > c.calls+8 {
					countErrorf(t, "%d calls of Go, want %d", calls, c.calls)
				}
				if left := r.jit.hosts - hosts; left > 4 {
					countErrorf(t, "native code left %d times", left)
				}
			})
		}
	}
}

// A value read from a private field and used after a write of that field is
// the value read, whether native code makes the write or Go does: a write
// Go makes of a private field, or by a private setter, is a store to what
// is live across it (ssa's keepAcrossStores). The write is in the function
// that reads, in one it calls, inlined or too large to be, and by a setter
// of both kinds, or of an object that may be another; the objects are of the layouts the sites met, of more than
// they remember, whose accesses are Go's, of one new at each call, and of
// another evaluation's class; and what is written is an object and a
// number, of which there is no pointer.
func TestJITPrivateWriteKeepsWhatItOverwrites(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	const setup = `
class R { constructor(o) { return o } }
let turn = 0;
function make() {
	return class P extends R {
		#x;
		set #s(w) { this.#x = w }
		set #S(w) { let n = 0; for (let i = 0; i < 2; i++) { n += i; n ^= turn; n = n * 3 + i | 0 } turn = n & 7; this.#x = w }
		get #g() { return this.#x }
		static init(o, w) { o.#x = w; return o }
		static wr(o, w) { o.#x = w }
		static Wr(o, w) { let n = 0; for (let i = 0; i < 2; i++) { n += i; n ^= turn; n = n * 3 + i | 0 } turn = n & 7; o.#x = w }
		static wrs(o, w) { o.#s = w }
		static field(o, w) { const t = o.#x; o.#x = w; return t.v }
		static inlined(o, w) { const t = o.#x; P.wr(o, w); return t.v }
		static called(o, w) { const t = o.#x; P.Wr(o, w); return t.v }
		static setter(o, w) { const t = o.#x; o.#s = w; return t.v }
		static largeSetter(o, w) { const t = o.#x; o.#S = w; return t.v }
		static setterInlined(o, w) { const t = o.#x; P.wrs(o, w); return t.v }
		static getter(o, w) { const t = o.#g; o.#x = w; return t.v }
		static both(o, w) { const t = o.#g; o.#S = w; return t.v }
		static string(o, w) { const t = o.#x; o.#x = w; return t + "." }
		static stringSetter(o, w) { const t = o.#x; o.#S = w; return t + "." }
		static fieldByGo(o, w, q) { const t = o.#x; q.#x = w; return t.v }
		static setterByGo(o, w, q) { const t = o.#x; q.#S = w; return t.v }
		static stringByGo(o, w, q) { const t = o.#x; q.#x = w; return t + "." }
		static twice(o, w) { const t = o.#x; o.#x = w; const u = o.#x; o.#s = t; return t.v + "/" + (u.v ?? u) + "/" + o.#x.v }
	};
}
const P = make(), Q = make(), other = { v: -1 };
let fresh = 0, round = 0;
function shaped(C, name) { const o = {}; o[name] = 1; return new C(o) }
const one = [shaped(P, "a")], many = [], others = [shaped(Q, "a"), one[0]];
for (let i = 0; i < 72; i++) many.push(shaped(P, "m" + i));
function objects(kind) { return kind === "one" ? one : kind === "many" ? many : kind === "new" ? [shaped(P, "n" + fresh++)] : others }
function rounds(name, kind, n, w) {
	let s = "";
	round++;
	const p = P[name], q = Q[name];
	const string = name.startsWith("string"), os = objects(name.endsWith("ByGo") ? "one" : kind);
	for (let i = 0; i < n; i++) {
		const o = os[i % os.length], C = os === others && i % 2 === 0 ? Q : P;
		// The write's object: the read's, or with ByGo often one of many
		// layouts, which only the write's site gives up on.
		const m = many[(i + 24 * round) % 72];
		P.init(m, w);
		C.init(o, string ? "s" + i : { v: i });
		s += (C === P ? p : q)(o, w, i % 3 === 0 || !name.endsWith("ByGo") ? o : m) + ",";
	}
	return s;
}
`
	for _, name := range []string{"field", "inlined", "called", "setter", "largeSetter", "setterInlined", "getter", "both", "string", "stringSetter", "twice",
		"fieldByGo", "setterByGo", "stringByGo"} {
		for _, marking := range jitMarkingModes() {
			t.Run(fmt.Sprintf("%s, marking=%v", name, marking), func(t *testing.T) {
				t.Parallel()
				if marking {
					jitMarkingForTest(t)
				}
				jitTestSwitch(t, func(jc *jitTestConfig) { jc.noBaseline = true })
				_, run := jitTierRuntimeForTest(t, jitInvocationsForFeedback, setup)
				for _, kind := range []string{"one", "new", "others", "many", "one"} {
					for range 6 {
						run(fmt.Sprintf("rounds(%q, %q, 24, other)", name, kind))
						run(fmt.Sprintf("rounds(%q, %q, 24, 7)", name, kind))
					}
				}
			})
		}
	}
}
