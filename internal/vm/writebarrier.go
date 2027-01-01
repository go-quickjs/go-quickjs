package vm

import (
	"os"
	"runtime"
	"runtime/metrics"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/go-quickjs/go-quickjs/internal/gopace"
	"github.com/go-quickjs/go-quickjs/internal/spanclock"
	weak "github.com/go-quickjs/go-quickjs/internal/weakref"
	_ "unsafe" // linkname
)

// nativeWB is the runtime's write-barrier flag, set while the collector
// marks, as native code and the JIT read it (internal/jit/barrier.go).
//
//go:linkname nativeWB runtime.writeBarrier
var nativeWB struct {
	enabled bool
	pad     [3]byte
	alignme uint64
}

func init() { gopace.Marks = func() bool { return nativeWB.enabled || weak.Marks() } }

// gcYieldState is Config.GCYieldMode's: while the collector marks, a runtime
// whose process has one P waits, at the points Go runs between its
// instructions, until the marking is done.
//
// With one P, Go runs no dedicated mark worker: a fractional one takes a
// quarter of the P, so a mark phase lasts four times its work or more, and
// all that while every store of a pointer of Go's goes through the write
// barrier -- the engine's own, a script's stores being of values, which are
// none -- and what it shades. Waiting leaves the
// P idle, and Go gives an idle P to its idle mark worker, which marks at
// full speed: the mark phase is over in its own work's time, and the
// program runs none of it under the barrier, as with
// GODEBUG=gcstoptheworld=1 but for this goroutine alone.
//
// The points are where the program is in Go already, none of them in the
// native handlers' loop or the JIT's code: the interrupt check, which the
// interpreter, the native handlers and native code reach at least every
// thousand back edges and every four thousand calls (checkInterruptNow);
// each return of native code to Go and each call of Go from it
// (jitRegStretch, jitHostCall); and a pool's refill (jitRefillPool). With
// the option off, each costs one test of a field that is false.
type gcYieldState struct {
	// on is the option.
	on bool
	// one is whether GOMAXPROCS was 1 when last read, which checks says
	// when to read again.
	one bool
	// wait is on and one: whether the runtime may wait at all, which the
	// JIT's fast calls of Go read before they ask whether the collector
	// marks (jitStubMarking, the string routines), so that with the option on by
	// default they keep their fast way where the process has more than
	// one P.
	wait bool
	// checks counts the checks made while marking since GOMAXPROCS was
	// last read: it is read at the first, after each wait, and every
	// gcYieldRecheck checks made while the collector marks. So a change of
	// GOMAXPROCS from 1 is seen at the next mark phase, and one to 1 within
	// gcYieldRecheck checks made while the collector marks.
	checks int
	// pauses, waited and worst count the waits, their sum and the longest
	// (GCYieldStats).
	pauses        int
	waited, worst time.Duration
	// marking, when a test sets it (SetGCMarkingForTest), is what the
	// runtime takes for the collector's marking in place of the
	// write-barrier flag, so that a test knows when the runtime finds the
	// collector marking rather than leaving it to where the collector's
	// cycles fall.
	marking func() bool
}

// gcMarking reports whether the collector marks, as Config.GCYieldMode's checks
// see it: the write-barrier flag, or a test's answer (SetGCMarkingForTest).
func (r *Runtime) gcMarking() bool {
	if f := r.gcYield.marking; f != nil {
		return f()
	}
	return nativeWB.enabled
}

// SetGCMarkingForTest has Config.GCYieldMode's checks take marking's answer for
// whether the collector marks, in place of the collector's own state; nil
// gives them the collector's again. Each check, and each look of a wait,
// asks it once. It is for tests, which then know when the runtime finds the
// collector marking: the collector's cycles start and end where the
// process's allocation and the machine's speed put them, which a check may
// meet or not.
func (r *Runtime) SetGCMarkingForTest(marking func() bool) { r.gcYield.marking = marking }

// GCYieldMode is Config.GCYieldMode: whether a runtime waits while the
// collector marks, where the process has one P.
type GCYieldMode int8

