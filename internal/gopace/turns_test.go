package gopace

import (
	"math"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	_ "unsafe" // linkname
)

// marks has the pace take it that Go marks, for a test. When Go does it is told so as well,
// or the end of a cycle that marked as it was last looked would be told to nobody.
var marks atomic.Bool

// goMarks is set while Go marks.
//
//go:linkname goMarks runtime.writeBarrier
var goMarks struct {
	enabled bool
	_       [3]byte
	_       uint64
}

// whenArmed is called once, by who asks whether Go marks as the next cycle is counted
// (passedArmed): between two lines of who has it counted.
var whenArmed atomic.Pointer[func()]

func init() {
	Marks = func() bool {
		if f := whenArmed.Load(); f != nil && passed.state.Load()&passedArmed != 0 && whenArmed.CompareAndSwap(f, nil) {
			(*f)()
		}
		return marks.Load() || goMarks.enabled
	}
}

// quiet waits until no cycle asked for is under way.
func quiet(t *testing.T) {
	t.Helper()
	if !Await(20 * time.Second) {
		t.Fatal("a cycle asked for does not end")
	}
}

// TestTurns: a turn is over once both heaps have allocated, together, what lives on both,
// and no cycle brings it nearer.
func TestTurns(t *testing.T) {
	t.Parallel()
	p := pacer{inUse: 30 * mb}
	at := func(cycles, made, engine, percent uint64) uint64 {
		g := figuresOf(cycles, 50*mb, 60*mb, percent)
		g.made, p.made = made, engine
		p.turn(g)
		return p.turns
	}
	for _, c := range []struct {
		name                          string
		cycles, made, engine, percent uint64
		want                          uint64
	}{
		{"less than lives", 0, 40 * mb, 39 * mb, 100, 0},
		{"cycles by the hundred", 100, 40 * mb, 39 * mb, 100, 0},
		{"as much", 100, 40 * mb, 40 * mb, 100, 1},
		{"no more since", 200, 40 * mb, 40 * mb, 100, 1},
		{"as much again on the engine's", 200, 40 * mb, 120 * mb, 100, 2},
		{"half of it at GOGC=50", 200, 80 * mb, 120 * mb, 50, 3},
		{"the collector is off", 200, 9000 * mb, 9000 * mb, math.MaxUint64, 3},
	} {
		if got := at(c.cycles, c.made, c.engine, c.percent); got != c.want {
			t.Errorf("%s: %d turns, want %d", c.name, got, c.want)
		}
	}
	p = pacer{}
	if p.turn(figuresOf(0, 0, 3*mb, 100)); p.turns != 0 {
		t.Error("a small process has a turn with less than Go's least heap allocated")
	}
}

var sink []byte

// TestDueWhileGoMarks: a cycle that comes to be due while one marks, whoever's, is not
// asked for then, when it would be shared with who else asks; and it is once that has
// ended, though nobody looks again.
func TestDueWhileGoMarks(t *testing.T) {
	// Serial: Go's collections
	if percentOf() == math.MaxUint64 {
		t.Skip("Go's collector is off")
	}
	h := NewHeap()
	defer h.Close()
	kept := make([]byte, 64*mb)
	runtime.GC()
	h.Look(0, 0, true) // the cycle's end is seen
	quiet(t)
	marks.Store(true)
	defer marks.Store(false)
	begun := Begun()
	GivenBack(64 * mb)
	time.Sleep(10 * time.Millisecond)
	if n := Begun() - begun; n != 0 {
		t.Fatalf("%d cycles were asked for while Go marks", n)
	}
	marks.Store(false)
	runtime.GC()
	// Meanwhile the process is not still, or a look at it would do (standsStill), and it
	// allocates less than has Go begin a cycle, whose end would.
	start := time.Now()
	for made := time.Duration(0); Begun() == begun; time.Sleep(time.Millisecond) {
		if gone := time.Since(start); gone > 20*time.Second {
			t.Fatal("no cycle was asked for though one was due as another marked")
		} else if gone >= made*idleWait/2 {
			made++
			sink = make([]byte, idleMakes+idleMakes/4)
		}
	}
	quiet(t)
	runtime.KeepAlive(kept)
}

