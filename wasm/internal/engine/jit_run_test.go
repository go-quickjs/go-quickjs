//go:build quickjs_jit && !android && !ios && ((amd64 && (linux || windows)) || (arm64 && (darwin || linux)))

package engine

import (
	"context"
	"errors"
	"fmt"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unsafe"

	"github.com/go-quickjs/go-quickjs/wasm/internal/module"
)

func init() { CheckRunsForTest() }

// writeOnce is what a compile on the spot does to the execs: it stops them,
// waits for those in cj's code, and lets them go.
func writeOnce(cj *codeJIT) {
	cj.mu.Lock()
	defer cj.mu.Unlock()
	cj.stopRuns()
	cj.startRuns()
}

// writer makes writes of cjs, one after the other, the first before it
// returns, until the function it returns is called.
func writer(cjs ...*codeJIT) (stop func()) {
	quit, done := make(chan struct{}), make(chan struct{})
	first := make(chan struct{})
	go func() {
		defer close(done)
		for n := 0; ; n++ {
			writeOnce(cjs[n%len(cjs)])
			if n == 0 {
				close(first)
			}
			select {
			case <-quit:
				return
			default:
				runtime.Gosched()
			}
		}
	}()
	<-first
	return func() { close(quit); <-done }
}

// within fails the test where f takes longer than any wait of the test's.
func within(t *testing.T, what string, f func()) {
	t.Helper()
	done := make(chan struct{})
	go func() { defer close(done); f() }()
	select {
	case <-done:
	case <-time.After(time.Minute):
		b := make([]byte, 1<<20)
		t.Fatalf("%s: not done after a minute\n%s", what, b[:runtime.Stack(b, true)])
	}
}

// noneIn fails where an exec's word is one of cjs' ids.
func noneIn(t *testing.T, cjs ...*codeJIT) {
	t.Helper()
	jitExecs.mu.Lock()
	defer jitExecs.mu.Unlock()
	for _, e := range jitExecs.list {
		for _, cj := range cjs {
			if e.run.in.Load() == cj.id {
				t.Fatalf("the exec of record %p is left in code %d", e.run, cj.id)
			}
		}
	}
}

// What every entry and exit reads of a Code is lines away from what a
// thread writes, and an exec's word from what another's thread does.
func TestJITRunWordsApart(t *testing.T) {
	t.Parallel()
	var cj codeJIT
	type field struct {
		name string
		at   uintptr
	}
	read := []field{{"stop", unsafe.Offsetof(cj.stop)}, {"left", unsafe.Offsetof(cj.left)}, {"catches", unsafe.Offsetof(cj.catches)},
		{"links", unsafe.Offsetof(cj.links)}, {"frames", unsafe.Offsetof(cj.frames)}, {"rframes", unsafe.Offsetof(cj.rframes)}}
	written := []field{{"osrThreshold", unsafe.Offsetof(cj.osrThreshold)}, {"mu", unsafe.Offsetof(cj.mu)}, {"gate", unsafe.Offsetof(cj.gate)}, {"waits", unsafe.Offsetof(cj.waits)}, {"raws", unsafe.Offsetof(cj.raws)},
		{"codeBytes", unsafe.Offsetof(cj.codeBytes)}, {"bg", unsafe.Offsetof(cj.bg)}, {"dropped", unsafe.Offsetof(cj.dropped)}, {"the end", unsafe.Sizeof(cj)}}
	for _, r := range read {
		if r.at < jitLineBytes {
			t.Errorf("%s is %d bytes from the Code's start", r.name, r.at)
		}
		for _, w := range written {
			if d := max(r.at, w.at) - min(r.at, w.at); d < jitLineBytes {
				t.Errorf("%s and %s are %d bytes apart", r.name, w.name, d)
			}
		}
	}
	for range 100 {
		run := execPool.New().(*exec).jit.run
		if at := uintptr(unsafe.Pointer(&run.in)); at%jitLineBytes != 0 || uintptr(unsafe.Pointer(&run.codes))-at < jitLineBytes || uintptr(unsafe.Pointer(&run.mu))-at < jitLineBytes {
			t.Fatalf("an exec's word at %#x, its record's lock at %p and chains at %p", at, &run.mu, &run.codes)
		}
	}
}

