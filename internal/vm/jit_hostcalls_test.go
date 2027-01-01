//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"strings"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/jit/abi"
)

// hostCallsSetup's native callees make calls of Go on their own frames
// (jitRegFrameOp) two levels below the run, each a level whose words the
// run's context holds with no view made (jitRegFrameCallee): a rest
// parameter's array, an arguments object and reads of the arguments
// without one, new.target in a plain call and in a class's constructor,
// closures their pools run out of, a scope's end closing a loop's
// bindings, a derived constructor's arrow reading this; a generator whose
// frame op reads its arguments, its level the view's way; a loop long
// enough to poll in a callee, and calls in tail position from one. And
// what runs no script: an iterator's return() that throws and reads its
// own stack trace from a callee's for-of break, a generator closed in
// place by one, and awaits in a callee, of a settled promise and of one
// that suspends it.
const hostCallsSetup = `
	function rp(a, ...r) { return r.length * 10 + a + (r[1] | 0) }
	function rpc(x) { return rp(x, 1, 2, x) + rp(x) }
	function frest(n) { let s = 0; for (let i = 0; i < n; i++) s += rpc(i % 7); return s }

	function ao(a) { 'use strict'; return arguments.length * 100 + arguments[arguments.length - 1] }
	function ar() { let t = 0; for (let i = 0; i < arguments.length; i++) t += arguments[i]; return t * 3 + arguments.length }
	function aoc(x) { return ao(x, 2, x + 1) + ar(x, 4) + ar() }
	function fargs(n) { let s = 0; for (let i = 0; i < n; i++) s += aoc(i % 9); return s }

	function ntp() { return new.target === undefined ? 1 : 2 }
	class P { constructor(x) { this.t = (new.target === P ? 10 : 20) + x } }
	class Q extends P { constructor(x) { super(x); this.u = new.target === Q ? 1 : 3 } }
	function ntc(x) { const p = new P(x), q = new Q(x); return ntp() + p.t + q.t + q.u }
	function fnt(n) { let s = 0; for (let i = 0; i < n; i++) s += ntc(i % 5); return s }

	function mk(x) { const a = () => x + 1, b = function () { return x * 2 }; return a() + b() }
	function lets(x) { const fs = []; for (let i = 0; i < 3; i++) fs.push(() => i + x); let t = 0; for (const f of fs) t += f(); return t }
	class A { constructor() { this.a = 1 } }
	class B extends A { constructor(x) { super(); const f = () => this; this.ok = f() === this ? x : -x } }
	function clc(x) { return mk(x) + lets(x) + new B(x).ok }
	function fcl(n) { let s = 0; for (let i = 0; i < n; i++) s += clc(i % 11); return s }

	function* ga(n) { for (let i = 0; i < n; i++) yield arguments.length + i }
	function gac(x) { let t = 0; for (const v of ga(x % 4, 9)) t += v; return t }
	function fgen(n) { let s = 0; for (let i = 0; i < n; i++) s += gac(i); return s }

	function lp(n) { let s = 0; for (let i = 0; i < n; i++) s = (s + i * 7) % 1000003; return s }
	function lpc(x) { return lp(3000 + x) }
	function fpoll(n) { let s = 0; for (let i = 0; i < n; i++) s += lpc(i % 13); return s }

	function t1(n) { 'use strict'; return n > 0 ? t2(n - 1) : 7 }
	function t2(n) { 'use strict'; return t1(n) + 0 }
	function tz(n) { 'use strict'; return n > 0 ? tz(n - 1) : n }
	function tlc(x) { return t1(x % 6) + tz(x % 9) }
	function ftail(n) { let s = 0; for (let i = 0; i < n; i++) s += tlc(i); return s }

	function mkIt() {
		let i = 0
		return {
			[Symbol.iterator]() { return this },
			next() { return { value: i++, done: false } },
			return() { throw new Error(new Error('r').stack.split('\n').slice(0, 5).map(l => l.trim()).join('|')) },
		}
	}
	function brk(x) { for (const v of mkIt()) { if (v > x % 3) break } }
	function brkc(x) { try { brk(x); return 'none' } catch (e) { return e.message } }
	function fret(n) { let s = ''; for (let i = 0; i < n; i++) s = brkc(i) + '#' + i; return s }

	function* g3() { yield 1; yield 2; yield 3 }
	function cl3() { const it = g3(); for (const v of it) { if (v === 1) break } const r = it.next(); return (r.done ? 1 : 0) + (r.value === undefined ? 2 : 0) }
	function cl3c(x) { return cl3() + x }
	function fclose(n) { let s = 0; for (let i = 0; i < n; i++) s += cl3c(i % 3); return s }

	var acc = []
	async function aw(p, x) { const v = await p; acc.push(v + x + ':' + new Error('a').stack.split('\n').slice(0, 4).map(l => l.trim()).join('|')) }
	function awc(i) { aw(Promise.resolve(i), 1); aw(i, 2); aw(new Promise(r => r(i * 2)), 3) }
	function fawait(n) { acc = []; for (let i = 0; i < n; i++) awc(i); return acc.length }
`

