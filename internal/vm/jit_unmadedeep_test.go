//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
	"github.com/go-quickjs/go-quickjs/internal/jit/ssa"
)

// deepTailSetup's functions make closures at each run and only call them,
// one of which calls another in tail position: ownCall's makes the call
// itself, below's from a function inlined in it, chain's through two calls
// in tail position; given and givenLoop give theirs to a callee that calls
// it. drive runs f at depth d, 50 times at each of m turns.
const deepTailSetup = `"use strict";
	var st = [{ k: 1, v: 3 }, null, { k: 2, v: 5 }, { k: 1, v: 7 }];
	function ownCall(x) {
		const top = () => st[x & 3];
		const is = (o) => o !== null && o.k === 1;
		const test = () => is(top());
		let s = 0;
		if (test()) s += x;
		if (x % 3 === 0 || test()) s += 1;
		return s;
	}
	function below(x) {
		const top = () => st[x & 3];
		const is = (o) => o !== null && o.k === 1;
		const via = (o) => is(o);
		const test = () => { const r = via(top()); return r ? 2 : 1; };
		let s = 0;
		if (test() === 2) s += x;
		if (x % 3 === 0 || test() === 2) s += 1;
		return s;
	}
	function chain(x) {
		const top = () => st[x & 3];
		const is = (o) => o !== null && o.k === 1;
		const via = (o) => is(o);
		const test = () => via(top());
		let s = 0;
		if (test()) s += x;
		if (x % 3 === 0 || test()) s += 1;
		return s;
	}
	function twice(f, y) { return (f(y) ? 1 : 0) + (f(y + 1) ? 2 : 0); }
	function given(x) {
		const is = (o) => o !== null && o.k === 1;
		const at = (i) => is(st[(i + x) & 3]);
		return twice(at, x) + x;
	}
	function some(a, f) { for (let i = 0; i < a.length; i++) if (f(a[i])) return i; return -1; }
	function givenLoop(x) {
		const is = (o) => o !== null && o.v > x % 9;
		const at = (o) => is(o);
		return some(st, at) + x;
	}
	function run(f, k) { let s = 0; for (let i = 0; i < k; i++) s += f(i) + 0; return s; }
	function deep(d, f, k) { return d === 0 ? run(f, k) : deep(d - 1, f, k) + 0; }
	function drive(f, d, m) { let s = 0; for (let i = 0; i < m; i++) s += deep(d, f, 50) + 0; return s; }`

// deepTailRuns checks that name's 4,000 runs deep in the stack, its code
// warmed at depth first, stay in native code: no more than a few exits at
// its call in tail position, however many the runs, nor calls of Go, which
// a function judged to leave too often has at each run; that its code is
// invalidated once at most, and compiled twice at most; and that what it
// answers is the interpreter's.
func deepTailRuns(t *testing.T, name string, first int) {
	t.Helper()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	var warms, rounds []string
	for range 12 {
		warms = append(warms, fmt.Sprintf("drive(%s, %d, 20)", name, first))
	}
	for range 4 {
		rounds = append(rounds, fmt.Sprintf("drive(%s, 40, 20)", name))
	}
	r := jitAgreesForTest(t, deepTailSetup, warms...)
	compiles, deopts := 0, 0
	r.jitTest.tierHook = func(e JITTierEvent) {
		switch {
		case e.Func.Name != name:
		case e.Deopt:
			deopts++
		default:
			compiles++
		}
	}
	before := r.RegNativeStats()
	jitRunRoundsLikeInterpForTest(t, r, deepTailSetup, rounds...)
	after := r.RegNativeStats()
	exits := after.HostOps["tail_call_w"] - before.HostOps["tail_call_w"]
	calls := after.GoCalls - before.GoCalls
	t.Logf("%d exits, %d calls of Go, %d compiles, %d deoptimizations", exits, calls, compiles, deopts)
	if exits > 8 || calls > 8 {
		countErrorf(t, "%d exits at the call in tail position and %d calls of Go over 4,000 runs, want few", exits, calls)
	}
	if deopts > 1 || compiles > 2 {
		countErrorf(t, "%d deoptimizations and %d compiles, want at most 1 and 2", deopts, compiles)
	}
}

