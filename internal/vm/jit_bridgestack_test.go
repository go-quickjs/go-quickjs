//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"context"
	"errors"
	"fmt"
	"runtime"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"unsafe"

	"github.com/go-quickjs/go-quickjs/internal/heap"
	"github.com/go-quickjs/go-quickjs/internal/jit/abi"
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
					if got := r.strGo(v.String()); got != want {
						t.Errorf("bridged %s, want %s", got, want)
					}
					bridgeStackEmptyForTest(t, r, args)
					if ins, _, _ := r.JITBridgeCounts(); ins == 0 {
						countErrorf(t, "no call entered its code by the bridge")
					}
					if tc.takes && s.bridgeTakes[0]+s.bridgeTakes[1] == takes {
						countErrorf(t, "Go took no level over")
					}
					if tc.deopts && s.guards == deopts {
						countErrorf(t, "no deoptimization")
					}
					if tc.invalidates && s.invalidated == invalidated {
						countErrorf(t, "no code invalidated")
					}
				})
			}
		})
	}
}

// TestBridgeStackInterrupted stops a run with its deadline while a level
// the handlers' bridge entered spins in its loop: the run's error is the
// deadline's, and the bridge stack is empty as the run returns. That the
// bridge entered a level at all is a count, which stress may take away.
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
		countErrorf(t, "no call entered its code by the bridge")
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
	return r.strGo(v.String())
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
	if got := r.strGo(v.String()); got != want {
		t.Errorf("bridged %s, want %s", got, want)
	}
	bridgeStackEmptyForTest(t, r, args)
	s := r.jit
	if ins, _, _ := r.JITBridgeCounts(); ins == 0 {
		countErrorf(t, "no call entered its code by the bridge")
	}
	if s.bridgeTakes[0]+s.bridgeTakes[1] == 0 {
		countErrorf(t, "Go took no level over")
	}
}

// bridgeTailSetup is the tail-call cases' script: down calls, from the
// handlers (it is refused), a fresh closure g each time, whose code the
// bridge enters in the context a callback Go entered (dirty, strict code
// with a call in tail position) has just left its TailFrame and FrameThis
// in, at a depth of 0 or past tailCallDepth (d): g calls itself in tail
// position, then calls in tail position another optimized function, a
// function the interpreter runs (a with), a built-in, and the optimized
// one through call and apply -- strict code's, whose calls in tail
// position give their frame up (regTail). Past tailCallDepth g's frame is
// given to the callee's code natively where it has some, after which
// nothing holds g's closure but what holds the callee's; other's call of
// Go takes the level over, where the bridge stack's check holds its entry
// to its window. deep runs g's calls of itself a hundred thousand frames
// deep from there, which only frames given up let end without a
// RangeError, as in the interpreter.
const bridgeTailSetup = `
function other(x) { var t = 0; for (var j = 0; j < 2; j++) t += j; return x + t + Object.keys({ a: x }).length }
function dirty(v) { "use strict"; var t = 0; for (var j = 0; j < 4; j++) t += j; return other(v + t) }
function w(x) { var env = { x: x }; with (env) { return x + 1 } }
function mk(k) {
	"use strict";
	return function g(x, d) {
		var t = 0;
		for (var j = 0; j < 2; j++) t += j;
		if (d <= 0) {
			switch (k % 6) {
			case 0: return other(x + t);
			case 1: return w(x + t);
			case 2: return Math.max(x + t, k);
			case 3: return other.call(null, x + t);
			case 4: return other.apply(null, [x + t]);
			default: return x + t + k;
			}
		}
		return g(x + 1, d - 1);
	};
}
function down(n, d, r) { if (d > 0) return 1 + down(n, d - 1, r); var s = 0; for (var i = 0; i < n; i++) { s += [i].map(dirty)[0]; s += mk(i)(i, i % 3 === 0 ? r : i % 3) } return s }
function drive(n) { return "" + down(n, 0, 2) + "," + down(n, 40, 2) + "," + down(4, 40, 100000) }`

// TestBridgeTailCalls has the bridge enter code whose function makes
// calls in tail position (bridgeTailSetup), shallow and deep, of every
// kind of callee: the interpreter's answers, idle and while the collector
// marks, the bridge stack and the argument stack as they began, the
// calls entered by the bridge, and levels Go took over.
func TestBridgeTailCalls(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	want := bridgeStackReference(t, bridgeTailSetup, `drive(300)`)
	for _, marking := range []bool{false, true} {
		t.Run(fmt.Sprintf("marking=%v", marking), func(t *testing.T) {
			t.Parallel()
			if marking {
				jitMarkingForTest(t)
			}
			nativeMarking(t, marking)
			r := newTestRuntime(t, Config{JIT: true}.withNative(true))
			defer r.Close()
			r.jitStress = jitStressConfig{}
			r.SetJITWarmUp(1, 1)
			r.SetJITBackground(false)
			if _, err := r.Run(compileForTest(t, bridgeTailSetup)); err != nil {
				t.Fatal(err)
			}
			jitClosureOfForTest(t, r, "down").closureCode.jitRegRefused = true
			if _, err := r.Run(compileForTest(t, `drive(30)`)); err != nil {
				t.Fatal(err)
			}
			bridged0, _, _ := r.JITBridgeCounts()
			takes0 := r.jit.bridgeTakes[0] + r.jit.bridgeTakes[1]
			args := len(r.argStack)
			v, err := r.Run(compileForTest(t, `drive(300)`))
			if err != nil {
				t.Fatal(err)
			}
			if got := r.strGo(v.String()); got != want {
				t.Errorf("got %s, want %s", got, want)
			}
			bridgeStackEmptyForTest(t, r, args)
			bridged, _, _ := r.JITBridgeCounts()
			if bridged-bridged0 < 300 {
				t.Errorf("%d calls entered by the bridge, want 300 at least", bridged-bridged0)
			}
			if r.jit.bridgeTakes[0]+r.jit.bridgeTakes[1] == takes0 {
				t.Error("Go took no level the bridge entered over")
			}
		})
	}
}

