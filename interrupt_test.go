package quickjs_test

import (
	"context"
	"errors"
	"testing"
	"time"

	quickjs "github.com/go-quickjs/go-quickjs"
)

// TestInterruptIsNotAValue pins that a stop -- the context's end -- stops a
// script however the interrupt reaches it: a promise reaction used to turn
// it into a rejection that the next .catch took, and an iterator being
// closed dropped it, and the script ran on for good (KI-14). The runtime's
// next call is not stopped. What it measures is the script's own count of
// what it did past the stop, which the script makes due itself (stop): no
// handler or catch ever sees the interrupt, and a loop of a.slice() over a
// long array stops at the first call after it, the walk counting towards
// the next check (KI-14): counted as one step, it ran a thousand calls on,
// seconds, where only the counted checks notice a stop, as under the race
// detector.
func TestInterruptIsNotAValue(t *testing.T) {
	for name, c := range map[string]struct{ src, check, want string }{
		"reaction": {`var big = new Array(100000).fill(1), turns = 0, caught = 0;
			function spin() { while (true) { big.slice(); if (++turns == 3) stop(); } }
			function again() { caught++; return Promise.resolve().then(spin).catch(again); }
			Promise.resolve().then(spin).catch(again);`, `[turns, caught].join()`, "3,0"},
		// The interrupt meets the iterator's closing, which a throw out of
		// the loop began: the throw goes on to its catch, as the standard
		// has it, the interrupt remembered, and Array.from's next call does
		// not begin.
		"iterator return": {`var big = new Array(100000).fill(1), turns = 0, caught = 0;
			var it = {[Symbol.iterator]() { return this }, next() { return {done: false} },
				return() { while (true) { big.slice(); if (++turns == 3) stop(); } }};
			Array.from({length: 2 ** 31}, function () { try { for (var x of it) throw 1; } catch (e) { caught++ } });`, `[turns, caught].join()`, "3,1"},
		// Its empty loop's back edges are checked every so many: how many
		// turns it made past the stop is not the point, that nothing caught
		// it is.
		"async catch": {`var turns = 0, caught = 0;
			(async () => { for (;;) { try { await null; while (true) if (++turns == 3) stop(); } catch (e) { caught++ } } })()`, `String(caught)`, "0"},
	} {
		t.Run(name, func(t *testing.T) {
			rt := quickjs.New()
			defer rt.Close()
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			if err := rt.Set("stop", func() { cancel() }); err != nil {
				t.Fatal(err)
			}
			if _, err := rt.EvalContext(ctx, c.src); !errors.Is(err, context.Canceled) {
				t.Fatalf("err = %v, want the stop", err)
			}
			if got := evalString(t, rt, c.check); got != c.want {
				t.Errorf("%s = %s, want %s", c.check, got, c.want)
			}
			if v, err := rt.Eval(`1 + 1`); err != nil || v.Int() != 2 {
				t.Errorf("the next call: %v, %v", v, err)
			}
		})
	}
}

// TestNestedEvalKeepsTheOuterCall pins that a Go function evaluating more
// script, from inside a running one, leaves the running one as it was: it
// used to clear the outer deadline when it returned, so a script that
// looped after calling it ran for good, and to drain the outer script's jobs
// in the middle of it (KI-15).
func TestNestedEvalKeepsTheOuterCall(t *testing.T) {
	rt := quickjs.New()
	defer rt.Close()
	if err := rt.Set("helper", func(r *quickjs.Runtime) (int, error) {
		v, err := r.Eval(`log.push("helper"); 21 * 2`)
		return v.Int(), err
	}); err != nil {
		t.Fatal(err)
	}
	v, err := rt.Eval(`var log = []; Promise.resolve().then(() => log.push("job"));
		log.push("before"); const n = helper(); log.push("after " + n); log.join()`)
	if err != nil || v.String() != "before,helper,after 42" {
		t.Errorf("= %v, %v", v, err)
	}
	if v, _ := rt.Eval(`log.join()`); v.String() != "before,helper,after 42,job" {
		t.Errorf("after the turn: %v", v)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	start := time.Now()
	if _, err := rt.EvalContext(ctx, `helper(); for (;;) {}`); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("err = %v, want the outer deadline", err)
	}
	if d := time.Since(start); d > 5*time.Second {
		t.Errorf("stopped after %v", d)
	}
}