func percentOf() uint64 {
	pace.mu.Lock()
	defer pace.mu.Unlock()
	return read().percent
}

// TestHostCycles: of the cycles Go was made to run those are the host's that were not
// asked for here, also while one of both is under way.
func TestHostCycles(t *testing.T) {
	// Serial: Go's collections
	quiet(t)
	first := HostCycles()
	for range 5 {
		runtime.GC()
	}
	if n := HostCycles() - first; n != 5 {
		t.Errorf("%d cycles of the host's, want 5", n)
	}

	// Alone, ours is known for ours. A cycle that Go began by itself just before has it
	// taken for the host's: such a round says nothing.
	told := 0
	for range 100 {
		first = HostCycles()
		all, forced := ran()
		Collect(runtime.GC, nil)
		quiet(t)
		nowAll, now := ran()
		n := HostCycles() - first
		if n > now-forced {
			t.Fatalf("%d cycles of the host's, of %d that were forced", n, now-forced)
		}
		if nowAll-all == 1 {
			if told++; n != 0 {
				t.Fatal("a cycle asked for here is taken for the host's")
			}
		}
	}
	if told < 10 {
		t.Errorf("%d rounds of 100 had no cycle of Go's own beside, want 10", told)
	}

	// The host's, while ours is not over.
	first = HostCycles()
	marked, host := make(chan struct{}), make(chan struct{})
	Collect(func() {
		runtime.GC()
		close(marked)
		<-host
	}, nil)
	<-marked
	if n := HostCycles() - first; n != 0 {
		t.Errorf("%d cycles of the host's while the first asked for here is not over, want none", n)
	}
	runtime.GC()
	if n := HostCycles() - first; n != 1 {
		t.Errorf("%d cycles of the host's beside one asked for here, want 1", n)
	}
	close(host)
	quiet(t)
	if n := HostCycles() - first; n != 1 {
		t.Errorf("%d cycles of the host's once that is over, want 1", n)
	}
}

// TestHostCyclesWithTwoOfOurs: a cycle that is asked for here while the last one sweeps
// changes nothing of what the host's are, whichever ends first, nor do two that Go runs
// one cycle for.
func TestHostCyclesWithTwoOfOurs(t *testing.T) {
	// Serial: Go's collections
	quiet(t)
	// ours asks for one, which marks (runs) once it is told to and is over once it is told.
	ours := func(begin func(gc func()) <-chan struct{}, runs bool) (mark, end func()) {
		marks, marked, ends := make(chan struct{}), make(chan struct{}), make(chan struct{})
		if begin(func() {
			<-marks
			if runs {
				runtime.GC()
			}
			close(marked)
			<-ends
		}) == nil {
			t.Fatal("no cycle was begun")
		}
		return func() { close(marks); <-marked }, func() {
			was := over.Load()
			close(ends)
			for end := time.Now().Add(20 * time.Second); over.Load() == was; time.Sleep(time.Millisecond) {
				if time.Now().After(end) {
					t.Fatal("the cycle does not end")
				}
			}
		}
	}
	first := func(gc func()) <-chan struct{} { return begin(gc, nil) }
	next := func(gc func()) <-chan struct{} { return second(gc, nil) }
	for _, firstEndsFirst := range []bool{true, false} {
		was, want := HostCycles(), uint64(0)
		look := func(when string) {
			if n := HostCycles() - was; n != want {
				t.Errorf("first ends first %v: %d cycles of the host's %s, want %d", firstEndsFirst, n, when, want)
			}
		}
		host := func(when string) { runtime.GC(); want++; look(when) }
		host("before ours")
		markA, endA := ours(first, true)
		look("as ours is asked for")
		markA()
		look("as ours has marked")
		host("while ours sweeps")
		markB, endB := ours(next, true)
		look("as a second is asked for")
		markB()
		look("as the second has marked")
		host("while both sweep")
		if firstEndsFirst {
			endA()
			look("as the first is over")
			host("after it")
			endB()
		} else {
			endB()
			look("as the second is over")
			host("after it")
			endA()
		}
		quiet(t)
		look("as both are over")
		host("after both")

		markA, endA = ours(first, true)
		// Begun before the first has marked, which one of Go's own had ended for (second).
		markB, endB = ours(func(gc func()) <-chan struct{} { return another(gc, nil) }, false)
		markA()
		markB()
		look("as one cycle was run for two of ours")
		if firstEndsFirst {
			endA()
			look("as one of the two is over")
			endB()
		} else {
			endB()
			look("as one of the two is over")
			endA()
		}
		quiet(t)
		look("as both of the two are over")
		host("after the two")
	}
}