// TestBridgeTailFramed has a level the bridge entered call the
// interpreter first (w, a with), which makes it a frame of the handlers'
// (nativegen's levelFrame), and then, past tailCallDepth, give its frame
// natively to h, which calls the interpreter too and whose code leaves
// for Go -- a property of a Proxy, a call of Go -- where Go takes the
// level over: the frame's state is h's
// then, not the function's the bridge entered, which had Go run h's
// instruction with the other's register code. The interpreter's answers,
// idle and while the collector marks.
func TestBridgeTailFramed(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	const setup = `
function w(x) { var env = { x: x }; with (env) { return x + 1 } }
var px = new Proxy({ v: 1 }, {});
function h(y) { "use strict"; var t = 0; for (var k = 0; k < 2; k++) t += k; t += w(y); return y + t + px.v + Object.keys(px).length }
function mk(k) {
	"use strict";
	return function f(x, d) { var t = 0; for (var j = 0; j < 2; j++) t += j; t += w(x); if (d > 0) return f(x + 1, d - 1); return h(x + t + k) };
}
function down(n, d) { if (d > 0) return 1 + down(n, d - 1); var s = 0; for (var i = 0; i < n; i++) s += mk(i)(i, 2); return s }
function drive(n) { return "" + down(n, 0) + "," + down(n, 40) }`
	want := bridgeStackReference(t, setup, `drive(300)`)
	for _, marking := range []bool{false, true} {
		t.Run(fmt.Sprintf("marking=%v", marking), func(t *testing.T) {
			t.Parallel()
			if marking {
				jitMarkingForTest(t)
			}
			nativeMarking(t, marking)
			r := newTestRuntime(t, Config{JIT: true}.withNative(true))
			defer r.Close()
			r.jitStress = jitStressConfig{}
			r.SetJITWarmUp(1, 1)
			r.SetJITBackground(false)
			if _, err := r.Run(compileForTest(t, setup)); err != nil {
				t.Fatal(err)
			}
			jitClosureOfForTest(t, r, "down").closureCode.jitRegRefused = true
			if _, err := r.Run(compileForTest(t, `drive(30)`)); err != nil {
				t.Fatal(err)
			}
			bridged0, _, _ := r.JITBridgeCounts()
			args := len(r.argStack)
			v, err := r.Run(compileForTest(t, `drive(300)`))
			if err != nil {
				t.Fatal(err)
			}
			if got := r.strGo(v.String()); got != want {
				t.Errorf("got %s, want %s", got, want)
			}
			bridgeStackEmptyForTest(t, r, args)
			if bridged, _, _ := r.JITBridgeCounts(); bridged-bridged0 < 300 {
				countErrorf(t, "%d calls entered by the bridge, want 300 at least", bridged-bridged0)
			}
		})
	}
}

// TestBridgeTailFramedUnmade is TestBridgeTailFramed where Go takes the
// level over at once after the give -- h makes no call by the handlers
// first, which would make its frame's state h's natively (nativegen's
// levelFrame) -- and where the frame the level's call by the handlers
// made is one Go has not made (nativeMake): its slot's fields, its base
// among them, are those of the frame g last made there, at another
// window, with a stack trace. The frame's state Go makes h's at the take
// (jitBridgeFrame) is at the level's window, not at the base the slot
// holds, which had the handlers run h on g's old window. From the
// handlers and from baseline code, idle and while the collector marks:
// the interpreter's answers.
func TestBridgeTailFramedUnmade(t *testing.T) {
	t.Parallel()
	// Of calls that the bridge enters, no check being due.
	collectWhenDue(t)
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	const setup = `
function w(x) { var env = { x: x }; with (env) { return x + 1 } }
var px = new Proxy({ v: 1 }, {});
function h(y) { "use strict"; var t = 0; for (var k = 0; k < 2; k++) t += k; return y + t + px.v + Object.keys(px).length }
function mk(k) {
	"use strict";
	return function f(x, d) { var t = 0; for (var j = 0; j < 2; j++) t += j; t += w(x); if (d > 0) return f(x + 1, d - 1); return h(x + t + k) };
}
function g(a, b, c, d, e) { var env = { a: a }; with (env) { return new Error("e").stack.length > 0 ? a : b } }
function down(n, d) {
	if (d > 0) return 1 + down(n, d - 1);
	var s = 0;
	for (var i = 0; i < n; i++) {
		var p0 = i, p1 = i + 1, p2 = i + 2, p3 = i + 3, p4 = i + 4, p5 = i + 5;
		s += g(p0, p1, p2, p3, p4 + p5) + mk(i)(i, 2);
	}
	return s;
}
function drive(n) { return "" + down(n, 0) + "," + down(n, 40) }`
	want := bridgeStackReference(t, setup, `drive(300)`)
	for _, baseline := range []bool{false, true} {
		for _, marking := range []bool{false, true} {
			t.Run(fmt.Sprintf("baseline=%v/marking=%v", baseline, marking), func(t *testing.T) {
				t.Parallel()
				if baseline {
					setTestSwitch(t, func(c *testConfig) { c.jit.baselineTier, c.jit.baselineFirst = true, true })
				}
				if marking {
					jitMarkingForTest(t)
				}
				nativeMarking(t, marking)
				r := newTestRuntime(t, Config{JIT: true}.withNative(true))
				defer r.Close()
				r.jitStress = jitStressConfig{}
				r.SetJITWarmUp(1, 1)
				r.SetJITBackground(false)
				if _, err := r.Run(compileForTest(t, setup)); err != nil {
					t.Fatal(err)
				}
				jitClosureOfForTest(t, r, "down").closureCode.jitRegRefused = true
				if _, err := r.Run(compileForTest(t, `drive(30)`)); err != nil {
					t.Fatal(err)
				}
				bridged0, _, _ := r.JITBridgeCounts()
				takes0 := r.jit.bridgeTakes[0] + r.jit.bridgeTakes[1]
				args := len(r.argStack)
				v, err := r.Run(compileForTest(t, `drive(300)`))
				if err != nil {
					t.Fatal(err)
				}
				if got := r.strGo(v.String()); got != want {
					t.Errorf("got %s, want %s", got, want)
				}
				bridgeStackEmptyForTest(t, r, args)
				if bridged, _, _ := r.JITBridgeCounts(); bridged-bridged0 < 300 {
					t.Errorf("%d calls entered by the bridge, want 300 at least", bridged-bridged0)
				}
				if r.jit.bridgeTakes[0]+r.jit.bridgeTakes[1]-takes0 < 300 {
					t.Error("Go took fewer than 300 levels the bridge entered over")
				}
			})
		}
	}
}

// bridgeTailThrowSetup is TestBridgeTailGivenThrows' script: X, a level
// the bridge entered that Go takes over at a call of Go (Object.keys,
// every fifth call), past tailCallDepth gives its frame by Go to cells,
// whose captured registers are in cells of their own, which a closure it
// keeps captures; cells' code leaves for Go at a property of a Proxy,
// which opens the cells on the window's registers (jitRegReopenCells), and
// one call in seven throws there. The frame ends with the throw, which the
// caller catches (down) or Go's caller meets (downU), and the closures
// read what they captured later (later).
const bridgeTailThrowSetup = `
var px = new Proxy({ v: 7 }, {});
var seen = [];
function cells(y) {
	"use strict";
	var a = y + 1, b = y * 2;
	seen.push(function () { return a + ":" + b });
	var t = px.v;
	if (y % 7 === 3) throw new Error("e" + y + ":" + t);
	return a + b + t;
}
function X(i, d) { "use strict"; var t = i % 5 === 0 ? Object.keys({ i: i }).length : 1; if (d > 0) return X(i + t - 1, d - 1); return cells(i) }
function down(n, d) {
	if (d > 0) return down(n, d - 1);
	var s = "";
	for (var i = 0; i < n; i++) {
		try { s += X(i, 2) + ";" } catch (e) { s += e.message + ";" }
	}
	return s;
}
function downU(n, d) {
	if (d > 0) return downU(n, d - 1);
	var s = "";
	for (var i = 0; i < n; i++) if (i % 7 !== 3) s += X(i, 2) + ";";
	return s + X(n, 2);
}
function later() { var s = ""; for (var j = 0; j < seen.length; j++) s += seen[j]() + ";"; seen = []; return s }
function drive(n) { return down(n, 0) + "/" + down(n, 40) + "/" + later() }`

