//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
	"github.com/go-quickjs/go-quickjs/internal/jit/abi"
)

// jitGensLinkedForTest reports whether a generator's steps have been linked
// to native callers in r: a link has a generator entry.
func jitGensLinkedForTest(r *Runtime) bool {
	for _, l := range r.jit.regLinks {
		if l.gen != 0 {
			return true
		}
	}
	return false
}

// jitFrameWork is what Go made and read of the levels of native calls: the
// levels it found the code of for a frame, made views of, put off and made
// after all, and the frame records it walked.
type jitFrameWork struct {
	found, views, lazyMade, records uint64
}

// gensAfterSetup's plain(n) calls Go from the last of five native callees,
// kinds of call in turn: a built-in, a function native code calls through
// Go (a with statement), one called by f.apply(this, arguments), a call made
// from a callee inlined into the level (small), and an exit at each
// hundredth turn, whose level's operand is a string. gens(n) runs the same
// work below a generator.
const gensAfterSetup = `
	const src = [0, 1, 2, 3]
	function viaGo(x) { with ({}) {} return x + 1 }
	function small(x) { return viaGo(x) + 1 }
	function hand() { return viaGo.apply(this, arguments) }
	function leave(x) { return x * 2 }
	function l5(i) { return src.slice(0, 2).length + viaGo(i) + hand(i, 2) + small(i) + leave(i % 100 === 99 ? '7' : i) }
	function l4(i) { return l5(i) + 1 }
	function l3(i) { return l4(i) + 1 }
	function l2(i) { return l3(i) + 1 }
	function l1(i) { return l2(i) + 1 }
	function plain(n) { let s = 0; for (let i = 0; i < n; i++) s += l1(i); return s }
	function* gen(n) { for (let i = 0; i < n; i++) yield l1(i) }
	function gens(n) { let s = 0; for (const x of gen(n)) s += x; return s }
	const held = gen(1e9)
	function hold(n) { let s = 0; for (let i = 0; i < n; i++) s += held.next().value; return s }
`

// TestJITPlainLoopAfterGenerators holds a loop with no generator among its
// levels to the same work after a loop over a generator as before it: Go
// makes the frames and the views of the levels' calls of Go and exits, and
// walks the frame records, as many times and no more -- once the generator
// has finished, and with one suspended, live but not among the levels.
func TestJITPlainLoopAfterGenerators(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	regFourParallel(t, func(t *testing.T) {
		var records uint64
		jitTestSwitch(t, func(jc *jitTestConfig) {
			// The tests' checks walk the records themselves, and topCheck
			// has every call of Go view its level: none here but the count.
			jc.walkCheck, jc.topCheck, jc.chainCheck, jc.levelsCheck, jc.scanCheck = nil, nil, nil, nil, nil
			jc.markerCheck = func(*Runtime, uintptr, *jitRegEntry, *abi.CallState) { records++ }
			jc.noInline = func(fn *bytecode.Function) bool { return strings.HasPrefix(fn.Name, "l") }
		})
		r := jitRuntimeForTest(t, Config{JIT: true})
		if _, err := r.Run(compileForTest(t, gensAfterSetup)); err != nil {
			t.Fatal(err)
		}
		run := func(src string) string {
			t.Helper()
			v, err := r.Run(compileForTest(t, src))
			return regNativeShow(r, v, err)
		}
		interp := newTestRuntime(t, Config{})
		defer func() { interp.Close(); interp.ReleaseClosed() }()
		if _, err := interp.Run(compileForTest(t, gensAfterSetup)); err != nil {
			t.Fatal(err)
		}
		v, err := interp.Run(compileForTest(t, `plain(1000)`))
		if err != nil {
			t.Fatal(err)
		}
		want := regNativeShow(interp, v, err)
		// Until its work is the same twice over: compiled, its sites
		// learned.
		measure := func() jitFrameWork {
			t.Helper()
			run(`plain(1)`)
			var last jitFrameWork
			for i := range 60 {
				was := jitFrameWork{r.jit.regLevelsFound, r.jit.viewsMade, r.jit.regLazyMade, records}
				if got := run(`plain(1000)`); got != want {
					t.Fatalf("plain(1000) = %s, the interpreter's %s", got, want)
				}
				now := jitFrameWork{r.jit.regLevelsFound - was.found, r.jit.viewsMade - was.views, r.jit.regLazyMade - was.lazyMade, records - was.records}
				if i > 20 && now == last {
					return now
				}
				last = now
			}
			countFatalf(t, "the plain loop's work does not settle: %+v", last)
			return last
		}
		before := measure()
		if jitGensLinkedForTest(r) {
			t.Fatal("a generator's steps linked before any generator ran")
		}
		if before.views == 0 {
			countFatalf(t, "the plain loop views no level: %+v; the test tests nothing", before)
		}
		for range 30 {
			if got := run(`gens(1000)`); got != want {
				t.Fatalf("gens(1000) = %s, plain(1000) = %s", got, want)
			}
		}
		if !jitGensLinkedForTest(r) {
			countFatalf(t, "no generator's steps linked to native callers: the test tests nothing")
		}
		after := measure()
		run(`hold(3000)`)
		live := measure()
		t.Logf("plain(1000) = %s; before %+v, after a generator %+v, one suspended %+v", want, before, after, live)
		for _, w := range []jitFrameWork{after, live} {
			if w.found > before.found || w.views > before.views || w.lazyMade > before.lazyMade || w.records > before.records {
				countErrorf(t, "the plain loop's work grew: %+v before any generator, %+v after", before, w)
			}
		}
	})
}

