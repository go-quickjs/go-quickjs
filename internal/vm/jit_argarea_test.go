//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import "testing"

// argAreaSetup calls code that keeps its arguments (ssa.Func's FrameArgs)
// with more arguments than it has formals, every way into it: a native
// call, a call in tail position, a construction, a method call, Go's call
// of it from the interpreter's frames, and f.apply(x, arguments); its
// reads of the arguments object, a rest parameter and arguments[i] from
// the frame's argument area (mir's argsEntry), a throw from below it and
// an exit below it, where o's shape changes.
const argAreaSetup = `
var o = { v: 1 }, flip = 0
function keep(a, b) {
	var s = arguments.length * 1000
	for (var i = 0; i < arguments.length; i++) s += arguments[i] * (i + 1)
	if (a === 7) throw new Error("t" + s)
	return s + o.v
}
function rest(a, ...r) { return a + r.length * 100 + (r[2] | 0) }
function K(a) { this.n = arguments.length + a }
function viaApply() { return keep.apply(null, arguments) }
function tail(n) { "use strict"; return keep(n, 2, 3, 4, 5, 6, 7) }
function below(n) { return keep(n, 1, 2, 3, 4) + 1 }
function run(n) {
	var t = 0
	for (var i = 0; i < n; i++) {
		if (i === n >> 1) o = flip++ & 1 ? { v: 2 } : { w: 0, v: 3 }
		t += keep(i, 2, 3, 4, 5) + keep(i) + rest(i, 1, 2, 3, 4, 5) + new K(i, 9, 9).n + viaApply(i, 8, 9, 10) + tail(i) + below(i)
		try { t += keep(7, 1, 2, 3) } catch (e) { t += e.message.length }
	}
	return t
}
`

// TestJITArgumentArea: code that keeps its arguments, called with more
// than its formals every way in, gives the interpreter's answers, natively
// and through Go, idle and marking, under the JIT's stress (a compile at
// the first call, budgets and deoptimizations): its arguments come from
// its frame's argument area, past its registers, as its entries lay them.
func TestJITArgumentArea(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	rounds := []string{}
	for range 30 {
		rounds = append(rounds, `run(40)`)
	}
	rounds = append(rounds, `keep(1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 16, 17, 18, 19)`)
	regBothMarking(t, func(t *testing.T) {
		jitAgreesForTest(t, argAreaSetup, rounds...)
		for _, c := range []jitStressConfig{{threshold: true, budget: 3}, {threshold: true, budget: 3, deopt: 7}} {
			jitAgreesForTestWith(t, c, argAreaSetup, rounds...)
		}
	})
}