// TestBridgeTailGivenThrows is TestBridgeTailGivenCells for a frame Go
// gave to code with captured variables that throws there
// (bridgeTailThrowSetup): its end, the throw's, in the handlers or in Go, closes the
// cells as cells' captures say (nativeGiven); caught by the caller, and
// met by Go's caller -- its program's run ends with the error -- the
// closures read what they captured afterwards. From the handlers and from
// baseline code, idle and while the collector marks: the interpreter's
// answers, the frames given by Go.
func TestBridgeTailGivenThrows(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	// uncaught runs downU deep past tailCallDepth until its last call
	// throws out of the run, then later, as its own run.
	uncaught := func(t *testing.T, r *Runtime) string {
		_, err := r.Run(compileForTest(t, `downU(38, 40)`))
		if err == nil {
			t.Fatal("downU threw nothing")
		}
		thrown := err.Error()
		v, err2 := r.Run(compileForTest(t, `later()`))
		if err2 != nil {
			t.Fatal(err2)
		}
		return thrown + "/" + r.strGo(v.String())
	}
	ref := newTestRuntime(t, Config{}.withNative(false))
	defer ref.Close()
	if _, err := ref.Run(compileForTest(t, bridgeTailThrowSetup)); err != nil {
		t.Fatal(err)
	}
	v, err := ref.Run(compileForTest(t, `drive(200)`))
	if err != nil {
		t.Fatal(err)
	}
	want := ref.strGo(v.String())
	wantU := uncaught(t, ref)
	for _, baseline := range []bool{false, true} {
		for _, marking := range []bool{false, true} {
			t.Run(fmt.Sprintf("baseline=%v/marking=%v", baseline, marking), func(t *testing.T) {
				t.Parallel()
				if baseline {
					setTestSwitch(t, func(c *testConfig) { c.jit.baselineTier, c.jit.baselineFirst = true, true })
				}
				if marking {
					jitMarkingForTest(t)
				}
				nativeMarking(t, marking)
				r := newTestRuntime(t, Config{JIT: true}.withNative(true))
				defer r.Close()
				r.jitStress = jitStressConfig{}
				r.SetJITWarmUp(1, 1)
				r.SetJITBackground(false)
				if _, err := r.Run(compileForTest(t, bridgeTailThrowSetup)); err != nil {
					t.Fatal(err)
				}
				jitClosureOfForTest(t, r, "down").closureCode.jitRegRefused = true
				jitClosureOfForTest(t, r, "downU").closureCode.jitRegRefused = true
				for range 3 {
					if _, err := r.Run(compileForTest(t, `drive(20)`)); err != nil {
						t.Fatal(err)
					}
				}
				given0 := r.jit.tailsGiven
				args := len(r.argStack)
				v, err := r.Run(compileForTest(t, `drive(200)`))
				if err != nil {
					t.Fatal(err)
				}
				if got := r.strGo(v.String()); got != want {
					t.Errorf("caught: got %.300s, want %.300s", got, want)
				}
				bridgeStackEmptyForTest(t, r, args)
				if r.jit.tailsGiven-given0 < 20 {
					t.Errorf("Go gave %d frames, want 20 at least", r.jit.tailsGiven-given0)
				}
				if got := uncaught(t, r); got != wantU {
					t.Errorf("uncaught: got %.300s, want %.300s", got, wantU)
				}
			})
		}
	}
}

// TestBridgeCodeDroppedWhileRunning has Go let go of the code of a level
// the bridge entered while the level runs a call it made by the handlers
// (w, a with, which calls dropOuter): the level is not taken, and the
// retired list keeps its code (regClose, regInUse), which its entry names
// (jitBridgeEntry's e) -- what the bridge stack's check holds at the take
// that follows (Object.keys) -- and which its end reads (levelEnd). From
// the handlers and from baseline code, idle and while the collector
// marks: the interpreter's answers, code let go of while a level ran it.
func TestBridgeCodeDroppedWhileRunning(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	const setup = `
function w(x) { var env = { x: x }; with (env) { return dropOuter(x) + x } }
function outer(i) { var t = 0; for (var k = 0; k < 2; k++) t += k; t += w(i); if (i % 3 === 0) t += Object.keys({ a: i }).length; return t + i }
function down(n) { var s = 0; for (var i = 0; i < n; i++) s += outer(i); return s }`
	ref := func(t *testing.T) string {
		r := newTestRuntime(t, Config{}.withNative(false))
		defer r.Close()
		r.objSetOwnRaw(r.global, r.atoms.intern("dropOuter"), r.NewFunction("dropOuter", 1,
			func(*Runtime, Value, []Value) (Value, error) { return Int(0), nil }), propWritable|propConfigurable)
		if _, err := r.Run(compileForTest(t, setup)); err != nil {
			t.Fatal(err)
		}
		v, err := r.Run(compileForTest(t, `"" + down(300)`))
		if err != nil {
			t.Fatal(err)
		}
		return r.strGo(v.String())
	}
	want := ref(t)
	for _, baseline := range []bool{false, true} {
		for _, marking := range []bool{false, true} {
			t.Run(fmt.Sprintf("baseline=%v/marking=%v", baseline, marking), func(t *testing.T) {
				t.Parallel()
				if baseline {
					setTestSwitch(t, func(c *testConfig) { c.jit.baselineTier, c.jit.baselineFirst = true, true })
				}
				if marking {
					jitMarkingForTest(t)
				}
				nativeMarking(t, marking)
				r := newTestRuntime(t, Config{JIT: true}.withNative(true))
				defer r.Close()
				r.jitStress = jitStressConfig{}
				r.SetJITWarmUp(1, 1)
				r.SetJITBackground(false)
				var outer *closure
				armed, retired := false, 0
				r.objSetOwnRaw(r.global, r.atoms.intern("dropOuter"), r.NewFunction("dropOuter", 1,
					func(rt *Runtime, _ Value, args []Value) (Value, error) {
						if !armed || int(args[0].Number())%10 != 9 {
							return Int(0), nil
						}
						if e := outer.closureCode.jitReg; e != nil && e.cached && rt.jit.regCache[e.key] == e {
							rt.jit.dropReg(e.key, e)
							if slices.Contains(rt.jit.regRetired, e) && len(rt.jit.bridges) != 0 {
								retired++
							}
						}
						return Int(0), nil
					}), propWritable|propConfigurable)
				if _, err := r.Run(compileForTest(t, setup)); err != nil {
					t.Fatal(err)
				}
				outer = jitClosureOfForTest(t, r, "outer")
				jitClosureOfForTest(t, r, "down").closureCode.jitRegRefused = true
				if _, err := r.Run(compileForTest(t, `down(30)`)); err != nil {
					t.Fatal(err)
				}
				armed = true
				bridged0, _, _ := r.JITBridgeCounts()
				args := len(r.argStack)
				v, err := r.Run(compileForTest(t, `"" + down(300)`))
				if err != nil {
					t.Fatal(err)
				}
				if got := r.strGo(v.String()); got != want {
					t.Errorf("got %s, want %s", got, want)
				}
				bridgeStackEmptyForTest(t, r, args)
				if bridged, _, _ := r.JITBridgeCounts(); bridged-bridged0 < 100 {
					countErrorf(t, "%d calls entered by the bridge, want 100 at least", bridged-bridged0)
				}
				if retired == 0 {
					countErrorf(t, "no code let go of while a level the bridge entered ran it")
				}
			})
		}
	}
}

