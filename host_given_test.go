package quickjs_test

import (
	"context"
	"errors"
	"math"
	"runtime"
	"testing"
	"time"

	quickjs "github.com/go-quickjs/go-quickjs"
	"github.com/go-quickjs/go-quickjs/internal/apitest"
	"github.com/go-quickjs/go-quickjs/internal/gopace"
	"github.com/go-quickjs/go-quickjs/internal/gopace/gopacetest"
	"github.com/go-quickjs/go-quickjs/internal/heap"
	"github.com/go-quickjs/go-quickjs/internal/hostaccess"
)

// TestEveryWayAValueComesIsCounted: each value that names something in the runtime's heap
// counts for the next cycle of Go's, in whatever way it comes to the host, and none that is
// a number, a boolean or the like.
func TestEveryWayAValueComesIsCounted(t *testing.T) {
	t.Parallel()
	rt := quickjs.New()
	defer rt.Close()
	eval := func(src string) quickjs.Value { return evalIn(t, rt, src) }
	must := func(v quickjs.Value, err error) {
		t.Helper()
		if err != nil {
			t.Error(err)
		}
	}
	o := eval(`globalThis.o = { o: {}, n: 1, t: 'a text of some length', a: [{}, 'x', 2], big: 1n << 70n, s: Symbol('s') }`)
	a, err := o.Get("a")
	if err != nil {
		t.Fatal(err)
	}
	f, throws := eval(`(function () { return o })`), eval(`(function () { throw new Error('thrown') })`)
	c, p, rejected := eval(`(class { })`), eval(`Promise.resolve(o)`), eval(`(function () { return Promise.reject(o) })`)
	program, err := quickjs.Compile("p.js", `o`)
	if err != nil {
		t.Fatal(err)
	}
	took := 0
	for name, fn := range map[string]any{
		"takes":  func(quickjs.Value, quickjs.Value) { took++ },
		"passes": func(v quickjs.Value) quickjs.Value { return v },
	} {
		if err := rt.Set(name, fn); err != nil {
			t.Fatal(err)
		}
	}
	rt.OnUnhandledPromiseRejection(func(reason, promise quickjs.Value) { took++ })
	ctx := context.Background()
	h := apitest.Heap(rt)
	for _, way := range []struct {
		name string
		want uint64
		take func()
	}{
		{"Get of an object", 1, func() { must(o.Get("o")) }},
		{"Get of a string", 1, func() { must(o.Get("t")) }},
		{"Get of a BigInt", 1, func() { must(o.Get("big")) }},
		{"Get of a symbol", 1, func() { must(o.Get("s")) }},
		{"Get of a number", 0, func() { must(o.Get("n")) }},
		{"Get of what is not there", 0, func() { must(o.Get("none")) }},
		{"Index of an object", 1, func() { must(a.Index(0)) }},
		{"Index of a number", 0, func() { must(a.Index(2)) }},
		{"Runtime.Get", 1, func() { must(rt.Get("o")) }},
		{"Global", 1, func() { rt.Global() }},
		{"Call", 1, func() { must(f.Call()) }},
		{"CallContext", 1, func() { must(f.CallContext(ctx)) }},
		{"New", 1, func() { must(c.New()) }},
		{"an error's Value", 1, func() {
			if _, err := throws.Call(); err == nil {
				t.Error("nothing was thrown")
			}
		}},
		{"Eval", 1, func() { must(rt.Eval(`o`)) }},
		{"Eval of a number", 0, func() { must(rt.Eval(`1`)) }},
		{"EvalContext", 1, func() { must(rt.EvalContext(ctx, `o`)) }},
		{"RunProgram", 1, func() { must(rt.RunProgram(program)) }},
		{"Encode", 1, func() { must(rt.Encode([]int{1})) }},
		{"NewObject", 1, func() { rt.NewObject() }},
		{"NewArray", 1, func() { must(rt.NewArray()) }},
		{"NewBytes", 1, func() { rt.NewBytes([]byte{1}) }},
		{"NewArrayBuffer", 1, func() { rt.NewArrayBuffer([]byte{1}, quickjs.CopyMemory) }},
		{"NewError", 1, func() { rt.NewError("TypeError", "x") }},
		{"Decode into a Value", 1, func() {
			var v quickjs.Value
			must(v, o.Decode(&v))
		}},
		{"Decode into a list of Values", 2, func() {
			var v []quickjs.Value
			must(quickjs.Value{}, a.Decode(&v))
		}},
		{"Decode into Go's own", 0, func() {
			var v struct{ N int }
			must(quickjs.Value{}, o.Decode(&v))
		}},
		{"a callback's arguments", 2, func() { must(rt.Eval(`takes(o, 'another text'); 1`)) }},
		{"a callback's argument, given back", 1, func() { must(rt.Eval(`passes(o); 1`)) }},
		{"Await", 2, func() { must(p.Await(ctx)) }}, // and what it waits for, while it does
		{"a rejection and its promise", 3, func() { // and what the call gives
			must(rejected.Call())
			if err := rt.RunJobs(); err != nil {
				t.Error(err)
			}
		}},
	} {
		was := h.MemoryStats().HostRootsGiven
		way.take()
		if n := h.MemoryStats().HostRootsGiven - was; n != way.want {
			t.Errorf("%s: %d values count, want %d", way.name, n, way.want)
		}
	}
	if took != 2 {
		t.Errorf("the host's functions were called %d times, want 2", took)
	}
}

