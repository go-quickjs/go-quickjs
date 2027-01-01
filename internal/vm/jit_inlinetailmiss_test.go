//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"strings"
	"testing"
)

// inlineTailMissSetup is TestJITInlinedTailCallPastItsFunctions's: calls,
// inlined in loops, that go on to more functions than are inlined at them.
// $R is what returns the call: return, or a binding and its return.
const inlineTailMissSetup = `"use strict";
	const make = [
		k => function f0(a) { return k + a }, k => function f1(a) { return k + a * 2 }, k => function f2(a) { return k - a }, k => function f3(a) { return k ^ a },
		k => function f4(a) { return k + a * 5 }, k => function f5(a) { return k + a * 6 }, k => function f6(a) { return k - a * 7 }, k => function f7(a) { return k ^ a * 8 },
		k => function f8(a) { return a === bad ? names() : k + a * 9 }, k => function f9(a) { if (a === bad) throw new RangeError('f9'); return k + a },
	];
	let bad = -1;
	function names() { return new Error('x').stack.split('\n').slice(1, 6).map(l => l.trim().split(' ')[1]).join() }
	const fns = make.map((m, i) => m(i)), objs = fns.map((f, i) => ({ k: i, m: f }));
	fns.push(Math.abs, (a => a + 100), fns[2].bind(null, 3)), objs.push({ m: Math.abs }, { m: a => a + 100 }, { m: fns[2].bind(null, 3) });
	function plain(f, a) { $R f(a) }
	function method(o, a) { $R o.m(a) }
	function via(f, a) { $R f.call(objs[0], a) }
	function outer(f, a) { $R plain(f, a) }
	function run(n, m, by) {
		let s = 0;
		if (by === 0) for (let i = 0; i < n; i++) s = (s + plain(fns[i % m], i & 7)) | 0;
		else if (by === 1) for (let i = 0; i < n; i++) s = (s + method(objs[i % m], i & 7)) | 0;
		else if (by === 2) for (let i = 0; i < n; i++) s = (s + via(fns[i % m], i & 7)) | 0;
		else for (let i = 0; i < n; i++) s = (s + outer(fns[i % m], i & 7)) | 0;
		return s;
	}
	function deep(d, n, m, by) { const v = d === 0 ? run(n, m, by) : deep(d - 1, n, m, by); return v }
	// What a function past those inlined sees of the stack, and throws.
	function again(by, i, a) { const v = by === 0 ? plain(fns[i], a) : by === 1 ? method(objs[i], a) : by === 2 ? via(fns[i], a) : outer(fns[i], a); return v }
	function sees(by) { bad = 8; let s; for (let i = 0; i < 90; i++) s = again(by, i % 9, i % 9); bad = -1; return s }
	function throws(by) { bad = 6; let n = 0; for (let i = 0; i < 90; i++) try { n += again(by, i % 10, i % 10 === 9 ? 6 : 0) } catch (e) { n += e.message === 'f9' ? 1000 : 1e6 } bad = -1; return n }
`

// TestJITInlinedTailCallPastItsFunctions checks a call in tail position in
// an inlined frame, its functions inlined, that goes on to others (ssa's
// missCalls): a plain one, a method's, one through Function.prototype.call
// and one in a frame inlined in another, of functions native code calls and
// of those Go does, with the stack shallow and past the depth where the
// frame is given up, answering as interpreted, stack traces and throws
// among it; and that it leaves native code no more often than the same call
// not in tail position does.
func TestJITInlinedTailCallPastItsFunctions(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	for by, name := range []string{"plain", "method", "via", "outer"} {
		for _, marking := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s,marking=%v", name, marking), func(t *testing.T) {
				t.Parallel()
				if marking {
					jitMarkingForTest(t)
				}
				var exits [2]uint64
				background, breaks := false, false
				for k, ret := range []string{"let v; return v =", "return"} {
					want, r := newTestRuntime(t, Config{}), newTestRuntime(t, Config{JIT: true})
					defer want.Close()
					defer r.Close()
					r.SetJITWarmUp(1, 1)
					background, breaks = r.jitStress.background, r.jitTest.breaks != nil
					for _, rt := range []*Runtime{want, r} {
						if _, err := rt.Run(compileForTest(t, strings.ReplaceAll(inlineTailMissSetup, "$R", ret))); err != nil {
							t.Fatal(err)
						}
					}
					both := func(src string) {
						t.Helper()
						w, err := want.Run(compileForTest(t, src))
						if err != nil {
							t.Fatal(err)
						}
						v, err := r.Run(compileForTest(t, src))
						if err != nil || r.strGo(v.String()) != want.strGo(w.String()) {
							t.Fatalf("%s: %s = %v, %v, want %v", ret, src, v, err, want.strGo(w.String()))
						}
					}
					for _, m := range []int{4, 4, 5, 6, 10, 10, 10, 10} {
						both(fmt.Sprintf("'' + run(2000, %d, %d)", m, by))
					}
					exits[k] = r.JITStats().Hosts
					for range 3 {
						both(fmt.Sprintf("'' + run(2000, 13, %d)", by))
						both(fmt.Sprintf("'' + deep(%d, 2000, 13, %d)", tailCallDepth+5, by))
						both(fmt.Sprintf("'' + deep(%d, 200, 13, %d)", tailCallDepth-3, by))
						both(fmt.Sprintf("sees(%d)", by))
						both(fmt.Sprintf("'' + throws(%d)", by))
					}
				}
				// With compiles in the background the code that leaves runs on
				// until the next is installed, for longer or shorter; under the
				// break stress it leaves where the stress breaks it.
				if exits[1] > exits[0] && !background && !breaks {
					t.Errorf("left native code %d times in tail position, %d not", exits[1], exits[0])
				}
				t.Logf("left native code %d times in tail position, %d not", exits[1], exits[0])
			})
		}
	}
}