// TestJITDeepTailCallOfUnmadeClosure checks that a call in tail position a
// closure makes, which its function makes at each run and only calls, stays
// in native code deep in the stack, the closure inlined and not made: its
// frame is left out of the call (ssa's leftOutAlone). Each such call had
// left native code, no call being made from the frame of a closure not
// made, and the function was judged slow. The runs are deep from the first
// compile on, or first deep once the code is compiled, which then is
// invalidated once.
func TestJITDeepTailCallOfUnmadeClosure(t *testing.T) {
	t.Parallel()
	for _, name := range []string{"ownCall", "below", "chain", "given", "givenLoop"} {
		for _, first := range []int{40, 0} {
			if first == 0 && (name == "ownCall" || name == "below") {
				// Their closure's callee, inlined at every call, has no
				// code of its own yet, and none is asked for at the exit:
				// each call leaves native code until Go has called the
				// callee some 110 times.
				continue
			}
			t.Run(fmt.Sprintf("%s warmed at %d", name, first), func(t *testing.T) {
				t.Parallel()
				deepTailRuns(t, name, first)
			})
		}
	}
}

// unmadeDeepSetup's functions each call, in tail position from a closure
// they make and only call, a function that shows whether the frame left out
// and the closure not made are as the interpreter has them: it reads and
// assigns bindings the closure assigned (counts), throws to a handler of the
// maker's, which goes on calling the closure (throws), takes a stack trace
// or throws what has one (traces), or their call sites (sites), reads the
// maker's arguments (args), meets a value its code was not compiled for,
// which leaves native code under the call (odds), runs past polls (polls),
// takes a closure the maker only gives it (takes) or the maker's this
// (keeps). KEEP makes the closure, where the setup asks for it.
const unmadeDeepSetup = `
	var odd = { v: "x" }, kept = [], sink;
	function add(o, x) { return o.n + x; }
	function counts(n, at) {
		let c = 0, d = 0;
		const bump = (x) => { c += x; return c + d; };
		const test = (x) => { "use strict"; d++; c -= 1; return bump(x === at ? odd.v : x); }; KEEP
		let s = 0;
		for (let i = 0; i < n; i++) { s = test(i); d += 2; c = typeof c === "string" ? 0 : c + 1; }
		return s + ":" + c + ":" + d;
	}
	function T(x, at) { if (x === at) throw new RangeError("at " + x); return x; }
	function throws(n, at) {
		let s = 0, c = 0;
		const test = (x) => { "use strict"; c++; return T(x, at); }; KEEP
		for (let i = 0; i < n; i++) { try { s += test(i); } catch (e) { s += e.message.length + c; } }
		return s + ":" + c;
	}
	function where(x, at) {
		if (x === at) return new Error("w").stack;
		if (x === at + 1) throw new RangeError("thrown");
		return "";
	}
	function traces(n, at) {
		let s = "";
		const test = (x) => { "use strict"; return where(x, at); }; KEEP
		for (let i = 0; i < n; i++) { try { s += test(i); } catch (e) { s += e.stack; } }
		return s;
	}
	function hook(e, sites) {
		return sites.map((s) => s.getFunctionName() + ":" + s.getLineNumber() + ":" + s.getColumnNumber() + ":" + s.isToplevel() + ":" + typeof s.getThis()).join();
	}
	function sites(n, at) {
		let s = "";
		const test = (x) => { "use strict"; return where(x, at); }; KEEP
		const old = Error.prepareStackTrace;
		Error.prepareStackTrace = hook;
		for (let i = 0; i < n; i++) { try { s += test(i); } catch (e) { s += e.stack; } }
		Error.prepareStackTrace = old;
		return s;
	}
	function look(x, at) { return x === at ? args.arguments : null; }
	function args(n, at) {
		let s = "";
		const test = (x) => { "use strict"; return look(x, at); }; KEEP
		for (let i = 0; i < n; i++) { const a = test(i); if (a !== null) s += a.length + "," + a[0] + "," + a[1]; }
		return s;
	}
	function mul(x, y) { return x * y + 1; }
	function odds(n, at) {
		let s = 0;
		const test = (x) => { "use strict"; return mul(x === at ? odd : x, 3); }; KEEP
		for (let i = 0; i < n; i++) { const v = test(i); s += v === v ? v : 100; }
		return s;
	}
	function turns(x, m) { let s = x; for (let i = 0; i < m; i++) s = (s * 3 + i) % 1009; return s; }
	function polls(n, at) {
		let s = 0;
		const test = (x) => { "use strict"; return turns(x, x % 10 === 0 ? 3000 : 5); }; KEEP
		for (let i = 0; i < n; i++) s += test(i);
		return s;
	}
	function hold(f, x, at) { if (x === at) kept.push(f); return f(x); }
	function takes(n, at) {
		let s = 0;
		const own = (x) => { s++; return x + s; };
		const test = (x) => { "use strict"; return hold(own, x, at); }; KEEP
		let r = 0;
		for (let i = 0; i < n; i++) r += test(i);
		if (at >= 0) { const f = kept.pop(); r += f(1); r += f === own ? 1000 : 0; }
		return r + ":" + s;
	}
	class K {
		constructor(n) { this.n = n; }
		m(n, at) {
			let s = 0;
			const test = (x) => add(x === at ? odd : this, x); KEEP
			for (let i = 0; i < n; i++) { const v = test(i); s += v === v ? v : 7; }
			return s;
		}
	}
	const k = new K(3);
	function keeps(n, at) { return k.m(n, at); }
	function deep(d, f, n, at) { if (d === 0) { const r = f(n, at); return r; } const r = deep(d - 1, f, n, at); return r; }`