// gensAmongSetup's calls of Go have generators among their levels, or live
// and not among them, at every depth and in each way one ends.
const gensAmongSetup = `
	const src = [3, 1, 2]
	function go(x) { with ({}) {} if (x === 17) throw new RangeError('at ' + x); return x + 1 }
	function trace(x) { with ({}) {} return new Error('t').stack.split('\n').slice(0, 9).map(l => l.trim()).join('|') + x }
	function callers(x) { with ({}) {} const c = callers.caller; return (c ? c.name : 'none') + x }
	function deep(n, x) { return n === 0 ? src.slice(0, 2).length + go(x) : deep(n - 1, x) + 1 }
	function deepCaught(n, x) { try { return deep(n, x) } catch (e) { return -e.message.length } }
	function deepLeave(n, x) { return n === 0 ? x * 2 : deepLeave(n - 1, x) + 1 }
	function deepTrace(n, x) { return n === 0 ? trace(x) : deepTrace(n - 1, x) }
	function deepCaller(n, x) { return n === 0 ? callers(x) + '' : deepCaller(n - 1, x) + '' }
	function deepEach(n, x) { let s = 0; if (n === 0) src.forEach(v => { s += v + go(x) }); else s = deepEach(n - 1, x) + 1; return s }
	function deepTail(n, x) { 'use strict'; if (n === 0) return deepCaught(1, x); return deepTail(n - 1, x) }

	function* g1(n, d) { for (let i = 0; i < n; i++) yield deepCaught(d, i % 20) }
	function at(d) { let s = 0; for (const v of g1(60, d)) s += v; return s }
	function* outer(n, d) { for (const v of g1(n, d)) yield v + deepCaught(d, 1) }
	function* outer2(n, d) { for (const v of outer(n, d)) yield v + deepCaught(d, 2) }
	function nested(d) { let s = 0; for (const v of outer2(40, d)) s += v; return s }
	function under(n, d) { return n === 0 ? nested(d) : under(n - 1, d) + deepCaught(2, 3) }

	function* thrower(n) { for (let i = 0; i < n; i++) yield deep(3, i) }
	function throws() { let s = 0; for (let k = 0; k < 20; k++) { try { for (const v of thrower(30)) s += v } catch (e) { s += e.message.length * 1000 } s += deepCaught(3, k) } return s }
	function early() { let s = 0; for (let k = 0; k < 20; k++) { for (const v of g1(30, 2)) { s += v; if (v > 8) break } s += deepCaught(3, k) } return s }
	function dropped() { let s = 0; for (let k = 0; k < 20; k++) { const g = g1(30, 2); s += g.next().value + deepCaught(2, k) + g.next().value + deepCaught(4, k) } return s }
	function returned() { let s = 0; for (let k = 0; k < 20; k++) { const g = g1(9, 2); s += g.next().value; s += g.return(5).value + deepCaught(2, k); s += g.next().done ? 1 : 2 } return s }
	const both = g1(1e9, 1)
	function apart() { let s = 0; for (let k = 0; k < 100; k++) s += both.next().value + deepCaught(4, k % 20); return s }

	function* leaver(n, x) { for (let i = 0; i < n; i++) yield deepLeave(4, i < n - 1 ? i : x) }
	function leaves(x) { let s = ''; for (let k = 0; k < 30; k++) { let t = 0; for (const v of leaver(10, k < 29 ? 1 : x)) t += v; s += t + ',' + deepLeave(3, k) + ';' } return s }
	function* tracer(n, d) { for (let i = 0; i < n; i++) yield deepTrace(d, i) }
	function traces(d) { let s = ''; for (const v of tracer(20, d)) s = v; return s + deepTrace(d, 1) }
	function* callered(n, d) { for (let i = 0; i < n; i++) yield d < 0 ? callers(i) + '' : deepCaller(d, i) }
	function caller(d) { let s = ''; for (const v of callered(20, d)) s = v + s.length; return s + deepCaller(1, 1) }
	function* eacher(n) { for (let i = 0; i < n; i++) yield deepEach(2, i % 9) }
	function each() { let s = 0; for (const v of eacher(40)) s += v; src.forEach(v => { for (const w of eacher(3)) s += w * v; s += deepEach(1, v) }); return s }
	function* tailer(n) { for (let i = 0; i < n; i++) yield deepTail(i % 5, i % 20) }
	function tails() { let s = 0; for (const v of tailer(60)) s += v + deepTail(2, 3); return s }
	function* sent() { let x = 0; for (;;) x = yield deepCaught(2, x % 20) }
	function sends() { const g = sent(); g.next(); let s = 0; for (let i = 0; i < 60; i++) s += g.next(i).value + deepCaught(1, i % 20); return s }
	function fills() { let s = 0; for (let i = 0; i < 40; i++) { const [a, b] = g1(5, 2); s += a + b + deepCaught(2, i % 20) } return s }
`

