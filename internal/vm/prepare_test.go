package vm

import (
	"context"
	"errors"
	"fmt"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
	"github.com/go-quickjs/go-quickjs/internal/compiler/regcomp"
)

// tablesOf says which tables cl's template has: n for names, k for
// constants, c for caches, r for register code, which a look for functions
// that no longer run may have taken back (idleLook).
func tablesOf(cl *closure) string {
	s := ""
	for _, x := range []struct {
		has bool
		as  string
	}{{cl.names != nil, "n"}, {cl.consts != nil, "k"}, {cl.ic != nil, "c"}, {cl.reg != nil || cl.regTaken, "r"}} {
		if x.has {
			s += x.as
		}
	}
	return s
}

// A runtime makes a function's tables as the function first runs in it, and
// a template of each function it makes with none: loading a program makes
// nothing for the functions inside one that has not run.
func TestTablesMadeAtFirstRun(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{})
	defer r.Close()
	run := func(src string) {
		t.Helper()
		if _, err := r.Run(compileForTest(t, src)); err != nil {
			t.Fatal(err)
		}
	}
	run(`function outer(o) {
		return function mid() { return function inner() { return o.a } }
	}`)
	outer := r.objFn(globalObject(r, "outer")).closure
	if got := tablesOf(outer); got != "" {
		t.Fatalf("a function not called has tables %q, want none", got)
	}
	run(`var mid = outer({a: 1}), again = outer({a: 2})`)
	if got := tablesOf(outer); got != "kcr" && got != "nkcr" {
		t.Errorf("a function called has tables %q, want its constants, caches and code", got)
	}
	mid, again := r.objFn(globalObject(r, "mid")).closure, r.objFn(globalObject(r, "again")).closure
	if got := tablesOf(mid); got != "" {
		t.Errorf("a closure not called has tables %q, want none", got)
	}
	if mid.closureCode != again.closureCode {
		t.Fatal("two closures of a template share no tables")
	}
	v, err := r.Run(compileForTest(t, `mid()()`))
	if err != nil {
		t.Fatal(err)
	}
	if v != Float(1) {
		t.Errorf("mid()() = %v, want 1", v)
	}
	if got := tablesOf(again); got != tablesOf(mid) || got == "" {
		t.Errorf("a closure's template has tables %q once another of it ran, want its %q", got, tablesOf(mid))
	}
}

