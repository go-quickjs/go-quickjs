//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"sync/atomic"
	"testing"
)

// TestBridgeRunsInPlace has the handlers' calls of a function whose calls
// go to the JIT, but whose code neither the bridge nor Go enters -- a
// leaf, which Go answers without its code, and code judged slow at its
// entries (entrySlow), either compiled for Go or for native callers alone
// (jitRegEntry's callee) -- run in place by the handlers, with no call of
// Go (nativeJITCall), on either side of the collector's marking: each had
// been a call of Go, about 875 ns, to be declined. The calls of code
// judged slow count toward its retry as Go's declines count
// (jitRegRetrySlow), and the call that retries it is Go's; code for native
// callers alone Go declines uncounted, and so do the handlers.
func TestBridgeRunsInPlace(t *testing.T) {
	// Serial: counts native exits (nativeCounting), which holds the
	// collector off.
	const (
		leaf   = "function f(a, b) { return a * b + 1 }"
		loop   = "function f(a, b) { var t = 0; for (var k = 0; k < 3; k++) t += a * b; return t + 1 }"
		caller = `
function g(n) { var s = 0; for (var i = 0; i < n; i++) s += f(i, 2); return s }`
	)
	// The calls the handlers made themselves (nativeCounters' calls): a
	// call of Go, which answers a leaf without a frame and runs code
	// judged slow in a run of its own, makes none.
	made := func(t *testing.T) int64 { return atomic.LoadInt64(&nativeCountsOf(t).calls) }
	for _, c := range []struct {
		name, f      string
		slow, callee bool
		want         func(n int) int
	}{
		{"leaf", leaf, false, false, func(n int) int { return n * n }},
		{"leaf for native callers", leaf, false, true, func(n int) int { return n * n }},
		{"slow", loop, true, false, func(n int) int { return 3*n*(n-1) + n }},
		{"slow for native callers", loop, true, true, func(n int) int { return 3*n*(n-1) + n }},
	} {
		t.Run(c.name, func(t *testing.T) {
			regBothMarkingNative(t, func(t *testing.T) {
				nativeCounting(t)
				r := newTestRuntime(t, Config{JIT: true}.withNative(true))
				t.Cleanup(func() { r.Close(); r.ReleaseClosed() })
				jitDefaultsForTest(r)
				r.jitStress.background = false
				if _, err := r.Run(compileForTest(t, c.f+caller)); err != nil {
					t.Fatal(err)
				}
				fv, _ := r.GetProp(Obj(r.Global()), r.Intern("f"))
				gv, _ := r.GetProp(Obj(r.Global()), r.Intern("g"))
				fcl, gcl := r.objFn(fv.Object()).closure, r.objFn(gv.Object()).closure
				if fcl.reg == nil {
					r.regOf(fcl)
				}
				if leaf := fcl.reg.leaf != regLeafNone; leaf == c.slow {
					t.Fatalf("f a leaf %v", leaf)
				}
				e := r.jitRegFor(fcl, fcl.reg)
				if e == nil || e.code == nil || e.life == nil {
					countSkipf(t, "f not compiled: %+v", e)
				}
				fcl.closureCode.setJITReg(e)
				gcl.closureCode.jitRegRefused = true
				e.callee = c.callee
				life := e.life
				if c.slow {
					life.entrySlow = true
					r.jitBridgeWordsForTest()
					life.retryAfterForTest(2)
				}
				run := func(n int) {
					t.Helper()
					v, err := r.Call(gv, Undefined, []Value{Float(float64(n))})
					if got, want := regNativeShow(r, v, err), c.want(n); got != itoaForTest(want) {
						t.Fatalf("g(%d) = %s, want %d", n, got, want)
					}
				}
				// The site's cache filled by its first call, a miss's, Go's.
				run(1)
				const n = 1000
				x, ins := made(t), r.jit.bridgeIns
				starts, slow := life.starts, life.slowCalls
				run(n)
				if d := made(t) - x; d != n {
					countErrorf(t, "%d of %d calls made by the handlers", d, n)
				}
				if d := r.jit.bridgeIns - ins; d != 0 {
					countErrorf(t, "%d calls entered f's code by the bridge", d)
				}
				if d := life.starts - starts; d != 0 {
					countErrorf(t, "Go entered f's code %d times", d)
				}
				want := uint64(0)
				if c.slow && !c.callee {
					want = n
				}
				if d := life.slowCalls - slow; d != want {
					countErrorf(t, "%d of %d calls counted toward the retry, want %d", d, n, want)
				}
				if !c.slow || c.callee {
					return
				}
				// The retry, at its call (jitNativeRetry<<slowBackoff
				// declines), Go's: two calls in place, the third Go's.
				at := life.slowFrom + jitNativeRetry
				life.slowCalls = at - 3
				run(3)
				if next := at + jitNativeRetry<<3; life.entrySlow || life.slowFrom+jitNativeRetry != next || life.slowBackoff != 3 {
					countErrorf(t, "not retried at its call: slow %v, the next at %d, want %d, backoff %d", life.entrySlow, life.slowFrom+jitNativeRetry, next, life.slowBackoff)
				}
			})
		})
	}
}

