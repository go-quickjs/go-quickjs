//go:build amd64 || arm64

package vm

import (
	"fmt"
	"strings"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
	"github.com/go-quickjs/go-quickjs/internal/heap"
)

// dueMode is a way to run a function's calls: by the handlers or baseline code,
// each call counted by itself (counted), or by optimized code, which counts its
// polls instead.
type dueMode struct {
	name    string
	cfg     Config
	set     func(*testConfig)
	counted bool
}

// The builds with the JIT add its tiers (native_due_jit_test.go).
var dueModes = []dueMode{{"handlers", Config{}, func(*testConfig) {}, true}}

// duePolls is how often r's optimized code has polled.
var duePolls = func(r *Runtime) int64 { return 0 }

// dueFar is a count that no run of these tests comes to: a check comes only
// where the test asks for it.
const dueFar = 1 << 20

// dueRuntime is a runtime of mode m that has run src. Its global due sets both
// counters far off and then calls f. Its heap collects when it is asked and at
// no other time, and Go's collector is held, after whose cycles the sites'
// caches are filled anew, each by a call that goes to Go (nativeStill).
func dueRuntime(t *testing.T, m dueMode, native, steps bool, src string, f func(r *Runtime)) *Runtime {
	t.Helper()
	holdCollector(t)
	setTestSwitch(t, func(c *testConfig) {
		m.set(c)
		c.counters = new(nativeCounters)
		c.heapChecks = &heap.Checks{}
		c.heapSteps = &heap.StepMode{On: steps, Small: true, Objects: 200}
	})
	r := newTestRuntime(t, m.cfg.withNative(native))
	t.Cleanup(r.Close)
	jitDefaultsForTest(r)
	r.SetJITBackground(false)
	r.objSetOwnRaw(r.global, r.atoms.intern("due"), r.NewFunction("due", 0, func(r *Runtime, _ Value, _ []Value) (Value, error) {
		r.setBackEdges(dueFar)
		r.interruptCounter = dueFar
		f(r)
		return Undefined, nil
	}), propDefault)
	dueRun(t, r, src)
	return r
}

func dueRun(t *testing.T, r *Runtime, src string) {
	t.Helper()
	if _, err := r.Run(compileForTest(t, src)); err != nil {
		t.Fatal(err)
	}
}

// dueLeft is what running src leaves to Go: calls, of the handlers' and of
// optimized code's, and polls, the jumps back among them.
func dueLeft(t *testing.T, r *Runtime, src string) (calls, polls int64) {
	t.Helper()
	count := func() (calls, polls int64) {
		for op, n := range r.nativeCounts.exits {
			switch name := bytecode.ROp(op).String(); {
			case strings.HasPrefix(name, "call") || strings.HasPrefix(name, "new_w"):
				calls += n
			case strings.HasPrefix(name, "j"):
				polls += n
			}
		}
		for _, n := range r.JITInRefusals() {
			calls += int64(n)
		}
		return calls, polls + duePolls(r)
	}
	c, p := count()
	dueRun(t, r, src)
	calls, polls = count()
	return calls - c, polls - p
}