// bridgeTailGenericSetup is TestBridgeTailFramedGeneric's script: X,
// strict code down calls from the handlers or from its baseline code (it
// is refused the optimizing tier), calls the interpreter first (w, a
// with), which makes its level a frame of the handlers' (nativegen's
// levelFrame), and past tailCallDepth calls one of twelve functions in
// tail position, a call its site holds too many functions for (a generic
// jump, mir's genericWindowTailJump), which gives X's frame to that one's
// code natively, a function with more registers than X; that one calls
// the interpreter twice (w2), on the level's frame state, with values
// live in its registers across the calls.
func bridgeTailGenericSetup() string {
	src := `function w(x) { var env = { x: x }; with (env) { return x + 1 } }
function w2(y) { var env = { y: y }; with (env) { return y + new Error("e").stack.split("\n").slice(1, 4).join("|") } }
var ys = [];
`
	for q := 0; q < 12; q++ {
		src += fmt.Sprintf("ys.push(function y%d(v) { \"use strict\"; var t = %d; for (var k = 0; k < 2; k++) t += k; "+
			"var a = v + 1, b = v + 2, c = v + 3, d = v + 4, e = v + 5, f = v + 6, g = v + 7, h = v + 8, j = v + 9, l = v + 10; "+
			"var r = w2(v + t) + w2(v); return r + [a, b, c, d, e, f, g, h, j, l].join(\",\") + t });\n", q, q)
	}
	return src + `function X(i, d) { "use strict"; w(i); if (d > 0) return X(i, d - 1); return ys[i % 12](i) }
function down(n, d) { if (d > 0) return down(n, d - 1) + ""; var s = ""; for (var i = 0; i < n; i++) s += X(i, 2) + ";"; return s }
function drive(n) { return down(n, 0) + "/" + down(n, 40) }`
}

// TestBridgeTailFramedGeneric has a level the bridge entered, which a
// call by the handlers made a frame of theirs, give its frame by a
// generic jump in tail position to another function's code, which calls
// the interpreter (bridgeTailGenericSetup): the handlers' frame state is
// the function's whose code the level runs then, not the one the bridge
// entered, which it had kept until Go took the level over -- the VM's
// stack's top a callee's return made of it below the registers of the
// code the level ran, where the next call's window wrote over them. From the handlers and from
// baseline code, idle and while the collector marks: the interpreter's
// answers.
func TestBridgeTailFramedGeneric(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	setup := bridgeTailGenericSetup()
	want := bridgeStackReference(t, setup, `drive(200)`)
	for _, baseline := range []bool{false, true} {
		for _, marking := range []bool{false, true} {
			t.Run(fmt.Sprintf("baseline=%v/marking=%v", baseline, marking), func(t *testing.T) {
				t.Parallel()
				if baseline {
					setTestSwitch(t, func(c *testConfig) { c.jit.baselineTier, c.jit.baselineFirst = true, true })
				}
				if marking {
					jitMarkingForTest(t)
				}
				nativeMarking(t, marking)
				r := newTestRuntime(t, Config{JIT: true}.withNative(true))
				defer r.Close()
				r.jitStress = jitStressConfig{}
				r.SetJITWarmUp(1, 1)
				r.SetJITBackground(false)
				if _, err := r.Run(compileForTest(t, setup)); err != nil {
					t.Fatal(err)
				}
				jitClosureOfForTest(t, r, "down").closureCode.jitRegRefused = true
				for range 3 {
					if _, err := r.Run(compileForTest(t, `drive(20)`)); err != nil {
						t.Fatal(err)
					}
				}
				bridged0, _, _ := r.JITBridgeCounts()
				args := len(r.argStack)
				v, err := r.Run(compileForTest(t, `drive(200)`))
				if err != nil {
					t.Fatal(err)
				}
				if got := r.strGo(v.String()); got != want {
					t.Errorf("got %.300s, want %.300s", got, want)
				}
				bridgeStackEmptyForTest(t, r, args)
				if bridged, _, _ := r.JITBridgeCounts(); bridged-bridged0 < 200 {
					countErrorf(t, "%d calls entered by the bridge, want 200 at least", bridged-bridged0)
				}
			})
		}
	}
}

// TestBridgeTailGivenCells has Go give the frame of a level the bridge
// entered, which Go took over at a call of Go (Object.keys, every fifth
// call), past tailCallDepth to cells, whose captured registers are in
// cells of their own and which calls map in tail position: its code
// leaves for Go there, which opens the cells on the window's registers
// (jitRegReopenCells), and makes the call once the frame is gone. The
// native loop's state of the frame is cells' from the give (nativeGiven),
// and its end closes the cells, as cells' captures say. Left X's, which
// captures nothing, the cells stayed open on a window later frames wrote
// over, which the closures map was given read when called later. From
// the handlers and from baseline code, idle and while the collector
// marks: the interpreter's answers, the frames given by Go.
func TestBridgeTailGivenCells(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	const setup = `
function Node(i) { this.node = { body: [i, i + 1, i + 2], other: i } }
var seen = [];
Node.prototype.cells = function (key) {
	"use strict";
	var _this = this, node = this.node, container = node[key];
	if (Array.isArray(container)) {
		var f = function (_, k) { return key + ":" + container[k] + ":" + (_this.node === node) };
		seen.push(f);
		return container.map(f);
	}
	return [key + ":" + container];
};
var keys = ["body", "other", "body"];
function X(o, i, d) { "use strict"; var t = i % 5 === 0 ? Object.keys(o).length : 1; if (d > 0) return X(o, i + t - 1, d - 1); return o.cells(keys[i % 3]) }
function down(n, d) {
	if (d > 0) return down(n, d - 1);
	var s = "";
	for (var i = 0; i < n; i++) s += X(new Node(i), i, 2).join() + ";";
	return s;
}
function later() { var s = ""; for (var j = 0; j < seen.length; j++) s += seen[j](0, 1) + ";"; seen = []; return s }
function drive(n) { return down(n, 0) + "/" + down(n, 40) + "/" + later() }`
	want := bridgeStackReference(t, setup, `drive(200)`)
	for _, baseline := range []bool{false, true} {
		for _, marking := range []bool{false, true} {
			t.Run(fmt.Sprintf("baseline=%v/marking=%v", baseline, marking), func(t *testing.T) {
				t.Parallel()
				if baseline {
					setTestSwitch(t, func(c *testConfig) { c.jit.baselineTier, c.jit.baselineFirst = true, true })
				}
				if marking {
					jitMarkingForTest(t)
				}
				nativeMarking(t, marking)
				r := newTestRuntime(t, Config{JIT: true}.withNative(true))
				defer r.Close()
				r.jitStress = jitStressConfig{}
				r.SetJITWarmUp(1, 1)
				r.SetJITBackground(false)
				if _, err := r.Run(compileForTest(t, setup)); err != nil {
					t.Fatal(err)
				}
				jitClosureOfForTest(t, r, "down").closureCode.jitRegRefused = true
				for range 3 {
					if _, err := r.Run(compileForTest(t, `drive(20)`)); err != nil {
						t.Fatal(err)
					}
				}
				bridged0, _, _ := r.JITBridgeCounts()
				given0 := r.jit.tailsGiven
				args := len(r.argStack)
				v, err := r.Run(compileForTest(t, `drive(200)`))
				if err != nil {
					t.Fatal(err)
				}
				if got := r.strGo(v.String()); got != want {
					t.Errorf("got %.300s, want %.300s", got, want)
				}
				bridgeStackEmptyForTest(t, r, args)
				if bridged, _, _ := r.JITBridgeCounts(); bridged-bridged0 < 200 {
					countErrorf(t, "%d calls entered by the bridge, want 200 at least", bridged-bridged0)
				}
				if r.jit.tailsGiven-given0 < 20 {
					t.Errorf("Go gave %d frames, want 20 at least", r.jit.tailsGiven-given0)
				}
			})
		}
	}
}

