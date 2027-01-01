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

// Under the engine heap, the VM's ValueStack holds 8-byte NaN-boxed uint64
// values rather than Go heap pointers, so writing a built-in call's window
// while Go's collector marks requires zero Go write-barrier (storeRef) calls
// while still taking the window path for every call.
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
	if window < 1000 || calls != 0 {
		t.Errorf("%d calls on the window while the collector marks, %d stores through the barrier: want 0 on engine-heap ValueStack", window, calls)
	}
}

// builtinTargetSetup's loop calls T.cw, Array.prototype.copyWithin, which
// the code compiles in as its site's built-in (ssa.CallSite's Builtin)
// once the site has learned it: its function compared with it, the same
// called by the routine that asks nothing of the site
// (jitCallBuiltinGo). swap gives the property another function -- another
// built-in, a script function, a bound function, another realm's
// copyWithin -- which the compare misses, the call going the way it went
// before.
const builtinTargetSetup = `
var T = [1, 2, 3, 1]
T.cw = Array.prototype.copyWithin
function loop(n) {
	let s = 0, last
	for (let i = 0; i < n; i++) {
		s = (s * 31 + i) | 0; s ^= s >>> 5; s = (s * 31 + 7) | 0; s ^= s >>> 3
		last = T.cw(3, i & 1)
		s = (s + last.length + T[3]) | 0
	}
	return s + ':' + T.join() + ':' + (last === T)
}
function swap(f) { T.cw = f }
var others = {
	fill: Array.prototype.fill,
	script: function (k, j) { return [this.length, k, j] },
	bound: Array.prototype.copyWithin.bind([9, 8, 7, 6]),
	back: Array.prototype.copyWithin,
}
`

// A call of the built-in its site learned is made by the routine that
// asks nothing of the site where the code finds its function to be the
// built-in it compiled in, and gives the interpreter's results; a call of
// any other function -- another built-in, a script function, a bound
// function, another realm's copy of the same built-in -- misses the
// compare and goes the way it went before, with the interpreter's results
// too. Idle, and while the collector marks.
func TestJITBuiltinCallTarget(t *testing.T) {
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
			want := newTestRuntime(t, Config{})
			t.Cleanup(func() { want.Close(); want.ReleaseClosed() })
			r := jitRuntimeForTest(t, Config{JIT: true})
			rts := []*Runtime{want, r}
			for _, rt := range rts {
				if _, err := rt.Run(compileForTest(t, builtinTargetSetup)); err != nil {
					t.Fatal(err)
				}
			}
			run := func(src string) {
				t.Helper()
				var got [2]string
				for i, rt := range rts {
					v, err := rt.Run(compileForTest(t, "''+("+src+")"))
					if err != nil {
						t.Fatalf("%s: %v", src, err)
					}
					got[i] = rt.strGo(v.String())
				}
				if got[0] != got[1] {
					t.Fatalf("%s: the JIT's %q, the interpreter's %q", src, got[1], got[0])
				}
			}
			for range 4 {
				run("loop(500)")
			}
			jitNativeForTest(t, r, "loop")
			target := r.jit.goTarget
			run("loop(500)")
			if got := r.jit.goTarget - target; got < 500 {
				t.Errorf("%d calls of the built-in compiled in, in 500 turns, want 500", got)
			}
			// Another realm's copyWithin, which the swap gives T.
			for _, rt := range rts {
				re := keepRealm(t, rt)
				v, err := rt.RunIn(re, compileForTest(t, "Array.prototype.copyWithin"))
				if err != nil {
					t.Fatal(err)
				}
				others, err := rt.GetProp(Obj(rt.Global()), rt.Intern("others"))
				if err != nil {
					t.Fatal(err)
				}
				if err := rt.SetProp(others, rt.Intern("realm"), v); err != nil {
					t.Fatal(err)
				}
			}
			for _, k := range []string{"fill", "script", "bound", "realm", "back"} {
				run("swap(others." + k + "), loop(200)")
				run("loop(300)")
			}
		})
	}
}

// builtinCalleeSetup's loop calls rec, a native callee four levels deep,
// whose deepest level calls built-ins its sites learned: Object.keys, a
// string's method, an array's unshift and shift, and JSON.parse, at a site
// of its own throwing at some turns, which the loop catches with a stack
// trace through rec's levels; and a map, native code's loop calling cb.
const builtinCalleeSetup = `
'use strict'
var O = {p: 1, q: 2, r: 3}, S = 'abcdefgh', A = [1, 2, 3], B = [4, 5, 6]
function cb(x, i) { return x * 2 + i }
function leaf(i) {
	let s = Object.keys(O).length + S.big().length
	A.unshift(i); s += A.shift()
	s += B.map(cb)[2]
	s += JSON.parse('{"a":' + (i & 7) + '}').a
	if ((i & 63) == 5) JSON.parse('{bad')
	return s
}
function rec(d, i) { return d > 0 ? rec(d - 1, i) + 1 : leaf(i) }
function loop(n) {
	let s = 0, out = ''
	for (let i = 0; i < n; i++) {
		s = (s * 31 + i) | 0; s ^= s >>> 5
		try { s = (s + rec(3, i)) | 0 } catch (e) { out = e.name + ':' + e.stack.split('\n').slice(1, 4).join('|') }
	}
	return s + ':' + out + ':' + A.join()
}
`

// A call of the built-in its site learned from a native callee's level is
// made by its routine from the run's context, with the level's frame put
// off (jitCallBuiltinCallee), and gives the interpreter's results: a
// throw's stack trace through the callee's levels among them. Idle, and
// with native code seeing the collector mark (jitMarkingForTest).
func TestJITBuiltinCallFromCallee(t *testing.T) {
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
			want := newTestRuntime(t, Config{})
			t.Cleanup(func() { want.Close(); want.ReleaseClosed() })
			r := jitRuntimeForTest(t, Config{JIT: true})
			rts := []*Runtime{want, r}
			for _, rt := range rts {
				if _, err := rt.Run(compileForTest(t, builtinCalleeSetup)); err != nil {
					t.Fatal(err)
				}
			}
			run := func(src string) {
				t.Helper()
				var got [2]string
				for i, rt := range rts {
					v, err := rt.Run(compileForTest(t, "''+("+src+")"))
					if err != nil {
						t.Fatalf("%s: %v", src, err)
					}
					got[i] = rt.strGo(v.String())
				}
				if got[0] != got[1] {
					t.Fatalf("%s: the JIT's %q, the interpreter's %q", src, got[1], got[0])
				}
			}
			for range 4 {
				run("loop(500)")
			}
			jitNativeForTest(t, r, "leaf")
			target, fast := r.jit.goTarget, r.jit.goFast
			run("loop(500)")
			gotTarget, gotFast := r.jit.goTarget-target, r.jit.goFast-fast
			t.Logf("%d calls of built-ins compiled in, %d through GoFast", gotTarget, gotFast)
			// keys, big, unshift, shift and parse at each of 500 turns.
			// map is native code's loop, calling cb, which makes its
			// array through GoFast (ssa.GoNewArray) at each turn; the 8
			// calls of parse that throw go GoFast's way too, their site
			// never settled (jitRegCallSettle counts the calls that
			// return).
			if gotTarget < 5*500 {
				t.Errorf("%d calls of built-ins compiled in from the callee, in 500 turns, want at least %d", gotTarget, 5*500)
			}
			if gotFast > 500+16 {
				t.Errorf("%d calls of Go through GoFast in 500 turns: want the built-ins' calls from the callee made by their routine", gotFast)
			}
		})
	}
}
