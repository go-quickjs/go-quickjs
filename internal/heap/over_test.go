package heap

import (
	"fmt"
	"math"
	"runtime"
	"testing"
	"testing/synctest"
	"time"

	"github.com/go-quickjs/go-quickjs/internal/gopace"
	"github.com/go-quickjs/go-quickjs/internal/gopace/gopacetest"
)

// take allocates n bytes, or until h is to make way.
func take(t *testing.T, h *Heap, n int) {
	t.Helper()
	for range n / 1024 {
		if h.Over() {
			return
		}
		if _, _, err := h.AllocFlatASCIIBytes(1000); err != nil {
			t.Fatal(err)
		}
	}
}

func newOver(t *testing.T, cfg Config) (h *Heap, asked *int) {
	t.Helper()
	cfg.GoGC, cfg.MinorTrigger, cfg.MajorMinBytes = func() {}, math.MaxInt64/4, math.MaxInt64/4
	h, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(h.Close)
	asked = new(int)
	h.OnDue = func(int) { *asked++ }
	h.Entered()
	return h, asked
}

// TestOverTheLimitMakesWay: a heap that takes memory while the process is over Go's limit has
// the script's next safepoint asked for, or the call's end, where it waits for the cycle that
// was asked for: for 10 ms at the most, no longer than the script's context or abort lasts, or
// than the process is over the limit, and not again before it has taken more.
func TestOverTheLimitMakesWay(t *testing.T) {
	// Serial: sets Go's memory limit, and holds a cycle asked for.
	holds, _ := gopacetest.Over(t)
	h, asked := newOver(t, Config{})
	over := func() (wrong string) {
		holds(0)
		holds(2 * gopacetest.Limit)
		*asked = 0
		if take(t, h, 4<<20); !h.Over() || !h.Behind() || *asked != 1 {
			return fmt.Sprintf("with 4 MB more taken: over %t, the end of the call is asked %t, and %d safepoints, want one", h.Over(), h.Behind(), *asked)
		}
		return ""
	}
	// wait returns how long h waited, which is once.
	wait := func(done, abort <-chan struct{}, least time.Duration) (took time.Duration) {
		t.Helper()
		gopacetest.Try(t, func() (wrong string) {
			if wrong = over(); wrong != "" {
				return wrong
			}
			waits, was := h.stats.GaveWay, h.stats.GaveWayFor
			if h.MakeWay(done, abort); h.Over() || h.Behind() {
				return "it waits twice for the same"
			}
			took = time.Duration(h.stats.GaveWayFor - was)
			if n := h.stats.GaveWay - waits; n != 1 || took < least {
				return fmt.Sprintf("waited %v, %d times; want %v at the least, once", took, n, least)
			}
			return ""
		})
		return took
	}
	wait(nil, nil, waitMost)
	closed := make(chan struct{})
	close(closed)
	for name, ends := range map[string][2]<-chan struct{}{"context": {closed, nil}, "abort": {nil, closed}} {
		short := time.Duration(math.MaxInt64)
		for range 5 { // other threads may have the CPU for so long
			short = min(short, wait(ends[0], ends[1], 0))
		}
		if short >= waitMost {
			t.Errorf("waited %v though the script's %s had ended", short, name)
		}
	}
	gopacetest.Try(t, over)
	waits := h.stats.GaveWay
	holds(0)
	if h.MakeWay(nil, nil); h.stats.GaveWay != waits {
		t.Error("waited though the process was within the limit again")
	}
	if take(t, h, 4<<20); h.Over() {
		t.Error("is to make way though the process is within the limit")
	}
}

// TestNobodyMakesWay: who takes memory has nothing asked of it where the process is within
// Go's limit, or has none, or is over it by what the last
// cycle has left, or no cycle that was asked for is under way, or where it is not to
// wait, or is in a bubble of synctest's, whose clock stands while it runs.
func TestNobodyMakesWay(t *testing.T) {
	// Serial: sets Go's memory limit, and holds a cycle asked for.
	none := func(name string, h *Heap, asked *int) {
		t.Helper()
		if take(t, h, 16<<20); h.Over() || h.Behind() || *asked != 0 || h.stats.GaveWay != 0 {
			t.Errorf("%s: over %t, the end of the call is asked %t, %d safepoints asked for and %d waits", name, h.Over(), h.Behind(), *asked, h.stats.GaveWay)
		}
	}
	h, asked := newOver(t, Config{})
	none("without a limit", h, asked)
	holds, end := gopacetest.Over(t)
	no, noAsked := newOver(t, Config{NoWaits: true})
	none("not to wait", no, noAsked)
	in, inAsked := newOver(t, Config{})
	synctest.Test(t, func(t *testing.T) { none("in a bubble", in, inAsked) })
	holds(0)
	none("within the limit", h, asked)
	holds(2 * gopacetest.Limit)
	runtime.GC()
	holds(2 * gopacetest.Limit)
	none("over the limit by what a cycle has left", h, asked)
	const limit = uint64(gopacetest.Limit)
	for _, held := range [][]uint64{{2 * limit, 2*limit + limit/7}, {0, 2 * limit, 0}, {0, limit}} {
		gopacetest.Try(t, func() (wrong string) {
			for _, n := range held {
				holds(n)
			}
			if want := held[len(held)-1] != 0; gopace.OverLimit() != want {
				return fmt.Sprintf("with %d bytes held of %d, one after another: over the limit %t", held, limit, !want)
			}
			return ""
		})
	}
	// Nobody asks for another: over the limit one is due soon, and a wait for that is right.
	release := gopace.Hold()
	defer release()
	holds(0) // after whoever was asking as the hold began
	end()
	holds(0)
	holds(2 * limit)
	none("with no cycle under way", h, asked)
}