// TestNativeLoopsAreInterruptible pins that a stop -- the context's end --
// stops the engine's own loops that run no script between their steps:
// fill over an array-like of four billion, JSON.stringify of a long dense
// array, and Intl's reading of a locale list of length 2^53 - 1 (KI-16). The
// stop is made due just before each loop begins, where it then finds it:
// fill's and the locale list's run for good, and stringify's would return
// its text, if they did not look. What fill wrote before it stopped is at
// most a counted check's steps, 4,096. The array stringify walks is made
// before, apart: made in the walk's run, its one allocation of 240 MB,
// which nothing interrupts, took four seconds under the race detector, and
// the stop was found after it, in fill.
func TestNativeLoopsAreInterruptible(t *testing.T) {
	for name, c := range map[string]struct{ setup, src string }{
		"fill":        {`var o = {length: 2 ** 32 + 3}`, `stop(); Array.prototype.fill.call(o, 7)`},
		"stringify":   {`var a = new Array(1e6).fill(1)`, `stop(); JSON.stringify(a).length`},
		"locale list": {``, `stop(); Intl.getCanonicalLocales({length: 2 ** 53 - 1})`},
	} {
		t.Run(name, func(t *testing.T) {
			rt := quickjs.New()
			defer rt.Close()
			if _, err := rt.Eval(c.setup); err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			if err := rt.Set("stop", func() { cancel() }); err != nil {
				t.Fatal(err)
			}
			if _, err := rt.EvalContext(ctx, c.src); !errors.Is(err, context.Canceled) {
				t.Fatalf("err = %v, want the stop", err)
			}
			if name == "fill" {
				if v, err := rt.Eval(`Object.keys(o).length - 1`); err != nil || v.Int() > 4096 {
					t.Errorf("fill wrote %v elements past the stop: %v", v, err)
				}
			}
		})
	}
}

// TestSlowTurnsAreInterruptible pins that a deadline, or AbortOn's channel,
// stops a loop at the turn it is in, however few turns it makes and however
// long each takes, as Node stops it. The engine's checks are counted, every
// 1,024 back edges and every 4,096 calls, so a loop each of whose turns
// converted a string of 10 million digits to a number ran 20 seconds past a
// deadline of 100 ms, until the host's stop came to run the counters out.
// The JIT's differential fuzzer found it: a program whose number strings
// grew ran past the fuzz worker's 10 seconds. With the race detector on, a
// stop is noticed at the counted checks only (stopwatch.go).
func TestSlowTurnsAreInterruptible(t *testing.T) {
	if raceDetector {
		t.Skip("the race detector keeps a stop to the counted checks")
	}
	for name, opts := range map[string][]quickjs.Option{"interpreter": nil, "jit": {quickjs.WithJIT()}} {
		t.Run(name, func(t *testing.T) {
			rt := quickjs.New(opts...)
			defer rt.Close()
			if _, err := rt.Eval(`var s = "1".repeat(1e7), t = "1".repeat(1e7), n = 0; s.length + t.length`); err != nil {
				t.Fatal(err)
			}
			for _, body := range []string{"+s", "s * 1", "s < 1", "s == 1", "Number(s)", "parseFloat(s)",
				"parseInt(s)", "Math.abs(s)", "JSON.parse(s)", "s === t"} {
				ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
				start := time.Now()
				_, err := rt.EvalContext(ctx, "for (;;) { n += "+body+" }")
				cancel()
				if !errors.Is(err, context.DeadlineExceeded) {
					t.Fatalf("%s: err = %v, want the deadline", body, err)
				}
				if d := time.Since(start); d > 2*time.Second {
					t.Errorf("%s: stopped after %v", body, d)
				}
			}
			stop := make(chan struct{})
			rt.AbortOn(stop)
			time.AfterFunc(100*time.Millisecond, func() { close(stop) })
			start := time.Now()
			if _, err := rt.Eval(`for (;;) { n += +s }`); err == nil {
				t.Error("an aborted script returned no error")
			}
			if d := time.Since(start); d > 2*time.Second {
				t.Errorf("aborted: stopped after %v", d)
			}
		})
	}
}