// An exec made while a writer has the execs stopped -- before it reads their
// words, or after -- does not get in until the writer is done, and does
// then; and a call that begins then returns what it should after.
func TestJITRunNewExec(t *testing.T) {
	t.Parallel()
	for _, after := range []bool{false, true} {
		code := budgetCode(t, manyWAT(2), NewJITBudget(0))
		inst := instantiateCode(t, code, hostH(func(context.Context, uint64) uint64 { return 0 }))
		if _, err := call(t, inst, "f1", 3); err != nil {
			t.Fatal(err)
		}
		cj := code.jit.Load()
		var stopped atomic.Bool
		in, called := make(chan bool, 1), make(chan error, 1)
		var x *exec
		start := func() {
			stopped.Store(true)
			x = execPool.New().(*exec)
			go func() {
				x.jit.run.enter(cj)
				in <- stopped.Load()
			}()
			go func() {
				res, err := Invoke(context.Background(), mustExport(inst, "f1"), []Val{{N: 9}})
				if err == nil && (res[0].N != fk(1, 9) || stopped.Load()) {
					err = fmt.Errorf("f1(9) = %d while the execs were stopped: %v", res[0].N, stopped.Load())
				}
				called <- err
			}()
		}
		cj.mu.Lock()
		if after {
			code.test.jit.walked = start
		} else {
			code.test.jit.stopped = start
		}
		cj.stopRuns()
		select {
		case <-in:
			t.Fatal("an exec entered while the execs were stopped")
		case err := <-called:
			t.Fatalf("a call returned while the execs were stopped: %v", err)
		case <-time.After(50 * time.Millisecond):
		}
		stopped.Store(false)
		cj.startRuns()
		code.test.jit.stopped, code.test.jit.walked = nil, nil
		cj.mu.Unlock()
		within(t, "entering once the writer is done", func() {
			if <-in {
				t.Error("an exec entered while the execs were stopped")
			}
			if err := <-called; err != nil {
				t.Error(err)
			}
		})
		// The next writer waits for the exec that got in, and has found it there
		// before the exec leaves.
		wrote, walked := make(chan struct{}), make(chan struct{})
		code.test.jit.walked = func() { close(walked) }
		go func() { writeOnce(cj); close(wrote) }()
		within(t, "a writer's look at the execs", func() { <-walked })
		select {
		case <-wrote:
			t.Fatal("a writer did not wait for the exec in the code")
		case <-time.After(50 * time.Millisecond):
		}
		x.jit.run.leave(cj)
		within(t, "a writer, its exec gone", func() { <-wrote })
		code.test.jit.walked = nil
		if len(cj.waits) != 0 || cap(cj.waits) == 0 || cj.waits[:1][0] != nil {
			t.Fatalf("the writer's list holds %d execs, %v", len(cj.waits), cj.waits[:cap(cj.waits)])
		}
	}
}

func mustExport(inst *Instance, name string) *Function {
	ext, ok := inst.Export(name)
	if !ok {
		panic("no export " + name)
	}
	return ext.Func
}

// A token left for a writer that is done, or none left since one was there,
// costs the next writer a reading of the word, not its wait.
func TestJITRunTokens(t *testing.T) {
	t.Parallel()
	code := budgetCode(t, manyWAT(1), NewJITBudget(0))
	cj := code.jit.Load()
	for range 200 {
		xs := []*exec{execPool.New().(*exec), execPool.New().(*exec), execPool.New().(*exec)}
		for _, x := range xs {
			x.jit.run.enter(cj)
		}
		cj.sayLeft()
		cj.sayLeft()
		var gone atomic.Int32
		wrote := make(chan int32)
		go func() {
			cj.mu.Lock()
			defer cj.mu.Unlock()
			cj.stopRuns()
			n := gone.Load()
			cj.startRuns()
			wrote <- n
		}()
		for _, x := range xs {
			go func() { gone.Add(1); x.jit.run.leave(cj) }()
		}
		within(t, "a writer", func() {
			if n := <-wrote; n != 3 {
				t.Errorf("the writer went on with %d of 3 execs gone", n)
			}
		})
	}
}

