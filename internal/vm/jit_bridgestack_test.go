//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"context"
	"errors"
	"fmt"
	"runtime"
	"strings"
	"testing"
	"time"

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
					got = v.String().Go()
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
					t.Errorf("no call made by %s (jitIn %d, linkIn %d)", c.name, ins-ins0, links-links0)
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
var odd = 7;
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
					got = v.String().Go()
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
					t.Errorf("calls by %s %d, levels entered by the bridge %d (want %d of each); calls Go finished beneath them %d of %d (want 8)",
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
			if got := v.String().Go(); got != want {
				t.Errorf("got %s, want %s", got, want)
			}
			bridgeStackEmptyForTest(t, r, args)
			links, _, _ := r.JITLinkCounts()
			bridged, _, _ := r.JITBridgeCounts()
			if links-links0 < 500 || bridged-bridged0 < 500 {
				t.Errorf("calls by linkIn %d, levels entered by the bridge %d: want 500 of each", links-links0, bridged-bridged0)
			}
		})
	}
}
