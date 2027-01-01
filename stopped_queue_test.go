package quickjs_test

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	quickjs "github.com/go-quickjs/go-quickjs"
)

// endable is a context that ends when end is called, with an error that says
// whose it is, and counts what is registered with it (context.AfterFunc).
type endable struct {
	err  error
	done chan struct{}

	mu    sync.Mutex
	ended bool
	next  int
	funcs map[int]func()
}

func newEndable(name string) *endable {
	return &endable{err: fmt.Errorf("%s: %w", name, context.Canceled), done: make(chan struct{}), funcs: map[int]func(){}}
}

func (e *endable) Deadline() (time.Time, bool) { return time.Time{}, false }
func (e *endable) Done() <-chan struct{}       { return e.done }
func (e *endable) Value(any) any               { return nil }

func (e *endable) Err() error {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.ended {
		return e.err
	}
	return nil
}

func (e *endable) end() {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.ended {
		return
	}
	e.ended = true
	close(e.done)
	for _, f := range e.funcs {
		go f()
	}
	clear(e.funcs)
}

func (e *endable) AfterFunc(f func()) (stop func() bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.ended {
		go f()
		return func() bool { return false }
	}
	n := e.next
	e.next++
	e.funcs[n] = f
	return func() bool {
		e.mu.Lock()
		defer e.mu.Unlock()
		_, ok := e.funcs[n]
		delete(e.funcs, n)
		return ok
	}
}

func (e *endable) registered() int {
	e.mu.Lock()
	defer e.mu.Unlock()
	return len(e.funcs)
}

// stoppedRun is a runtime whose script stops, by what the test says, within
// a call a host's function makes.
type stoppedRun struct {
	t          *testing.T
	rt         *quickjs.Runtime
	outer, own *endable
	abort      chan struct{}
	stopping   quickjs.Value
	quiet      quickjs.Value
	log        []string
}

func newStoppedRun(t *testing.T, stop, fn string, opts ...quickjs.Option) *stoppedRun {
	t.Helper()
	if stop == "limit" {
		opts = append(opts, quickjs.WithMemoryLimit(12<<20))
	}
	s := &stoppedRun{t: t, rt: quickjs.New(opts...), outer: newEndable("outer"), own: newEndable("own"), abort: make(chan struct{})}
	t.Cleanup(func() { s.rt.Close() })
	s.rt.AbortOn(s.abort)
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(s.rt.Set("stop", func() {
		switch stop {
		case "outer":
			s.outer.end()
		case "own":
			s.own.end()
		case "both":
			s.own.end()
			s.outer.end()
		case "abort":
			close(s.abort)
		case "close":
			s.rt.Close()
		}
	}))
	must(s.rt.Set("log", s.say))
	body := "stop(); for (;;);"
	if stop == "limit" {
		body = "const a = []; for (;;) a.push(new Array(1e5).fill(0));" // large ones: few collections see them
	}
	var err error
	s.stopping, err = s.rt.Eval("(" + fn + " { " + body + " })")
	must(err)
	s.quiet, err = s.rt.Eval("(() => 'quiet')")
	must(err)
	return s
}

func (s *stoppedRun) say(what string) { s.log = append(s.log, what) }

// ended says how a call or a run ended: which context, which limit.
func ended(v quickjs.Value, err error) string {
	var thrown *quickjs.Error
	switch {
	case err == nil:
		return "ok"
	case errors.As(err, &thrown):
		return "thrown " + err.Error()
	case errors.Is(err, quickjs.ErrMemoryLimit):
		return "limit"
	case errors.Is(err, quickjs.ErrClosed):
		return "closed"
	case errors.Is(err, context.Canceled):
		for _, name := range []string{"outer", "own"} {
			if strings.Contains(err.Error(), name+": ") {
				return name
			}
		}
		return "canceled"
	}
	return err.Error()
}

