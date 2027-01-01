//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"sync"
	"testing"
)

// viewlessSetup's native callees call functions native code calls through
// Go -- each holds a direct eval, which no native code runs -- from the
// run's context, with no view of their levels (jitRegGoCallFromRun):
// constructions, a derived constructor's super() and another new.target
// (fc), a function that keeps its arguments (fa), a forwarding call's
// callee read as a caller (fcall), callers read (ft), a level deep in the
// stack whose frame a strict function's call in tail position gave it, so
// that it runs another function than the one its record's call found (ftd,
// by a stack trace's names), a throw a callee catches (g), one that leaves
// its levels for the run's own to catch (f2), a stack trace through inlined
// calls (fs) and one three native levels deep, whose levels Go makes as it
// takes it (jitRegMakeLazy; fr), and the same calls with a generator's
// resumption among the levels, which go their own way (jitRegGoCallLevels).
const viewlessSetup = `
	function h(x) { eval(''); if (x === 13) throw new RangeError('at ' + x); return x + 1 }
	function hn(x) { eval(''); return x + 1 }
	function hs(x) { eval(''); return new Error('s').stack.split('\n').slice(0, 7).map(l => l.trim()).join('|') + ':' + x }
	function g(x) { try { return h(x) } catch (e) { return -e.message.length } }
	function k(x) { return g(x) * 2 }
	function f(n) { let s = 0; for (let i = 0; i < n; i++) s += k(i % 20); return s }
	function g2(x) { return h(x) }
	function k2(x) { return g2(x) + 1 }
	function f2(n) { let s = 0; for (let i = 0; i < n; i++) { try { s += k2(i % 20) } catch (e) { s -= 1000 } } return s }
	function gs(x) {
		return hs(x)
	}
	function ks(x) {
		return gs(x)
	}
	function fs(n) { let s = ''; for (let i = 0; i < n; i++) s = ks(i); return s }
	function rs(d, x) {
		if (d > 0) return rs(d - 1, x) + '.'
		return hs(x)
	}
	function fr(n) { let s = ''; for (let i = 0; i < n; i++) s = rs(3, i); return s }
	function* gen(n) { for (let i = 0; i < n; i++) yield k(i % 20) }
	function fg(n) { let s = 0; for (const v of gen(n)) s += v; return s }
	class C { constructor(x) { this.c = hn(x) + (new.target === C ? 1 : 2) } }
	class D extends C { constructor(x) { super(x); this.d = hn(x + 1) + (new.target === D ? 10 : 20) } }
	function NT() {}
	function fc(n) { let s = 0; for (let i = 0; i < n; i++) { const c = new C(i % 20), d = new D(i % 20), r = Reflect.construct(D, [i % 20], NT); s += c.c + d.c + d.d + r.d } return s }
	function ga() { let t = 0; for (let i = 0; i < arguments.length; i++) t += hn(arguments[i]); return t + arguments.length }
	function fa(n) { let s = 0; for (let i = 0; i < n; i++) s += ga(i % 20, 1, 2) + ga(i % 20); return s }
	function hc(x) { eval(''); return hc.caller === gc ? x : -x }
	function gc(x, y) { return hc(x) + y }
	function fw() { return gc.apply(this, arguments) }
	function fcall(n) { let s = 0; for (let i = 0; i < n; i++) s += fw(i, 2); return s }
	function tt(x) { eval(''); const c = tt.caller; return (c ? c.name : 'none') + x }
	function tb(x) { return tt(x) + ':' + x }
	function tc(x) { return tt(x) }
	function ta(x) { return x % 2 ? tb(x) : tc(x) }
	function ft(n) { let s = ''; for (let i = 0; i < n; i++) s = ta(i) + s.length; return s }
	function sb(x) { 'use strict'; return hs(x) + ':b' }
	function sc(x) { 'use strict'; return hs(x) + ':c' }
	function sa(x) { 'use strict'; return x % 2 ? sb(x) : sc(x) }
	function sd(d, x) { return (d > 0 ? sd(d - 1, x) : sa(x)) + '.' }
	function ftd(n) { let s = ''; for (let i = 0; i < n; i++) s = sd(i & 4 ? 60 : 0, i) + s.length; return s }
`

