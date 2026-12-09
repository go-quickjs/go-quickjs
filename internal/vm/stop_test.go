package vm

import (
	"context"
	"errors"
	"testing"
	"time"
)

// watchStopForTest is the public Runtime's watch on its context
// (watchEngine in package quickjs) for this package's tests, which run
// scripts with Runtime.SetContext: once ctx ends, the counters are run out
// until r runs no script, so that the next back edge or call checks
// (stop.go). The function it returns ends the watch. With the race
// detector on, it watches nothing.
func watchStopForTest(r *Runtime, ctx context.Context) (unwatch func()) {
	if raceDetector {
		return func() {}
	}
	quit := make(chan struct{})
	stop := context.AfterFunc(ctx, func() {
		for wait := time.Millisecond; ; wait = min(2*wait, 16*time.Millisecond) {
			r.interruptCounter, r.backEdges = 0, 0
			if r.frameDepth == 0 && r.hostCalls == 0 {
				return
			}
			select {
			case <-quit:
				return
			case <-time.After(wait):
			}
		}
	})
	return func() {
		close(quit)
		stop()
	}
}

// A stop spends the interrupt counter and keeps it spent while it lasts, so
// that a tick, which asks only the counter, reports it at once: after a
// check that found the stop, and after one made while it lasts, which had
// rearmed the counter.
func TestStopSpendsTheCounter(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{})
	defer r.Close()
	abort := make(chan struct{})
	close(abort)
	r.SetAbort(abort)
	if err := r.checkInterruptNow(); !errors.Is(err, context.Canceled) {
		t.Fatalf("check: %v, want context.Canceled", err)
	}
	for i := range 2 {
		if err := r.tick(); !errors.Is(err, context.Canceled) {
			t.Fatalf("tick %d after the stop: %v, want context.Canceled", i, err)
		}
		if err := r.checkInterruptNow(); !errors.Is(err, context.Canceled) {
			t.Fatalf("check %d after the stop: %v, want context.Canceled", i, err)
		}
	}
}
