//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"bytes"
	"fmt"
	"runtime"
	"runtime/metrics"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"unsafe"

	"github.com/go-quickjs/go-quickjs/internal/jit/abi"
)

// jitRunCounts are the JIT's counters a timed-out run's report gives
// (jitRunWithin), read on the runtime's goroutine before and after the
// run: compiles, entries, exits and deoptimizations, invalidations and
// polls.
type jitRunCounts struct {
	compiled, reoptimized, osrs, entries, goCalls, hosts, guards, budgets uint64
	invalidated, interpreted, unwound, callsLeft, baseline                uint64
}

// jitRunCountsOf is r's JIT's counters now, all 0 where it has no JIT.
func jitRunCountsOf(r *Runtime) jitRunCounts {
	s := r.jit
	if s == nil {
		return jitRunCounts{}
	}
	return jitRunCounts{compiled: s.compiled, reoptimized: s.reoptimized, osrs: s.osrs, entries: s.entries, goCalls: s.goCalls,
		hosts: s.hosts, guards: s.guards, budgets: s.budgets, invalidated: s.invalidated, interpreted: s.interpreted,
		unwound: s.unwound, callsLeft: s.callsLeft, baseline: uint64(s.blCompiles)}
}

// since says what the counters counted from b to c.
func (c jitRunCounts) since(b jitRunCounts) string {
	return fmt.Sprintf("compiles %d (again %d, for a loop's frame %d, baseline %d), native entries %d, calls of Go %d, exits to Go %d, deoptimizations %d, invalidations %d, polls %d, invocations finished in the interpreter %d, native calls Go finished %d (callees left %d)",
		c.compiled-b.compiled, c.reoptimized-b.reoptimized, c.osrs-b.osrs, c.baseline-b.baseline, c.entries-b.entries, c.goCalls-b.goCalls,
		c.hosts-b.hosts, c.guards-b.guards, c.invalidated-b.invalidated, c.budgets-b.budgets, c.interpreted-b.interpreted, c.unwound-b.unwound, c.callsLeft-b.callsLeft)
}

// jitRunTier keeps a run's tier events -- compiles and invalidations --
// with when each came (jitRunWithin), from the runtime's tier hook, called
// on the goroutine that compiles: the last ones and the longest gap
// between them, from the run's start to its end.
type jitRunTier struct {
	start  time.Time
	n      int
	last   [12]jitRunTierEvent
	gapAt  time.Duration
	gap    time.Duration
	prevAt time.Duration
}

type jitRunTierEvent struct {
	at time.Duration
	e  JITTierEvent
}

func (k *jitRunTier) add(e JITTierEvent) {
	at := time.Since(k.start)
	if d := at - k.prevAt; d > k.gap {
		k.gap, k.gapAt = d, k.prevAt
	}
	k.prevAt = at
	k.last[k.n%len(k.last)] = jitRunTierEvent{at, e}
	k.n++
}

// report says the events up to end, the run's length.
func (k *jitRunTier) report(end time.Duration) string {
	if d := end - k.prevAt; d > k.gap {
		k.gap, k.gapAt = d, k.prevAt
	}
	var b strings.Builder
	fmt.Fprintf(&b, "%d tier events, the longest stretch without one %v from %v", k.n, k.gap.Round(time.Microsecond), k.gapAt.Round(time.Microsecond))
	first := max(0, k.n-len(k.last))
	for i := first; i < k.n; i++ {
		ev := k.last[i%len(k.last)]
		what := "compile " + ev.e.Reason
		if ev.e.Deopt {
			what = "invalidation " + ev.e.Reason
		}
		fmt.Fprintf(&b, "\n\t\tat %v: %s of %s (compiles %d, deoptimizations %d)", ev.at.Round(time.Microsecond), what, ev.e.Func.Name, ev.e.Compiles, ev.e.Deopts)
	}
	return b.String()
}