const (
	// GCYieldAuto waits where the process has one P and GODEBUG stops no
	// world (gcstoptheworld), unless its waits find another goroutine
	// wanting the P: one that does takes it while the runtime waits, the
	// marking goes on at a quarter of it, and the wait lasts as long again
	// -- beside a goroutine that spins, the V8 suite had taken 12% longer
	// and a single wait up to 115 ms. Go's own accounts say so: it runs
	// its idle mark worker, and leaves the P idle, only while no goroutine
	// is runnable, so either while the runtime waits proves the P was
	// free, and a goroutine that holds it leaves both at zero. Once the
	// process's waits add up to gcYieldVerdict, they are judged: the P
	// free for under 1/gcYieldFreeShare of them found it taken, and the
	// process's runtimes do not wait in the backoff's phases after it --
	// gcYieldBackoff, doubled at each such verdict after it up to
	// gcYieldBackoffMax, and back to gcYieldBackoff after a verdict that
	// found it free.
	GCYieldAuto GCYieldMode = iota
	// GCYieldOn waits where the process has one P, whatever else runs.
	GCYieldOn
	// GCYieldOff never waits.
	GCYieldOff
)

// gcYieldVerdict and gcYieldFreeShare are how GCYieldAuto judges its waits
// (gcYieldShared.judge): once the process's waits since the last verdict add
// up to gcYieldVerdict, the P free -- Go's marking with it idle and its time
// idle -- for under 1/gcYieldFreeShare of their length found it taken.
//
// A wait's length tells nothing: Go's idle mark worker looks for runnable
// goroutines but not for timers, so a waiting runtime's sleep returns only
// when the worker stops -- at the marking's end, or when it is preempted
// after 10 ms, as a goroutine holding the P is. One poll lasts the rest of a
// mark phase, up to 22 ms alone on a Ryzen 9 9950X3D2, and 8 to 28 ms
// beside a spinning goroutine. Go's accounts of the P's time do tell.
// Beside a spinning goroutine the P was free for none of any wait, on
// Windows and Linux. Alone, the idle marking alone was under an eighth of 30 of 72
// windows of 32 ms over five suites' runs: at one P the fractional mark
// worker, which runs whatever else is runnable, often did the marking,
// and the P then sat idle until the phase ended. With its idle time, the
// P was free for 0.23 to 1.0 of every window, and over 24 ms or more no
// window read under an eighth.
//
// The two sums are on different clocks. The waits are measured by
// spanclock, the performance counter on Windows and Go's monotonic clock
// elsewhere, which resolves any wait. The P's free time is Go's own
// account, made with Go's clock, which on Windows is the interrupt time:
// it moves every 0.5 ms, or every 15.6 ms on a machine whose timer runs at
// its default rate, so that a wait of a few milliseconds alone can read
// none. Go also adds the P's idle time at the end of the mark phase after
// it, so that a wait's shows in the next's. The verdict is therefore on a
// sum, not on one wait -- alone, single waits of up to 20 ms read none --
// and the window is sized by that clock: two of its 15.6 ms steps, summed,
// read the free time, while a goroutine that holds the P leaves none
// however the clock steps.
const (
	gcYieldVerdict   = 32 * time.Millisecond
	gcYieldFreeShare = 8
)

// gcYieldBackoff and gcYieldBackoffMax are how many mark phases GCYieldAuto
// does not wait in after a verdict found the P taken, before it tries
// again: gcYieldBackoff after the first, twice as many after each such
// verdict of the next try, up to gcYieldBackoffMax. Beside a goroutine
// that stays, each try costs about gcYieldVerdict of waiting, paid once in
// up to 65 phases rather than at each -- once in 9 had cost EvalBundle 4%
// beside a spinner -- and a goroutine that ran a while and stopped costs
// no more than 8 phases' waits.
const (
	gcYieldBackoff    = 8
	gcYieldBackoffMax = 64
)

// gcYieldAutoState is GCYieldAuto's state in a runtime: whether it
// watches its waits (on), the process's backoff it shares (shared), and the
// collector's cycles and the P's free time at its last look.
type gcYieldAutoState struct {
	on     bool
	cycle  uint64
	free   time.Duration
	shared *gcYieldShared
	// read reads the collector's cycles and the P's free time (gcReader); sleep
	// sleeps for d (time.Sleep); now reads the clock a wait is measured by
	// (spanclock.Now). A test's seams (testConfig).
	read  func() (cycles uint64, free time.Duration)
	sleep func(d time.Duration)
	now   func() time.Duration
}

// gcYieldShared is GCYieldAuto's backoff and the waits it judges, the
// process's: another goroutine takes the process's one P, not a runtime's,
// so that a runtime made beside it -- a host's runtime for each request,
// v8bench's for each benchmark -- takes up what the runtimes before it
// found rather than waiting as long again. Two words, read and written
// atomically by the runtimes of separate goroutines: phase, the
// collector's cycle the last decision was made at and, in its low bit,
// whether its mark phase is skipped; back, the phases left to skip in its
// low half and the next verdict's backoff in its high half. Under mu, the
// waits since the last verdict and the P's free time over them, judged at
// window (gcYieldVerdict, a test's own).
type gcYieldShared struct {
	phase, back  atomic.Uint64
	mu           sync.Mutex
	waited, free time.Duration
	window       time.Duration
}