// TestBridgeStackClosureHeldTail is TestBridgeStackClosureHeld for levels
// whose function makes calls in tail position (bridgeTailSetup): a fresh
// closure each call, which nothing but the level's window holds until its
// calls in tail position deep in the stack give the frame to another
// function's code, collections forced at each take (gcAtTake) and from
// another goroutine, the collector paced to run often, so that anything
// that read the closure the bridge entered after that would read it freed
// (jitBridgeEntry's e; the bridge stack's check holds each entry to its
// window at every take besides). Run under GODEBUG=gccheckmark=1 and
// checkptr too.
func TestBridgeStackClosureHeldTail(t *testing.T) {
	// Serial: forces collections (runtime.GC at each take, gcAtTake, and
	// in a loop on another goroutine) and paces the collector.
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	paceCollector(t, 1)
	want := bridgeStackReference(t, bridgeTailSetup, `drive(400)`)
	r := newTestRuntime(t, Config{JIT: true}.withNative(true))
	defer r.Close()
	r.jitTest.gcAtTake = true
	r.SetJITWarmUp(1, 1)
	if _, err := r.Run(compileForTest(t, bridgeTailSetup)); err != nil {
		t.Fatal(err)
	}
	jitClosureOfForTest(t, r, "down").closureCode.jitRegRefused = true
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
	v, err := r.Run(compileForTest(t, `drive(400)`))
	close(stop)
	<-done
	if err != nil {
		t.Fatal(err)
	}
	if got := r.strGo(v.String()); got != want {
		t.Errorf("bridged %s, want %s", got, want)
	}
	bridgeStackEmptyForTest(t, r, args)
	if ins, _, _ := r.JITBridgeCounts(); ins == 0 {
		countErrorf(t, "no call entered its code by the bridge")
	}
	if r.jit.bridgeTakes[0]+r.jit.bridgeTakes[1] == 0 {
		t.Error("Go took no level the bridge entered over")
	}
}

// TestCallInResultHeld holds the calls optimized code makes into the
// handlers -- a call of Go jitIn makes, and a native call linkIn makes --
// to the collector's rule now that a context's In words are an address
// the collector does not scan (abi.Context's In): each call's callee makes
// and returns a fresh object, which the caller holds across a second
// such call and reads after it, its In words keeping the level's words
// (InLevel) while the callee runs. Collections run at each take of a
// level and where Go makes the frames below the callees jitIn runs
// (gcAtTake), and from another goroutine throughout, the collector paced
// to run often; a callee takes a stack trace now and then, which has Go
// make those frames. Idle and marking, the interpreter's answers, the
// bridge stack empty after (jitBridgeStackCheck checks the In words at
// every take besides). Run under GODEBUG=gccheckmark=1 and checkptr too,
// it finds an object freed while the level held it.
func TestCallInResultHeld(t *testing.T) {
	// Serial: forces collections (runtime.GC at each take, gcAtTake, and
	// in a loop on another goroutine) and paces the collector.
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	paceCollector(t, 1)
	const setup = `
function mkw(k) { var env = { k: k }; with (env) { return { v: k, a: [k, k + 1], s: "w" + (k % 97 === 5 ? new Error("e").stack.length : k) } } }
function viaGo(n) {
	var s = 0;
	for (var i = 0; i < n; i++) { var o = mkw(i), p = mkw(i + 1); s += o.v + o.a[1] + o.s.length + p.a[0] + p.s.length }
	return s;
}
function mk0(x) { var t = 0; for (var k = 0; k < 2; k++) t += x; return { v: t, a: [x] } }
function mk1(x) { var t = { v: x * 2, a: [x, x] }; for (var k = 0; k < 2; k++) t.v += k; return t }
function mk2(x) { var t = x; for (var k = 0; k < 2; k++) t += k; return { v: x % 89 === 3 ? new Error("l").stack.length : t, a: [1, 2, 3] } }
function mk3(x) { var t = ""; for (var k = 0; k < 2; k++) t += x; return { v: t, a: [] } }
function mk4(x) { var t = 0; for (var k = 0; k < 2; k++) t -= x; return { v: t, a: [x, x, x, x] } }
var mks = [mk0, mk1, mk2, mk3, mk4];
function viaLink(n) {
	var s = 0;
	for (var i = 0; i < n; i++) { var o = mks[i % 5](i), p = mks[(i + 2) % 5](i); s += o.a.length + p.a.length + (o.v + p.v).length }
	return s;
}
mk0(1); mk0(1); mk1(1); mk1(1); mk2(1); mk2(1); mk3(1); mk3(1); mk4(1); mk4(1);`
	letGo := []string{"mk0", "mk1", "mk2", "mk3", "mk4"}
	for _, c := range []struct {
		name, src string
		letGo     []string
	}{{"jitIn", `"" + viaGo(2000)`, nil}, {"linkIn", `"" + viaLink(2000)`, letGo}} {
		want := bridgeStackReference(t, setup, c.src)
		for _, marking := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/marking=%v", c.name, marking), func(t *testing.T) {
				// Serial: its parent's collections and pace.
				if marking {
					jitMarkingForTest(t)
				}
				nativeMarking(t, marking)
				r := newTestRuntime(t, Config{JIT: true}.withNative(true))
				defer r.Close()
				r.jitStress = jitStressConfig{}
				r.SetJITWarmUp(1, 1)
				r.SetJITBackground(false)
				if _, err := r.Run(compileForTest(t, setup)); err != nil {
					t.Fatal(err)
				}
				for range 2 {
					if _, err := r.Run(compileForTest(t, c.src)); err != nil {
						t.Fatal(err)
					}
				}
				for _, name := range c.letGo {
					e := regEntryNamedForTest(r, name)
					if e == nil {
						t.Fatalf("%s has no code to let go of", name)
					}
					r.jit.regLetGo(r.jitRegKeyOf(jitGlobalClosureForTest(r, name)), e)
				}
				if c.letGo != nil {
					r.SetJITWarmUp(0xffff, 0xffff)
				}
				ins0, _, _, _ := r.JITInCounts()
				links0, _, _ := r.JITLinkCounts()
				r.jitTest.gcAtTake = true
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
				var got string
				for range 3 {
					v, err := r.Run(compileForTest(t, c.src))
					if err != nil {
						got = "throws " + err.Error()
						break
					}
					got = r.strGo(v.String())
				}
				close(stop)
				<-done
				if got != want {
					t.Errorf("got %s, want %s", got, want)
				}
				bridgeStackEmptyForTest(t, r, args)
				ins, _, _, _ := r.JITInCounts()
				links, _, _ := r.JITLinkCounts()
				if c.letGo == nil && ins == ins0 || c.letGo != nil && links == links0 {
					countErrorf(t, "no call made by %s (jitIn %d, linkIn %d)", c.name, ins-ins0, links-links0)
				}
				t.Logf("calls by jitIn %d, by linkIn %d", ins-ins0, links-links0)
			})
		}
	}
}

