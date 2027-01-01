package vm

import (
	"context"
	"testing"
)

// TestDrainingEnds holds that a drain of the queue is over when it has ended,
// however it did -- with the queue run, a stop, a panic of a job's -- also as
// a drain within a drain: a stop left after it is forgotten by the host's next
// call, and not before (ClearStop).
func TestDrainingEnds(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name string
		job  func(r *Runtime)
	}{
		{"run", func(r *Runtime) {}},
		{"stop", func(r *Runtime) { r.Stop(context.Canceled) }},
		{"panic", func(r *Runtime) { panic("the job's") }},
	} {
		for _, within := range []bool{false, true} {
			name := c.name
			if within {
				name += " within a drain"
			}
			t.Run(name, func(t *testing.T) {
				t.Parallel()
				r := newTestRuntime(t, Config{})
				drain := func() {
					defer func() { recover() }()
					r.DrainJobs()
				}
				job := func() {
					if !r.Draining() {
						t.Error("the queue is not being run in a job of it")
					}
					c.job(r)
					r.ClearStop()
				}
				if within {
					r.EnqueueJob(func() {
						r.EnqueueJob(job)
						drain()
						if !r.Draining() {
							t.Error("the drain is over with the one within it")
						}
						r.ClearStop()
						if stopped := r.Stopped() != nil; stopped != (c.name == "stop") {
							t.Errorf("after the drain within, stopped is %v", stopped)
						}
					})
				} else {
					r.EnqueueJob(job)
				}
				drain()
				if r.Draining() {
					t.Error("the queue is being run after its drain has ended")
				}
				if stopped := r.Stopped() != nil; stopped != (c.name == "stop") {
					t.Errorf("after the drain, stopped is %v", stopped)
				}
				r.ClearStop()
				if err := r.Stopped(); err != nil {
					t.Errorf("the host's next call finds the stop %v", err)
				}
			})
		}
	}
}
