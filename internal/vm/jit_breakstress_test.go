//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"bufio"
	"flag"
	"fmt"
	"maps"
	"math"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/heap"
	"github.com/go-quickjs/go-quickjs/internal/jit/ssa"
	weak "github.com/go-quickjs/go-quickjs/internal/weakref"
)

// breakTests is, by test, what QJS_JIT_STRESS's break=N counted in the
// runtimes with the JIT the test made (jitBreakTest).
var breakTests sync.Map

func init() {
	testRuntimeMade = append(testRuntimeMade, func(tb testing.TB, r *Runtime) {
		// Only code of the optimizing tier has what can be broken.
		if b := r.jitTest.breaks; b != nil && r.jitFeed {
			name, _, _ := strings.Cut(tb.Name(), "/")
			c, _ := breakTests.LoadOrStore(name, new(jitBreakTest))
			b.test = c.(*jitBreakTest)
			// A runtime the test neither releases nor returns to the host
			// from ends its turn here; of one collected by then, the words
			// are left.
			w, words := weak.Make(r), b.words
			tb.Cleanup(func() {
				if r := w.Value(); r != nil && r.jit != nil {
					r.jitTest.breaks.turnEnd(r.jit)
				}
				for _, what := range words.wentOn(0) {
					if t := jitBreakAll; t != nil {
						t.breaches.Add(1)
					}
					tb.Errorf("%s, in a runtime let go of", what)
				}
			})
		}
	})
}

func init() { testMainEnds = append(testMainEnds, breakStressEnd) }

// breakStressEnd prints, under QJS_JIT_STRESS's break=N, what the switch did in
// the tests' runtimes, and for each test whose runtimes have the optimizing
// tier the entries of native code, the visits and the breaks. It fails where
// a check of the switch's found something, where such a test entered no
// native code and testdata/break_no_native.txt gives no reason -- the switch
// tried nothing there -- and where a run of the whole package broke nothing;
// one of a few tests (-run) may visit too few places.
func breakStressEnd(rc int) int {
	if report, ok := JITBreakReport(); report != "" {
		fmt.Println(report)
		lines, idle := breakTestLines()
		fmt.Print(lines)
		if len(idle) != 0 {
			fmt.Printf("break stress: no native code, and no reason in testdata/break_no_native.txt: %s\n", strings.Join(idle, " "))
		}
		if f := flag.Lookup("test.run"); f != nil && f.Value.String() != "" {
			ok = ok || jitBreakAll.breaches.Load() == 0
		}
		if !ok || len(idle) != 0 {
			fmt.Println("break stress: FAIL")
			rc = max(rc, 1)
		}
	}
	return rc
}

// breakTestLines is a line a test of what the switch counted in it, and the
// tests that entered no native code and are not listed with their reason,
// or are listed and entered some.
func breakTestLines() (lines string, idle []string) {
	listed := map[string]bool{}
	if f, err := os.Open("testdata/break_no_native.txt"); err == nil {
		defer f.Close()
		for s := bufio.NewScanner(f); s.Scan(); {
			if name, _, ok := strings.Cut(s.Text(), ": "); ok {
				listed[name] = true
			}
		}
	}
	var all []string
	breakTests.Range(func(k, v any) bool {
		name, c := k.(string), v.(*jitBreakTest)
		all = append(all, fmt.Sprintf("break stress: %s: %d entries, %d visits, %d breaks\n", name, c.entries.Load(), c.visits.Load(), c.broke.Load()))
		switch ran := c.entries.Load() != 0; {
		case !ran && !listed[name]:
			idle = append(idle, name)
		case ran && listed[name]:
			idle = append(idle, name+" (listed, and entered some)")
		}
		return true
	})
	slices.Sort(all)
	slices.Sort(idle)
	return strings.Join(all, ""), idle
}

// breakScripts are programs with a comparison Go converts the operand of
// below compiled code: each run of step makes 24, and calls says how often
// valueOf ran for them.
var breakScripts = []struct{ name, answer, right string }{
	{"an operand converted to a string", `"1"`, `2`},
	{"an operand compared with a string", `1`, `"2"`},
}

