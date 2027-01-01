package quickjs_test

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	quickjs "github.com/go-quickjs/go-quickjs"
)

// reporting is a runtime whose OnUncaughtException logs what it is given,
// and whose report(fn) queues fn, as a module in Go would, and reports what it
// throws.
func reporting(t *testing.T, log *[]string, opts ...quickjs.Option) *quickjs.Runtime {
	t.Helper()
	rt := quickjs.New(opts...)
	t.Cleanup(func() { rt.Close() })
	rt.OnUncaughtException(func(err error) {
		var e *quickjs.Error
		*log = append(*log, fmt.Sprintf("%v (an *Error: %v)", err, errors.As(err, &e)))
	})
	for name, fn := range map[string]any{
		"report": func(fn quickjs.Value) {
			rt.EnqueueJob(func() {
				_, err := fn.Call()
				rt.ReportUncaught(err)
			})
		},
		"log": func(s string) { *log = append(*log, s) },
	} {
		if err := rt.Set(name, fn); err != nil {
			t.Fatal(err)
		}
	}
	return rt
}

// TestReportUncaught holds what reaches OnUncaughtException's handler by
// ReportUncaught, and when: the error as it is, at once, in the order with what
// the engine's own jobs throw; and nothing of a nil error, without a handler, or
// once the runtime is closed.
func TestReportUncaught(t *testing.T) {
	t.Parallel()
	t.Run("a script's exception", func(t *testing.T) {
		t.Parallel()
		var log []string
		rt := reporting(t, &log)
		if _, err := rt.Eval(`report(() => { throw new RangeError("first") }); queueMicrotask(() => { throw new Error("second") });
			report(() => log("no error")); report(() => { throw 3 }); 0`); err != nil {
			t.Fatal(err)
		}
		want := []string{"RangeError: first (an *Error: true)", "Error: second (an *Error: true)", "no error", "3 (an *Error: true)"}
		if !slices.Equal(log, want) {
			t.Errorf("the log is %q, want %q", log, want)
		}
	})
	t.Run("the same error", func(t *testing.T) {
		t.Parallel()
		rt := quickjs.New()
		t.Cleanup(func() { rt.Close() })
		var got []error
		rt.OnUncaughtException(func(err error) { got = append(got, err) })
		thrower, err := rt.Eval(`(function thrower() { throw new RangeError("x") })`)
		if err != nil {
			t.Fatal(err)
		}
		_, thrown := thrower.Call()
		wraps, plain := fmt.Errorf("the timer: %w", thrown), errors.New("a Go error")
		want := []error{thrown, wraps, plain}
		for i, err := range want {
			rt.ReportUncaught(err)
			if len(got) != i+1 || got[i] != err {
				t.Fatalf("the handler has %v after the report of %v", got, err)
			}
		}
		if e, ok := got[0].(*quickjs.Error); !ok || !strings.Contains(e.Stack(), "thrower") {
			t.Errorf("the handler has %#v, want the *Error with its stack", got[0])
		}
		rt.ReportUncaught(nil)
		rt.OnUncaughtException(nil)
		rt.ReportUncaught(thrown)
		rt.OnUncaughtException(func(err error) { got = append(got, err) })
		rt.Close()
		rt.ReportUncaught(thrown)
		if len(got) != len(want) {
			t.Errorf("the handler was called for %v, want nothing of nil, without a handler and once closed", got[len(want):])
		}
	})
	t.Run("two in one job", func(t *testing.T) {
		t.Parallel()
		var log []string
		rt := reporting(t, &log)
		rt.EnqueueJob(func() {
			rt.ReportUncaught(errors.New("one"))
			rt.ReportUncaught(errors.New("two"))
			log = append(log, "the job goes on")
		})
		if _, err := rt.Eval(`queueMicrotask(() => log("behind")); 0`); err != nil {
			t.Fatal(err)
		}
		if want := []string{"one (an *Error: false)", "two (an *Error: false)", "the job goes on", "behind"}; !slices.Equal(log, want) {
			t.Errorf("the log is %q, want %q", log, want)
		}
	})
	t.Run("within a function a script called", func(t *testing.T) {
		t.Parallel()
		var log []string
		rt := reporting(t, &log)
		if err := rt.Set("now", func(fn quickjs.Value) { _, err := fn.Call(); rt.ReportUncaught(err) }); err != nil {
			t.Fatal(err)
		}
		if _, err := rt.Eval(`now(() => { throw new Error("x") }); log("the script goes on")`); err != nil {
			t.Fatal(err)
		}
		if want := []string{"Error: x (an *Error: true)", "the script goes on"}; !slices.Equal(log, want) {
			t.Errorf("the log is %q, want %q", log, want)
		}
	})
}

