//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import "testing"

// TestJITCallStatesPastGenerators runs functions that step a generator at a
// site that met generators of several functions, then make a native call
// that Go writes their frame at: its callee throws into their handler, or
// ends what their code depends on, a constant global or a prototype's
// method, so that it returns to the code's lazy exit. Such a site's call is
// laid once for each generator function, each with a state of its own. Go
// writes every register of the frame from the state of the call it is at,
// whichever was laid last: a register the state lacks keeps what an older
// frame left. A generator that throws in its step leaves by the step's own
// call.
func TestJITCallStatesPastGenerators(t *testing.T) {
	t.Parallel()
	const prelude = `
		function* g1(n) { yield n; yield 1 }
		function* g2(n) { yield n * 2; yield 7 }
		function* g3(n) { let a = n + 1; yield a; yield a * 2 }
		var gens = [g1, g2, g3]
		// Every answer of body compared, body made anew in each round and
		// leaving at each hundredth turn past the thousandth. Were states
		// cut short, a throw past a next would give a wrong answer in every
		// mode with the JIT, body being compiled by turn 899.
		function check(sites, step, leave, call, answer) {
			for (let round = 0; round < 2; round++) {
				const src = "var G$ = 1; function P$() {} P$.prototype.m = function () { return 1 };" +
					"function callee$(k, on) { let s = 0; for (let i = 0; i < 3; i++) s += i * k; if (on) { " + leave + " } return s }" +
					"(function (it, o, k, on, a, b) { const x = a * 3 + 1, y = b + 'y', z = a - k; let t = 0; " + step +
					" let c = 0; " + call + "; return x + '|' + y + '|' + z + '|' + t + '|' + c })"
				const f = (0, eval)(src.replaceAll("$", round)), o = (0, eval)("new P" + round)
				for (let k = 0; k < 2000; k++) {
					const a = k & 15, b = "b" + (k & 7), on = k > 1000 && k % 100 == 99, j = k % sites
					const got = f(gens[j](k), o, k, on, a, b)
					const t = j == 0 ? k + 1 : j == 1 ? k * 2 + 7 : k * 3 + 3
					const want = (a * 3 + 1) + "|" + b + "y|" + (a - k) + "|" + t + "|" + answer(k, on)
					if (got !== want) return "round " + round + ", turn " + k + ": " + got + ", want " + want
				}
			}
			return ""
		}
		// The generators' own throws, in a step in the function's handler.
		var boom = 0
		function* t1(n) { yield n; if (boom) throw new RangeError("t"); yield 1 }
		function* t2(n) { yield n * 2; if (boom) throw new RangeError("t"); yield 7 }
		function* t3(n) { let a = n + 1; yield a; if (boom) throw new RangeError("t"); yield a * 2 }
		var throwing = [t1, t2, t3]
		// The turns are a script's own loop, whose code has the function
		// called and not inlined. Were states cut short, every mode with the
		// JIT would answer wrongly by turn 1299.
		function checkThrows(sites, step) {
			for (let round = 0; round < 2; round++) {
				const got = (0, eval)("{ const f = (function (it, k, a, b) { const x = a * 3 + 1, y = b + 'y', z = a - k; let t = " + round + ", c = 0; try { " + step +
					" } catch (e) { c = 'E' } return x + '|' + y + '|' + z + '|' + c }); let bad = ''; for (let k = 0; k < 2000 && !bad; k++) {" +
					"const a = k & 15, b = 'b' + (k & 7), on = k % 100 == 99, it = throwing[k % " + sites + "](k); boom = on; const got = f(it, k, a, b); boom = 0;" +
					"const want = (a * 3 + 1) + '|' + b + 'y|' + (a - k) + '|' + (on ? 'E' : 0); if (got !== want) bad = 'turn ' + k + ': ' + got + ', want ' + want } bad }")
				if (got) return "round " + round + ", " + got
			}
			return ""
		}
		var steps = ["t += it.next().value; t += it.next().value;", "for (const v of it) t += v;", "{ const [p, q] = it; t += p + q }"]
		var leaves = [
			["throw new RangeError('t')", "try { c = callee$(k, on) } catch (e) { c = e.name }", (k, on) => on ? "RangeError" : 3 * k],
			["G$ = k", "c = callee$(k, on) + (G$ > 1 ? 1 : 0)", (k) => 3 * k + (k >= 1099 ? 1 : 0)],
			["P$.prototype.m = function () { return k > 0 ? 2 : 3 }", "c = o.m() - o.m() + callee$(k, on) + o.m()", (k) => 3 * k + (k >= 1099 ? 2 : 1)],
		]`
	for _, m := range []struct {
		name   string
		cfg    Config
		stress jitStressConfig
	}{
		{"handlers", Config{}.withNative(true), jitStressConfig{}},
		{"table", Config{}.withNative(false), jitStressConfig{}},
		{"jit", Config{JIT: true}.withNative(true), jitStressConfig{}},
		{"jit, table", Config{JIT: true}.withNative(false), jitStressConfig{}},
		{"jit, background", Config{JIT: true}.withNative(true), jitStressConfig{background: true, checks: 40}},
		{"jit, no baseline", Config{JIT: true, JITNoBaseline: true}.withNative(true), jitStressConfig{}},
		{"jit, threshold", Config{JIT: true}.withNative(true), jitStressConfig{threshold: true}},
		{"jit, threshold, budget, deopt", Config{JIT: true}.withNative(true), jitStressConfig{threshold: true, budget: 3, deopt: 7}},
	} {
		t.Run(m.name, func(t *testing.T) {
			t.Parallel()
			r := newTestRuntime(t, m.cfg)
			defer r.Close()
			r.SetEvaluator(captureEvaluator)
			r.jitStress = m.stress
			r.SetJITBackground(m.name == "jit, background")
			do := func(src string) Value {
				t.Helper()
				v, err := r.Run(compileForTest(t, src))
				if err != nil {
					t.Fatal(err)
				}
				return v
			}
			do(prelude)
			for _, sites := range []string{"2", "3"} {
				for i, step := range []string{"next", "for...of", "destructuring"} {
					if got := r.strGo(do("checkThrows(" + sites + ", steps[" + string(rune('0'+i)) + "])").String()); got != "" {
						t.Errorf("%s of %s functions' generators, one of which throws: %s", step, sites, got)
					}
					for j, leave := range []string{"a throw", "a global's second value", "a prototype's new method"} {
						is, js := string(rune('0'+i)), string(rune('0'+j))
						if got := r.strGo(do("check(" + sites + ", steps[" + is + "], leaves[" + js + "][0], leaves[" + js + "][1], leaves[" + js + "][2])").String()); got != "" {
							t.Errorf("%s of %s functions' generators, then %s: %s", step, sites, leave, got)
						}
					}
				}
			}
		})
	}
}
