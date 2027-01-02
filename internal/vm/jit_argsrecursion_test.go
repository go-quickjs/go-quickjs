//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"testing"
)

// argsRecursionSetup is EarleyBoyer's shape: lst and app read their
// arguments -- lst through `var a = arguments`, a's length and elements
// read as an object's, app by index and count -- and tree makes, at each
// level of its recursion, a closure that calls them, called natively from
// deeper in the recursion while its outer runs are in its code.
const argsRecursionSetup = `
	function lst() { var a = arguments; var r = 0; for (var i = a.length - 1; i >= 0; i--) r += a[i]; return r }
	function app() { if (arguments.length === 0) return 0; var r = arguments[arguments.length - 1]; for (var i = arguments.length - 2; i >= 0; i--) r += arguments[i]; return r }
	function tree(d) {
		if (d === 0) return lst(1, 2, 3)
		const step = function (k) { let s = 0; for (let i = 0; i < 2; i++) s += app(k, i) + lst(k); return s }
		return step(d) + tree(d - 1) + step(d)
	}
	function run(n) { let s = 0; for (let i = 0; i < n; i++) s += tree(12); return s }`

// Neither an arguments object's length and elements, nor a recursion's
// calls of Go, leave native code at every call:
//   - a.length of an object that is no array, once its speculation has
//     failed, is Go's read from native code (ssa.GoHost); and at an exit Go
//     reads it, and an element by a local's key, and goes on natively;
//   - a[i] of an arguments object that aliases nothing is Go's read from
//     native code (jitKeyedClass, ssa.GoIndex), as an ordinary object's;
//   - a call of Go leaves code due to be compiled again only where the
//     compile can be made then (jitRegCompileDueNow): step's, called natively
//     from deeper in its own recursion, had left at each call for a compile
//     refused while those calls were in its code.
//
// EarleyBoyer's sc_list, sc_append and loop3 had so left native code some
// 3,000 times a run, the interpreter finishing over 200 invocations. Each
// mechanism alone undone has this leave 16 to 130 times.
func TestJITArgumentsInRecursion(t *testing.T) {
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	defer holdCollectorNow(t)()
	both := jitBothForTest(t, argsRecursionSetup)
	for range 30 {
		both.agree(t, `run(20)`)
	}
	// A few, each speculation's first failure: lst's and app's code too,
	// native callees of their own.
	if s := both.jit.jit; s.interpreted > 8 || s.hosts > 8 {
		t.Errorf("finished in the interpreter %d times, left for Go %d times", s.interpreted, s.hosts)
	}
	jitAgreesForTest(t, argsRecursionSetup, `run(2)`, `run(5)`)
}

// TestJITRecursiveWindow keeps the caller's arguments live as it writes
// each callee's window. Vary the argument area on successive levels and
// leave native code at the bottom with all the frames still on the stack.
func TestJITRecursiveWindow(t *testing.T) {
	t.Parallel()
	both := jitBothForTest(t, `
			function descend(n, x) {
			let saved = arguments[arguments.length - 1]
			if (!n) return x.value()
			let y = n & 1 ? descend(n-1, x, 7, n) : descend(n-1, x, n)
			return y + saved + arguments.length
			}
			let x = {value() {return 1}}
			function run() { return descend(41, x, 3) }
	`)
	for range 150 {
		both.script(t, "run()")
	}
	jitNativeForTest(t, both.jit, "descend")
	both.agree(t, "run()")
	both.script(t, "x.value = function() {return 5}")
	both.agree(t, "run()")
	both.script(t, "x.value = function() {throw new TypeError('bottom')}")
	both.agree(t, "run()")
	both.script(t, "x.value = function() {return 7}")
	both.agree(t, "run()")
}