// jitRunWatch looks once at a run from another goroutine, at half its
// window (jitRunWithin), and keeps what it saw for the run's report if it
// times out: where native code runs -- the contexts native code runs in,
// the code each run's level runs and the code that last called Go in each
// (jitWatchLevels); the back-edge counter and the VM's stack's top, twice
// 10ms apart -- and the stacks of all goroutines.
//
// It writes nothing the run reads. The stacks are taken with the world
// stopped (runtime.Stack), which a goroutine in native code joins only
// once it calls Go -- a poll, an operation's call: the look waits for it,
// and a long wait for the world to stop (stopped, in seconds) says the run
// spent it in native code that called Go nowhere; the whole look (wait) is
// the printing of the stacks too. The run's goroutine is known by how its
// stack begins (run). The contexts and the runs are read from another
// goroutine than the one that writes them, word by word and atomically, as
// watchStopForTest writes the run's counters: not under the race
// detector, which would report the reads of the words Go writes on the
// run's goroutine. The stacks are taken there too.
type jitRunWatch struct {
	r       *Runtime
	stop    chan struct{}
	done    chan struct{}
	looked  bool
	at      time.Duration
	levels  []jitWatchLevel
	last    int
	edges   [2]int64
	top     [2]int64
	depth   int64
	wait    time.Duration
	stopped float64
	stacks  []byte
	waiting bool
	run     []byte
}

// jitWatchLevel is a context in the chain native code runs in, as the
// watch read it: its place in the chain, what Live, Level and Code held,
// and the entry whose code a run of native code Go began there runs
// (jitState's regRuns), if any; and where the code that last called Go in
// the context goes on after the call (GoResume, GoSite), addresses in it.
// Native calls take no context of their own: the context of a run is
// every native callee's in it.
type jitWatchLevel struct {
	i                 int
	live, level, code uint64
	run               *jitRegEntry
	resume, site      uintptr
}

// jitWatchRun starts r's watch, which looks at after: the run's start is
// now, on the calling goroutine. Its end (end) stops it.
func jitWatchRun(r *Runtime, after time.Duration) *jitRunWatch {
	w := &jitRunWatch{r: r, stop: make(chan struct{}), done: make(chan struct{})}
	// "goroutine 7 ", as the stacks of all begin the run's.
	self := make([]byte, 64)
	self = self[:runtime.Stack(self, false)]
	w.run = self[:bytes.IndexByte(self, '[')]
	start := time.Now()
	go func() {
		defer close(w.done)
		select {
		case <-w.stop:
			return
		case <-time.After(after):
		}
		w.looked, w.at = true, time.Since(start)
		if !raceDetector {
			w.levels, w.last = jitWatchLevels(r)
			w.edges[0] = atomic.LoadInt64((*int64)(unsafe.Pointer(&r.backEdges)))
			w.top[0] = atomic.LoadInt64((*int64)(unsafe.Pointer(&r.stackTop)))
			w.depth = atomic.LoadInt64((*int64)(unsafe.Pointer(&r.frameDepth)))
			time.Sleep(10 * time.Millisecond)
			w.edges[1] = atomic.LoadInt64((*int64)(unsafe.Pointer(&r.backEdges)))
			w.top[1] = atomic.LoadInt64((*int64)(unsafe.Pointer(&r.stackTop)))
		}
		taken := make(chan []byte, 1)
		stops := jitWorldStops()
		from := time.Now()
		go func() {
			// All of them: the package's paused tests alone, some 1,500 goroutines,
			// fill a megabyte, and the run's may be the last. In one go, if it can be: the
			// world stops for each.
			for size := max(1<<20, runtime.NumGoroutine()<<11); ; size *= 2 {
				buf := make([]byte, size)
				if n := runtime.Stack(buf, true); n < size || size >= 1<<26 {
					taken <- buf[:n]
					return
				}
			}
		}()
		select {
		case w.stacks = <-taken:
		case <-w.stop:
			// The run ended before the world could stop: the stacks once
			// it has, which says how long native code held it off.
			w.waiting = true
			w.stacks = <-taken
		}
		w.wait = time.Since(from)
		_, w.stopped = jitHistDelta(jitWorldStops(), stops, -1)
	}()
	return w
}