// TestDueCallIsCounted: a call that a counter run down leaves to Go is counted
// there, whatever answers it, so that the call after it is native again. Go
// answered a leaf without a frame and counted nothing: once the counter had come
// to 1, by the handlers' own calls alone, each later call of a loop of such
// calls went to Go.
func TestDueCallIsCounted(t *testing.T) {
	// Serial: forces collections (nativeStill).
	for _, c := range []struct {
		name, def, call string
		// uncounted says that nothing counts the calls, which none leaves.
		uncounted bool
	}{
		{"frame", "function f(o, i) { var a = i, b; if (i % 3) b = a; else b = o.v; return a + b }", "f(o, i)", false},
		{"property and number", "function f(o, i) { return (o.v + i) | 0 }", "f(o, i)", false},
		{"numbers, a method", "function f(o, i) { return (i * 3) | 0 }", "o.f(o, i)", false},
		{"arrow", "var f = i => i * 2", "f(i)", false},
		{"pure that calls", "function g(i) { return i + 1 } function f(i) { return g(i) * 2 }", "f(i)", false},
		{"longer pure body", "function f(o, i) { return (i * 3 + o.v * 2 - i * 5 + o.v) < i }", "f(o, i)", false},
		{"write of this", "function f(i) { this.w = i }", "(o.f(i), 1)", false},
		{"write of this, a value", "function f(i) { this.w = i; return i }", "o.f(i)", false},
		{"read of this", "function f() { return this.v }", "o.f()", false},
		{"element of this", "function f(i) { return this.list[i] }", "o.f(i & 3)", false},
		{"length of this", "function f() { return this.list.length }", "o.f()", false},
		{"argument", "function f(i) { return i }", "f(i)", true},
		{"constant", "function f() { return 1 }", "f()", true},
		{"getter", "var g = { get v() { return this.w }, w: 1 }", "g.v", false},
		{"pure getter", "var g = { get v() { return this.w + 1 }, w: 1 }", "g.v", false},
		{"setter", "var g = { set v(x) { this.w = x } }", "(g.v = i)", false},
		{"private getter", "class C { #x = 1; get x() { return this.#x } } var c = new C", "c.x", false},
		{"class", "class C { constructor(x) { this.x = x } }", "new C(i).x", false},
		{"function constructed", "function C(x) { this.x = x }", "new C(i).x", false},
		{"fields", "class C { x = 1; y = 2 }", "new C(i).x", false},
		{"derived class", "class B { constructor(x) { this.x = x } } class C extends B { }", "new C(i).x", false},
		{"derived class, fields", "class B { constructor(x) { this.x = x } } class C extends B { y = 2 }", "new C(i).x", false},
		{"generator", "function* G() { for (;;) yield 1 } var it = G()", "it.next().value", false},
		{"iterator of a map", "var m = new Map; for (var j = 0; j < 9000; j++) m.set(j, j); var it = m.values()", "it.next().value", false},
		{"Function's call", "function f(i) { return i + 1 }", "f.call(o, i)", false},
		{"Reflect.apply", "function f(i) { return i + 1 }", "Reflect.apply(f, o, [i])", false},
		{"bound", "function g(i) { return i + 1 } var f = g.bind(null)", "f(i)", false},
		{"tail call", "function g(i) { 'use strict'; if (i < 0) return 0; return i } function f(i) { 'use strict'; return g(i) }", "f(i)", false},
		{"closure", "var f = function () { var n = 0; return function () { return ++n } }()", "f()", false},
		{"callback", "", "o.list.map(x => x + 1).length", false},
		{"push", "var a = []", "a.push(1)", false},
		{"Math.max", "", "Math.max(i, 1)", false},
	} {
		t.Run(c.name, func(t *testing.T) {
			// Serial: forces collections (nativeStill).
			src := c.def + `;
var o = { v: 1, list: [1, 2, 3, 4], w: 1 }; if (typeof f === "function") o.f = f;
function loop(n) { var s = 0; due(); for (var i = 0; i < n; i++) s = (s + ` + c.call + `) | 0; return s }`
			for _, m := range append([]dueMode{{"table", Config{}, func(*testConfig) {}, true}}, dueModes...) {
				t.Run(m.name, func(t *testing.T) {
					// Serial: forces collections (nativeStill).
					at := dueFar
					r := dueRuntime(t, m, m.name != "table", false, src, func(r *Runtime) { r.interruptCounter = at })
					for range 20 {
						dueRun(t, r, `loop(1000)`)
					}
					// Several, for the native handlers' own calls to count.
					for _, due := range []int{1, 2, 3} {
						var calls, polls, c1, p1 int64
						// The heap collects after a cycle of Go's that has ended,
						// wherever in the runs that shows, which costs a call and a
						// poll that go to Go.
						var collected [2]uint64
						nativeStill(t, "the runs with a check due and not", func() {
							was := heapCollections(t)
							at = dueFar
							calls, polls = dueLeft(t, r, `loop(1000)`)
							mid := heapCollections(t)
							at = due
							c1, p1 = dueLeft(t, r, `loop(1000)`)
							collected = [2]uint64{mid - was, heapCollections(t) - mid}
						}, func() bool { return collected[0] == collected[1] })
						if c1 > calls+1 || p1 > polls {
							t.Errorf("the counter at %d, %d calls and %d polls go to Go, with the counter high %d and %d", at, c1, p1, calls, polls)
						}
						if m.counted && !c.uncounted && at == 1 && r.interruptCounter <= 1 {
							t.Error("a thousand calls on, the check due has not been made")
						}
					}
				})
			}
		})
	}
}

// TestDueCallAtTheFrameLimit: a leaf called where no frame is left is answered
// without one whether a check is due or not. Made with a frame for the check, it
// threw a RangeError at one call of a thousand or so.
func TestDueCallAtTheFrameLimit(t *testing.T) {
	t.Parallel()
	const src = `
var o = { v: 1, w: 0, list: Array.from({ length: 100 }, (_, i) => i), set(i) { this.w = i; return i }, get(i) { return this.list[i] } };
function pure(o, i) { return (o.v + i) | 0 }
var up = 1, arrow = i => i * 2 + up;
function loop(n) { var s = 0; for (var i = 0; i < n; i++) s = (s + CALL) | 0; return s }`
	for _, call := range []string{"pure(o, i)", "arrow(i)", "o.set(i)", "o.get(i)"} {
		for _, native := range []bool{false, true} {
			r := newTestRuntime(t, Config{}.withNative(native))
			dueRun(t, r, strings.Replace(src, "CALL", call, 1))
			run := compileForTest(t, `loop(100)`)
			want, err := r.Run(run)
			if err != nil {
				t.Fatal(err)
			}
			most := r.maxFrames
			// The program's frame and the loop's.
			r.maxFrames = 2
			for at := 1; at <= 40; at++ {
				r.interruptCounter = at
				if got, err := r.Run(run); err != nil || got != want {
					t.Errorf("native %v, %s, the counter at %d: %v, %v; want %v", native, call, at, got, err, want)
				}
			}
			r.maxFrames = most
		}
	}
}

