//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"context"
	"errors"
	"fmt"
	"runtime"
	"testing"
	"time"
)

// TestBridgeStackBalanced ends levels the handlers' bridge entered in
// every way one ends -- a return, Go's take of it at a call of Go, a
// throw through it to the interpreter's try, a deoptimization in it, a
// generator resumed and suspended in it, a lazy exit of its code
// invalidated while it ran a callee, levels nested through jitIn with
// arguments kept and constructions at both, and a deadline that stops the
// run inside it -- and holds the bridge stack (jitState's bridges) to
// what the levels pushed: the interpreter's answers, the stack empty and
// the argument stack where it began as each run returns, and the way the
// case is about taken (jitBridgeStackCheck checks the stack against the
// bridged contexts at each take and turn's end besides).
func TestBridgeStackBalanced(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name, setup, src string
		// refused are the functions kept from the optimizing tier, whose
		// calls are the interpreter's handlers'.
		refused []string
		// takes says Go took a level over; deopts that a deoptimization
		// left one; invalidates that code was invalidated while a level
		// ran it, which left at its call's return (a lazy exit).
		takes, deopts, invalidates bool
	}{
		{name: "return", setup: `
function add(a, b) { var t = a; for (var k = 0; k < 2; k++) t += b; return t - b }
function caller(n) { var s = 0; for (var i = 0; i < n; i++) s += add(i, 1); return s }`,
			src: `"" + caller(400)`, refused: []string{"caller"}},
		{name: "take", setup: `
function host(x) { var t = 0; for (var k = 0; k < 1; k++) t += Object.keys({a: x, b: 1}).length + x; return t }
function caller(n) { var s = 0; for (var i = 0; i < n; i++) s += host(i); return s }`,
			src: `"" + caller(400)`, refused: []string{"caller"}, takes: true},
		{name: "throw", setup: `
function thrower(x) { var t = x; for (var k = 0; k < 1; k++) { if (x % 13 === 7) throw new Error("t" + x); if (x % 17 === 3) null.p } return t }
function caller(n) { var s = ""; for (var i = 0; i < n; i++) { try { s += thrower(i) } catch (e) { s += e.constructor.name } } return s }`,
			src: `"" + caller(400)`, refused: []string{"caller"}},
		{name: "deopt", setup: `
function num(x) { var t = 0; for (var k = 0; k < 2; k++) t += x * 2; return t }
function caller(n) { var s = 0; for (var i = 0; i < n; i++) s += num(i); return s + ":" + num("3") + ":" + num(1.5) }`,
			src: `"" + caller(400)`, refused: []string{"caller"}, deopts: true},
		{name: "lazy", setup: `
var proto = { m() { return 1 } };
var o = Object.create(proto);
function g(i) { if (i === 300) proto.m = function () { return 2 }; return i }
function f(i) { var t = 0; for (var k = 0; k < 1; k++) t += g(i) + o.m(); return t }
function caller(n) { var s = 0; for (var i = 0; i < n; i++) s += f(i); return s }`,
			src: `"" + caller(400)`, refused: []string{"caller"}, invalidates: true},
		{name: "generator", setup: `
function* gen(n) { for (var i = 0; i < n; i++) yield i * 2 }
function steps(x) { var t = 0; var it = gen(3); for (var k = 0; k < 3; k++) t += it.next().value + x; return t }
function caller(n) { var s = 0; for (var i = 0; i < n; i++) s += steps(i); return s }`,
			src: `"" + caller(400)`, refused: []string{"caller"}},
		{name: "nested", setup: `
function Point(x, y) { this.x = x; this.y = y; for (var k = 0; k < 1; k++) this.s = arguments.length }
function inner(a, b) { var t = 0; for (var k = 0; k < 1; k++) t += arguments.length + a + (b | 0); return t + new Point(a, b).s }
function via(f, a) { return f(a, 1, 2) }
function outer(a, b) { var t = 0; for (var k = 0; k < 1; k++) t += via(inner, a) + arguments.length; return t + new Point(a).x }
function caller(n) { var s = 0; for (var i = 0; i < n; i++) s += outer(i, 2, 3); return s }`,
			src: `"" + caller(400)`, refused: []string{"caller", "via"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			want := bridgeStackReference(t, tc.setup, tc.src)
			for _, marking := range []bool{false, true} {
				t.Run(fmt.Sprintf("marking=%v", marking), func(t *testing.T) {
					t.Parallel()
					nativeMarking(t, marking)
					r := newTestRuntime(t, Config{JIT: true}.withNative(true))
					defer r.Close()
					r.SetJITWarmUp(1, 1)
					if _, err := r.Run(compileForTest(t, tc.setup)); err != nil {
						t.Fatal(err)
					}
					for _, name := range tc.refused {
						jitClosureOfForTest(t, r, name).closureCode.jitRegRefused = true
					}
					args := len(r.argStack)
					s := r.jitState()
					takes, deopts, invalidated := s.bridgeTakes[0]+s.bridgeTakes[1], s.guards, s.invalidated
					v, err := r.Run(compileForTest(t, tc.src))
					if err != nil {
						t.Fatal(err)
					}
					if got := v.String().Go(); got != want {
						t.Errorf("bridged %s, want %s", got, want)
					}
					bridgeStackEmptyForTest(t, r, args)
					if ins, _, _ := r.JITBridgeCounts(); ins == 0 {
						t.Error("no call entered its code by the bridge")
					}
					if tc.takes && s.bridgeTakes[0]+s.bridgeTakes[1] == takes {
						t.Error("Go took no level over")
					}
					if tc.deopts && s.guards == deopts {
						t.Error("no deoptimization")
					}
					if tc.invalidates && s.invalidated == invalidated {
						t.Error("no code invalidated")
					}
				})
			}
		})
	}
}