// TestCallInRetValueBeneath has a level the bridge entered beneath a
// pending call into the handlers -- jitIn's, of a function with a with
// statement, and linkIn's, of functions whose code the cache let go of --
// make native calls Go finishes: leaves compiled for numbers, each sent
// to Go by the first string it is given, which takes the bridged level
// (inner) over as a run of its own, past the calling level's run, and has
// it go on in its code with Go's answer in its context's RetValue
// (jitResumed).
// RetValue is a transit word Go writes just before the code that reads it
// goes on, and a call into the handlers gets its answer elsewhere (jitBack
// the keep cell, linkBack the return registers, Go's ends the keep cell or
// a RetValue written once the callee has ended), so InLevel does not keep
// it: with one context for every level, the run's RetValue overwrites
// the calling level's, which reads none. The interpreter's
// answers, idle and marking; hundreds of calls into the handlers, each
// with its bridged level, and at least 8 calls Go finished beneath a
// pending call of the case's kind, which the test counts (jitTestConfig's
// resumed).
func TestCallInRetValueBeneath(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	// Leaves, each compiled for numbers and sent to Go by the first
	// string it is given, answering a number; inner, which passes the
	// string on as it is, its code staying valid, and its loop long
	// enough that its bridged entries are not judged slow.
	var leaves strings.Builder
	for i := range 16 {
		fmt.Fprintf(&leaves, "function S%d(x) { var t = x; for (var k = 0; k < 2; k++) t += x; return typeof t === \"string\" ? t.length + %d : t }\nS%d(1); S%d(2);\n", i, i, i, i)
	}
	setup := leaves.String() + `
var sf = [S0, S1, S2, S3, S4, S5, S6, S7, S8, S9, S10, S11, S12, S13, S14, S15];
var odd = 0; odd = 7; // Its second value: no constant global.
function leaf(x) { var t = x; for (var k = 0; k < 2; k++) t += x; return t }
function inner(k) { var t = 0; for (var j = 0; j < 40; j++) t += (j ^ k) & 7; return t + leaf(k) + (k % 17 === 7 ? sf[(k >> 4) & 15](odd) : 0) }
function mkw(k) { var env = { k: k }; with (env) { return inner(k) + 1 } }
function viaGo(n) { var s = 0; for (var i = 0; i < n; i++) s += mkw(i); return s }
function mk0(x) { var t = 0; for (var k = 0; k < 2; k++) t += k; return inner(x) + t }
function mk1(x) { var t = 1; for (var k = 0; k < 2; k++) t += k; return inner(x + 1) * t }
function mk2(x) { var t = 2; for (var k = 0; k < 2; k++) t += k; return inner(x + 2) - t }
function mk3(x) { var t = 3; for (var k = 0; k < 2; k++) t += k; return inner(x * 2) + t }
function mk4(x) { var t = 4; for (var k = 0; k < 2; k++) t += k; return inner(x * 3) - t }
var mks = [mk0, mk1, mk2, mk3, mk4];
function viaLink(n) { var s = 0; for (var i = 0; i < n; i++) s += mks[i % 5](i); return s }
mk0(1); mk0(1); mk1(1); mk1(1); mk2(1); mk2(1); mk3(1); mk3(1); mk4(1); mk4(1);`
	letGo := []string{"mk0", "mk1", "mk2", "mk3", "mk4"}
	for _, c := range []struct {
		name, src string
		letGo     []string
	}{{"jitIn", `"" + viaGo(800)`, nil}, {"linkIn", `"" + viaLink(800)`, letGo}} {
		want := bridgeStackReference(t, setup+"; odd = \"odd\"", c.src)
		for _, marking := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/marking=%v", c.name, marking), func(t *testing.T) {
				t.Parallel()
				regNoInline(t)
				if marking {
					jitMarkingForTest(t)
				}
				nativeMarking(t, marking)
				r := newTestRuntime(t, Config{JIT: true}.withNative(true))
				defer r.Close()
				r.jitStress = jitStressConfig{}
				r.SetJITWarmUp(1, 1)
				r.SetJITBackground(false)
				if _, err := r.Run(compileForTest(t, setup)); err != nil {
					t.Fatal(err)
				}
				// Warmed on numbers alone: inner's calls of the leaves
				// natively, the leaves' code a number's.
				if _, err := r.Run(compileForTest(t, `for (var w = 0; w < 40; w++) inner(w)`)); err != nil {
					t.Fatal(err)
				}
				if _, err := r.Run(compileForTest(t, c.src)); err != nil {
					t.Fatal(err)
				}
				for _, name := range c.letGo {
					e := regEntryNamedForTest(r, name)
					if e == nil {
						t.Fatalf("%s has no code to let go of", name)
					}
					r.jit.regLetGo(r.jitRegKeyOf(jitGlobalClosureForTest(r, name)), e)
				}
				if c.letGo != nil {
					r.SetJITWarmUp(0xffff, 0xffff)
				}
				ins0, _, _, _ := r.JITInCounts()
				links0, _, _ := r.JITLinkCounts()
				bridged0, _, _ := r.JITBridgeCounts()
				resumed0 := r.jit.resumed
				// The calls Go finished whose caller -- inner, which Go took
				// over from the bridge at its callee's exit, a run of its
				// own -- goes on natively in a run past the pending call
				// into the handlers of the case's kind (linkIn's InLinkRet
				// set), the calling level's run below it.
				beneath := 0
				r.jitTest.resumed = func(r *Runtime) {
					s := r.jit
					if s.jitInL == 0 {
						return
					}
					in := (*abi.InWords)(nativePtr(&s.jitInL))
					if (in.InLinkRet != 0) == (c.letGo != nil) && int(in.InRunAt)-1 < s.regRunAt {
						beneath++
					}
				}
				args := len(r.argStack)
				var got string
				for i := range 3 {
					// The leaves' code made for numbers until the first
					// measured run, whose string sends each to Go.
					src := c.src
					if i == 0 {
						src = `odd = "odd"; ` + src
					}
					v, err := r.Run(compileForTest(t, src))
					if err != nil {
						got = "throws " + err.Error()
						break
					}
					got = r.strGo(v.String())
				}
				if got != want {
					t.Errorf("got %s, want %s", got, want)
				}
				bridgeStackEmptyForTest(t, r, args)
				ins, _, _, _ := r.JITInCounts()
				links, _, _ := r.JITLinkCounts()
				bridged, _, _ := r.JITBridgeCounts()
				calls, min := ins-ins0, uint64(2000)
				if c.letGo != nil {
					// linkIn makes the calls until Go compiles the callees
					// for their native caller again, after some hundreds.
					calls, min = links-links0, 300
				}
				if calls < min || bridged-bridged0 < min || beneath < 8 {
					countErrorf(t, "calls by %s %d, levels entered by the bridge %d (want %d of each); calls Go finished beneath them %d of %d (want 8)",
						c.name, calls, bridged-bridged0, min, beneath, r.jit.resumed-resumed0)
				}
				t.Logf("calls by %s %d, bridged %d, calls Go finished %d, %d of them beneath", c.name, calls, bridged-bridged0, r.jit.resumed-resumed0, beneath)
			})
		}
	}
}