// places are where the host's code runs while the queue is run, each given
// what it is to do there, and "script", a function a script called.
var stoppedPlaces = []struct {
	name string
	put  func(s *stoppedRun, act func())
}{
	{"job", func(s *stoppedRun, act func()) { s.rt.EnqueueJob(act) }},
	{"posted function", func(s *stoppedRun, act func()) {
		s.rt.StartAsyncWork().Complete(func(err error) {
			if err == nil {
				act()
			}
		})
	}},
	{"rejection handler", func(s *stoppedRun, act func()) {
		s.rt.OnUnhandledRejection(func(quickjs.Value) { act() })
		if err := s.rt.NewPromise().Reject("nobody's"); err != nil {
			s.t.Fatal(err)
		}
	}},
	{"uncaught handler", func(s *stoppedRun, act func()) {
		s.rt.OnUncaughtException(func(error) { act() })
		fn, err := s.rt.Eval("(() => queueMicrotask(() => { throw 1 }))")
		if err != nil {
			s.t.Fatal(err)
		}
		s.rt.EnqueueJob(func() { fn.Call() })
	}},
	{"script", func(s *stoppedRun, act func()) {
		if err := s.rt.Set("act", act); err != nil {
			s.t.Fatal(err)
		}
		fn, err := s.rt.Eval("(() => { act() })")
		if err != nil {
			s.t.Fatal(err)
		}
		s.rt.EnqueueJob(func() { fn.Call() })
	}},
}

// TestWhoStopsWhat holds that a stop belongs to who set it. The context a
// call was given is the call's: it stops alone, whoever made it, and the
// next call and the rest of the queue run. The context the jobs run under,
// an abort, the memory limit and Close are the run's: the next call of the
// same job returns the stop, nothing behind it runs, and RunJobs returns it.
// Where both contexts are over, the run's is what the call, the next one and
// RunJobs return. What comes from outside after that starts anew, where the
// host may still run anything, and what the stopped run left does not run
// then.
func TestWhoStopsWhat(t *testing.T) {
	t.Parallel()
	call := func(s *stoppedRun) (quickjs.Value, error) { return s.stopping.Call() }
	callOwn := func(s *stoppedRun) (quickjs.Value, error) { return s.stopping.CallContext(s.own) }
	evalOwn := func(s *stoppedRun) (quickjs.Value, error) {
		if err := s.rt.Set("stopping", s.stopping); err != nil {
			return quickjs.Value{}, err
		}
		return s.rt.EvalContext(s.own, "stopping()")
	}
	jobsOwn := func(s *stoppedRun) (quickjs.Value, error) {
		s.rt.EnqueueJob(func() { s.stopping.Call() })
		return quickjs.Value{}, s.rt.RunJobsContext(s.own)
	}
	rows := []struct {
		stop, by string
		do       func(*stoppedRun) (quickjs.Value, error)
		// first is how the call ends, next the one after it, and run what
		// RunJobsContext returns; after is what the next Eval returns.
		first, next, run, after string
	}{
		{"outer", "Call", call, "outer", "outer", "outer", "ok"},
		{"outer", "CallContext", callOwn, "outer", "outer", "outer", "ok"},
		{"outer", "EvalContext", evalOwn, "outer", "outer", "outer", "ok"},
		{"outer", "RunJobsContext", jobsOwn, "outer", "outer", "outer", "ok"},
		{"own", "CallContext", callOwn, "own", "ok", "ok", "ok"},
		{"own", "EvalContext", evalOwn, "own", "ok", "ok", "ok"},
		{"own", "RunJobsContext", jobsOwn, "own", "ok", "ok", "ok"},
		{"both", "CallContext", callOwn, "outer", "outer", "outer", "ok"},
		{"both", "EvalContext", evalOwn, "outer", "outer", "outer", "ok"},
		{"both", "RunJobsContext", jobsOwn, "outer", "outer", "outer", "ok"},
		{"abort", "Call", call, "canceled", "canceled", "canceled", "canceled"},
		{"abort", "CallContext", callOwn, "canceled", "canceled", "canceled", "canceled"},
		{"limit", "Call", call, "limit", "limit", "limit", "ok"},
		{"limit", "CallContext", callOwn, "limit", "limit", "limit", "ok"},
		{"close", "Call", call, "closed", "closed", "closed", "closed"},
		{"close", "CallContext", callOwn, "closed", "closed", "closed", "closed"},
	}
	for _, place := range stoppedPlaces {
		for _, row := range rows {
			t.Run(place.name+"/"+row.stop+"/"+row.by, func(t *testing.T) {
				t.Parallel()
				s := newStoppedRun(t, row.stop, "() =>")
				place.put(s, func() {
					s.rt.EnqueueJob(func() { s.say("behind") })
					s.say("first " + ended(row.do(s)))
					s.say("next " + ended(s.quiet.Call()))
				})
				run := ended(quickjs.Value{}, s.rt.RunJobsContext(s.outer))
				want := []string{"first " + row.first, "next " + row.next}
				switch {
				case row.by == "RunJobsContext":
					// The drain within the drain came to it first.
					want = append([]string{"behind"}, want...)
				case row.run == "ok":
					want = append(want, "behind")
				}
				if !slices.Equal(s.log, want) || run != row.run {
					t.Errorf("the log is %q and RunJobsContext ended with %s, want %q and %s", s.log, run, want, row.run)
				}
				s.log = nil
				// It asks for a stop at every 1,024 elements, and collects nothing there, as a
				// loop does.
				if after := ended(s.rt.Eval("new Uint8Array(1e5).reverse(); 0")); after != row.after || len(s.log) != 0 {
					t.Errorf("the next Eval ended with %s and ran %q, want %s and nothing", after, s.log, row.after)
				}
				if row.after == "ok" {
					if err := s.rt.RunJobs(); err != nil {
						t.Errorf("the next RunJobs returned %v", err)
					}
				}
				// Where the run's context ends the call's, it does so on a goroutine of
				// Go's, which lets go of the call's own once it has ended it.
				n, m := s.outer.registered(), s.own.registered()
				for end := time.Now().Add(10 * time.Second); n+m != 0 && time.Now().Before(end); n, m = s.outer.registered(), s.own.registered() {
					time.Sleep(time.Millisecond)
				}
				if n != 0 || m != 0 {
					t.Errorf("%d functions are left with the run's context and %d with the call's", n, m)
				}
			})
		}
	}
}