// TestJITGeneratorsAmongLevels holds the calls of Go, the exits and the
// stack traces of levels with a generator's resumption among them, at each
// depth and beside live ones that are not, to the interpreter's answers;
// and the question whether one is among them (jitRegGensIn), which a
// level's depth word answers (abi.DepthGens), to the levels as a walk of
// their frame records finds them, each answer: both met deep, with none
// among the levels after generators ran, and under stress.
func TestJITGeneratorsAmongLevels(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	once := []string{`at(0)`, `at(1)`, `at(7)`, `nested(0)`, `nested(3)`, `under(4, 2)`, `throws()`, `early()`, `dropped()`, `returned()`, `apart()`,
		`leaves(1)`, `leaves(1.5)`, `leaves('4')`, `traces(0)`, `traces(4)`, `caller(-1)`, `caller(0)`, `caller(3)`, `each()`, `tails()`, `sends()`, `fills()`}
	rounds := slices.Repeat(once, 3)
	for _, c := range []jitStressConfig{{}, {threshold: true, budget: 3, deopt: 7}} {
		for _, inline := range []bool{true, false} {
			t.Run(fmt.Sprintf("stress=%+v/inline=%v", c, inline), func(t *testing.T) {
				t.Parallel()
				regFourParallel(t, func(t *testing.T) {
					var mu sync.Mutex
					// The deepest walk of each answer.
					var deepest [2]int
					jitTestSwitch(t, func(jc *jitTestConfig) {
						if !inline {
							jc.noInline = func(*bytecode.Function) bool { return true }
						}
						jc.levelsCheck = func(r *Runtime, what, root, idx int, e *jitRegEntry, got int) {
							if err := jitLevelsCheck(r, what, root, idx, e, got); err != nil {
								panic("vm: the levels answered wrongly: " + err.Error())
							}
							if what != jitLevelsGens {
								return
							}
							gens, n, ok := jitGensWalked(r, root, idx)
							if !ok {
								return
							}
							if gens != (got != 0) {
								panic(fmt.Sprintf("vm: the depth word says a generator among %d levels: %v; the records %v", n, got != 0, gens))
							}
							mu.Lock()
							defer mu.Unlock()
							if got == 0 && !jitGensLinkedForTest(r) {
								return
							}
							deepest[got] = max(deepest[got], n)
						}
					})
					r := jitAgreesForTestWith(t, c, gensAmongSetup, rounds...)
					if !jitGensLinkedForTest(r) {
						countFatalf(t, "no generator's steps linked to native callers: the test tests nothing")
					}
					mu.Lock()
					defer mu.Unlock()
					if deepest[0] < 4 || deepest[1] < 4 {
						countErrorf(t, "the deepest levels asked of: %d with none among them, %d with one; want at least 4 of each", deepest[0], deepest[1])
					}
					t.Logf("the deepest levels asked of: %d with none among them, %d with one", deepest[0], deepest[1])
				})
			})
		}
	}
}