// jitWorldStops is how long the process's stops of the world took to have
// every goroutine stopped, the collector's aside.
func jitWorldStops() *metrics.Float64Histogram {
	s := []metrics.Sample{{Name: "/sched/pauses/stopping/other:seconds"}}
	metrics.Read(s)
	if s[0].Value.Kind() != metrics.KindFloat64Histogram {
		return nil
	}
	return s[0].Value.Float64Histogram()
}

// end stops the watch and waits for its look, if it has begun one.
func (w *jitRunWatch) end() {
	close(w.stop)
	<-w.done
}

// jitWatchLevels reads the chain of contexts native code runs in, from
// the first r's JIT made (jitState's ssaCtxs, linked by Next): each
// context's Live, Level and Code, and the entry of the run of native code
// at its place, if any (regRuns); and which of them Go entered last
// (ssaCtx), -1 for none. Every word is read atomically. The contexts never
// move and the chain only grows at its end. A slice's array may be made
// again as it grows: its header is read twice and used where both reads
// agree, the old array, kept by the pointer read, holding what it held.
func jitWatchLevels(r *Runtime) ([]jitWatchLevel, int) {
	s := (*jitState)(atomic.LoadPointer((*unsafe.Pointer)(unsafe.Pointer(&r.jit))))
	if s == nil {
		return nil, -1
	}
	header := func(p unsafe.Pointer) (unsafe.Pointer, int) {
		h := (*[2]unsafe.Pointer)(p)
		for range 8 {
			d, n := atomic.LoadPointer(&h[0]), atomic.LoadUintptr((*uintptr)(unsafe.Pointer(&h[1])))
			if d == atomic.LoadPointer(&h[0]) && n == atomic.LoadUintptr((*uintptr)(unsafe.Pointer(&h[1]))) {
				return d, int(n)
			}
		}
		return nil, 0
	}
	ctxs, n := header(unsafe.Pointer(&s.ssaCtxs))
	if ctxs == nil || n == 0 {
		return nil, -1
	}
	runs, nruns := header(unsafe.Pointer(&s.regRuns))
	entered := atomic.LoadPointer((*unsafe.Pointer)(unsafe.Pointer(&s.ssaCtx)))
	word := func(p *uint64) uint64 { return atomic.LoadUint64(p) }
	var levels []jitWatchLevel
	last := -1
	c := (*abi.Context)(atomic.LoadPointer((*unsafe.Pointer)(ctxs)))
	for i := 0; c != nil && i < 1<<16; i++ {
		l := jitWatchLevel{i: i, live: word(&c.Live), level: word(&c.Level), code: word(&c.Code),
			resume: atomic.LoadUintptr(&c.GoResume), site: atomic.LoadUintptr(&c.GoSite)}
		if runs != nil && i < nruns {
			run := (*jitRegRun)(unsafe.Add(runs, uintptr(i)*unsafe.Sizeof(jitRegRun{})))
			l.run = (*jitRegEntry)(atomic.LoadPointer((*unsafe.Pointer)(unsafe.Pointer(&run.e))))
		}
		if unsafe.Pointer(c) == entered {
			last = i
		}
		levels = append(levels, l)
		c = (*abi.Context)(atomic.LoadPointer(&c.Next))
	}
	return levels, last
}

// jitWatchName is e's function's name, "?" for none.
func jitWatchName(e *jitRegEntry) string {
	if e != nil {
		if fn := e.key.Value(); fn != nil {
			return fn.Name
		}
	}
	return "?"
}

// What a report says of a look that shows nothing of the run's program: the
// run ended before the look or before the stacks could be taken, or the run's
// goroutine was not in its program, which it had yet to begin or had left.
const (
	jitWatchNoLook  = "the watch did not look"
	jitWatchLate    = "taken only after the run ended"
	jitWatchOutside = "the run's goroutine outside its program"
)