// TestHostCyclesBesideOurs has several of the host's goroutines have Go run cycles beside
// those asked for here: the count never falls, and each forced cycle is one of both.
func TestHostCyclesBesideOurs(t *testing.T) {
	// Serial: Go's collections
	quiet(t)
	ours := func() uint64 {
		own.mu.Lock()
		defer own.mu.Unlock()
		return own.done
	}
	done, was := ours(), HostCycles()
	_, forced := ran()
	stop := make(chan struct{})
	var wg sync.WaitGroup
	for range 3 {
		wg.Go(func() {
			for {
				select {
				case <-stop:
					return
				default:
					runtime.GC()
				}
			}
		})
	}
	last := was
	for end := time.Now().Add(300 * time.Millisecond); time.Now().Before(end); runtime.Gosched() {
		Collect(runtime.GC, nil)
		n := HostCycles()
		if n < last {
			t.Errorf("the count fell from %d to %d", last, n)
			break
		}
		last = n
	}
	close(stop)
	wg.Wait()
	quiet(t)
	_, now := ran()
	if n, o := HostCycles()-was, ours()-done; n+o != now-forced || n == 0 {
		t.Errorf("%d cycles of the host's and %d of ours, of %d that were forced", n, o, now-forced)
	}
}

// TestStillProcessLetsGoOfTheDead: what is told to be dead on Go's heap goes though both
// heaps allocate nothing more, once the process has been still for idleWait, and not
// before; and one that allocates a little now and then is still.
func TestStillProcessLetsGoOfTheDead(t *testing.T) {
	// Serial: Go's collections
	if percentOf() == math.MaxUint64 {
		t.Skip("Go's collector is off")
	}
	wipe()
	type payload [64 * mb]byte
	freed := make(chan struct{})
	h := NewHeap()
	defer h.Close()
	apart(func() {
		p := new(payload)
		runtime.AddCleanup(p, func(freed chan struct{}) { close(freed) }, freed)
		runtime.GC()
		h.Look(0, 0, true)
		runtime.KeepAlive(p)
	})
	quiet(t)
	begun := Begun()
	h.Dropped(20 * mb) // more than a quarter of what lives (idleDue), and no cycle is due for it by itself
	made := uint64(0)
	for range 6 { // a process that does something
		time.Sleep(idleWait / 4)
		if n := Begun() - begun; n != 0 {
			t.Fatalf("%d cycles while the process allocates, and has not allocated what lives", n)
		}
		made += idleMakes
		h.Look(made, 0, true)
	}
	for end := time.After(30 * time.Second); ; {
		select {
		case <-freed:
			return
		case <-end:
			t.Fatal("64 MB that are dead are on Go's heap still, the process being still")
		case <-time.After(idleWait / 2):
			made += 1 << 10
			h.Look(made, 0, true)
		}
	}
}