// In a test's binary a writer waits a bounded time for a token, and then
// says which exec is in the Code; where that has left, it goes on.
func TestJITRunWaitBound(t *testing.T) {
	t.Parallel()
	if c := runChecks; c == nil || c.bound <= 0 {
		t.Fatalf("the writers' wait is not bounded: %+v", c)
	}
	code := budgetCode(t, manyWAT(1), NewJITBudget(0))
	cj := code.jit.Load()
	x := execPool.New().(*exec)
	c := &runChecker{bound: time.Millisecond}
	await := func() (said any) {
		defer func() { said = recover() }()
		c.await(cj, x.jit.run)
		return nil
	}
	x.jit.run.enter(cj)
	want := fmt.Sprintf("wasm jit: code %d waited 1ms for exec %p, whose record %p still names it\n", cj.id, x, x.jit.run)
	if said, _ := await().(string); !strings.HasPrefix(said, want) {
		t.Errorf("a writer past its bound said %.200q, want %q", said, want)
	}
	x.jit.run.leave(cj)
	if said := await(); said != nil {
		t.Errorf("a writer past its bound, the exec gone, said %.200v", said)
	}
	runtime.KeepAlive(x)
}

// No exec is in a Code while a writer has the execs stopped, however an
// entry and the flag's setting fall, and neither waits for ever: of many
// writers in a row each gets its turn, and so does each entry beside them.
func TestJITRunExcludes(t *testing.T) {
	t.Parallel()
	cj := budgetCode(t, manyWAT(1), NewJITBudget(0)).jit.Load()
	const threads = 4
	// The writes end at a count, or after a time: where many of them wait
	// for a thread's turn of a processor, the count takes a hundred times
	// as long as where few do.
	writes, during := 50_000, 2*time.Second
	if raceDetector {
		// It finds what is not ordered in any two that meet.
		writes = 1000
	}
	// written is odd during a write; it is not atomic, so the race detector
	// finds an entry not ordered with the writes.
	var inside [threads]struct {
		n atomic.Int32
		_ [jitLineBytes]byte
	}
	var written, seen int
	var made atomic.Int64
	var done atomic.Bool
	var wg, writers sync.WaitGroup
	for g := range threads {
		wg.Go(func() {
			x := execPool.New().(*exec)
			sum := 0
			for !done.Load() {
				x.jit.run.enter(cj)
				inside[g].n.Store(1)
				sum += written & 1
				inside[g].n.Store(0)
				x.jit.run.leave(cj)
			}
			if sum != 0 {
				t.Errorf("thread %d was in the code during %d writes", g, sum)
			}
		})
	}
	begun := time.Now()
	for range 2 {
		writers.Go(func() {
			for n := 0; n < writes && time.Since(begun) < during; n++ {
				cj.mu.Lock()
				cj.stopRuns()
				written++
				for k := range inside {
					seen += int(inside[k].n.Load())
				}
				written++
				cj.startRuns()
				cj.mu.Unlock()
				made.Add(1)
			}
		})
	}
	within(t, "the writes", writers.Wait)
	done.Store(true)
	within(t, "the entries", wg.Wait)
	if seen != 0 || made.Load() == 0 || int64(written) != 2*made.Load() {
		t.Errorf("%d execs in the code as it was written, %d of %d writes", seen, written/2, made.Load())
	}
	t.Logf("%d writes in %v", made.Load(), time.Since(begun))
	noneIn(t, cj)
}