// TestBridgeArgsTransit has a run's level read its arguments -- by index
// and by length -- after the level the bridge entered beneath its call
// into the handlers (linkIn's, of a function with a with statement, which
// has no optimized code) was given its own kept arguments (the context's
// Argc and Args, bridgeIn's): those words are transit, written for the
// entered code's entry and dead after it, Go reading a level's arguments
// from its frame's argument area, so a context a run shared with the
// levels the bridge enters in it would need to keep none of them for its
// other users. The interpreter's answer, idle and marking, with calls by
// linkIn and levels the bridge entered.
func TestBridgeArgsTransit(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	const setup = `
function inner(x, y, z) { var s = 0; for (var i = 0; i < arguments.length; i++) s += arguments[i]; return s }
function mkw(k) { var env = { k: k }; with (env) { return inner(k, k + 1, k + 2, k + 3, k + 4) } }
function outer(a, b, c) { var t = mkw(a); return t + arguments.length + arguments[0] + arguments[2] + arguments[3].length }
function drive(n) { var s = 0; for (var i = 0; i < n; i++) s += outer(i, i * 2, i * 3, "x"); return s }`
	want := bridgeStackReference(t, setup, `"" + drive(600)`)
	for _, marking := range []bool{false, true} {
		t.Run(fmt.Sprintf("marking=%v", marking), func(t *testing.T) {
			t.Parallel()
			if marking {
				jitMarkingForTest(t)
			}
			nativeMarking(t, marking)
			r := newTestRuntime(t, Config{JIT: true}.withNative(true))
			defer r.Close()
			r.jitStress = jitStressConfig{}
			r.SetJITWarmUp(1, 1)
			r.SetJITBackground(false)
			if _, err := r.Run(compileForTest(t, setup)); err != nil {
				t.Fatal(err)
			}
			if _, err := r.Run(compileForTest(t, `drive(50)`)); err != nil {
				t.Fatal(err)
			}
			links0, _, _ := r.JITLinkCounts()
			bridged0, _, _ := r.JITBridgeCounts()
			args := len(r.argStack)
			v, err := r.Run(compileForTest(t, `"" + drive(600)`))
			if err != nil {
				t.Fatal(err)
			}
			if got := r.strGo(v.String()); got != want {
				t.Errorf("got %s, want %s", got, want)
			}
			bridgeStackEmptyForTest(t, r, args)
			links, _, _ := r.JITLinkCounts()
			bridged, _, _ := r.JITBridgeCounts()
			if links-links0 < 500 || bridged-bridged0 < 500 {
				countErrorf(t, "calls by linkIn %d, levels entered by the bridge %d: want 500 of each", links-links0, bridged-bridged0)
			}
		})
	}
}

// TestBridgeStackCheckInWords puts wrong In words into the contexts of a
// runtime with several chunks of them: the bridge stack's check, which
// runs at every take in every test of the package, must fail on each, and
// on none once they are mended.
func TestBridgeStackCheckInWords(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	r := jitAgreesForTest(t, "function f(n) { return n + 1 }", "f(1)", "f(2)", "f(3)")
	s := r.jit
	for len(s.inBlocks) < 3 {
		if !r.jitGrowContexts() {
			t.Fatalf("%d chunks of contexts, and no more to be had", len(s.inBlocks))
		}
	}
	failure := func() (why string) {
		defer func() {
			if p := recover(); p != nil {
				why = fmt.Sprint(p)
			}
		}()
		jitBridgeStackCheck(r, true)
		return ""
	}
	ctxs, blocks := s.ssaCtxs, s.inBlocks
	last := len(ctxs) - 1
	apart := new(abi.InWords)
	for _, c := range []struct {
		name string
		put  func()
	}{
		{"none", func() { ctxs[2].In = 0 }},
		{"another context's", func() { ctxs[last].In = ctxs[1].In }},
		{"the next context's", func() { ctxs[1].In = ctxs[2].In }},
		{"exchanged", func() { ctxs[1].In, ctxs[last].In = ctxs[last].In, ctxs[1].In }},
		{"held by nothing", func() { ctxs[last].SetIns(apart) }},
		{"the runtime context's", func() { ctxs[1].SetIns(&s.rtIn) }},
		{"a chunk let go of", func() { s.inBlocks = blocks[:len(blocks)-1] }},
		{"a first chunk let go of", func() { s.inBlocks = blocks[1:] }},
		{"a chunk too many", func() { s.inBlocks = append(slices.Clone(blocks), make([]abi.InWords, 4)) }},
	} {
		first, second, end := ctxs[1].In, ctxs[2].In, ctxs[last].In
		c.put()
		why := failure()
		ctxs[1].In, ctxs[2].In, ctxs[last].In, s.inBlocks = first, second, end, blocks
		if !strings.Contains(why, "In words") {
			t.Errorf("%s: the check said %q", c.name, why)
		}
		if why := failure(); why != "" {
			t.Fatalf("%s: mended, the check said %q", c.name, why)
		}
	}
	runtime.KeepAlive(apart)
}

// TestBridgeEntryOfClosedCode lets go of the code a bridge stack entry
// names while the level goes on in other code: f, which the bridge
// entered deeper than tailCallDepth frames, gave its frame to h's code by
// a call in tail position, natively, and h calls the interpreter, whose
// host function finds f's code run by nobody and lets go of it -- the
// host itself, or an install of f's code compiled again in the
// background. The entry named the code still, an address the collector
// does not see: collected, its memory was another entry's by the time the
// level ended, natively, and the level's back edges were added to a word
// of the object that entry named as its function's state. The host fills
// the freed memory with entries of its own, whose word must stay as it
// was; the entry's address is cleared, and the script's answer the
// interpreter's.
func TestBridgeEntryOfClosedCode(t *testing.T) {
	// Serial: forces collections (runtime.GC), which it waits for.
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	const setup = `
function w(x, z) { var env = { x: x }; with (env) { if (z) letGo(); return x + 1 } }
function h(y, z) { "use strict"; var t = 0; for (var j = 0; j < 3; j++) t += j; return w(y, z) + t }
function f(x, z) { "use strict"; var t = 0; for (var j = 0; j < 50; j++) t += j; return h(x + t, z) }
function down(n, d, z) { if (d > 0) return 1 + down(n, d - 1, z); var s = 0; for (var i = 0; i < n; i++) s += f(i, z); return s }`
	for _, background := range []bool{false, true} {
		t.Run(fmt.Sprintf("background=%v", background), func(t *testing.T) {
			// Serial: as the test.
			// A call with a collection due is no bridge's: none is asked for.
			r := newTestRuntime(t, Config{JIT: true, test: &testConfig{heapChecks: &heap.Checks{}}}.withNative(true))
			defer r.Close()
			r.jitStress = jitStressConfig{}
			r.SetJITWarmUp(1, 1)
			r.SetJITBackground(background)
			other := &jitEntry{}
			var others []*jitRegEntry
			var collected atomic.Bool
			done, taken := false, false
			r.objSetOwnRaw(r.global, r.atoms.intern("letGo"), Obj(r.newNativeFunc("letGo", 0, func(r *Runtime, _ Value, _ []Value) (Value, error) {
				s := r.jit
				if done || s == nil || len(s.bridges) == 0 {
					return Undefined, nil
				}
				b := &s.bridges[len(s.bridges)-1]
				at := b.e
				if !bridgeLetGoForTest(t, r, b, background, &collected) {
					return Undefined, nil
				}
				done = true
				for i := 0; i < 200 && !collected.Load(); i++ {
					runtime.GC()
					time.Sleep(time.Millisecond)
				}
				if !collected.Load() {
					t.Error("the entry let go of was not collected")
					return Undefined, nil
				}
				// Its finalizer has run: the next collection frees it.
				for range 3 {
					runtime.GC()
				}
				for len(others) < 1<<18 && !taken {
					x := &jitRegEntry{loopMean: 1, life: other}
					others = append(others, x)
					taken = uintptr(unsafe.Pointer(x)) == at
				}
				if b.e != 0 {
					t.Errorf("the entry of a level names closed code (its memory another's: %v)", taken)
				}
				return Undefined, nil
			})), propDefault)
			if _, err := r.Run(compileForTest(t, setup)); err != nil {
				t.Fatal(err)
			}
			for _, name := range []string{"down", "w"} {
				jitClosureOfForTest(t, r, name).closureCode.jitRegRefused = true
			}
			for range 5 {
				if _, err := r.Run(compileForTest(t, `down(200, 40, false)`)); err != nil {
					t.Fatal(err)
				}
				jitWaitDrainForTest(r)
			}
			args := len(r.argStack)
			v, err := r.Run(compileForTest(t, `"" + down(200, 40, true)`))
			if err != nil {
				t.Fatal(err)
			}
			if got := r.strGo(v.String()); got != "265740" {
				t.Errorf("got %s, want 265740", got)
			}
			if !done {
				t.Fatal("no level that had given its frame away found")
			}
			if !taken {
				t.Log("the freed entry's memory was given to no entry of the test's")
			}
			if other.bridgeWork != 0 {
				t.Errorf("the level's end wrote %d to another object", other.bridgeWork)
			}
			bridgeStackEmptyForTest(t, r, args)
			runtime.KeepAlive(others)
		})
	}
}

