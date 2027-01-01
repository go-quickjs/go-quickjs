//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"strings"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/jit/ssa"
)

// TestJITStringBuilderKeepsEarlierStrings checks that a string kept from
// before an append of a loop's string builder (ssa's stringBuilders, whose
// appends grow it in place) is the string it was: one name for it in the
// builder's web, assigned on some turns alone, was taken for a string of
// its own, and grew with every append after it. It is kept for a value
// after the loop, by an exit's frame alone, an inlined callee's too, by a
// handler's, in a closure's binding, beside a second builder that starts
// from the first, and across an inner loop.
func TestJITStringBuilderKeepsEarlierStrings(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	jitShapesForTest(t, `
const L = "yyyyyyyyyyyyyyyyyyyyyyyyy", P = i => "x" + (100000 + i), rep = (i, n) => P(i) + L.repeat(n);
let boom = (j, i) => { if (j === 4) throw i };
shape("kept", i => { let s = P(i), t; for (let j = 0; j < 6; j++) { if (j === 3) t = s; s += L } return t + "," + s }, i => rep(i, 3) + "," + rep(i, 6));
shape("length", i => { let s = P(i), t; for (let j = 0; j < 6; j++) { if (j === 3) t = s; s += L } return t.length }, i => rep(i, 3).length);
shape("max", i => { let s = P(i), t = ""; for (let j = 0; j < 6; j++) { if (j < 4 && s.length > t.length) t = s; s += L } return t }, i => rep(i, 3));
shape("before", i => { let s = P(i), t, u; for (let j = 0; j < 6; j++) { u = t; t = s; s += L } return u + "," + t }, i => rep(i, 4) + "," + rep(i, 5));
shape("exit", i => { let s = P(i), t; for (let j = 0; j < 6; j++) { if (j === 3) t = s; s += L } if (i === last) return t + "!"; return s }, i => i === last ? rep(i, 3) + "!" : rep(i, 6));
shape("loopexit", i => { let s = P(i), t; for (let j = 0; j < 6; j++) { if (j === 3) t = s; s += L; if (j === 5 && i === last) return t + "!" } return s }, i => i === last ? rep(i, 3) + "!" : rep(i, 6));
function build(i, n) { let s = P(i), t; for (let j = 0; j < n; j++) { if (j === 3) t = s; s += L } if (i === last) return t + "!"; return s }
shape("inlined", i => build(i, 6) + ".", i => (i === last ? rep(i, 3) + "!" : rep(i, 6)) + ".");
shape("handler", i => { let s = P(i), t; try { for (let j = 0; j < 6; j++) { if (j === 3) t = s; s += L; boom(j, i) } } catch (e) { return t + e } }, i => rep(i, 3) + i);
shape("handlerlast", i => { let s = P(i), t; try { for (let j = 0; j < 6; j++) { if (j === 3) t = s; s += L; if (j === 5 && i === last) null.x } } catch (e) { return t } return s }, i => i === last ? rep(i, 3) : rep(i, 6));
shape("captured", i => { let s = P(i), t; const get = () => t; for (let j = 0; j < 6; j++) { if (j === 3) t = s; s += L } return get() }, i => rep(i, 3));
shape("twobuilders", i => { let s = P(i), u = ""; for (let j = 0; j < 6; j++) { if (j === 2) u = s; s += L; u += "z" } return s + "," + u }, i => rep(i, 6) + "," + rep(i, 2) + "zzzz");
shape("startsfrom", i => { let s = P(i); for (let j = 0; j < 3; j++) s += L; let u = s; for (let j = 0; j < 3; j++) { s += L; u += "z" } return s + "," + u }, i => rep(i, 6) + "," + rep(i, 3) + "zzz");
shape("nested", i => { let s = P(i), t; for (let k = 0; k < 3; k++) { if (k === 1) t = s; for (let j = 0; j < 3; j++) s += L } return t + "," + s }, i => rep(i, 3) + "," + rep(i, 9));
shape("nestedinner", i => { let s = P(i), t; for (let k = 0; k < 3; k++) for (let j = 0; j < 3; j++) { if (k === 1 && j === 1) t = s; s += L } return t + "," + s }, i => rep(i, 4) + "," + rep(i, 9));
shape("elem", i => { let s = P(i); const a = []; for (let j = 0; j < 6; j++) { if (j === 3) a[0] = s; s += L } return a[0] }, i => rep(i, 3));
`)
}