// jitWatchMissed reports whether the account why is of a look that shows
// nothing of the run's program.
func jitWatchMissed(why string) bool {
	return strings.Contains(why, jitWatchNoLook) || strings.Contains(why, jitWatchLate) || strings.Contains(why, jitWatchOutside)
}

// outside reports whether the stacks have the run's goroutine and it is not
// in a program (Runtime.runProgram).
func (w *jitRunWatch) outside() bool {
	for _, g := range bytes.Split(w.stacks, []byte("\n\n")) {
		if bytes.HasPrefix(g, w.run) {
			return !bytes.Contains(g, []byte(").runProgram("))
		}
	}
	return false
}

// report says what the watch saw, the code ids of the contexts native
// calls ran in named by the entries r has for them now (jitState's
// regSelves); read on the runtime's goroutine, once the run has ended.
func (w *jitRunWatch) report() string {
	if !w.looked {
		return jitWatchNoLook
	}
	var b strings.Builder
	fmt.Fprintf(&b, "at %v:", w.at.Round(time.Millisecond))
	if raceDetector {
		b.WriteString(" the contexts and counters not read under the race detector;")
	} else {
		fmt.Fprintf(&b, " back-edge counter %d, then %d 10ms later; the VM's stack's top %d, then %d; interpreter frames %d;", w.edges[0], w.edges[1], w.top[0], w.top[1], w.depth)
		calls := 0
		for _, l := range w.levels {
			if l.live == abi.LiveCall {
				calls++
			}
		}
		fmt.Fprintf(&b, " %d contexts, %d of them native calls', Go entered context %d last", len(w.levels), calls, w.last)
		s := w.r.jit
		for _, l := range w.levels {
			if l.live != abi.LiveCall && l.run == nil && l.resume == 0 && l.site == 0 {
				continue
			}
			fmt.Fprintf(&b, "\n\t\tcontext %d: level %d", l.i, l.level)
			if l.run != nil {
				fmt.Fprintf(&b, ", a run of native code in %s's", jitWatchName(l.run))
			}
			if l.live == abi.LiveCall {
				id := l.code &^ abi.CodeKept
				var e *jitRegEntry
				if s != nil && id != 0 && id < uint64(len(s.regSelves)) {
					e = s.regSelves[id]
				}
				fmt.Fprintf(&b, ", a native call of code %d (%s), its header kept %v", id, jitWatchName(e), l.code&abi.CodeKept != 0)
			}
			for _, at := range []struct {
				what string
				addr uintptr
			}{{"its last call of Go goes on", l.resume}, {"its last saving call of Go", l.site}} {
				if at.addr == 0 {
					continue
				}
				var e *jitRegEntry
				if s != nil {
					e = s.regCodeAt(at.addr)
				}
				if e == nil {
					fmt.Fprintf(&b, "; %s at %#x, in no code placed now", at.what, at.addr)
					continue
				}
				fmt.Fprintf(&b, "; %s in %s's code, %#x in", at.what, jitWatchName(e), at.addr-e.code.Start())
			}
		}
	}
	how := "taken"
	if w.waiting {
		how = jitWatchLate
	} else if w.outside() {
		how += ", " + jitWatchOutside
	}
	fmt.Fprintf(&b, "\n\tgoroutines' stacks, %s, in %v, the world stopped within at most %.3gs:\n%s", how, w.wait.Round(time.Millisecond), w.stopped, w.stacks)
	return b.String()
}