// TestBridgeInPlaceKeepsItsOwnArguments has the handlers run in place a
// function that keeps no arguments of its own after a call of one that does,
// and one that does after a call of one that does not: each frame keeps
// arguments where its own function does, not where the call before it did.
func TestBridgeInPlaceKeepsItsOwnArguments(t *testing.T) {
	// Serial: counts native exits (nativeCounting), which holds the
	// collector off.
	const src = `
function own(a, b) { return arguments[a & 1] }
function none(a, b) { for (var k = 0; k < 1; k++) b += a; return b }
function f(a, b) { for (var k = 0; k < 1; k++) probe(); return a }
function h(a, b) { for (var k = 0; k < 1; k++) probe(); return arguments[0] }
function afterOwn(n) { var s = 0; for (var i = 0; i < n; i++) { own(i, 2, 3); s += f(i, 7) } return s }
function afterNone(n) { var s = 0; for (var i = 0; i < n; i++) { none(i, 2); s += h(i, 7) } return s }`
	made := func(t *testing.T) int64 { return atomic.LoadInt64(&nativeCountsOf(t).calls) }
	for _, c := range []struct {
		name, f, g string
		kept       int
	}{{"none after its own", "f", "afterOwn", 0}, {"its own after none", "h", "afterNone", 2}} {
		t.Run(c.name, func(t *testing.T) {
			regBothMarkingNative(t, func(t *testing.T) {
				nativeCounting(t)
				r := newTestRuntime(t, Config{JIT: true}.withNative(true))
				t.Cleanup(func() { r.Close(); r.ReleaseClosed() })
				jitDefaultsForTest(r)
				r.jitStress.background = false
				probed, wrong := 0, 0
				r.objSetOwnRaw(r.global, r.atoms.intern("probe"), Obj(r.newNativeFunc("probe", 0, func(r *Runtime, _ Value, _ []Value) (Value, error) {
					f := r.frameAt(r.frameDepth - 1)
					if f.cl == nil {
						f = r.frameAt(r.frameDepth - 2)
					}
					if probed++; len(f.args) != c.kept || f.cl == nil || f.cl.fn.Name != c.f {
						wrong++
					}
					return Undefined, nil
				})), propWritable|propConfigurable)
				if _, err := r.Run(compileForTest(t, src)); err != nil {
					t.Fatal(err)
				}
				at := func(name string) (Value, *closure) {
					v, _ := r.GetProp(Obj(r.Global()), r.Intern(name))
					cl := r.objFn(v.Object()).closure
					if cl.reg == nil {
						r.regOf(cl)
					}
					return v, cl
				}
				for _, name := range []string{"own", "none", c.g} {
					_, cl := at(name)
					cl.closureCode.jitRegRefused = true
				}
				gv, _ := at(c.g)
				run := func(n int) {
					t.Helper()
					v, err := r.Call(gv, Undefined, []Value{Float(float64(n))})
					if got, want := regNativeShow(r, v, err), itoaForTest(n*(n-1)/2); got != want {
						t.Fatalf("%s(%d) = %s, want %s", c.g, n, got, want)
					}
				}
				// The sites fed, then the code, which the site's cache enters
				// in place from its next call on.
				run(2)
				_, fcl := at(c.f)
				e := r.jitRegFor(fcl, fcl.reg)
				if e == nil || e.code == nil || e.life == nil {
					t.Fatalf("%s not compiled: %+v", c.f, e)
				}
				fcl.closureCode.setJITReg(e)
				e.life.entrySlow = true
				r.jitBridgeWordsForTest()
				e.life.retryAfterForTest(2)
				run(2)
				const n = 100
				x, starts := made(t), e.life.starts
				probed, wrong = 0, 0
				run(n)
				if d := made(t) - x; d != 2*n {
					// A call that is due a poll is Go's, and each is under stress.
					countErrorf(t, "%d of %d calls made by the handlers", d, 2*n)
				}
				if d := e.life.starts - starts; d != 0 {
					t.Errorf("%s's code entered %d times", c.f, d)
				}
				if e.invalid || e.life.slowCalls < n {
					t.Errorf("%s's code invalid %v, %d calls counted toward its retry, want %d at least", c.f, e.invalid, e.life.slowCalls, n)
				}
				if probed != n || wrong != 0 {
					t.Errorf("%d of %d frames of %s do not keep the %d arguments its code asks for", wrong, probed, c.f, c.kept)
				}
			})
		})
	}
}