func breakScript(answer, right string) string {
	return `let calls = 0
function A() { this.a = 1 } A.prototype.k = 1
class V { constructor(x) { this.x = x } valueOf() { calls++; mark(); return ` + answer + ` } }
const o = new A, vs = [new V(1), new V(2)]
function low(o, v) {
	let s = 0, m = 0
	for (let i = 0; i < 6; i++) { s += o.k; if (i >= 1) { if (v < ` + right + `) m++ } }
	return s * 10 + m
}
function live(n) { let s = 0; for (let i = 0; i < n; i++) s = (s * 3 + low(o, vs[i & 1])) % 1000003; return s }
function step(k) { return calls + ' ' + live(4) + ' ' + calls }`
}

// breakStressRun runs source, then step(0) to step(steps-1), in r, and returns
// their answers.
func breakStressRun(t *testing.T, r *Runtime, source string, steps int) string {
	t.Helper()
	r.objSetOwnRaw(r.global, r.atoms.intern("mark"), Obj(r.newNativeFunc("mark", 0, func(r *Runtime, _ Value, _ []Value) (Value, error) {
		r.jitBreakMarked()
		return Undefined, nil
	})), propWritable|propConfigurable)
	if _, err := r.Run(compileForTest(t, source)); err != nil {
		t.Fatal(err)
	}
	var out strings.Builder
	for k := range steps {
		v, err := r.Run(compileForTest(t, fmt.Sprintf("'' + step(%d)", k)))
		if err != nil {
			t.Fatal(err)
		}
		fmt.Fprintln(&out, r.strGo(v.String()))
	}
	return out.String()
}

// breakRuntime is a runtime with the JIT and the switch at one in n.
func breakRuntime(t *testing.T, n, gc uint64, onBreach func(string)) *Runtime {
	t.Helper()
	setTestSwitch(t, func(c *testConfig) { c.jit.breaks = &jitBreaks{n: n, gc: gc, onBreach: onBreach} })
	r := newTestRuntime(t, Config{JIT: true})
	r.SetJITBackground(false)
	// On the spot under QJS_JIT_STRESS's background too: its code comes late
	// and its budget has loops leave every few turns, so that so few levels
	// wait natively that the breaks of a small rate may find none.
	r.jitStress.background = false
	r.SetJITWarmUp(8, 8)
	return r
}

// Native code broken under its calls (jitBreaks), at small rates and large,
// answers as the interpreter, converts each operand once, and passes the
// switch's checks.
func TestJITBreakStress(t *testing.T) {
	t.Parallel()
	for _, s := range breakScripts {
		source := breakScript(s.answer, s.right)
		want := breakStressRun(t, newTestRuntime(t, Config{}), source, 30)
		for _, n := range []uint64{1, 3, 11, 31, 101, jitBreakNever} {
			t.Run(fmt.Sprintf("%s/%d", s.name, n), func(t *testing.T) {
				t.Parallel()
				found := 0
				r := breakRuntime(t, n, 0, func(what string) {
					if found++; found <= 3 {
						t.Error(what)
					}
				})
				if got := breakStressRun(t, r, source, 30); got != want {
					t.Errorf("answers\n%s\nwant\n%s", got, want)
				}
				b := r.jitTest.breaks
				if n == jitBreakNever {
					if b.visits == [jitBreakPlaces]uint64{} || b.codes != 0 {
						countErrorf(t, "visits %v, %d codes broken; want some and none", b.visits, b.codes)
					}
				} else if b.codes == 0 || b.sent == 0 && r.runNative {
					// Without the native handlers, which record what a site's
					// operands are, a conversion of an object leaves whole at an
					// exit: no level may wait at its call for a break to find.
					countErrorf(t, "%d codes broken, %d levels sent out; want some of each", b.codes, b.sent)
				}
			})
		}
	}
}

