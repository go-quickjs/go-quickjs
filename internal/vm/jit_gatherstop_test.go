//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
)

// jitGatherStopsMost is how many of a program's stops TestJITGatherStopped
// stops at, of all, evenly apart, past which a run of each had been
// longer than the test is worth.
const jitGatherStopsMost = 96

// jitGatherStopCase is a program whose function's compiles in the
// background TestJITGatherStopped stops the gathers of: calls are run in
// turn, each answer checked against the interpreter's -- the last ones
// after the crash, warm, compiling the function again where a call meets
// a value of a new kind.
type jitGatherStopCase struct {
	name, src string
	calls     []string
	// again marks a program whose last calls compile the function again.
	again bool
}

var jitGatherStopCases = []jitGatherStopCase{
	{name: "call", src: `function add(a, b) { return a + b; }
function work(n) { var s = 0; for (var i = 0; i < n; i++) s = add(s, i) | 0; return s; }`,
		calls: []string{"work(1000)", "work(1000)", "work(1000)"}},
	// What the asking writes of the function's learning: a construction's
	// pool, a call of two closures of one function, a polymorphic method,
	// a call through Function.prototype.call, loops' callbacks and a
	// generator's step; then a double where ints were.
	{name: "learned", src: `function Point(x, y) { this.x = x; this.y = y; }
var fs = []; for (var i = 0; i < 2; i++) fs.push(function (v) { return v + 1; });
function A() {} A.prototype.m = function (v) { return v * 2; };
function B() {} B.prototype.m = function (v) { return v - 1; };
var objs = [new A(), new B()];
function G(a, b) { return a + b; }
function* gen(n) { for (var i = 0; i < n; i++) yield i; }
function work(n, d) {
	var s = 0;
	for (var i = 0; i < n; i++) {
		var p = new Point(i, 1);
		s += p.x + p.y + d;
		s += fs[i & 1](i);
		s += objs[i & 1].m(i);
		s += G.call(null, i, 2);
	}
	[1, 2, 3].forEach(function (v) { s += v; });
	s += [1, 2, 3].map(v => v * 2).length;
	for (var v of gen(3)) s += v;
	return s;
}`, calls: []string{"work(200, 1)", "work(200, 1)", "work(200, 1)", "work(200, 0.5)", "work(200, 0.5)", "work(200, 0.5)"}, again: true},
}