// TestRegExpMatchingIsInterruptible pins that a regular expression's match
// takes as long as it takes, as in V8, and that a deadline stops it: a match
// had a budget of steps instead, which a pattern with a catastrophic backtrack
// spent on every call of a loop that caught the error -- running long past
// any deadline -- and which ordinary patterns over long strings ran out of,
// throwing where V8 answers (KI-16, KI-17).
//
// A host that cannot stop a script -- no deadline -- keeps the budget, so
// that a catastrophic pattern cannot hang it for good.
func TestRegExpMatchingIsInterruptible(t *testing.T) {
	rt := quickjs.New()
	defer rt.Close()
	long, cancelLong := context.WithTimeout(context.Background(), time.Minute)
	defer cancelLong()
	v, err := rt.EvalContext(long, `[/z/.test("a".repeat(6e7)), "a".repeat(6e7).replace(/b/g, "c").length].join()`)
	if err != nil || v.String() != "false,60000000" {
		t.Errorf("long subjects: %v, %v", v, err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, err = rt.EvalContext(ctx, `for (;;) { try { /(a+)+$/.test("a".repeat(28) + "b") } catch (e) {} }`)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("err = %v, want the deadline", err)
	}
	if d := time.Since(start); d > 3*time.Second {
		t.Errorf("stopped after %v", d)
	}
}

// TestBackreferencesMatchIsStopped pins that a host's two means end a slow
// match of a pattern with back references, which would go on for years: its
// context's deadline, and the runtime's memory limit where the match comes to
// hold more than that.
func TestBackreferencesMatchIsStopped(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		opts []quickjs.Option
	}{
		{"interpreted", nil},
		{"jit", []quickjs.Option{quickjs.WithJIT()}},
	} {
		for _, flags := range []string{"", "i", "u"} {
			rt := quickjs.New(tc.opts...)
			ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
			_, err := rt.EvalContext(ctx, `const slow = /^(?:(a+)\1?)+$/`+flags+`;
				for (;;) slow.test("a".repeat(40) + "b")`)
			if !errors.Is(err, context.DeadlineExceeded) {
				t.Errorf("%s /%s: %v, want the deadline", tc.name, flags, err)
			}
			cancel()
			rt.Close()

			rt = quickjs.New(append(tc.opts, quickjs.WithMemoryLimit(32<<20))...)
			_, err = rt.Eval(`/(?:(a|b)\1?)*c/` + flags + `.test("ab".repeat(1e6))`)
			if !errors.Is(err, quickjs.ErrMemoryLimit) {
				t.Errorf("%s /%s: %v, want the memory limit", tc.name, flags, err)
			}
			rt.Close()
		}
	}
}

// TestStringSearchIsLinear pins that indexOf and lastIndexOf take time
// linear in the string and the needle: on a string with anything but ASCII
// in it, a needle that almost matched everywhere was compared again at every
// position, which took seconds and could not be interrupted (KI-16).
func TestStringSearchIsLinear(t *testing.T) {
	start := time.Now()
	checkEval(t, `const s = "€" + "a".repeat(3.2e5);
		[s.indexOf("a".repeat(1.6e5) + "b"), s.lastIndexOf("b" + "a".repeat(1.6e5)),
		 "a".repeat(1e6).lastIndexOf("a".repeat(5e5))].join()`, "-1,-1,500000")
	if d := time.Since(start); d > 3*time.Second {
		t.Errorf("took %v", d)
	}
}

// TestLongJobQueue pins that a program whose promise chain is merely long
// runs to its end: the job queue gave up after a million jobs, with an error
// nothing could catch (KI-18). One that queues itself forever is stopped by
// the host's deadline, as a loop is.
func TestLongJobQueue(t *testing.T) {
	t.Parallel()
	checkEval(t, `var n = 0; (async () => { for (let i = 0; i < 1.1e6; i++) await null; n = 1 })(); 0`, "0")
	rt := quickjs.New()
	defer rt.Close()
	if v, err := rt.Eval(`var done = false; (async () => { for (let i = 0; i < 1.1e6; i++) await null; done = true })(); 0`); err != nil || v.Int() != 0 {
		t.Fatalf("= %v, %v", v, err)
	}
	if v, _ := rt.Eval(`done`); !v.Bool() {
		t.Errorf("done = %v", v)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	if _, err := rt.EvalContext(ctx, `(function again() { Promise.resolve().then(again) })()`); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("err = %v, want the deadline", err)
	}
}