// TestRequestCostsOnePoll: a collection that the heap asks for takes one jump
// back and one call through Go, or one poll of optimized code, and leaves all
// else native, wherever it was asked for and whatever is called next.
func TestRequestCostsOnePoll(t *testing.T) {
	// Serial: forces collections (nativeStill).
	const turns, asked = 500, 50
	const src = `
function leaf(o, i) { return (o.v + i) | 0 }
function framed(o, i) { var a = i, b; if (i % 3) b = a; else b = o.v; return a + b }
function mid(o, i) { var s = 0; for (var k = 0; k < 3; k++) s = (s + leaf(o, k)) | 0; return s + i }
function asks(o, i) { if (i % 10 === 5) due(); var s = 0; for (var k = 0; k < 3; k++) s = (s + leaf(o, k)) | 0; return s + i }
function calls(n) { var s = 0; for (var i = 0; i < n; i++) { if (i % 10 === 5) due(); s = (s + mid(o, i)) | 0 } return s }
function callee(n) { var s = 0; for (var i = 0; i < n; i++) s = (s + asks(o, i)) | 0; return s }
function leaves(n) { var s = 0; for (var i = 0; i < n; i++) { if (i % 10 === 5) due(); s = (s + leaf(o, i)) | 0 } return s }
function methods(n) { var s = 0; for (var i = 0; i < n; i++) { if (i % 10 === 5) due(); s = (s + o.set(i)) | 0 } return s }
function frames(n) { var s = 0; for (var i = 0; i < n; i++) { if (i % 10 === 5) due(); s = (s + framed(o, i)) | 0 } return s }
function loops(n) { var s = 0; for (var i = 0; i < n; i++) { if (i % 10 === 5) due(); for (var k = 0; k < 3; k++) s = (s + k) | 0 } return s }
var list = Array.from({ length: 500 }, (_, i) => i);
function each(n) { var s = 0; list.forEach(function (i) { if (i % 10 === 5) due(); s = (s + mid(o, i)) | 0 }); return s }
function straight(n) { var s = 0; list.forEach(function (i) { if (i % 10 === 5) due(); s = (s + leaf(o, leaf(o, i))) | 0 }); return s }
var o = { v: 1, w: 0, set(i) { this.w = i; return i } };`
	for _, m := range dueModes {
		for _, steps := range []bool{false, true} {
			for _, c := range []struct {
				name string
				// calls and polls are what each request takes of the handlers.
				calls, polls int64
			}{
				{"calls", 1, 1}, {"callee", 1, 1}, {"leaves", 1, 1}, {"methods", 1, 1}, {"frames", 1, 1},
				{"loops", 0, 1}, {"each", 1, 1}, {"straight", 1, 0},
			} {
				t.Run(fmt.Sprintf("%s/steps=%v/%s", m.name, steps, c.name), func(t *testing.T) {
					// Serial: forces collections (nativeStill).
					ask := false
					r := dueRuntime(t, m, true, steps, src, func(r *Runtime) {
						if ask {
							r.heap.RequestMajorGC()
						}
					})
					run := fmt.Sprintf("%s(%d)", c.name, turns)
					for range 20 {
						dueRun(t, r, run)
					}
					ask = true
					// Not the first, in which a function may still be compiled anew.
					dueRun(t, r, run)
					for range 2 {
						var c1, p1 int64
						var n int
						nativeStill(t, "the runs with requests and without", func() {
							// A run with requests first, for its polls to notice the
							// cycles of Go's collector that have ended: each empties
							// the sites' caches (releaseRegCallsAtCycle), which calls
							// that go to Go fill again. The run without requests has no
							// poll, and left them to the one with.
							ask = true
							dueRun(t, r, run)
							ask = false
							calls, polls := dueLeft(t, r, run)
							ask = true
							majors := r.heap.MemoryStats().MajorGCs
							c1, p1 = dueLeft(t, r, run)
							c1, p1 = c1-calls, p1-polls
							n = int(r.heap.MemoryStats().MajorGCs - majors)
						})
						if n < asked || n > asked+1 {
							t.Errorf("%d collections made, %d asked for", n, asked)
						}
						if m.counted && (c1 != c.calls*asked || p1 != c.polls*asked) {
							t.Errorf("%d calls and %d polls more go to Go for %d collections, want %d and %d", c1, p1, asked, c.calls*asked, c.polls*asked)
						}
						if !m.counted && (c1 > asked || p1 > asked) {
							t.Errorf("%d calls and %d polls more go to Go for %d collections, want one each at most", c1, p1, asked)
						}
					}
				})
			}
		}
	}
}