// TestJITViewlessCalls holds the calls of Go a native callee makes from
// the run's context to the interpreter's answers, exactly -- a caught
// throw's value, an uncaught one's resumption at the run's catch, a stack
// trace's frames, names and lines, the levels between made as the trace
// is taken, a generator among the levels -- with the native handlers and
// without, the collector idle and marking, and under the boundary's
// stress; and requires that the calls went that way.
func TestJITViewlessCalls(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	rounds := []string{`f(200)`, `f2(200)`, `fs(60)`, `fr(60)`, `fg(200)`, `fc(200)`, `fa(200)`, `fcall(200)`, `ft(200)`, `ftd(200)`,
		`f(400)`, `f2(400)`, `fs(120)`, `fr(120)`, `fg(400)`, `fc(400)`, `fa(400)`, `fcall(400)`, `ft(400)`, `ftd(400)`}
	for _, marking := range jitMarkingModes() {
		for _, native := range []bool{true, false} {
			for _, c := range []jitStressConfig{{}, {threshold: true, budget: 3, deopt: 7}} {
				t.Run(fmt.Sprintf("marking=%v/native=%v/stress=%+v", marking, native, c), func(t *testing.T) {
					t.Parallel()
					if marking {
						jitMarkingForTest(t)
					}
					// The walk's records-only check, the one guard on the
					// levels while a call is made with no view, which the
					// contexts' checks stand aside for (jitViewless):
					// what it checked during such calls.
					var mu sync.Mutex
					var viewless jitWalkStats
					jitTestSwitch(t, func(jc *jitTestConfig) {
						jc.walkCheck = func(r *Runtime, p int) {
							n, err := jitWalkCheck(r)
							if err != nil {
								panic("vm: the frame records and the contexts differ: " + err.Error())
							}
							for i := range r.jit.regRuns {
								if r.jit.regRuns[i].f != nil && jitViewless(r, i) {
									mu.Lock()
									viewless.add(n)
									mu.Unlock()
									break
								}
							}
						}
					})
					want := newTestRuntime(t, Config{}.withNative(native))
					defer func() { want.Close(); want.ReleaseClosed() }()
					r := jitRuntimeForTest(t, Config{JIT: true}.withNative(native))
					r.jitStress = c
					for _, rt := range []*Runtime{want, r} {
						rt.SetEvaluator(captureEvaluator)
						if _, err := rt.Run(compileForTest(t, viewlessSetup)); err != nil {
							t.Fatal(err)
						}
					}
					for i, src := range rounds {
						src = "''+(" + src + ")"
						wv, werr := want.Run(compileForTest(t, src))
						gv, gerr := r.Run(compileForTest(t, src))
						if werr != nil || gerr != nil {
							// Two runtimes that both throw show nothing.
							t.Fatalf("round %d (%s): error %v, interpreter's %v; want an answer", i, src, gerr, werr)
						}
						if r.strGo(gv.String()) != want.strGo(wv.String()) {
							t.Fatalf("round %d (%s): got %s, interpreter %s", i, src, r.strGo(gv.String()), want.strGo(wv.String()))
						}
					}
					if r.jit.viewlessCalls == 0 {
						t.Errorf("no call of Go made from the run's context")
					}
					mu.Lock()
					defer mu.Unlock()
					if viewless.walked == 0 || viewless.depths == 0 || viewless.closures == 0 {
						t.Errorf("the walk's records-only check during calls with no view: %+v; want levels walked, depth words and closures checked", viewless)
					}
					t.Logf("%d calls with no view; the walk's check during them: %+v", r.jit.viewlessCalls, viewless)
				})
			}
		}
	}
}