// TestStoppedAsyncFunction holds what a call of an async function returns
// that its own context stops: the promise, and no error. The stop is the
// call's all the same: what the call is part of goes on.
func TestStoppedAsyncFunction(t *testing.T) {
	t.Parallel()
	for _, place := range stoppedPlaces {
		if place.name == "rejection handler" {
			// The promise it leaves is rejected, and nobody's: the handler
			// is called for it again.
			continue
		}
		for _, row := range []struct{ stop, first, next, run string }{
			{"own", "ok", "ok", "ok"},
			{"outer", "ok", "outer", "outer"},
			{"both", "ok", "outer", "outer"},
		} {
			t.Run(place.name+"/"+row.stop, func(t *testing.T) {
				t.Parallel()
				s := newStoppedRun(t, row.stop, "async () =>")
				place.put(s, func() {
					s.rt.EnqueueJob(func() { s.say("behind") })
					s.say("first " + ended(s.stopping.CallContext(s.own)))
					s.say("next " + ended(s.quiet.Call()))
				})
				run := ended(quickjs.Value{}, s.rt.RunJobsContext(s.outer))
				want := []string{"first " + row.first, "next " + row.next}
				if row.run == "ok" {
					want = append(want, "behind")
				}
				if !slices.Equal(s.log, want) || run != row.run {
					t.Errorf("the log is %q and RunJobsContext ended with %s, want %q and %s", s.log, run, want, row.run)
				}
			})
		}
	}
}