// TestReportUncaughtHandlerRuns holds that the handler may run a script, whose
// exception is an error to it as anywhere in Go, queue a job, and report
// another error, which it is called with within its own call.
func TestReportUncaughtHandlerRuns(t *testing.T) {
	t.Parallel()
	var log []string
	rt := reporting(t, &log)
	depth := 0
	rt.OnUncaughtException(func(err error) {
		depth++
		log = append(log, fmt.Sprintf("%d %v", depth, err))
		if depth == 1 {
			v, err := rt.Eval(`queueMicrotask(() => log("the handler's job")); 6 * 7`)
			log = append(log, fmt.Sprint(v, err))
			_, err = rt.Eval(`throw new TypeError("the handler's")`)
			rt.ReportUncaught(err)
			log = append(log, "the handler goes on")
		}
		depth--
	})
	if _, err := rt.Eval(`report(() => { throw new Error("x") }); queueMicrotask(() => log("behind")); 0`); err != nil {
		t.Fatal(err)
	}
	want := []string{"1 Error: x", "behind", "the handler's job", "42 <nil>", "2 TypeError: the handler's", "the handler goes on"}
	if !slices.Equal(log, want) {
		t.Errorf("the log is %q, want %q", log, want)
	}
}

// TestReportUncaughtStop holds that a stop is no exception: reported, it does
// not reach the handler while the jobs run, and ends the queue as it does
// unreported, and as it ends the engine's own job. What a call's own context
// stopped is the module's failure, an error like another. Outside the queue
// nobody else returns the stop, and the handler has it.
func TestReportUncaughtStop(t *testing.T) {
	t.Parallel()
	for _, row := range []struct {
		stop, run string
		own       bool
		reported  int
	}{
		{"outer", "outer", false, 0},
		{"limit", "limit", false, 0},
		{"abort", "canceled", false, 0},
		{"close", "closed", false, 0},
		{"both", "outer", true, 0},
		{"own", "ok", true, 1},
	} {
		t.Run(row.stop, func(t *testing.T) {
			t.Parallel()
			s := newStoppedRun(t, row.stop, "() =>")
			var got []error
			s.rt.OnUncaughtException(func(err error) { got = append(got, err) })
			s.rt.EnqueueJob(func() {
				var err error
				if row.own {
					_, err = s.stopping.CallContext(s.own)
				} else {
					_, err = s.stopping.Call()
				}
				s.rt.ReportUncaught(err)
				s.rt.ReportUncaught(fmt.Errorf("the callback: %w", err))
			})
			s.rt.EnqueueJob(func() { s.say("behind") })
			run := ended(quickjs.Value{}, s.rt.RunJobsContext(s.outer))
			if run != row.run || len(got) != 2*row.reported || len(s.log) != row.reported {
				t.Errorf("RunJobsContext ended with %s, the handler had %v and the log is %q; want %s and %d reports", run, got, s.log, row.run, 2*row.reported)
			}
		})
	}
	t.Run("another error after a stop", func(t *testing.T) {
		t.Parallel()
		s := newStoppedRun(t, "outer", "() =>")
		var got []error
		s.rt.OnUncaughtException(func(err error) { got = append(got, err) })
		other := errors.New("the module's")
		s.rt.EnqueueJob(func() { s.stopping.Call(); s.rt.ReportUncaught(other) })
		if run := ended(quickjs.Value{}, s.rt.RunJobsContext(s.outer)); run != "outer" || len(got) != 1 || got[0] != other {
			t.Errorf("RunJobsContext ended with %s and the handler had %v", run, got)
		}
	})
	t.Run("outside the queue", func(t *testing.T) {
		t.Parallel()
		s := newStoppedRun(t, "limit", "() =>")
		var got []error
		s.rt.OnUncaughtException(func(err error) { got = append(got, err) })
		_, err := s.stopping.Call()
		s.rt.ReportUncaught(err)
		if len(got) != 1 || !errors.Is(got[0], quickjs.ErrMemoryLimit) {
			t.Errorf("the handler had %v, want the limit", got)
		}
	})
}