// newGCYieldShared is a backoff that skips nothing, judging the waits at
// each window of them.
func newGCYieldShared(window time.Duration) *gcYieldShared {
	g := &gcYieldShared{window: window}
	g.phase.Store(^uint64(0))
	g.back.Store(gcYieldBackoff << 32)
	return g
}

// gcYieldProcess is the process's backoff (gcYieldShared).
var gcYieldProcess = newGCYieldShared(gcYieldVerdict)

// skipping reports whether the mark phase of the collector's cycle c is
// one the backoff skips, deciding it where c is a new cycle: the first
// runtime to look at a new cycle takes one from the phases left.
func (g *gcYieldShared) skipping(c uint64) bool {
	p := g.phase.Load()
	if p>>1 != c {
		b := g.back.Load()
		skip := uint64(0)
		if uint32(b) > 0 {
			skip = 1
		}
		if g.phase.CompareAndSwap(p, c<<1|skip) && skip == 1 {
			g.back.Store(b - 1)
		}
		p = g.phase.Load()
	}
	return p&1 != 0
}

// judge adds a wait of a mark phase, waited long, over which the P was free
// for free, and once the waits add up to the window judges them: free for
// under 1/gcYieldFreeShare of them found the P taken, and the phases after
// skip the backoff's, which the next such verdict doubles; more found it
// free, and the backoff is as at first.
func (g *gcYieldShared) judge(waited, free time.Duration) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.waited += waited
	g.free += free
	if g.waited < g.window {
		return
	}
	taken := g.free*gcYieldFreeShare < g.waited
	g.waited, g.free = 0, 0
	if !taken {
		g.back.Store(gcYieldBackoff << 32)
		return
	}
	next := g.back.Load() >> 32
	g.back.Store(min(2*next, gcYieldBackoffMax)<<32 | next)
}

// gcYieldInit sets up the runtime's waits for mode, with the seams a test
// gives in t.
func (r *Runtime) gcYieldInit(mode GCYieldMode, t *testConfig) {
	r.gcYieldAuto = gcYieldAutoState{sleep: time.Sleep, now: spanclock.Now, cycle: ^uint64(0), shared: gcYieldProcess}
	if t != nil {
		if t.gcYieldShared != nil {
			r.gcYieldAuto.shared = t.gcYieldShared
		}
		if t.gcYieldRead != nil {
			r.gcYieldAuto.read = t.gcYieldRead
		}
		if t.gcYieldSleep != nil {
			r.gcYieldAuto.sleep = t.gcYieldSleep
		}
		if t.gcYieldClock != nil {
			r.gcYieldAuto.now = t.gcYieldClock
		}
	}
	defer func() {
		y := &r.gcYield
		y.one = runtime.GOMAXPROCS(0) == 1
		y.wait = y.on && y.one
	}()
	switch mode {
	case GCYieldOn:
		r.gcYield.on = true
	case GCYieldAuto:
		if gcStopsTheWorld(os.Getenv("GODEBUG")) {
			// The world stopped for every mark phase already: no waits.
			return
		}
		r.gcYield.on, r.gcYieldAuto.on = true, true
		if r.gcYieldAuto.read == nil {
			r.gcYieldAuto.read = gcReader()
		}
	}
}

// gcStopsTheWorld reports whether godebug, GODEBUG's value, has the
// collector stop the world for its marking (gcstoptheworld=1 or 2).
func gcStopsTheWorld(godebug string) bool {
	for _, kv := range strings.Split(godebug, ",") {
		if k, v, ok := strings.Cut(strings.TrimSpace(kv), "="); ok && k == "gcstoptheworld" && v != "0" && v != "" {
			return true
		}
	}
	return false
}

// gcReader is a reader of the collector's cycles completed and the P's free
// time so far -- Go's marking with idle Ps and their time idle -- from
// runtime/metrics, into samples of its own: a mark phase's first check
// finds the count moved from the last phase's, and a wait's end, after the
// marking, the free time to the phase's end. Go adds a phase's marking and
// the idle time before it to its accounts at the phase's end, before the
// program runs again. The free time is -1 where Go has no such account.
func gcReader() func() (uint64, time.Duration) {
	s := make([]metrics.Sample, 3)
	s[0].Name = gcCyclesMetric
	s[1].Name = "/cpu/classes/gc/mark/idle:cpu-seconds"
	s[2].Name = "/cpu/classes/idle:cpu-seconds"
	return func() (uint64, time.Duration) {
		metrics.Read(s)
		var c uint64
		if s[0].Value.Kind() == metrics.KindUint64 {
			c = s[0].Value.Uint64()
		}
		if s[1].Value.Kind() != metrics.KindFloat64 || s[2].Value.Kind() != metrics.KindFloat64 {
			return c, -1
		}
		return c, time.Duration((s[1].Value.Float64() + s[2].Value.Float64()) * 1e9)
	}
}