// A crash of a snapshot's gather on the runtime's goroutine is noted as a
// crash, the function compiled all the same, and right: stopped at each
// question the gathers of its compiles ask and each call their walks
// derive (jitTestConfig's snapAsked, snapWalked), once or at every stop
// from there on. The gather stopped there leaves nothing half made the
// compiles after it read (jitRegSnapshotGuarded), nor anything in the
// walk's room for its targets (keptFound).
//
//   - once: the hand-over's gather crashes (jitRegHandOver), and the
//     compile gathers again with the function's program, compiled in the
//     background from that snapshot.
//   - every: that gather crashes too, and the compile is built on the
//     spot from feedback asked anew (jitRegCompile).
func TestJITGatherStopped(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	for _, c := range jitGatherStopCases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			// The interpreter's answers.
			plain := newTestRuntime(t, Config{})
			defer plain.Close()
			if _, err := plain.Run(compileForTest(t, c.src)); err != nil {
				t.Fatal(err)
			}
			want := make([]float64, len(c.calls))
			for i, call := range c.calls {
				v, err := plain.Run(compileForTest(t, call))
				if err != nil {
					t.Fatal(err)
				}
				want[i] = v.Number()
			}
			// stops counts the places the gathers stop at; from stop on
			// they panic, at stop alone unless every. places counts the
			// crashes of a gather with its program (jit_native.go's) and
			// of one without (the hand-over's).
			run := func(t *testing.T, stop int, every bool) (stops int, withProgram, without int, r *Runtime) {
				t.Helper()
				r = jitBackgroundRuntime(t)
				r.jitStress = jitStressConfig{threshold: true, background: true}
				// A turn that ends after one of Go's collections makes a major
				// one (PollGoGC), which empties the pools the code takes its
				// objects from: the next is Go's to make, where the code
				// leaves to be compiled again sooner, and a run stops at up
				// to twice as many places as another. None is made here.
				noGoCycles(t, r)
				// Crashes on purpose, noted as outside a test, not
				// panicked with.
				r.jitTest.crashPanics = false
				at := func(s *jitSnapshot) {
					stops++
					if stop != 0 && (stops == stop || every && stops > stop) {
						if s.root.p != nil {
							withProgram++
						} else {
							without++
						}
						pinUnclosedForTest(r)
						panic(fmt.Sprintf("a crash of the gather at its stop %d, a test's", stops))
					}
				}
				r.jitTest.snapAsked = func(s *jitSnapshot, _ jitSnapMethod, _ int64, _ bool, _ []any) {
					if !s.root.deriving {
						// Asked on the runtime's goroutine, not by a
						// derivation on a worker.
						at(s)
					}
				}
				r.jitTest.snapWalked = func(s *jitSnapshot, _ int) { at(s) }
				vals, atoms := r.heap.HandleMarks()
				if _, err := r.Run(compileForTest(t, c.src)); err != nil {
					t.Fatal(err)
				}
				for i, call := range c.calls {
					jitCallForTest(t, r, call, want[i])
				}
				if v, a := r.heap.HandleMarks(); v != vals || a != atoms {
					t.Errorf("the crashes left %d values and %d atoms held", v-vals, a-atoms)
				}
				r.jitTest.snapAsked, r.jitTest.snapWalked = nil, nil
				return stops, withProgram, without, r
			}
			all, _, _, r0 := run(t, 0, false)
			// The least of three: by when a worker has the first code ready, one
			// in some dozens compiles once more, and stops at ten places that
			// the runs below do not have.
			for range 2 {
				n, _, _, _ := run(t, 0, false)
				all = min(all, n)
			}
			if st := r0.JITStats(); c.again && st.Compiled+st.Reoptimized < 2 {
				t.Errorf("work compiled %d times, again %d: want it compiled again after the first", st.Compiled, st.Reoptimized)
			}
			if all == 0 {
				t.Fatal("no gather of a compile in the background asked anything")
			}
			step := max(1, all/jitGatherStopsMost)
			t.Logf("%d stops, every %d stopped at", all, step)
			// The runs whose gather with the program crashed, of every:
			// read once every run is done.
			var second, runs, unreached atomic.Int32
			t.Cleanup(func() {
				if second.Load() == 0 {
					t.Error("no run's gather with the program crashed: the compile on the spot was not reached")
				}
				// A run compiles at its own moments (the JIT's clocks, the
				// workers), and may stop at fewer places than the one that
				// counted them, none past its last.
				if u := unreached.Load(); u*10 > runs.Load() {
					countErrorf(t, "%d of %d runs did not reach their stop", u, runs.Load())
				}
			})
			for _, every := range []bool{false, true} {
				for stop := 1; stop <= all; stop += step {
					t.Run(fmt.Sprintf("every=%v/%d", every, stop), func(t *testing.T) {
						t.Parallel()
						stops, withProgram, without, r := run(t, stop, every)
						runs.Add(1)
						if stops < stop {
							// Its answers right, it stopped at no place.
							unreached.Add(1)
							t.Logf("%d stops, none at %d", stops, stop)
							return
						}
						n, list := r.JITCrashes()
						jitCrashesTaken(r)
						if n == 0 || n != withProgram+without || len(list) == 0 || !strings.Contains(list[0].Message, "a crash of the gather") {
							t.Fatalf("crashes %d (%d with the program, %d without), %+v; want each noted", n, withProgram, without, list)
						}
						if every && without != 0 && withProgram == 0 {
							t.Errorf("the hand-over's gather crashed %d times, the gather with the program never", without)
						}
						if every && withProgram != 0 {
							second.Add(1)
						}
						cl := jitGlobalClosureForTest(r, "work")
						if !jitHasCodeOfForTest(r, cl) {
							t.Errorf("work has no code once its gather crashed: %s", jitBackgroundStateForTest(r, cl))
						}
						for _, x := range r.jit.keptFound[:cap(r.jit.keptFound)] {
							if !reflect.ValueOf(x).IsZero() {
								t.Error("the walk's room for its targets kept what the crashed walk put there")
								break
							}
						}
					})
				}
			}
		})
	}
}