// TestStopInDrainWithinDrain holds that a stop met by a drain within another
// -- a job that runs the jobs, or evaluates a script, which runs them at its
// end -- is the outer drain's as well, and that what was posted and has not
// run waits for the next run.
func TestStopInDrainWithinDrain(t *testing.T) {
	t.Parallel()
	for _, stop := range []string{"outer", "limit"} {
		for _, by := range []string{"RunJobs", "Eval"} {
			t.Run(stop+"/"+by, func(t *testing.T) {
				t.Parallel()
				s := newStoppedRun(t, stop, "() =>")
				s.rt.StartAsyncWork().Complete(func(error) {
					s.rt.EnqueueJob(func() { s.say("stopping " + ended(s.stopping.Call())) })
					s.rt.EnqueueJob(func() { s.say("behind") })
					if by == "Eval" {
						s.say("within " + ended(s.rt.Eval("0")))
					} else {
						s.say("within " + ended(quickjs.Value{}, s.rt.RunJobs()))
					}
					s.say("next " + ended(s.quiet.Call()))
				})
				s.rt.StartAsyncWork().Complete(func(error) { s.say("posted " + ended(s.quiet.Call())) })
				run := ended(quickjs.Value{}, s.rt.RunJobsContext(s.outer))
				want := []string{"stopping " + stop, "within " + stop, "next " + stop}
				if !slices.Equal(s.log, want) || run != stop {
					t.Errorf("the log is %q and RunJobsContext ended with %s, want %q and %s", s.log, run, want, stop)
				}
				s.log = nil
				if err := s.rt.RunJobs(); err != nil || !slices.Equal(s.log, []string{"posted ok"}) {
					t.Errorf("the next RunJobs returned %v, and the log is %q, want what was posted", err, s.log)
				}
			})
		}
	}
}

// TestLimitWithinOwnContext holds that the memory limit, met within a call whose
// own context is over by the time it returns, stays the run's stop.
func TestLimitWithinOwnContext(t *testing.T) {
	t.Parallel()
	s := newStoppedRun(t, "limit", "() =>")
	if err := s.rt.Set("over", func() { s.stopping.Call(); s.own.end() }); err != nil {
		t.Fatal(err)
	}
	fn, err := s.rt.Eval("(() => { over(); for (;;); })")
	if err != nil {
		t.Fatal(err)
	}
	s.rt.EnqueueJob(func() {
		s.say("first " + ended(fn.CallContext(s.own)))
		s.say("next " + ended(s.quiet.Call()))
	})
	s.rt.EnqueueJob(func() { s.say("behind") })
	run := ended(quickjs.Value{}, s.rt.RunJobs())
	if want := []string{"first limit", "next limit"}; !slices.Equal(s.log, want) || run != "limit" {
		t.Errorf("the log is %q and RunJobs ended with %s, want %q and limit", s.log, run, want)
	}
}

// TestReserveMemoryKeepsStop holds that a refusal of ReserveMemory, which
// stops nothing where no script runs, leaves a stop there was: what it
// stopped is not run on.
func TestReserveMemoryKeepsStop(t *testing.T) {
	t.Parallel()
	s := newStoppedRun(t, "limit", "() =>")
	s.rt.EnqueueJob(func() {
		s.say("first " + ended(s.stopping.Call()))
		s.say("reserve " + ended(quickjs.Value{}, s.rt.ReserveMemory(1<<30)))
		s.say("next " + ended(s.quiet.Call()))
	})
	s.rt.EnqueueJob(func() { s.say("behind") })
	err := s.rt.RunJobs()
	if want := []string{"first limit", "reserve limit", "next limit"}; !slices.Equal(s.log, want) || !errors.Is(err, quickjs.ErrMemoryLimit) {
		t.Errorf("the log is %q and RunJobs returned %v, want %q and the limit", s.log, err, want)
	}
	s.log = nil
	if got := ended(quickjs.Value{}, s.rt.ReserveMemory(1<<30)); got != "limit" {
		t.Errorf("ReserveMemory ended with %s, want limit", got)
	}
	if err := s.rt.RunJobs(); err != nil || len(s.log) != 0 {
		t.Errorf("the next RunJobs returned %v and ran %q", err, s.log)
	}
	s.rt.EnqueueJob(func() { s.say("reserve " + ended(quickjs.Value{}, s.rt.ReserveMemory(1<<30))) })
	s.rt.EnqueueJob(func() { s.say("behind " + ended(s.quiet.Call())) })
	if err := s.rt.RunJobs(); err != nil || !slices.Equal(s.log, []string{"reserve limit", "behind ok"}) {
		t.Errorf("RunJobs returned %v and the log is %q: a refusal alone stops nothing", err, s.log)
	}
}