// TestReadingAsksForCycles: a host that only reads, for which nothing is allocated in the
// runtime's heap, has Go collect what it drops, where it keeps some of what it reads. Go's
// own goal goes by what the last cycle found alive, and so by all that was dropped beside
// those, or after it had begun to mark. None is asked for where Go's own come sooner than
// that, as in a build whose reads leave garbage of their own (checkptr's).
func TestReadingAsksForCycles(t *testing.T) {
	// Serial: counts cycles of Go's.
	if gopace.Goal(0, 0) > 1<<40 {
		t.Skip("Go's collector is off")
	}
	rt := quickjs.New()
	defer rt.Close()
	o := evalIn(t, rt, `({ o: {} })`)
	h := apitest.Heap(rt)
	was := h.MemoryStats()
	asked := func() uint64 { return h.MemoryStats().HostRootGoGCs - was.HostRootGoGCs }
	const most, apart = 2_000_000, 300_000
	kept, n := make([]quickjs.Value, 20_000), 0
	cycles, since, longest := gopace.Cycles(), 0, 0 // the most that were read from one cycle to the next
	for ; n < most && asked() < 2; n++ {
		v, err := o.Get("o")
		if err != nil {
			t.Fatal(err)
		}
		if n%32 == 0 {
			kept[n/32%len(kept)] = v
		}
		if n%1000 == 0 {
			if c := gopace.Cycles(); c != cycles {
				cycles, since = c, n
			}
			longest = max(longest, n-since)
		}
	}
	if n == most && longest > apart {
		t.Errorf("%d cycles were asked for in %d reads, %d of them with none of Go's", asked(), n, longest)
	}
	if made := h.MemoryStats().HostRootsGiven - was.HostRootsGiven; made != uint64(n) {
		t.Errorf("%d reads gave %d values", n, made)
	}
}