// linearBuildersSource is n strings each appended to once a turn of one
// loop: n webs of a string builder, in a function whose states each name
// the n strings.
func linearBuildersSource(name string, n int) string {
	var b strings.Builder
	fmt.Fprintf(&b, "function %s(a, rounds, x) {\n", name)
	for i := range n {
		fmt.Fprintf(&b, "var s%d = '';\n", i)
	}
	b.WriteString("for (var r = 0; r < rounds; r++) {\n")
	for i := range n {
		fmt.Fprintf(&b, "s%d += x;\n", i)
	}
	b.WriteString("}\nvar t = 0;\n")
	for i := range n {
		fmt.Fprintf(&b, "t += s%d.length;\n", i)
	}
	b.WriteString("return t;\n}\n")
	return b.String()
}

// linearBuilderLoopsSource is n loops, one after another, that each build a
// string.
func linearBuilderLoopsSource(name string, n int) string {
	var b strings.Builder
	fmt.Fprintf(&b, "function %s(a, rounds, x) {\nvar t = 0;\n", name)
	for i := range n {
		fmt.Fprintf(&b, "var s%d = ''; for (var r = 0; r < rounds; r++) s%d += x; t += s%d.length;\n", i, i, i)
	}
	b.WriteString("return t;\n}\n")
	return b.String()
}

// linearBuilderNamesSource is a loop that appends to one string n times a
// turn, before each of which another name may take the string from before
// it: one web, n of whose phis are taken out of it (ssa's appendsLast).
func linearBuilderNamesSource(name string, n int) string {
	var b strings.Builder
	fmt.Fprintf(&b, "function %s(a, rounds, x) {\nvar s = '';\n", name)
	for i := range n {
		fmt.Fprintf(&b, "var t%d = '';\n", i)
	}
	b.WriteString("for (var r = 0; r < rounds; r++) {\n")
	for i := range n {
		fmt.Fprintf(&b, "if (r & %d) t%d = s;\ns += x;\n", i%7+1, i)
	}
	b.WriteString("}\nvar t = s.length;\n")
	for i := range n {
		fmt.Fprintf(&b, "t += t%d.length;\n", i)
	}
	b.WriteString("return t;\n}\n")
	return b.String()
}