// bridgeLetGoForTest lets go of f's code, which the bridge stack's top
// entry b names and no level runs, by its function's code compiled again
// and installed in the background, or by dropping it, and reports whether
// it did; collected is set once the collector finds the entry unreachable.
func bridgeLetGoForTest(t *testing.T, r *Runtime, b *jitBridgeEntry, background bool, collected *atomic.Bool) bool {
	s := r.jit
	e := (*jitRegEntry)(nativePtr(&b.e))
	cl := jitClosureOfForTest(t, r, "f")
	o := r.stack[b.base].Object()
	if e == nil || cl.closureCode.jitReg != e || r.objFn(o).closure.fn.Name != "h" {
		return false
	}
	if s.regInUse(e) {
		t.Error("f's code in use, its level's frame h's")
		return false
	}
	runtime.SetFinalizer(e, func(*jitRegEntry) { collected.Store(true) })
	if background {
		jobs := len(s.regJobs)
		r.jitRegReoptimize(cl, cl.reg, e, -1)
		if len(s.regJobs) != jobs+1 {
			t.Error("no compile in the background asked for")
			return false
		}
		<-s.regJobs[jobs].done
		r.jitDrain()
		if ne := cl.closureCode.jitReg; ne == nil || ne == e {
			t.Error("the code compiled in the background not installed")
			return false
		}
	} else {
		cl.closureCode.setJITReg(nil)
		s.dropReg(e.key, e)
	}
	if e.code != nil {
		t.Error("f's code not closed")
	}
	return true
}

// TestBridgeStackCheckConversions has the check asked while the conversions
// of a comparison's two operands, and of an operator's, run, one of which
// breaks what the calling level's code depends on (jitInLeave): of the words
// as they are it says nothing, and of a wrong one it says so -- the context's
// place to go on at anything's, the refusal while the conversion that broke
// the code still runs, and the call's own place once it has returned.
func TestBridgeStackCheckConversions(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	for _, use := range []string{"if (v < w) m++", "m += v - w"} {
		for _, first := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s/first=%v", use, first), func(t *testing.T) {
				t.Parallel()
				// The turn before the one that breaks the code has Go take the
				// level from the handlers' bridge, from whose levels the
				// routine calls no conversion.
				src := `
					function A() { this.a = 1 } A.prototype.k = 1; A.prototype.j = 1;
					function B() { this.a = 1 } B.prototype = Object.create(A.prototype); B.prototype.z = 3;
					new A; new A; new B; new B;
					var plain = {}, target = B.prototype;
					class V { constructor(x, n) { this.x = x; this.n = n } valueOf() { this.x.k = 100; probe(this.n); return this.n } }
					function live(o, x, y) { let s = 0, m = 0; for (let i = 0; i < 6; i++) { s += o.k; if (i < 2) { const v = new V(i ? x : plain, 1), w = new V(i ? y : plain, 2); ` + use + ` } } return s * 10 + m }
					V.prototype.valueOf`
				turns := `
					for (let r = 0; r < 60; r++) live(new B, plain, plain);
					on(); "" + live(new B, ` + map[bool]string{true: "target, plain", false: "plain, target"}[first] + `)`
				var want string
				for _, cfg := range []Config{{}, {JIT: true}} {
					r := newTestRuntime(t, cfg.withNative(true))
					if cfg.JIT {
						r.SetJITWarmUp(8, 8)
						r.SetJITBackground(false)
					}
					on, asked := false, 0
					r.objSetOwnRaw(r.global, r.atoms.intern("on"), r.NewFunction("on", 0, func(*Runtime, Value, []Value) (Value, error) {
						on = true
						return Undefined, nil
					}), propDefault)
					r.objSetOwnRaw(r.global, r.atoms.intern("probe"), r.NewFunction("probe", 1, func(r *Runtime, _ Value, args []Value) (Value, error) {
						s := r.jit
						if !on || s == nil || len(s.inLeft) == 0 {
							return Undefined, nil
						}
						l := s.inLeft[0]
						c := s.jitInCtx(uintptr(unsafe.Pointer(l.in)))
						refusal := l.site + uintptr(int64((*abi.GoCallState)(nativePtr(&l.in.InCmpSt)).Fail))
						right, wrong := l.site, refusal
						if first && args[0].Number() == 2 {
							right, wrong = refusal, l.site
						}
						if c.GoSite != right {
							t.Errorf("operand %v: the level goes on at %#x, not at %#x", args[0], c.GoSite, right)
						}
						asked++
						said := func() (why string) {
							defer func() {
								if p := recover(); p != nil {
									why = fmt.Sprint(p)
								}
							}()
							jitBridgeStackCheck(r, false)
							return ""
						}
						if why := said(); why != "" {
							t.Errorf("operand %v: the check said %q", args[0], why)
						}
						for _, at := range []uintptr{wrong, right + 1, 0} {
							c.GoSite = at
							if why := said(); !strings.Contains(why, "refusal") {
								t.Errorf("operand %v, at %#x for %#x: the check said %q", args[0], at, right, why)
							}
						}
						c.GoSite = right
						return Undefined, nil
					}), propDefault)
					v, err := r.Run(compileForTest(t, src))
					if err != nil {
						t.Fatal(err)
					}
					// The conversion is the handlers' to run, as a function is
					// till its own code is made.
					r.objFn(v.Object()).closure.closureCode.jitRegRefused = true
					if v, err = r.Run(compileForTest(t, turns)); err != nil {
						t.Fatal(err)
					}
					if got := r.strGo(v.String()); !cfg.JIT {
						want = got
					} else if got != want {
						t.Errorf("compiled: %s, the interpreter: %s", got, want)
					}
					if n := map[bool]int{true: 2, false: 1}[first]; cfg.JIT && asked != n {
						countErrorf(t, "asked in %d conversions past the break, not %d", asked, n)
					}
				}
			})
		}
	}
}