// Linking a function again waits for the pass that cleared its link, and
// where an exec in a Code would do it, the test's binary says so.
func TestJITRunRelinkWaits(t *testing.T) {
	t.Parallel()
	code := budgetCode(t, manyWAT(2), NewJITBudget(0))
	inst := instantiateCode(t, code, hostH(func(context.Context, uint64) uint64 { return 0 }))
	if _, err := call(t, inst, "f0", 3); err != nil {
		t.Fatal(err)
	}
	cj, idx := code.jit.Load(), mustExport(inst, "f0").Index
	cj.mu.Lock()
	cj.stopRuns()
	entry := atomic.SwapUintptr(&cj.links[idx], 0)
	linked := make(chan struct{})
	go func() { cj.relink(execPool.New().(*exec), idx, code.get(idx)); close(linked) }()
	select {
	case <-linked:
		t.Error("a function linked again while a pass runs")
	case <-time.After(50 * time.Millisecond):
	}
	if atomic.LoadUintptr(&cj.links[idx]) != 0 {
		t.Error("the link stored while a pass runs")
	}
	cj.startRuns()
	cj.mu.Unlock()
	within(t, "linking after the pass", func() { <-linked })
	if got := atomic.LoadUintptr(&cj.links[idx]); got != entry {
		t.Errorf("linked to %#x, want %#x", got, entry)
	}
	x := execPool.New().(*exec)
	x.jit.run.enter(cj)
	want := fmt.Sprintf("wasm jit: exec %p waits for a writer in code %d", x, cj.id)
	func() {
		defer func() {
			if said := recover(); said != want {
				t.Errorf("linking from inside the code said %v, want %q", said, want)
			}
		}()
		cj.relink(x, idx, code.get(idx))
	}()
	x.jit.run.leave(cj)
	// Its Code's cleanup drops every code.
	runtime.KeepAlive(inst)
}

// trapWAT traps in native code after a loop of n turns: which way k says.
// alloc makes n structs, whose pools the allocation stub fills from inside
// native code.
const trapWAT = `(module
  (import "env" "h" (func $h (param i32) (result i32)))
  (memory 1)
  (type $ft (func (param i32) (result i32)))
  (type $s (struct (field i32) (field (ref null $s))))
  (table 2 funcref)
  (func $spin (param $n i32) (result i32)
    (loop $l (br_if $l (local.tee $n (i32.sub (local.get $n) (i32.const 1)))))
    (local.get $n))
  (func (export "trap") (param $n i32) (param $k i32) (result i32)
    (drop (call $spin (local.get $n)))
    (if (i32.eq (local.get $k) (i32.const 0)) (then (unreachable)))
    (if (i32.eq (local.get $k) (i32.const 1)) (then (return (i32.div_u (i32.const 1) (call $spin (local.get $n))))))
    (if (i32.eq (local.get $k) (i32.const 2)) (then (return (i32.load (i32.const -4)))))
    (if (i32.eq (local.get $k) (i32.const 3)) (then (return (call_indirect (type $ft) (i32.const 1) (i32.const 1)))))
    (if (i32.eq (local.get $k) (i32.const 4)) (then (return (call_indirect (type $ft) (i32.const 1) (i32.const 7)))))
    (if (i32.eq (local.get $k) (i32.const 5)) (then (return (i32.div_s (i32.const 0x80000000) (i32.sub (call $spin (local.get $n)) (i32.const 1))))))
    (if (i32.eq (local.get $k) (i32.const 6)) (then (return (struct.get $s 0 (ref.null $s)))))
    (call $h (local.get $n)))
  (func (export "alloc") (param $n i32) (result i32) (local $r (ref null $s)) (local $c i32)
    (loop $l
      (local.set $r (struct.new $s (local.get $n) (local.get $r)))
      (br_if $l (local.tee $n (i32.sub (local.get $n) (i32.const 1)))))
    (loop $m
      (local.set $c (i32.add (local.get $c) (i32.const 1)))
      (br_if $m (i32.eqz (ref.is_null (local.tee $r (struct.get $s 1 (local.get $r)))))))
    (local.get $c)))`