// TestJITUnmadeClosureLeftOut checks unmadeDeepSetup's functions, at depths
// on both sides of where a call in tail position gives its frame up, against
// the interpreter, and against the same functions with the closure made; the
// collector marking and not, and under the stress budgets.
func TestJITUnmadeClosureLeftOut(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	unmade, made := strings.ReplaceAll(unmadeDeepSetup, "KEEP", ""), strings.ReplaceAll(unmadeDeepSetup, "KEEP", "sink = test;")
	for _, name := range []string{"counts", "throws", "traces", "sites", "args", "odds", "polls", "takes", "keeps"} {
		for _, marking := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s marking %v", name, marking), func(t *testing.T) {
				t.Parallel()
				if marking {
					jitMarkingForTest(t)
				}
				// The calls left out of code that leaves a closure it calls
				// unmade.
				var left atomic.Int64
				jitTestSwitch(t, func(jc *jitTestConfig) {
					jc.ssaOptimized = func(fn *bytecode.Function, f *ssa.Func) {
						if f.Called == 0 {
							return
						}
						for _, b := range f.Blocks {
							for _, v := range b.Values {
								if v.Op == ssa.OpCall && v.LeavesFrame() {
									left.Add(1)
								}
							}
						}
					}
				})
				var rounds []string
				for _, at := range []int{-9, -9, -9, -9, 17, -9, 3} {
					for d := 28; d <= 40; d += 3 {
						rounds = append(rounds, fmt.Sprintf("deep(%d, %s, 40, %d)", d, name, at))
					}
				}
				for _, c := range []jitStressConfig{{}, {threshold: true, budget: 3}, {threshold: true, budget: 3, deopt: 7}} {
					r := jitAgreesForTestIn(t, Config{NodeQuirks: true}, c, unmade, rounds...)
					keeps := jitAgreesForTestIn(t, Config{NodeQuirks: true}, c, made, rounds...)
					before := r.RegNativeStats()
					for _, src := range rounds {
						got, err := r.Run(compileForTest(t, "''+"+src))
						want, werr := keeps.Run(compileForTest(t, "''+"+src))
						if err != nil || werr != nil {
							t.Fatal(err, werr)
						}
						if got, want := r.StrCopyGo(got.String()), keeps.StrCopyGo(want.String()); got != want {
							t.Fatalf("%s: got %s, with the closure made %s", src, got, want)
						}
					}
					// Of the depths, 28 to 40, most are past where the call
					// gives the closure's frame up. Not keeps', whose add has
					// its code invalidated by odd and, inlined wherever it is
					// called, no code of its own after: each deep call leaves
					// native code, as from any inlined frame.
					if n := r.RegNativeStats().HostOps["tail_call_w"] - before.HostOps["tail_call_w"]; name != "keeps" && c == (jitStressConfig{}) && n > 8 {
						t.Errorf("%d of the 1,400 calls in tail position left native code, want few", n)
					}
				}
				if left.Load() == 0 {
					t.Error("no code left the frame of a closure not made out of its call")
				}
			})
		}
	}
}
