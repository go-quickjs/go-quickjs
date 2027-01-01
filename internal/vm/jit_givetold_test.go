//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"slices"
	"strings"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/heap"
	"github.com/go-quickjs/go-quickjs/internal/jit/abi"
)

// Native code that gives something back to the pool it was taken from tells the
// collector of the pool, as Go does, unless the mark has it anyway. Between the two
// script runs, and steps of a mark with it: the look ahead then found the pool clean
// without what was out, the last step passed the pool by, and the pool had what is dead
// for its next.
//
// It takes two such calls in one mark: what is given back has to be out as the mark
// comes to the pool, and again as the look ahead does.
type giveBackCase struct {
	// src defines loop(n, at), whose turn at calls arg in the function fn between the
	// taking and the giving back.
	src, fn string
	pool    func(e *jitRegEntry) *abi.ObjectPool
	// ran counts how often native code gave back, or 0 where nothing does.
	ran func(s *jitState) uint64
	// plant leaves both calls out, and has the pool without what was given back until
	// the look ahead is over: nobody is told of that, and the check has to see it.
	plant bool
}

func testGivenBackIsTold(t *testing.T, c giveBackCase) {
	r := lookRuntime(t, true, heap.StepMode{On: true, Every: 2, Objects: 1, Hold: 1 << 20})
	noGoCycles(t, r)
	// Without QJS_JIT_STRESS's budget: a check that comes while fn runs has Go make
	// its frame, which may keep its cells (jitCellsHeld): they are not given back.
	r.jitStress = jitStressConfig{}
	r.SetJITBackground(false)
	r.SetJITWarmUp(1, 1)
	run := func(src string) Value {
		t.Helper()
		v, err := r.Run(compileForTest(t, src))
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
	during := func() {}
	arg := r.NewFunction("arg", 0, func(*Runtime, Value, []Value) (Value, error) {
		during()
		return Str(r.newString("xaby")), nil
	})
	if err := r.SetProp(Obj(r.global), r.atoms.intern("arg"), arg); err != nil {
		t.Fatal(err)
	}
	run(`"use strict"; ` + c.src + `; for (let i = 0; i < 60; i++) loop(100, i % 9 === 0 ? 50 : -1)`)
	s := r.jit
	e := r.objFn(run(c.fn).Object()).closure.jitReg
	if e == nil || e.code == nil || e.life == nil || e.invalid {
		t.Fatalf("%s has no code", c.fn)
	}
	pool := c.pool(e)
	if pool == nil {
		t.Fatalf("%s's code has no pool", c.fn)
	}
	call, plain := compileForTest(t, `loop(100, 50)`), compileForTest(t, `loop(100, -1)`)
	want, err := r.Run(plain)
	if err != nil {
		t.Fatal(err)
	}
	steps := func(what string, until func() bool) {
		for n := 0; !until(); n++ {
			if n == 100000 || !r.heap.MarkOpen() && n != 0 {
				t.Fatalf("no step after which %s", what)
			}
			r.heap.CollectMinor()
		}
	}
	// within runs the loop, and do in the turn that calls Go.
	within := func(do func()) {
		t.Helper()
		native, ran := c.ran(s), false
		var had uint64
		during = func() {
			during, ran = func() {}, true
			do()
			had = pool.Count
		}
		if _, err := r.Run(call); err != nil {
			t.Fatal(err)
		}
		if !ran || c.ran(s) == native && native != 0 || pool.Count != had+1 {
			t.Fatalf("Go was called: %v; native code gave back %d times, and left the pool %d of %d", ran, c.ran(s)-native, pool.Count, had+1)
		}
	}
	// last is what the pool gives next, inverted, which looks like nothing to a mark
	// that reads the goroutine's stack.
	last := func() uint64 {
		at := pool.Count - 1
		if pool.Cells != 0 {
			return ^uint64(*(*upvalue)(pool.Objects[at]))
		}
		return ^uint64(pool.Refs[at])
	}
	for tries := 0; ; tries++ {
		if tries == 50 {
			t.Fatal("no look ahead that comes to the function late enough")
		}
		r.heap.CollectMajor()
		within(func() {}) // which fills the pool
		within(func() {
			// What is out is old after this, and what is in the pool too, or gone.
			r.heap.CollectMinor()
		})
		old := last()
		if r.heap.MarkOpen() || r.heap.IsYoung(heap.Ref(^old)) {
			t.Fatal("a mark is open, or what was given back is young: a test of nothing")
		}
		steps("the mark is open", r.heap.MarkOpen)
		if e.majorTraceGen == s.majorTraceGen {
			t.Fatal("the mark has been at the code as it was opened")
		}
		had := pool.Count
		if c.plant {
			pool.Count = 0
		}
		first := within
		if c.plant {
			first = func(do func()) { do() }
		}
		first(func() {
			steps("the mark has been at the code", func() bool { return e.majorTraceGen == s.majorTraceGen })
		})
		steps("the look ahead has begun", func() bool { return len(s.look.units) != 0 })
		if slices.ContainsFunc(s.look.units, func(u jitUnit) bool { return u.key == e.key && u.of == unitCode }) {
			over := func() { steps("the look ahead is over", func() bool { return s.look.done == s.majorTraceGen }) }
			if c.plant {
				over()
				pool.Count = had
			} else {
				within(over)
			}
			if e.clean != s.majorTraceGen {
				t.Fatal("the look ahead has found something in the code: a test of nothing")
			}
			if last() != old {
				t.Fatal("the pool has something else than what was out: a test of nothing")
			}
			break
		}
	}
	defer func() {
		p := recover()
		if p != nil {
			r.heap.EndCollections()
		}
		if s, _ := p.(string); c.plant != strings.Contains(s, "a mark in steps has not reached") || p != nil && !c.plant {
			t.Errorf("the collection: %v", p)
		}
	}()
	r.heap.CollectMajor()
	if v, err := r.Run(plain); err != nil || v != want {
		t.Errorf("after the mark: %v, %v, want %v", v, err, want)
	}
}

// A RegExp literal's object, once the call of test it was made for is over: Go gives
// it back by jitRegExpPoolGive.
func TestJITRegExpGivenBackIsTold(t *testing.T) {
	t.Parallel()
	testGivenBackIsTold(t, giveBackCase{
		src: `globalThis.loop = function (n, at) { let c = 0; for (let i = 0; i < n; i++) if (/a(b)/.test(i === at ? arg() : "xaby")) c++; return c }`,
		fn:  "loop",
		pool: func(e *jitRegEntry) *abi.ObjectPool {
			for _, l := range e.life.literals {
				if src := (*jitPoolSource)(l.pool.Source); src != nil && src.lit != nil {
					return l.pool
				}
			}
			return nil
		},
		ran: func(s *jitState) uint64 { return s.rxNative },
	})
}

// cellsBackCase is a function's block of cells for its captured variables, as it
// returns having made no closure of them (ssa.Func's CellsBack). Nobody is told of the
// pool, and need not be: while a block is out, each minor collection finds it by the
// level that has it, and an open mark is given what that finds (heap.Visitor's Notes).
// A step comes after a minor collection.
var cellsBackCase = giveBackCase{
	src: `globalThis.kept = []; globalThis.one = function (i, at) { let s = i; if (i < 0) kept.push(() => ++s); if (i === at) arg(); s += 2; return s }
		globalThis.loop = function (n, at) { let c = 0; for (let i = 0; i < n; i++) c += one(i, at); return c }`,
	fn:   "one",
	pool: func(e *jitRegEntry) *abi.ObjectPool { return e.life.cellsPool },
	ran:  func(*jitState) uint64 { return 0 },
}

func TestJITCellsGivenBackAreReached(t *testing.T) {
	t.Parallel()
	testGivenBackIsTold(t, cellsBackCase)
}

// The check of a mark in steps finds what a pool was given untold, though it is one
// that a mark drains: the check's own marking had drained it before it looked.
func TestStepsCheckSeesWhatAPoolHas(t *testing.T) {
	t.Parallel()
	c := cellsBackCase
	c.plant = true
	testGivenBackIsTold(t, c)
}
