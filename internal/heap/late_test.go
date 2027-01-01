package heap

import (
	"math"
	"runtime"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/go-quickjs/go-quickjs/internal/gopace"
)

// behindGate is a host whose cycles are Go's own, and begin to mark once the test opens the
// gate, and sweep until it ends them.
func behindGate(t *testing.T, noWaits bool) (a *asking, open, end func()) {
	t.Helper()
	a = newAsking(t)
	gate, swept := make(chan struct{}), make(chan struct{})
	open = sync.OnceFunc(func() { close(gate) })
	end = sync.OnceFunc(func() { close(swept) })
	t.Cleanup(func() {
		open()
		end()
		a.asked() // none is under way
	})
	a.h.cfg.GoGC = func() { <-gate; runtime.GC(); <-swept }
	a.h.cfg.NoWaits = noWaits
	return a, open, end
}

// readUntilLate gives the host values, which it drops, until the cycle asked for is late, n
// at the most, and reports whether it was.
func (a *asking) readUntilLate(n int) bool {
	for range n {
		if a.read(); a.h.hostRoots.asks.late {
			return true
		}
	}
	return false
}

// TestLateCycleIsGivenTheCPU: with one CPU, once a quarter more than the distance has been
// dropped for all that is known, a call of the host's waits as it ends for the cycle asked
// for to have marked, or to have swept, for 10 ms at the most and no longer than its context
// lasts, and the next waits only once it is late again.
func TestLateCycleIsGivenTheCPU(t *testing.T) {
	// Serial: sets GOMAXPROCS, and forces collections (runtime.GC).
	defer runtime.GOMAXPROCS(runtime.GOMAXPROCS(1))
	a, open, end := behindGate(t, false)
	h := a.h
	if h.Behind() || h.CatchUpCalled() {
		t.Fatal("a cycle is late before any value was given")
	}
	if !a.readUntilLate(1 << 20) {
		t.Fatalf("no cycle was late after %d values", 1<<20)
	}
	if !h.Behind() || h.Quiet() || h.Makes(true) || !h.Makes(false) {
		t.Errorf("the end of the call is not asked: behind %t, quiet %t, makes %t and within another %t", h.Behind(), h.Quiet(), h.Makes(true), h.Makes(false))
	}
	wait := func() time.Duration {
		was := h.stats.GaveWayFor
		h.CatchUpCalled()
		return time.Duration(h.stats.GaveWayFor - was)
	}
	runtime.GC() // one of Go's own that is under way, or due, would end the wait
	if took := wait(); took < waitMost {
		t.Errorf("waited %v for a cycle that does not begin, want %v", took, waitMost)
	}
	if h.Behind() {
		t.Error("a call waits twice for the same")
	}
	if got := wait(); got != 0 || h.stats.GaveWay != 1 {
		t.Errorf("a call waited %v that was not late, and %d in all", got, h.stats.GaveWay)
	}

	h.cfg.MajorMinBytes, h.hostRoots.goal, h.hostRoots.enteredAt, h.hostRoots.found = 0, 0, math.MaxUint64, 1
	h.hostRoots.asks.late, h.hostRoots.behind = true, true
	if wait(); h.stats.CatchUps != 0 {
		t.Error("a call that has let a cycle mark waits for its end as well")
	}
	if wait(); h.stats.CatchUps != 1 {
		t.Errorf("the next, which is behind, waited %d times for its end", h.stats.CatchUps)
	}
	h.hostRoots.behind = false

	// shortest is the shortest of five waits for a cycle that is late: other threads may have
	// the CPU for as long as one.
	shortest := func(until <-chan struct{}) time.Duration {
		short := time.Duration(math.MaxInt64)
		for range 5 {
			h.hostRoots.asks.late = true
			h.LateUntil(until)
			short = min(short, wait())
		}
		return short
	}
	if took := shortest(nil); took < waitMost || took >= 2*waitMost {
		t.Errorf("waited %v for a cycle that does not begin, want %v", took, waitMost)
	}
	done := make(chan struct{})
	close(done)
	if took := shortest(done); took >= waitMost {
		t.Errorf("waited %v though the call's context had ended", took)
	}
	if most := time.Duration(h.stats.GaveWayMost); most < waitMost {
		t.Errorf("the longest wait is told as %v", most)
	}
	cycles := gopace.Cycles()
	h.hostRoots.asks.late = true
	open()
	wait()
	for gopace.Cycles() == cycles {
		runtime.Gosched()
	}
	if took := shortest(nil); took < waitMost {
		t.Errorf("waited %v for a cycle that sweeps, want %v", took, waitMost)
	}
	h.hostRoots.asks.late = false
	if h.noteLate(); !h.hostRoots.asks.late {
		t.Error("a cycle that sweeps is not late")
	}
	end()
	for gopace.Collecting() {
		runtime.Gosched()
	}
	if took := shortest(nil); took >= waitMost {
		t.Errorf("waited %v for a cycle that has swept", took)
	}
}