// A run that times out (jitRunWithin) says where it spent the time: what
// the process did, user and system CPU apart; what the JIT did over the
// run, and when it last compiled; and what a look at half the window saw
// -- the contexts native code runs in, each with its code's function, and
// every goroutine's stack. A run spinning in a native callee's loop has a
// context whose code is the callee's; one in Go, a BigInt's power, runs
// no native code, and its stack is the multiplication's.
func TestJITRunWatchSaysWhere(t *testing.T) {
	// Serial: reads time against a deadline (the runs').
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	common := []string{"process CPU", "user ", "system ", "JIT: compiles ", "polls ", "tier events", "watch at ", "goroutine "}
	t.Run("native", func(t *testing.T) {
		// Serial: reads time against a deadline (the run's).
		// spin called natively, not inlined in outer.
		jitNoLoopInlineForTest(t)
		r := jitRuntimeForTest(t, Config{JIT: true})
		const setup = `
			function spin(n) { let s = 0; for (let i = 0; i < n; i++) s = (s + i) | 0; return s }
			function outer(n) { return spin(n) + 1 }
			for (let k = 0; k < 50; k++) outer(1000)`
		if _, err := r.Run(compileForTest(t, setup)); err != nil {
			t.Fatal(err)
		}
		if jitCodeForTest(r, "spin") == nil || jitCodeForTest(r, "outer") == nil {
			t.Fatalf("spin or outer has no native code")
		}
		got, _, why := jitRunWatched(t, r, `outer(2000000000)`, 400*time.Millisecond)
		if got != jitTimedOut {
			t.Fatalf("outer(2000000000) gave %q, want %q", got, jitTimedOut)
		}
		want := common
		if !raceDetector {
			want = append(want, "in spin's code")
		}
		t.Logf("the account: %s", why)
		for _, w := range want {
			if !strings.Contains(why, w) {
				t.Errorf("the account says nothing of %q", w)
			}
		}
	})
	t.Run("Go", func(t *testing.T) {
		// Serial: reads time against a deadline (the run's).
		r := jitRuntimeForTest(t, Config{JIT: true})
		var why string
		// A machine that stands still for the length of a short run has the look come
		// once the run has ended, or not at all, or before the run has begun its program.
		// The account says so then, or that the power still makes the numbers it will
		// multiply, and a longer run is watched: the last must be told of.
		for window := 100 * time.Millisecond; window <= 1600*time.Millisecond; window *= 2 {
			var got string
			var took time.Duration
			got, took, why = jitRunWatched(t, r, `(7n ** 10000000n).toString().length`, window)
			if got != jitTimedOut {
				t.Fatalf("a long toString gave %q in %v, want %q", got, took, jitTimedOut)
			}
			making := strings.Contains(why, ").bigPow(") && !strings.Contains(why, "internal/bignum.")
			if !jitWatchMissed(why) && !making {
				break
			}
		}
		want := append(common, "internal/bignum.")
		if !raceDetector {
			want = append(want, "0 of them native calls'")
		}
		t.Logf("the account: %s", why)
		for _, w := range want {
			if !strings.Contains(why, w) {
				t.Errorf("the account says nothing of %q", w)
			}
		}
	})
	t.Run("missed", func(t *testing.T) {
		t.Parallel()
		// A look that shows nothing of the program says so, and one that shows the
		// program does not.
		r := jitRuntimeForTest(t, Config{JIT: true})
		look := func() *jitRunWatch {
			w := jitWatchRun(r, 0)
			<-w.done
			return w
		}
		var in *jitRunWatch
		r.objSetOwnRaw(r.global, r.atoms.intern("look"), Obj(r.newNativeFunc("look", 0, func(*Runtime, Value, []Value) (Value, error) {
			in = look()
			return Undefined, nil
		})), propDefault)
		before := look()
		if _, err := r.Run(compileForTest(t, "look()")); err != nil {
			t.Fatal(err)
		}
		never := jitWatchRun(r, time.Hour)
		for _, w := range []*jitRunWatch{before, in, never} {
			w.end()
		}
		for _, c := range []struct {
			what  string
			watch *jitRunWatch
			want  string
		}{
			{"a run that ended before the look", never, jitWatchNoLook},
			{"a run yet to begin its program", before, jitWatchOutside},
			{"a run in its program", in, ""},
		} {
			why := c.watch.report()
			if !strings.Contains(why, c.want) {
				t.Errorf("%s: the account says nothing of %q: %s", c.what, c.want, why)
			}
			if got := jitWatchMissed(why); got != (c.want != "") {
				t.Errorf("%s: taken for a look that missed the program: %v: %s", c.what, got, why)
			}
		}
	})
}