// gcCyclesMetric is the collector's cycles completed (runtime/metrics).
const gcCyclesMetric = "/gc/cycles/total:gc-cycles"

// gcCycles reads the collector's cycles completed into s, a sample of
// gcCyclesMetric: 0 where Go has no such count, which a wait then never
// sees move.
func gcCycles(s []metrics.Sample) uint64 {
	metrics.Read(s)
	if s[0].Value.Kind() != metrics.KindUint64 {
		return 0
	}
	return s[0].Value.Uint64()
}

// gcYieldRecheck is how many checks made while the collector marks a
// runtime makes between readings of GOMAXPROCS when it was not 1: a reading
// takes the scheduler's lock, a few tens of nanoseconds, and the JIT's
// calls of Go check at each.
const gcYieldRecheck = 64

// gcYieldPoll is how long a waiting runtime sleeps between looks at the
// write-barrier flag. The runtime gives no signal at a mark phase's end that
// a goroutine can wait on -- a cleanup or a finalizer runs only once its
// object's span is swept, up to milliseconds later -- so the flag is polled:
// each look interrupts the idle mark worker briefly, and the wait outlasts
// the marking by up to one sleep, which the platform's timer rounds up (on
// Windows to a few hundred microseconds). Polls of 1, 20 and 100
// microseconds won back the same share of the V8 suite's time at one P.
const gcYieldPoll = 20 * time.Microsecond

// gcYieldNow waits while the collector marks if the process has one P. It
// is called only with the option on and the write-barrier flag set.
//
//go:noinline
func (r *Runtime) gcYieldNow() {
	y := &r.gcYield
	a := &r.gcYieldAuto
	skip := false
	if y.checks == 0 {
		y.one = runtime.GOMAXPROCS(0) == 1
		y.wait = y.on && y.one
		if a.on && y.one {
			// GCYieldAuto: the cycle this check is in, whose mark phase
			// the process's backoff may skip, and the P's free time so
			// far, which a wait in it is judged by.
			a.cycle, a.free = a.read()
		}
	}
	if a.on && y.one {
		skip = a.shared.skipping(a.cycle)
	}
	if y.checks++; y.checks == gcYieldRecheck {
		y.checks = 0
	}
	if !y.one || skip {
		return
	}
	start := a.now()
	if r.gcYield.marking != nil {
		// A test's answer for the marking has no cycles of the
		// collector's to end it.
		for r.gcMarking() {
			a.sleep(gcYieldPoll)
		}
	} else {
		// The wait lasts the mark phase it began in: the collector's
		// cycles completed move at that phase's end, when the flag is
		// cleared -- and stay moved if the next cycle sets it again
		// before the sleep returns, as collections back to back do
		// (another goroutine's runtime.GC beside a percent of 1), where
		// the flag alone was never seen clear and the runtime never ran
		// again.
		s := []metrics.Sample{{Name: gcCyclesMetric}}
		c := gcCycles(s)
		for r.gcMarking() && gcCycles(s) == c {
			a.sleep(gcYieldPoll)
		}
	}
	d := a.now() - start
	if a.on {
		// The wait is judged by the P's free time over its mark phase:
		// the check before it read the count and the free time as the
		// cycle before this one left them, so a count moved by one is
		// this phase's end. The idle time this reads lags by one wait:
		// Go adds the P's idle time to its accounts at the end of the
		// next phase, so this wait's idle stretch is judged with the
		// next wait, which the window's sum allows for.
		if c, free := a.read(); c == a.cycle+1 && free >= 0 && a.free >= 0 {
			a.shared.judge(d, free-a.free)
		}
	}
	y.checks = 0
	y.pauses++
	y.waited += d
	y.worst = max(y.worst, d)
}

// GCYieldStats reports the waits Config.GCYieldMode has made the runtime take:
// how many, how long in all, and the longest.
func (r *Runtime) GCYieldStats() (pauses int, waited, worst time.Duration) {
	y := &r.gcYield
	return y.pauses, y.waited, y.worst
}
