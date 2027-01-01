package gopace

import (
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

// unasked forces cycles until they are counted no more, since nobody asks.
func unasked(t *testing.T) {
	t.Helper()
	for end := time.Now().Add(20 * time.Second); passed.state.Load()&passedArmed != 0; time.Sleep(time.Millisecond) {
		if runtime.GC(); time.Now().After(end) {
			t.Fatal("cycles are counted though nobody asks")
		}
	}
}

// TestPassedCountsCycles: each cycle of Go's is counted once at the most, while somebody
// asks, and none once nobody does.
func TestPassedCountsCycles(t *testing.T) {
	// Serial: forces collections.
	cycles := func() uint32 {
		var m runtime.MemStats
		runtime.ReadMemStats(&m)
		return m.NumGC
	}
	unasked(t) // nor is one before this told of from here on
	first, began := Passed(), cycles()
	for end := time.Now().Add(20 * time.Second); Passed() < first+5; {
		runtime.GC()
		if n, most := Passed()-first, uint64(cycles()-began); n > most {
			t.Fatalf("%d cycles counted of %d", n, most)
		}
		if time.Now().After(end) {
			t.Fatalf("%d cycles counted of %d", Passed()-first, cycles()-began)
		}
	}
	unasked(t)
	if last := passed.n.Load(); Passed() != last || passed.state.Load()&passedArmed == 0 {
		t.Error("the next cycle is not counted once somebody asks again")
	}
}

// TestMissedEndsWithTheMark: who looks for the end of a cycle's mark tells of it once, soon
// after and no later than the mark was long, and there is no timer from then on. Where the
// mark seems to have no end it gives up.
func TestMissedEndsWithTheMark(t *testing.T) {
	t.Parallel()
	for _, mark := range []time.Duration{0, 300 * time.Microsecond, 5 * time.Millisecond, 700 * time.Millisecond, time.Hour} {
		synctest.Test(t, func(t *testing.T) {
			start := time.Now()
			var mu sync.Mutex // the timers' goroutines write these, and nothing but it orders them after a read here
			var looks int
			var told []time.Duration
			seen := func() (int, []time.Duration) {
				synctest.Wait()
				mu.Lock()
				defer mu.Unlock()
				return looks, told
			}
			missed(func() bool {
				mu.Lock()
				defer mu.Unlock()
				looks++
				return time.Since(start) < mark
			}, func() {
				mu.Lock()
				defer mu.Unlock()
				told = append(told, time.Since(start))
			}, missedFirst)
			time.Sleep(time.Minute)
			was, at := seen()
			if mark < time.Minute && (len(at) != 1 || at[0] < mark || at[0] > 2*mark+missedFirst) {
				t.Errorf("a mark of %v is told of after %v, want once, no later than twice that", mark, at)
			}
			time.Sleep(24 * time.Hour)
			now, at := seen()
			if mark < time.Minute && now != was {
				t.Errorf("a mark of %v is looked for %d times more after it was told of", mark, now-was)
			}
			if mark > time.Minute && (now > 20 || len(at) != 0) {
				t.Errorf("a mark that seems to last is looked at %d times in a day, and told of after %v; want it given up", now, at)
			}
		})
	}
}

// onCycle is told of each cycle for a test that sets it.
var onCycle atomic.Pointer[func() (more bool)]

func init() {
	EachCycle(func() bool { f := onCycle.Load(); return f != nil && (*f)() })
}

// inTellings has f called at each telling of a cycle, with how many there have been, and do
// in a bubble, as nobody has asked for the next yet. tell has the cycle that is waited for
// told of here as one that has ended, in place of Go's goroutine: what is made here for the
// next then waits for none. told is how many tellings there have been once all that came of
// the last is done, by a goroutine from here or by Go's, if that has begun with one. More may
// come of a cycle that the process has on its own.
func inTellings(t *testing.T, f func(n uint64) (more bool), do func(t *testing.T, tell func(), told func() uint64)) {
	unasked(t)
	from := passed.wait.Load()
	var begun, done atomic.Uint64
	g := func() bool {
		defer done.Add(1)
		return f(begun.Add(1))
	}
	onCycle.Store(&g)
	defer onCycle.Store(nil)
	synctest.Test(t, func(t *testing.T) {
		told := func() uint64 {
			synctest.Wait()
			for done.Load() != passed.wait.Load()-from {
				runtime.Gosched()
			}
			return done.Load()
		}
		do(t, func() { cyclePassed(passed.wait.Load(), true) }, told)
	})
}

// TestCycleAmidTheTelling: a cycle that begins and ends while the one before is told of, and
// so before there is an object for it to find dead, is counted and told of all the same,
// though no other comes.
func TestCycleAmidTheTelling(t *testing.T) {
	// Serial: forces collections, and is told of the process's.
	var first, second uint64
	inTellings(t, func(n uint64) bool {
		switch n {
		case 1:
			first = Counted()
			runtime.GC()
		case 2:
			second = Counted()
		}
		return n == 1
	}, func(t *testing.T, tell func(), told func() uint64) {
		Passed()
		if tell(); told() < 2 {
			t.Fatal("it is not told of")
		}
		if second <= first {
			t.Errorf("%d cycles are counted as it is told of, and were before", second)
		}
	})
}

// TestCycleAsItIsFirstAsked: who asks while another that asked first has the next cycle
// counted is told of that, though it is over before there is an object for it.
func TestCycleAsItIsFirstAsked(t *testing.T) {
	// Serial: forces collections, and is told of the process's.
	inTellings(t, func(uint64) bool { return false }, func(t *testing.T, _ func(), told func() uint64) {
		f := func() {
			Passed() // as another goroutine asks
			runtime.GC()
		}
		whenArmed.Store(&f)
		defer whenArmed.Store(nil)
		if Passed(); whenArmed.Load() != nil {
			t.Fatal("nobody has asked between")
		}
		if told() == 0 {
			t.Error("it is not told of")
		}
	})
}

// TestCycleAfterTheLastAsked: who asks as the last cycle that anybody wanted is told of is
// told of the next, though that ends or begins to mark before the telling is done, and no
// other comes.
func TestCycleAfterTheLastAsked(t *testing.T) {
	// Serial: forces collections, and is told of the process's.
	for _, c := range []struct {
		name string
		next func()
	}{{"ends", runtime.GC}, {"marks", func() { marks.Store(true) }}} {
		t.Run(c.name, func(t *testing.T) {
			// Serial: forces collections, and is told of the process's.
			defer marks.Store(false)
			inTellings(t, func(n uint64) bool {
				if n == 2 { // which nobody has asked for since the first was told of
					Passed() // as another goroutine asks that knows of this one
					c.next()
				}
				return false
			}, func(t *testing.T, tell func(), told func() uint64) {
				Passed()
				tell()
				tell()
				if marks.Swap(false) {
					time.Sleep(time.Minute) // in the bubble: until the timers have gone off
				}
				if n := told(); n < 3 {
					t.Errorf("%d of 3 cycles are told of", n)
				}
			})
		})
	}
}