// The string builders' work (ssa's stringBuilders, Func's BuilderSteps)
// grows as the function does. Where a string's uses are had been found for
// each string by a walk over the whole function and every slot of its
// states: n strings built in one loop took seven times the steps for twice
// the strings, and n loops one after another four times. Each is at most
// three times now, twice and what the trees of the states' slots add; and
// for n names that each keep an earlier string of one builder, whose every
// block's states name them all, the steps at a block are no more than the
// names and thirty. Every addition is an append still.
func TestJITStringBuildersLinear(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	for _, sh := range []struct {
		name  string
		src   func(string, int) string
		sizes [3]int
		names bool
	}{
		{"builders", linearBuildersSource, [3]int{100, 200, 400}, false},
		{"loops", linearBuilderLoopsSource, [3]int{100, 200, 400}, false},
		{"names", linearBuilderNamesSource, [3]int{25, 50, 100}, true},
	} {
		t.Run(sh.name, func(t *testing.T) {
			t.Parallel()
			var steps [3]int
			for k, n := range sh.sizes {
				name := fmt.Sprintf("%s%d", sh.name, n)
				r := linearRuntime(t, sh.src(name, n))
				linearFirstCall(r, name, linearElemListsArgs(r), true)
				fn, _ := r.GetProp(Obj(r.Global()), r.Intern(name))
				cl := r.objFn(fn.Object()).closure
				e := r.jit.regCache[r.jitRegKeyOf(cl)]
				if e == nil || e.p == nil {
					t.Fatalf("%s: not lowered", name)
				}
				f, err := ssa.BuildWith(e.p, r.jitRegFeedbackFor(cl, e.p))
				if err != nil {
					t.Fatal(err)
				}
				jitRegShape(f, e.p, cl, cl.reg)
				ssa.Optimize(f)
				appends := 0
				for _, b := range f.Blocks {
					for _, v := range b.Values {
						if v.Op == ssa.OpCall && len(v.Calls()) == 1 && v.Calls()[0].Go == ssa.GoAppend {
							appends++
						}
					}
				}
				if appends != n {
					t.Errorf("%s: %d appends, want %d", name, appends, n)
				}
				steps[k] = f.BuilderSteps
				t.Logf("%s: %d steps, %d blocks", name, steps[k], len(f.Blocks))
				if most := len(f.Blocks) * (n + 30); sh.names && steps[k] > most {
					t.Errorf("%s: %d steps, at most %d for its %d blocks", name, steps[k], most, len(f.Blocks))
				}
			}
			for k := 1; k < len(steps) && !sh.names; k++ {
				if steps[k] > 3*steps[k-1] {
					t.Errorf("%d strings took %d steps, %d took %d", sh.sizes[k-1], steps[k-1], sh.sizes[k], steps[k])
				}
			}
		})
	}
}

// jitShapesForTest runs the shapes that setup's shape(name, f, want) names,
// each a function of a turn's number, 200 turns each -- the last, whose
// number is the script's last, one none before took the way of -- in an
// interpreter and with the JIT, both tiers and the optimizing tier alone,
// and fails for each turn whose answer is not want's.
func jitShapesForTest(t *testing.T, setup string) {
	t.Helper()
	const run = `
const last = 199;
let shapes = [];
function shape(name, f, want) { shapes.push([name, f, want]) }
` + "%s" + `
let out = [];
for (const [name, f, want] of shapes) {
	let bad = 0, first = "";
	for (let i = 0; i <= last; i++) {
		let got;
		try { got = f(i) } catch (e) { got = String(e) }
		if (got !== want(i) && !bad++) first = i + ": " + got + ", not " + want(i);
	}
	if (bad) out.push(name + ": " + bad + " wrong, first " + first);
}
out.join("\n");
`
	src := fmt.Sprintf(run, setup)
	for _, c := range []struct {
		name            string
		jit, noBaseline bool
		stress          jitStressConfig
	}{
		{name: "interpreter"},
		{name: "jit", jit: true},
		{name: "optimizing", jit: true, noBaseline: true},
		{name: "stress", jit: true, stress: jitStressConfig{threshold: true}},
		{name: "exits", jit: true, stress: jitStressConfig{threshold: true, budget: 3, deopt: 7}},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			if c.noBaseline {
				jitTestSwitch(t, func(jc *jitTestConfig) { jc.noBaseline = true })
			}
			var r *Runtime
			if c.jit {
				r = jitRuntimeForTest(t, Config{JIT: true})
				r.jitCallThreshold, r.jitICThreshold = jitInvocationsForFeedback, jitInvocationsForFeedback
				r.jitStress = c.stress
			} else {
				r = newTestRuntime(t, Config{})
				t.Cleanup(func() { r.Close(); r.ReleaseClosed() })
			}
			v, err := r.Run(compileForTest(t, src))
			if err != nil {
				t.Fatal(err)
			}
			if got := r.strGo(v.String()); got != "" {
				t.Error(got)
			}
			if c.jit && r.JITStats().SSAEntries == 0 {
				t.Error("no native entry")
			}
		})
	}
}