// TestNoWaitOutlastsTheContext: a call that waits as it ends for a cycle of Go's that is late
// waits no longer than its context lasts, which it may have been given for the whole of it or
// for a run that was over just before.
func TestNoWaitOutlastsTheContext(t *testing.T) {
	// Serial: holds a cycle of Go's that was asked for.
	gate, over := make(chan struct{}), make(chan struct{})
	pace := gopace.NewHeap()
	defer pace.Close()
	for !pace.Collect(func() { <-gate; close(over) }, nil) {
		time.Sleep(time.Millisecond) // another's is under way
	}
	defer func() { close(gate); <-over }()
	rt := quickjs.New()
	defer rt.Close()
	h := apitest.Heap(rt)
	var end func()
	if err := rt.Set("end", func() { heap.LateForTest(h); end() }); err != nil {
		t.Fatal(err)
	}
	ends := evalIn(t, rt, `(function () { end() })`)
	const most = 10 * time.Millisecond
	for _, way := range []struct {
		name string
		call func(ctx context.Context) error
	}{
		{"Eval", func(ctx context.Context) error { _, err := rt.EvalContext(ctx, `end()`); return err }},
		{"Call", func(ctx context.Context) error { _, err := ends.CallContext(ctx); return err }},
	} {
		// took is how long the call waited, its context having ended within it or not.
		took := func(ended bool) time.Duration {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			end = func() {
				if ended {
					cancel()
				}
			}
			was := h.MemoryStats()
			if err := way.call(ctx); err != nil && !ended {
				t.Fatalf("%s: %v", way.name, err)
			}
			s := h.MemoryStats()
			if n := s.GaveWay - was.GaveWay; n > 1 || n == 0 && !ended {
				t.Errorf("%s, its context ended %t: waited %d times, want once", way.name, ended, n)
			}
			return time.Duration(s.GaveWayFor - was.GaveWayFor)
		}
		runtime.GC() // one of Go's own that is under way, or due, would end the wait
		if d := took(false); d < most {
			t.Errorf("%s: waited %v for a cycle that does not begin, want %v", way.name, d, most)
		}
		short := time.Duration(math.MaxInt64)
		for range 5 { // other threads may have the CPU for so long
			short = min(short, took(true))
		}
		if short >= most {
			t.Errorf("%s: waited %v though its context had ended", way.name, short)
		}
	}
}

// TestOverTheLimitWaitsNoLongerThanTheRun: where the process is over Go's limit a script
// waits at its next safepoint for the cycle that was asked for, and one that is over, as its
// call ends, 10 ms each time. Neither does once its context has ended, or what the host gave
// to AbortOn, or the runtime is closed.
func TestOverTheLimitWaitsNoLongerThanTheRun(t *testing.T) {
	// Serial: sets Go's memory limit, and holds a cycle of Go's that was asked for.
	rt := quickjs.New()
	defer rt.Close()
	h := apitest.Heap(rt)
	const most = 10 * time.Millisecond
	var end, seen func()
	for name, f := range map[string]func(){
		"end": func() { end() }, "over": func() { heap.OverForTest(h); end() }, "seen": func() { seen() },
	} {
		if err := rt.Set(name, f); err != nil {
			t.Fatal(err)
		}
	}
	calls := map[string]quickjs.Value{
		"a script":   evalIn(t, rt, `(function () { end(); let a; for (let i = 0; i < 50000; i++) a = { a }; seen() })`),
		"a call end": evalIn(t, rt, `over`),
	}
	holds, _ := gopacetest.Over(t)
	const tries = 20 // one of Go's own cycles may end meanwhile, after which nobody waits
	for what, f := range calls {
		// waits runs f and returns how often and how long it waited, and how often before the
		// script had ended, where ends, unless it is nil, was called a millisecond after that
		// began to run.
		waits := func(ctx context.Context, ends func()) (n, inScript uint64, took time.Duration) {
			holds(0)
			holds(2 * gopacetest.Limit)
			var was heap.MemoryStats
			end = func() {
				was = h.MemoryStats() // a collection may have had it wait before
				if ends != nil {
					time.AfterFunc(time.Millisecond, ends)
				}
			}
			seen = func() { inScript = h.MemoryStats().GaveWay - was.GaveWay }
			if _, err := f.CallContext(ctx); err != nil && ends == nil {
				t.Fatalf("%s: %v", what, err)
			}
			s := h.MemoryStats()
			return s.GaveWay - was.GaveWay, inScript, time.Duration(s.GaveWayFor - was.GaveWayFor)
		}
		for try := 1; ; try++ {
			n, inScript, took := waits(context.Background(), nil)
			if n != 0 && took >= time.Duration(n)*most && (what != "a script" || inScript != 0) {
				break
			}
			if try == tries {
				t.Errorf("%s waited %d times, %d before it had ended, %v in all, want %v each time", what, n, inScript, took, most)
				break
			}
		}
		for _, by := range []string{"context", "AbortOn"} {
			for try := 1; ; try++ { // other threads may have the CPU for so long, or it is over before it waits
				ctx, cancel := context.WithCancel(context.Background())
				ends := cancel
				if by == "AbortOn" {
					stop := make(chan struct{})
					rt.AbortOn(stop)
					ends = func() { close(stop) }
				}
				n, _, took := waits(ctx, ends)
				cancel()
				rt.AbortOn(nil)
				if n != 0 && took < most {
					break
				}
				if try == tries {
					t.Errorf("%s waited %d times, %v in all, though what ends it by %s had come", what, n, took, by)
					break
				}
			}
		}
	}
	closed := quickjs.New()
	ch, was := apitest.Heap(closed), uint64(0)
	if err := closed.Set("end", func() { heap.OverForTest(ch); was = ch.MemoryStats().GaveWay; closed.Close() }); err != nil {
		t.Fatal(err)
	}
	if _, err := closed.Eval(`end()`); !errors.Is(err, quickjs.ErrClosed) {
		t.Errorf("a script that closed its runtime: %v, want %v", err, quickjs.ErrClosed)
	}
	if n := ch.MemoryStats().GaveWay - was; n != 0 {
		t.Errorf("a closed runtime waited %d times", n)
	}
}