// TestWaitedForMarkIsLookedAt: what a mark has found dropped that the host's call has waited
// for is let go of at the safepoint that follows, however late the cycle is told of.
func TestWaitedForMarkIsLookedAt(t *testing.T) {
	// Serial: sets GOMAXPROCS, and forces collections (runtime.GC).
	defer runtime.GOMAXPROCS(runtime.GOMAXPROCS(1))
	for range 10 {
		a, open, end := behindGate(t, false)
		h := a.h
		if !a.readUntilLate(1 << 20) {
			t.Fatal("no cycle was late")
		}
		seen := gopace.Passed()
		h.hostRoots.lookedAt = seen // what the cycle before found
		open()
		for cycles := gopace.Cycles(); gopace.Cycles() == cycles; {
			h.hostRoots.asks.late = true
			h.CatchUpCalled()
		}
		if h.hostRoots.lookedAt == seen {
			end()
			a.asked() // none is under way
			continue  // the mark may have ended between two of the calls, and no wait have seen it
		}
		if freed, _ := h.LookDropped(); freed == 0 {
			t.Error("nothing was let go of")
		}
		return
	}
	t.Error("the next look waits for the cycle to be told of")
}

// TestLateByHowMuch: a cycle is late once what may have been dropped comes to a quarter more
// than the distance, and to lateLeast.
func TestLateByHowMuch(t *testing.T) {
	// Serial: sets GOMAXPROCS, and forces collections (runtime.GC).
	defer runtime.GOMAXPROCS(runtime.GOMAXPROCS(1))
	a, _, _ := behindGate(t, false)
	b := newAsking(t)
	if !a.readUntilLate(1 << 20) { // the cycle that is under way for both
		t.Fatal("no cycle was late")
	}
	late := func(a *asking, distance uint64) bool {
		asks := &a.h.hostRoots.asks
		asks.late = false
		a.h.tellValues()
		a.h.values().SetDistance(distance)
		a.h.noteLate()
		return asks.late
	}
	dropped := a.h.hostRoots.unknownBytes() + objectLeast*uint64(a.h.hostRoots.liveCount)
	if !late(a, dropped/5*4-16) || late(a, dropped/5*4+16) {
		t.Errorf("with %d bytes dropped a cycle is late by a distance of %d: %t, and by %d: %t; want true, false", dropped,
			dropped/5*4-16, late(a, dropped/5*4-16), dropped/5*4+16, late(a, dropped/5*4+16))
	}
	for range 1000 {
		b.h.NewHostRoot(b.v)
	}
	if late(b, 1) {
		t.Error("a cycle is late for 1,000 values")
	}
}

// TestHostGivenFewDoesNotWait: a host waits for a cycle that is late for what others were
// given only if it has been given values itself since the last, and not few.
func TestHostGivenFewDoesNotWait(t *testing.T) {
	// Serial: sets GOMAXPROCS, and forces collections (runtime.GC).
	defer runtime.GOMAXPROCS(runtime.GOMAXPROCS(1))
	a, _, _ := behindGate(t, false)
	few, some := newAskingOf(t, a.h.values()), newAskingOf(t, a.h.values())
	a.cycle()
	if !a.readUntilLate(1 << 20) {
		t.Fatal("no cycle was late")
	}
	late := func(b *asking, n uint64) bool {
		for range n {
			b.h.NewHostRoot(b.v)
		}
		b.h.tellValues()
		b.h.noteLate()
		return b.h.Behind()
	}
	if late(few, 0) || late(few, askEvery/cellBytes-1) {
		t.Error("a host that was given few values waits for what another was given")
	}
	if !late(some, askEvery/cellBytes+1) {
		t.Error("a host that was given many values does not wait for the cycle that is late for all")
	}
}