// A stop that comes due as a function first runs, while its tables are made
// or anywhere after, is met where it is for one that has run before: making
// them is no place of its own to stop at, and neither skips a check nor
// makes one. Armed k checks ahead, an abort and the memory limit stop the
// body at the same count of what it did, with the same error, and the
// runtime goes on: the function then runs whole.
func TestStopsAtAFunctionsFirstRun(t *testing.T) {
	t.Parallel()
	const src = `var did = 0;
		function f(o) {
			did++;
			const g = () => { did++; const h = (x) => { did += x.a; return did }; return h(o) - h(o) };
			const s = g() * g();
			did++;
			return s + (() => { did++; return o.b })()
		}`
	type result struct {
		err error
		did float64
	}
	for _, native := range []bool{true, false} {
		for _, kind := range []string{"abort", "memory"} {
			// stopped is what a call of f comes to with a check due k counts
			// from it, f having run before where ran is true.
			stopped := func(k int, ran bool) result {
				cfg := Config{MemoryLimit: 1 << 30}.withNative(native)
				r := newTestRuntime(t, cfg)
				defer r.Close()
				for _, s := range []string{src, `var o = {a: 1, b: 2}`} {
					if _, err := r.Run(compileForTest(t, s)); err != nil {
						t.Fatal(err)
					}
				}
				f, o := globalObject(r, "f"), globalObject(r, "o")
				if ran {
					if _, err := r.Call(Obj(f), Undefined, []Value{Obj(o)}); err != nil {
						t.Fatal(err)
					}
					if _, err := r.Run(compileForTest(t, `did = 0`)); err != nil {
						t.Fatal(err)
					}
				} else if got := tablesOf(r.objFn(f).closure); got != "" {
					t.Fatalf("f has tables %q before its first run", got)
				}
				var res result
				call := r.newNativeFunc("call", 0, func(r *Runtime, _ Value, _ []Value) (Value, error) {
					limit := r.meter.limit
					if kind == "abort" {
						done := make(chan struct{})
						close(done)
						r.abort = done
					} else {
						// Over the limit, and enough allocated for the next
						// check to measure it.
						r.meter.limit, r.meter.allocsAt = 1, 0
					}
					r.interruptCounter = k
					_, res.err = r.Call(Obj(f), Undefined, []Value{Obj(o)})
					r.abort, r.meter.limit = nil, limit
					return Undefined, res.err
				})
				if err := r.SetProp(Obj(r.global), r.atoms.intern("call"), Obj(call)); err != nil {
					t.Fatal(err)
				}
				_, err := r.Run(compileForTest(t, `call()`))
				if (err == nil) != (res.err == nil) {
					t.Fatalf("the run ended with %v, the call with %v", err, res.err)
				}
				res.did = globalNumber(r, "did")
				r.EndNestedStop()
				if v, err := r.Run(compileForTest(t, `did = 0; f(o); did`)); err != nil || v != Float(9) {
					t.Fatalf("%s at %d: f run again: %v, %v, want 9", kind, k, v, err)
				}
				return res
			}
			stops := 0
			for k := 1; k <= 24; k++ {
				first, again := stopped(k, false), stopped(k, true)
				if first.err != again.err && first.err != nil && again.err != nil {
					t.Errorf("native %v, %s %d checks ahead: f's first run came to %+v, a later one to %+v", native, kind, k, first, again)
				} else if first != again {
					countErrorf(t, "native %v, %s %d checks ahead: f's first run came to %+v, a later one to %+v", native, kind, k, first, again)
				}
				if first.err != nil {
					stops++
				}
			}
			if stops == 0 {
				t.Errorf("native %v, %s: no check stopped f", native, kind)
			}
		}
	}
}

func globalNumber(r *Runtime, name string) float64 {
	return r.objGetOwn(r.global, r.atoms.intern(name)).value().Number()
}