// A visit looks at the innermost levels alone, jitBreakLevels of them, so
// that the code of a level below those is not broken while it waits there;
// a test's switch with no such bound breaks it, and the answers stay.
func TestJITBreakStressDeep(t *testing.T) {
	t.Parallel()
	const source = `function down(n, v) { if (n === 0) { mark(); return +v } return down(n - 1, v) + 1 }
function outer(v) { let s = 0; for (let i = 0; i < 6; i++) s = (s * 3 + down(100, v)) % 1000003; return s }
const v = { valueOf() { return 2 } }
function step(k) { let s = 0; for (let i = 0; i < 4; i++) s += outer(v); return s + ' ' + outer(k) }`
	want := breakStressRun(t, newTestRuntime(t, Config{}), source, 40)
	for _, levels := range []int{0, math.MaxInt} {
		t.Run(fmt.Sprint(levels), func(t *testing.T) {
			t.Parallel()
			// With a collection wanted at every few calls a hundred levels never wait in
			// native code at once.
			collectWhenDue(t)
			broken := 0
			setTestSwitch(t, func(c *testConfig) {
				c.jit.breaks = &jitBreaks{n: 3, levels: levels, onBroke: func(name string, level int) {
					if name == "outer" && level >= jitBreakLevels {
						broken++
					}
				}}
			})
			r := newTestRuntime(t, Config{JIT: true})
			// Outer's level is to wait in native code below a hundred others,
			// which QJS_JIT_STRESS's budget takes it out of before they are.
			r.jitStress = jitStressConfig{}
			r.SetJITBackground(false)
			r.SetJITWarmUp(8, 8)
			if got := breakStressRun(t, r, source, 40); got != want {
				t.Errorf("answers\n%s\nwant\n%s", got, want)
			}
			if (broken != 0) != (levels != 0) {
				t.Errorf("outer broken %d times under more than %d levels", broken, jitBreakLevels)
			}
		})
	}
}

// The innermost levels are so where each is the top of a stretch of its own,
// as each step of a recursion of generators is: the level whose loop polls
// is among them however deep it is, and its code is not broken at its own
// poll, past which the loop goes on (jitPollCheck).
func TestJITBreakStressStretches(t *testing.T) {
	t.Parallel()
	const source = `function f(n) { let s = 0; for (const v of w(n)) s += v; return s }
function* w(n) { yield n > 0 ? f(n - 1) + 1 : turns() }
function turns() { let s = 0; for (let i = 0; i < 300; i++) s = (s * 3 + i) % 1000003; mark(); return s }
function step(k) { let s = 0; for (let i = 0; i < 4; i++) s += f(200); return s }`
	want := breakStressRun(t, newTestRuntime(t, Config{}), source, 40)
	broken := 0
	setTestSwitch(t, func(c *testConfig) {
		c.jit.breaks = &jitBreaks{n: 7, onBroke: func(string, int) { broken++ }}
	})
	r := newTestRuntime(t, Config{JIT: true})
	r.SetJITBackground(false)
	r.SetJITWarmUp(8, 8)
	if got := breakStressRun(t, r, source, 40); got != want {
		t.Errorf("answers\n%s\nwant\n%s", got, want)
	}
	if broken == 0 {
		t.Error("no code broken")
	}
}

// The report names a call of Go by its operation.
func TestJITBreakStressOperations(t *testing.T) {
	t.Parallel()
	if at := jitBreakOpName(ssa.GoAddProp); at != "GoAddProp" {
		t.Errorf("the last operation's name is %s", at)
	}
	if after := jitBreakOpName(ssa.GoAddProp + 1); after != strconv.Itoa(int(ssa.GoAddProp)+1) {
		t.Errorf("a name after the last operation's: %s", after)
	}
}

// A runtime's breaks are its own visits': two that run the same program,
// with the collections of the switch's own alone, make the same.
func TestJITBreakStressRepeats(t *testing.T) {
	// Serial: the collector is held off.
	holdCollector(t)
	// QJS_GC_STEPS' small nursery has the heap collect by its own pace too, in
	// the midst of a run. That goes by what the last collection spent on the
	// goroutine's stack (goStack.floor): it looks up each word that may be a
	// reference, and which do so differs with where Go and the system have put
	// what the words name. So the third collection came after 111 KB in one
	// run and 115 in the next, and the polls and marks after it were others.
	setTestSwitch(t, func(c *testConfig) { c.heapSteps = &heap.StepMode{} })
	source := breakScript(breakScripts[0].answer, breakScripts[0].right)
	var first *jitBreaks
	for i := range 3 {
		r := breakRuntime(t, 11, 97, nil)
		breakStressRun(t, r, source, 30)
		b := r.jitTest.breaks
		if i == 0 {
			first = b
			continue
		}
		if b.visits != first.visits || b.broke != first.broke || b.last != first.last || !maps.Equal(b.kinds, first.kinds) {
			t.Errorf("run %d: visits %v, breaks %v, last %s; the first: %v, %v, %s", i, b.visits, b.broke, b.last, first.visits, first.broke, first.last)
		}
	}
}