// TestJITHostCallsWithNoView holds the calls of Go on a native callee's
// frame made from the run's context with no view of the level
// (jitHostCall, jitRegFrameCallee), and the polls, calls in tail
// position, iterator closes and awaits made from such a level, to the
// interpreter's answers, exactly -- a stack trace's frames and lines
// among them -- with the native handlers and without, the collector idle
// and marking, and with the view checks' views made (QJS_TEST_VIEWCHECKS)
// or not, as production runs; and requires, with no views forced, that
// operations on a callee's frame were made from its records.
func TestJITHostCallsWithNoView(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	type round struct {
		src   string
		drain bool
	}
	var rounds []round
	for _, n := range []int{200, 400} {
		for _, f := range []string{"frest", "fargs", "fnt", "fcl", "fgen", "fpoll", "ftail", "fret", "fclose"} {
			rounds = append(rounds, round{src: fmt.Sprintf("%s(%d)", f, n)})
		}
		rounds = append(rounds, round{src: fmt.Sprintf("fawait(%d)", n), drain: true})
	}
	for _, marking := range jitMarkingModes() {
		for _, native := range []bool{true, false} {
			for _, views := range []bool{false, true} {
				t.Run(fmt.Sprintf("marking=%v/native=%v/views=%v", marking, native, views), func(t *testing.T) {
					t.Parallel()
					if marking {
						jitMarkingForTest(t)
					}
					jitTestSwitch(t, func(jc *jitTestConfig) {
						jc.noForcedViews = !views
						if !views {
							// As production runs: no check that reads
							// the levels' views (QJS_TEST_VIEWCHECKS's).
							jc.walkCheck, jc.topCheck = nil, nil
						}
						if views && jc.topCheck == nil {
							jc.topCheck = func(r *Runtime, ctx *abi.Context) {
								if err := jitTopEndCheck(r, ctx); err != nil {
									panic("vm: a level calls Go off the stack's top: " + err.Error())
								}
							}
						}
					})
					want := newTestRuntime(t, Config{}.withNative(native))
					defer func() { want.Close(); want.ReleaseClosed() }()
					r := jitRuntimeForTest(t, Config{JIT: true}.withNative(native))
					for _, rt := range []*Runtime{want, r} {
						if _, err := rt.Run(compileForTest(t, hostCallsSetup)); err != nil {
							t.Fatal(err)
						}
					}
					for i, rd := range rounds {
						var got [2]string
						for k, rt := range []*Runtime{want, r} {
							v, err := rt.Run(compileForTest(t, "''+("+rd.src+")"))
							if err != nil {
								t.Fatalf("round %d (%s): %v", i, rd.src, err)
							}
							got[k] = rt.strGo(v.String())
							if rd.drain {
								if err := rt.DrainJobs(); err != nil {
									t.Fatalf("round %d (%s): %v", i, rd.src, err)
								}
								v, err := rt.Run(compileForTest(t, "acc.join(',')"))
								if err != nil {
									t.Fatalf("round %d (%s): %v", i, rd.src, err)
								}
								got[k] += "/" + rt.strGo(v.String())
							}
						}
						if got[1] != got[0] {
							t.Fatalf("round %d (%s): got %.300s, interpreter %.300s", i, rd.src, got[1], got[0])
						}
						if strings.HasPrefix(rd.src, "fret") && !strings.Contains(got[0], "at Object.return") {
							t.Fatalf("round %d (%s): no return() in the trace: %.300s", i, rd.src, got[0])
						}
					}
					if r.jit.calleeFrameOps == 0 {
						t.Errorf("no operation made on a native callee's frame")
					}
					if !views && r.jit.recordFrameOps == 0 {
						t.Errorf("no operation on a native callee's frame made from its records, of %d on callees' frames", r.jit.calleeFrameOps)
					}
					t.Logf("frame ops %d, on callees %d, from records %d", r.jit.frameOps, r.jit.calleeFrameOps, r.jit.recordFrameOps)
				})
			}
		}
	}
}