// A trap native code takes leaves the Code, whatever it is of, with a writer
// waiting for the exec or not: each writer gets on, and the exec is left in
// no code.
func TestJITRunTraps(t *testing.T) {
	t.Parallel()
	code := budgetCode(t, trapWAT, NewJITBudget(0))
	want := []TrapCode{TrapUnreachable, TrapDivByZero, TrapMemOutOfBounds, TrapFuncSigMismatch, TrapTableOutOfBounds, TrapDivUnrepresentable, TrapNullDereference}
	cj := code.jit.Load()
	stop := writer(cj)
	var wg sync.WaitGroup
	for g := range 4 {
		inst := instantiateCode(t, code, hostH(func(_ context.Context, k uint64) uint64 { return k }))
		trap := mustExport(inst, "trap")
		wg.Go(func() {
			for i := range 400 {
				k := (i + g) % (len(want) + 1)
				res, err := Invoke(context.Background(), trap, []Val{{N: uint64(1 + i*5)}, {N: uint64(k)}})
				if k == len(want) {
					if err != nil || res[0].N != uint64(1+i*5) {
						t.Errorf("trap(%d, %d) = %v, %v", 1+i*5, k, res, err)
					}
					continue
				}
				var tr *Trap
				if !errors.As(err, &tr) || tr.Code != want[k] {
					t.Errorf("trap(%d, %d) = %v, %v; want trap %v", 1+i*5, k, res, err, want[k])
				}
			}
		})
	}
	within(t, "the traps", wg.Wait)
	within(t, "the writer", stop)
	noneIn(t, cj)
}

// A panic or runtime.Goexit that begins inside native code, in the
// allocation stub's Go, leaves the Code with the call it ends: a writer that
// waits for the exec gets on, and later calls and writers do.
func TestJITRunBrokenOffInside(t *testing.T) {
	t.Parallel()
	for _, b := range breaks {
		code := budgetCode(t, trapWAT, NewJITBudget(0))
		inst := instantiateCode(t, code, hostH(func(context.Context, uint64) uint64 { return 0 }))
		alloc, cj := mustExport(inst, "alloc"), code.jit.Load()
		run := func(want uint64) {
			t.Helper()
			if res, err := Invoke(context.Background(), alloc, []Val{{N: want}}); err != nil || res[0].N != want {
				t.Fatalf("%s: alloc(%d) = %v, %v", b.name, want, res, err)
			}
		}
		run(10)
		wrote := make(chan struct{})
		var hooked atomic.Bool
		code.test.jit.allocHook = func() {
			if hooked.Swap(true) {
				return
			}
			waiting := make(chan struct{})
			code.test.jit.walked = func() { close(waiting) }
			go func() { writeOnce(cj); close(wrote) }()
			<-waiting
			select {
			case <-wrote:
				t.Errorf("%s: a writer did not wait for the stub's Go", b.name)
			case <-time.After(20 * time.Millisecond):
			}
			b.do()
		}
		within(t, b.name, func() {
			if !brokenOff(func() { Invoke(context.Background(), alloc, []Val{{N: 5000}}) }) {
				t.Errorf("%s: the call returned", b.name)
			}
			<-wrote
		})
		if !hooked.Load() {
			t.Fatalf("%s: the allocation stub did not run", b.name)
		}
		code.test.jit.allocHook, code.test.jit.walked = nil, nil
		noneIn(t, cj)
		run(5000)
		within(t, b.name+": the next writer", func() { writeOnce(cj) })
	}
}