// TestNoCycleIsLate: with more CPUs than one a cycle has one of them, and the host never
// waits; nor does it where it is not to, in a bubble of synctest's, whose clock stands while
// it runs, or for a cycle that is not under way.
func TestNoCycleIsLate(t *testing.T) {
	// Serial: sets GOMAXPROCS, and forces collections (runtime.GC).
	n := int((lateLeast + askLeast) / cellBytes)
	procs := func(n int) func() {
		was := runtime.GOMAXPROCS(n)
		return func() { runtime.GOMAXPROCS(was) }
	}
	for _, c := range []struct {
		name    string
		procs   int
		noWaits bool
	}{{"four CPUs", 4, false}, {"no waits", 1, true}} {
		t.Run(c.name, func(t *testing.T) {
			// Serial: sets GOMAXPROCS, and forces collections (runtime.GC).
			defer procs(c.procs)()
			a, _, _ := behindGate(t, c.noWaits)
			if a.readUntilLate(n) || a.h.Behind() {
				t.Error("a cycle was late")
			}
		})
	}
	t.Run("in a bubble", func(t *testing.T) {
		// Serial: sets GOMAXPROCS, and forces collections (runtime.GC).
		defer procs(1)()
		a, _, _ := behindGate(t, false)
		if !a.readUntilLate(n) {
			t.Fatal("no cycle was late outside one")
		}
		a.h.hostRoots.asks.late = false
		synctest.Test(t, func(t *testing.T) {
			if a.h.noteLate(); a.h.hostRoots.asks.late {
				t.Error("a cycle was late")
			}
		})
	})
	t.Run("none under way", func(t *testing.T) {
		// Serial: sets GOMAXPROCS, and forces collections (runtime.GC).
		defer procs(1)()
		a, open, end := behindGate(t, false)
		if !a.readUntilLate(n) {
			t.Fatal("no cycle was late")
		}
		a.h.hostRoots.asks.late = false
		release := gopace.Hold()
		defer release()
		open()
		end()
		a.asked()
		if a.h.noteLate(); a.h.hostRoots.asks.late {
			t.Error("a cycle was late that is over")
		}
	})
}

// TestClosedWithACycleUnderWay: a heap is closed while the cycle that it asked for has not
// begun to mark, or sweeps, and while a mark of its own is open. What is told as that cycle
// ends, and what the host releases or asks by then, reads nothing of the memory given up.
func TestClosedWithACycleUnderWay(t *testing.T) {
	// Serial: forces collections (runtime.GC).
	for _, sweeps := range []bool{false, true} {
		a, open, end := behindGate(t, true)
		h := a.h
		h.SetChecks(Checks{Poison: true}) // which gives the memory to the system at once
		h.PinValue(a.v)                   // which the host is given again and again
		kept := a.give(1000)
		for n := 0; OlderForTest(h) < len(kept); n++ { // the size of those is read as they are let go of
			if n == 100 {
				t.Fatalf("%d of %d values are older ones", OlderForTest(h), len(kept))
			}
			a.cycle()
			h.collectDropped()
		}
		for n := 0; n < 1<<20 && !gopace.Collecting(); n++ {
			a.read()
		}
		cycles := gopace.Cycles()
		if sweeps {
			for open(); gopace.Cycles() == cycles; {
				runtime.Gosched()
			}
		}
		h.CollectMinor() // nothing is young as a mark is opened
		if h.openMark(); !gopace.Collecting() || !h.MarkOpen() {
			t.Fatalf("a cycle is under way %t, a mark open %t", gopace.Collecting(), h.MarkOpen())
		}
		h.Close()
		for _, cell := range kept[:len(kept)/2] {
			h.ReleaseHostRoot(cell)
		}
		open()
		end()
		a.asked() // it has ended, and been told of
		kept = nil
		runtime.GC()
		h.CycleSeen()
		h.Polled()
		if freed, more := h.LookDropped(); freed != 0 || more || h.IdleWorth() || h.CollectIdle(time.Second) || h.CatchUp() {
			t.Errorf("sweeps %t: a closed heap has let go of %d values, or is due something", sweeps, freed)
		}
	}
}
