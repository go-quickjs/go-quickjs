//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/jit"
)

// builtinWindowSetup's loops call built-ins their sites learned from code
// the JIT compiles, so that native code writes each call's operands to the
// callee's window and Go calls the built-in on them in place
// (abi.GoOpWindow, jitRegBuiltinMade): copyWithin's of one argument and of
// three; a map whose callback recurses and allocates, and a JSON.stringify
// whose getter does -- calls back into script from the built-in, above its
// window, the receiver and the arguments read again after it; a plain
// call of a global built-in; a call of more operands than the context
// holds; and the sites' misses, which read the operands back to the
// context -- a script function, a bound function and another built-in at
// a site that learned one, from the loop's last turns.
const builtinWindowSetup = `
'use strict'
var A = [1, 2, 3, 1], B = [4, 5, 6, 7, 8]
function deep(n, x) { return n === 0 ? {v: x} : deep(n - 1, x + 1) }
function cb(x, i) { return deep(8, x + i).v }
var G = {a: 1, get b() { return deep(6, this.a).v }, c: 'x'}
var enc = encodeURIComponent
var S = 'ab'
function other(k) { return 'o' + k }
var bound = function (k) { return 'b' + k }.bind(null)
function work(n, late) {
	let s = 0, out = ''
	for (let i = 0; i < n; i++) {
		s = (s * 31 + i) | 0; s ^= s >>> 5; s = (s * 31 + 7) | 0; s ^= s >>> 3
		s = (s + A.copyWithin(3).length) | 0
		s = (s + B.copyWithin(4, 0, 1).length) | 0
		const m = B.map(cb)
		s = (s + m[4] + B[0]) | 0
		G.a = i & 7
		const j = JSON.stringify(G)
		s = (s + j.length + G.a) | 0
		s = (s + enc('a b' + (i & 3)).length) | 0
		const w = S.concat(1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, i & 3)
		s = (s + w.length) | 0
		let f = enc
		if (late && i >= n - 3) f = i === n - 1 ? other : i === n - 2 ? bound : String
		out = f(i & 1)
	}
	return s + ':' + out + ':' + B.join() + ':' + A.join()
}
`

// A built-in's call its site learned is made on the callee's window,
// native code having written the operands there, and gives the
// interpreter's results: the built-in calls script above its window and
// the operands are as they were after it, a call of more operands than
// the context holds, and the sites' misses with their operands read back.
// Idle, and while the collector marks, the barrier's and Go's calls'
// routines clobbering what native code may keep in registers.
func TestJITBuiltinCallWindow(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	for _, marking := range []bool{false, true} {
		t.Run(fmt.Sprintf("marking=%v", marking), func(t *testing.T) {
			t.Parallel()
			if marking {
				jitMarkingForTest(t)
				jitClobberStoresForTest(t)
				jitClobberCallsForTest(t)
			}
			var rounds []string
			for range 5 {
				rounds = append(rounds, "work(300, false)")
			}
			rounds = append(rounds, "work(300, true)", "work(300, false)")
			r := jitAgreesForTest(t, builtinWindowSetup, rounds...)
			jitNativeForTest(t, r, "work")
			window := r.jit.goWindow
			if _, err := r.Run(compileForTest(t, "''+work(300, false)")); err != nil {
				t.Fatal(err)
			}
			// copyWithin's two calls, map's, stringify's and enc's at each
			// of 300 turns: concat's, of more operands than the context
			// holds, has no window of its own to be learned.
			if got := r.jit.goWindow - window; got < 5*300 {
				t.Errorf("%d built-ins' calls on the callee's window in 300 turns, want at least %d", got, 5*300)
			}
		})
	}
}

// While the collector marks, the window's pointer words are stored again
// through the barrier's routine (mir's windowShade), as every pointer
// native code stores while it marks: copyWithin's receiver and its
// function, at each of the loop's turns.
func TestJITBuiltinCallWindowShades(t *testing.T) {
	// Serial: counts the barrier's stores, the process's (jit.StoreRefCalls).
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	const src = `
var A = [1, 2, 3, 1]
function loop(n) {
	let s = 0
	for (let i = 0; i < n; i++) {
		s = (s * 31 + i) | 0; s ^= s >>> 5; s = (s * 31 + 7) | 0; s ^= s >>> 3
		s = (s + A.copyWithin(3).length) | 0
	}
	return s
}`
	jitMarkingForTest(t)
	jitTestSwitch(t, func(jc *jitTestConfig) { jc.storeRef = jit.StoreRefCounting() })
	want := jitAgreesForTest(t, src, "loop(1000)", "loop(1000)", "loop(1000)")
	jitNativeForTest(t, want, "loop")
	calls, window := jit.StoreRefCalls(), want.jit.goWindow
	if _, err := want.Run(compileForTest(t, "loop(1000)")); err != nil {
		t.Fatal(err)
	}
	calls, window = jit.StoreRefCalls()-calls, want.jit.goWindow-window
	if window < 1000 || calls < 2*window {
		t.Errorf("%d calls on the window while the collector marks, %d stores through the barrier: want two at each", window, calls)
	}
}