// A host function that native code calls runs outside the Code: a writer
// gets on while it runs, a call it makes back into the Code or into another
// enters and leaves on its own, and a panic, a runtime.Goexit or a trap out
// of it, through the levels of several Codes, leaves the execs in none.
func TestJITRunBrokenOffInHost(t *testing.T) {
	t.Parallel()
	const k = 3
	for _, b := range append(breaks, struct {
		name string
		do   func()
	}{"error", nil}) {
		tab := NewTable(module.FuncRef, nil, 2*k, 2*k, true, false, Null)
		insts, cjs := make([]*Instance, k), make([]*codeJIT, k)
		var breaking atomic.Bool
		boom := errors.New("broken off")
		h := NewHostFunction(module.CanonicalFunc(&module.FuncType{Params: []module.ValueType{module.I32}, Results: []module.ValueType{module.I32}}), "h",
			func(ctx context.Context, _ *Instance, args, results []Val) error {
				for i, inst := range insts {
					writeOnce(cjs[i])
					if res, err := Invoke(ctx, mustExport(inst, "f1"), []Val{{N: 6}}); err != nil || res[0].N != fk(1, 6) {
						t.Errorf("%s: f1(6) from the host = %v, %v", b.name, res, err)
					}
					writeOnce(cjs[i])
				}
				results[0] = Val{N: 0}
				if breaking.Load() {
					if b.do == nil {
						return boom
					}
					b.do()
				}
				return nil
			})
		for i := range insts {
			code := budgetCode(t, ringWAT(2, k, i), NewJITBudget(0))
			insts[i] = instantiateCode(t, code, Extern{Kind: module.ExternTable, Table: tab}, Extern{Kind: module.ExternFunc, Func: h})
			cjs[i] = code.jit.Load()
			for j, name := range []string{"chain", "chain2"} {
				tab.Elems[j*k+i] = FuncRef(mustExport(insts[i], name))
			}
		}
		const c = 2 * k
		chain := func() ([]Val, error) {
			return Invoke(context.Background(), mustExport(insts[0], "chain"), []Val{{N: c}})
		}
		whole := func() {
			t.Helper()
			if res, err := chain(); err != nil || res[0].N != 103*(c+1) {
				t.Fatalf("%s: chain(%d) = %v, %v; want %d", b.name, c, res, err, 103*(c+1))
			}
		}
		within(t, b.name, func() {
			whole()
			breaking.Store(true)
			stop := writer(cjs...)
			for range 50 {
				if b.do == nil {
					if _, err := chain(); !errors.Is(err, boom) {
						t.Errorf("chain = %v, want the host's error", err)
					}
				} else if !brokenOff(func() { chain() }) {
					t.Errorf("%s: the call returned", b.name)
				}
			}
			stop()
			noneIn(t, cjs...)
			breaking.Store(false)
			whole()
		})
	}
}

// runStressWAT is manyWAT's module of n functions with a tail call and a
// catch of its own: tail(k, x) tail-calls f k through the table, and
// catch(x) returns what the host threw at it, x+1, or x where it did not.
func runStressWAT(n int) string {
	return strings.Replace(manyWAT(n), "(memory 1)", `(tag $e (export "e") (param i32))
  (memory 1)
  (func (export "tail") (param $k i32) (param $x i32) (result i32)
    (return_call_indirect $t (type $ft) (local.get $x) (local.get $k)))
  (func (export "catch") (param $x i32) (result i32)
    (block $b (result i32)
      (try_table (result i32) (catch $e $b) (call $h (i32.add (i32.const 1000) (local.get $x))))))`, 1)
}