// TestMarkEndsThoughTheHostOnlyReads: a mark that a script left open as it ended comes to its
// end though the host does nothing from there but read, or call a function that makes nothing.
// Each of those reads enters for as long as the mark is open.
func TestMarkEndsThoughTheHostOnlyReads(t *testing.T) {
	// Serial: the more else runs the longer a step takes by the clock, and the more calls
	// come before the next: some thousand, and a million where the step was interrupted
	// for 20 ms.
	const most = 30_000_000
	rt := quickjs.New()
	defer rt.Close()
	h, r := apitest.Heap(rt), hostaccess.VM(rt)
	r.BeginUse()
	h.SetChecks(heap.Checks{})
	h.SetSteps(heap.StepMode{On: true, Small: true, Objects: 10_000})
	r.EndUse()
	evalIn(t, rt, `globalThis.live = Array.from({ length: 60000 }, (_, i) => ({ i, o: { i } })); 1`)
	o, f := evalIn(t, rt, `({ n: 1, o: {} })`), evalIn(t, rt, `(function () { return 1 })`)
	for _, c := range []struct {
		what  string
		every int // so many are kept of as many
	}{{"n", 0}, {"o", 0}, {"o", 32}, {"call", 0}} {
		for turns := 0; !h.MarkOpen(); turns++ { // where one is open already the turn ends it
			if turns == 20 {
				t.Fatalf("the script left no mark open: %+v", h.Steps())
			}
			r.BeginUse()
			h.RequestMark()
			r.EndUse()
			evalIn(t, rt, `1`)
		}
		began, kept := h.Steps(), make([]quickjs.Value, 2000)
		n, steps, since := 0, uint64(0), 0 // since is how many calls had been made at the last step
		for ; h.Steps().Finished == began.Finished; n++ {
			if s := h.Steps().Steps - began.Steps; s != steps {
				steps, since = s, n
			} else if n-since == most {
				t.Fatalf("%s, 1 in %d kept: the mark is open yet after %d calls, the last %d without a step", c.what, c.every, n, most)
			}
			var v quickjs.Value
			var err error
			if c.what == "call" {
				v, err = f.Call()
			} else {
				v, err = o.Get(c.what)
			}
			if err != nil {
				t.Fatal(err)
			}
			if c.every != 0 && n%c.every == 0 {
				kept[n/c.every%len(kept)] = v
			}
		}
		if steps < 2 {
			t.Errorf("%s, 1 in %d kept: the mark had %d steps, want some", c.what, c.every, steps)
		}
		t.Logf("%s, 1 in %d kept: %d until the mark's end, %d steps", c.what, c.every, n, steps)
		runtime.KeepAlive(kept)
	}
}