// Code another runtime sharing the program compiled is known as a closure of
// its function is made, which is then given its way in (planCall) and its
// tables with it, before any call of it here.
func TestTablesOfAFunctionAnotherRuntimeRan(t *testing.T) {
	t.Parallel()
	fn := compileForTest(t, `function make() { return function (o) { return o.a } }
		var made = make(); if (globalThis.o) made(o)`)
	for i, want := range []string{"ncr", "ncr"} {
		r := newTestRuntime(t, Config{})
		defer r.Close()
		if i == 0 {
			if _, err := r.Run(compileForTest(t, `var o = {a: 1}`)); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := r.Run(fn); err != nil {
			t.Fatal(err)
		}
		if got := tablesOf(r.objFn(globalObject(r, "made")).closure); got != want {
			t.Errorf("runtime %d: made has tables %q, want %q", i, got, want)
		}
	}
}

// A runtime that calls a function another goroutine is compiling, or
// freezing, waits for it, however its own context stands, for as long as
// compiling it itself would take at most, and stops at its first check after.
func TestFirstCallWaitsAndThenStops(t *testing.T) {
	t.Parallel()
	fn := compileForTest(t, `var did = 0; function f() { for (;;) did++ }`)
	r := newTestRuntime(t, Config{})
	defer r.Close()
	if _, err := r.Run(fn); err != nil {
		t.Fatal(err)
	}
	f := fn.Constants[0].Fn
	held, release := make(chan bool), make(chan bool)
	go f.Reg.Hold(f.Reg.Body(), func() { held <- true; <-release })
	<-held
	ctx, cancel := context.WithCancel(context.Background())
	called := make(chan error)
	go func() {
		r.SetContext(ctx)
		_, err := r.Run(compileForTest(t, `f()`))
		called <- err
	}()
	cancel()
	select {
	case err := <-called:
		countSkipf(t, "the call ended with %v while another goroutine held f", err)
	case <-time.After(50 * time.Millisecond):
	}
	release <- true
	if err := <-called; !errors.Is(err, context.Canceled) {
		t.Errorf("the call ended with %v, want its context's end", err)
	}
}

// Runtimes that share a program call its functions for the first time as they
// are frozen: one is frozen as a runtime calls it, or thawed as another waits
// for it, and the functions it makes are the same to both (CI's race job
// runs this).
func TestProgramFrozenAsRuntimesRunIt(t *testing.T) {
	// Serial: runs the collector, whose cycles have the functions frozen.
	const makers = 600
	var src strings.Builder
	src.WriteString("var makers = [")
	for i := range makers {
		fmt.Fprintf(&src, "function (n) { let k = %d; return function (a) { const o = {}; o.x = a; return () => n + k + o.x + ((b) => b + k)(1) } },\n", i)
	}
	src.WriteString("]")
	thawed, whole := 0, 0
	for round := range 8 {
		fn := compileForTest(t, src.String())
		var ready, wg sync.WaitGroup
		start := make(chan bool)
		for g := range 4 {
			ready.Add(1)
			r := newTestRuntime(t, Config{})
			wg.Go(func() {
				defer r.Close()
				_, err := RunProgram[struct{}](r, fn)
				ready.Done()
				if err != nil {
					t.Error(err)
					return
				}
				<-start
				for i := range makers {
					// Two from each end, so that two meet at each function.
					if g%2 == 1 {
						i = makers - 1 - i
					}
					v, err := r.Run(compileForTest(t, fmt.Sprintf("makers[%d](%d)(3)()", i, g)))
					if want := Float(float64(g + 2*i + 4)); err != nil || v != want {
						t.Errorf("runtime %d: makers[%d] gave %v, %v, want %v", g, i, v, err, want)
						return
					}
				}
			})
		}
		ready.Wait()
		// Its second cycle has the functions frozen, block after block. The
		// aging counts a cycle only once the finalizer of the one before has
		// run, which the first call waits for. The runtimes start as the
		// first are frozen, in one round none, in the last all but a few.
		regcomp.AwaitFreezing()
		runtime.GC()
		frozen := 0
		for deadline := time.Now().Add(10 * time.Second); ; runtime.Gosched() {
			frozen = 0
			for _, c := range fn.Constants {
				if c.Fn.Frozen() {
					frozen++
				}
			}
			if frozen >= round*makers/8 {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("round %d: %d functions frozen after 10 s", round, frozen)
			}
		}
		thawed, whole = thawed+frozen, whole+makers-frozen
		close(start)
		wg.Wait()
	}
	t.Logf("as the runtimes started, %d functions were frozen and %d were not", thawed, whole)
}

// Two runtimes share a program whose functions are frozen, and go through
// them side by side: both call a function for the first time at once, then
// one calls the function it made, thawing that one, while the other makes
// another closure of it. A third goroutine walks the program all the while,
// from before the functions are frozen, as one that runs the program again
// does (listSites). Each function is one Function to all three: a walk may
// meet Functions let go of as they were frozen, but none that has run (CI's
// race job runs this).
func TestFrozenFunctionIsOneToEveryRuntime(t *testing.T) {
	// Serial: runs the collector, whose cycles have the functions frozen.
	const makers = 400
	var src strings.Builder
	src.WriteString("var makers = [")
	for i := range makers {
		fmt.Fprintf(&src, "function () { return function (a) { const o = {}; o.x = a; return () => o.x + %d } },\n", i)
	}
	src.WriteString("]")
	fn := compileForTest(t, src.String())
	var rs [2]*Runtime
	for g := range rs {
		rs[g] = newTestRuntime(t, Config{})
		defer rs[g].Close()
		if _, err := RunProgram[struct{}](rs[g], fn); err != nil {
			t.Fatal(err)
		}
	}
	// What the walks found with code of its own.
	found := map[*bytecode.Function]bool{}
	stop, walked := make(chan bool), make(chan int)
	walk := func() {
		p := &programSites{}
		listSites[struct{}](p, fn, 0)
		if len(p.fns) != 0 {
			var at, idx int
			eachSite[struct{}](p, fn, &at, &idx, func(f *bytecode.Function, _ int) { found[f] = true })
		}
	}
	go func() {
		for n := 1; ; n++ {
			walk()
			select {
			case <-stop:
				walk()
				walked <- n
				return
			default:
			}
		}
	}()
	// The second cycle has them frozen, once the aging has seen the first.
	regcomp.AwaitFreezing()
	runtime.GC()
	// A walk that looks into a function as it is frozen thaws it again, so
	// that a few may not be.
	frozen := 0
	for deadline := time.Now().Add(20 * time.Second); frozen < makers*9/10; time.Sleep(time.Millisecond) {
		frozen = 0
		for _, c := range fn.Constants {
			if c.Fn != nil && c.Fn.Frozen() {
				frozen++
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("%d of %d functions frozen after 20 s", frozen, makers)
		}
	}
	// step has both runtimes do their part at once.
	step := func(do func(g int) error) {
		t.Helper()
		var wg sync.WaitGroup
		var errs [2]error
		start := make(chan bool)
		for g := range rs {
			wg.Go(func() { <-start; errs[g] = do(g) })
		}
		close(start)
		wg.Wait()
		if err := errors.Join(errs[:]...); err != nil {
			t.Fatal(err)
		}
	}
	thawed := 0
	run := map[*bytecode.Function]bool{}
	for i := range makers {
		var made, again, arrow [2]Value
		var call [2]*bytecode.Function
		for g := range call {
			call[g] = compileForTest(t, fmt.Sprintf("makers[%d]()", i))
		}
		step(func(g int) (err error) {
			made[g], err = rs[g].Run(call[g])
			keepValue(t, rs[g], made[g])
			return err
		})
		inner := rs[0].objFn(made[0].object()).closure.fn
		if inner.Frozen() {
			thawed++
		}
		step(func(g int) (err error) {
			if g == 0 {
				arrow[0], err = rs[0].Call(made[0], Undefined, []Value{Int(5)})
				keepValue(t, rs[0], arrow[0])
			} else {
				again[1], err = rs[1].Run(call[1])
				keepValue(t, rs[1], again[1])
			}
			return err
		})
		var err error
		if arrow[1], err = rs[1].Call(again[1], Undefined, []Value{Int(6)}); err != nil {
			t.Fatal(err)
		}
		for g := range rs {
			if v, err := rs[g].Call(arrow[g], Undefined, nil); err != nil || v.Number() != float64(5+g+i) {
				t.Fatalf("runtime %d: function %d gave %v, %v, want %d", g, i, v, err, 5+g+i)
			}
		}
		if rs[1].objFn(made[1].object()).closure.fn != inner || rs[1].objFn(again[1].object()).closure.fn != inner {
			t.Errorf("function %d makes more than one Function for the function in it", i)
		}
		if rs[0].objFn(arrow[0].object()).closure.fn != rs[1].objFn(arrow[1].object()).closure.fn {
			t.Errorf("the function in function %d makes more than one Function for its arrow", i)
		}
		run[inner] = true
	}
	close(stop)
	n := <-walked
	if thawed < makers/2 {
		t.Errorf("only %d of %d functions were frozen as they were first called", thawed, makers)
	}
	for f := range found {
		if !run[f] {
			t.Errorf("a walk found %s with code, and no runtime has a closure of it", f.Text)
		}
	}
	if len(found) != makers {
		t.Errorf("the walks found %d functions with literals, want %d", len(found), makers)
	}
	t.Logf("%d walks; %d functions were frozen as they were first called", n, thawed)
}