// TestBridgeStackInterrupted stops a run with its deadline while a level
// the handlers' bridge entered spins in its loop: the run's error is the
// deadline's, and the bridge stack is empty as the run returns.
func TestBridgeStackInterrupted(t *testing.T) {
	// Serial: reads time against a deadline (the run's context's).
	const setup = `
function spin(x, lim) { var t = 0; for (;;) { t += x; if (t > lim) return t } }
function caller(n) { var s = 0; for (var i = 0; i < n; i++) s += spin(1, 100); return s + spin(1, Infinity) }
for (var w = 0; w < 5; w++) spin(1, 100)`
	r := newTestRuntime(t, Config{JIT: true}.withNative(true))
	defer r.Close()
	r.SetJITWarmUp(1, 1)
	if _, err := r.Run(compileForTest(t, setup)); err != nil {
		t.Fatal(err)
	}
	jitClosureOfForTest(t, r, "caller").closureCode.jitRegRefused = true
	args := len(r.argStack)
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	r.SetContext(ctx)
	_, err := r.Run(compileForTest(t, `"" + caller(10)`))
	if err == nil || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("the run ended with %v, want the deadline's error", err)
	}
	bridgeStackEmptyForTest(t, r, args)
	if ins, _, _ := r.JITBridgeCounts(); ins == 0 {
		t.Error("no call entered its code by the bridge")
	}
}

// bridgeStackReference is src's answer by the interpreter alone.
func bridgeStackReference(t *testing.T, setup, src string) string {
	t.Helper()
	r := newTestRuntime(t, Config{}.withNative(false))
	defer r.Close()
	if _, err := r.Run(compileForTest(t, setup)); err != nil {
		t.Fatal(err)
	}
	v, err := r.Run(compileForTest(t, src))
	if err != nil {
		t.Fatal(err)
	}
	return v.String().Go()
}

// bridgeStackEmptyForTest fails where r's bridge stack holds an entry, or
// its argument stack is not args long, as a run returns.
func bridgeStackEmptyForTest(t *testing.T, r *Runtime, args int) {
	t.Helper()
	if n := len(r.jit.bridges); n != 0 {
		t.Errorf("%d entries on the bridge stack as the run returned", n)
	}
	if n := len(r.argStack); n != args {
		t.Errorf("the argument stack %d long as the run returned, %d before", n, args)
	}
}

// TestBridgeStackClosureHeld holds what the bridge stack's entries name
// to the collector's rule: an entry's closure is a word the collector does
// not scan (jitBridgeEntry), read by the level's frame-making call by the
// handlers (levelFrame), while the level's frame and window hold it, and
// by its end (levelEnd), its frame gone, while its window's register 0,
// one of its caller's registers, holds the function. Each call's callee
// is a closure made for that call alone, which nothing else holds; its
// native callee calls in tail position; collections run at each take of a
// level (gcAtTake) and, from another goroutine, while levels run and end
// natively, the collector paced to run often. The interpreter's answers,
// the bridge stack empty after. Run under GODEBUG=gccheckmark=1 and
// checkptr too, it finds a closure freed while an entry named it.
func TestBridgeStackClosureHeld(t *testing.T) {
	// Serial: forces collections (runtime.GC at each take, gcAtTake, and
	// in a loop on another goroutine) and paces the collector.
	paceCollector(t, 1)
	const setup = `
function tail(x, k) { return x + k }
function via(x, k) { var t = 0; for (var j = 0; j < 1; j++) t = x; return tail(t, k) }
function mk(k) { return function (x) { var t = 0; for (var j = 0; j < 2; j++) t += via(x, k); if (x % 31 === 4) t += Object.keys({a: x}).length; return t } }
function caller(n) { var s = 0; for (var i = 0; i < n; i++) s += mk(i)(i) + [i, i + 1].length; return s }`
	want := bridgeStackReference(t, setup, `"" + caller(3000)`)
	r := newTestRuntime(t, Config{JIT: true}.withNative(true))
	defer r.Close()
	r.jitTest.gcAtTake = true
	r.SetJITWarmUp(1, 1)
	if _, err := r.Run(compileForTest(t, setup)); err != nil {
		t.Fatal(err)
	}
	jitClosureOfForTest(t, r, "caller").closureCode.jitRegRefused = true
	stop := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			select {
			case <-stop:
				return
			default:
				runtime.GC()
			}
		}
	}()
	args := len(r.argStack)
	v, err := r.Run(compileForTest(t, `"" + caller(3000)`))
	close(stop)
	<-done
	if err != nil {
		t.Fatal(err)
	}
	if got := v.String().Go(); got != want {
		t.Errorf("bridged %s, want %s", got, want)
	}
	bridgeStackEmptyForTest(t, r, args)
	s := r.jit
	if ins, _, _ := r.JITBridgeCounts(); ins == 0 {
		t.Error("no call entered its code by the bridge")
	}
	if s.bridgeTakes[0]+s.bridgeTakes[1] == 0 {
		t.Error("Go took no level over")
	}
}