// Instances of two modules' code run on many goroutines, the budget they
// share room for a few functions, so that code is placed and dropped at
// every turn: by calls, a call back from the host into either module,
// exceptions the native frames catch, tail calls, traps and calls broken
// off, while modules are made and let go of beside them. Each call returns
// what it should, the checks of CheckRunsForTest hold, and no exec is left
// in either Code. Run with the race detector, and on arm64.
func TestJITRunStress(t *testing.T) {
	// Serial: steps the engine's clock, forces collections and counts the
	// code every budget dropped.
	const n = 12
	unit, tables := unitSize(t, n)
	b := NewJITBudget(2*tables + 6*unit)
	steppingClock(t)
	codes := []*Code{budgetCode(t, runStressWAT(n), b), budgetCode(t, runStressWAT(n), b)}
	for _, c := range codes {
		if len(c.jit.Load().links) == 0 {
			t.Fatal("no native code")
		}
	}
	turns := 1500
	if testing.Short() || raceDetector {
		turns = 200
	}
	threads := 8
	before := ReadJITStats().Dropped
	quit := make(chan struct{})
	var beside sync.WaitGroup
	beside.Go(func() {
		for i := 0; ; i++ {
			select {
			case <-quit:
				return
			default:
			}
			inst := instantiateCode(t, budgetCode(t, manyWAT(1), b), hostH(func(context.Context, uint64) uint64 { return 0 }))
			if res, err := Invoke(context.Background(), mustExport(inst, "f0"), []Val{{N: 4}}); err != nil || res[0].N != 16 {
				t.Errorf("a module made beside: f0(4) = %v, %v", res, err)
			}
			if i%8 == 0 {
				runtime.GC()
			}
		}
	})
	var wg sync.WaitGroup
	for g := range threads {
		insts := make([]*Instance, len(codes))
		for m := range insts {
			insts[m] = instantiateCode(t, codes[m], Extern{Kind: module.ExternFunc, Func: NewHostFunction(
				module.CanonicalFunc(&module.FuncType{Params: []module.ValueType{module.I32}, Results: []module.ValueType{module.I32}}), "h",
				func(ctx context.Context, _ *Instance, args, results []Val) error {
					x := args[0].N
					switch {
					case x == 9999:
						panic("broken off")
					case x == 9998:
						runtime.Goexit()
					case x >= 1000 && x%2 == 0:
						return &Exception{hdr: header{kind: ObjExn}, Tag: insts[m].Tags[0], Vals: []Val{{N: x - 999}}}
					case x >= 1000:
						results[0] = Val{N: x - 1000}
						return nil
					}
					// Back into the other module and this one.
					for _, in := range []*Instance{insts[1-m], insts[m]} {
						k := uint64(g) % n
						res, err := Invoke(ctx, mustExport(in, fmt.Sprintf("f%d", k)), []Val{{N: 3}})
						if err != nil || res[0].N != fk(k, 3) {
							t.Errorf("f%d(3) from the host = %v, %v", k, res, err)
						}
					}
					results[0] = Val{N: 7}
					return nil
				})})
		}
		wg.Go(func() {
			do := func(in *Instance, want uint64, name string, args ...uint64) {
				vals := make([]Val, len(args))
				for i, a := range args {
					vals[i] = Val{N: a}
				}
				if res, err := Invoke(context.Background(), mustExport(in, name), vals); err != nil || res[0].N != want {
					t.Errorf("thread %d: %s%v = %v, %v; want %d", g, name, args, res, err, want)
				}
			}
			for i := range turns {
				in, k, x := insts[i%2], uint64(g*5+i*7)%n, uint64(i%40)
				do(in, fk(k, x), fmt.Sprintf("f%d", k), x)
				do(in, fk(k, x), "tail", k, x)
				do(in, uint32of(20+7), "rec", 20)
				do(in, x+1-x%2, "catch", x)
				do(in, 1000+fk(k, x), "ind", k, x)
				if _, err := Invoke(context.Background(), mustExport(in, "tail"), []Val{{N: n + 1}, {N: x}}); err == nil {
					t.Errorf("thread %d: a call past the table's end did not trap", g)
				}
				if !brokenOff(func() { Invoke(context.Background(), mustExport(in, "catch"), []Val{{N: 8998 + uint64(i%2)}}) }) {
					t.Errorf("thread %d: a call broken off returned", g)
				}
			}
		})
	}
	within10 := time.AfterFunc(10*time.Minute, func() {
		b := make([]byte, 1<<20)
		panic(fmt.Sprintf("the stress hangs\n%s", b[:runtime.Stack(b, true)]))
	})
	wg.Wait()
	close(quit)
	beside.Wait()
	within10.Stop()
	if ReadJITStats().Dropped == before {
		t.Error("no code dropped")
	}
	for _, c := range codes {
		noneIn(t, c.jit.Load())
	}
}
