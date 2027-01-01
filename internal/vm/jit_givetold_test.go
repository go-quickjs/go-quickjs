//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"slices"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/heap"
	"github.com/go-quickjs/go-quickjs/internal/jit/abi"
)

// Native code gives a RegExp literal's object back to the literal's pool, once the
// call of exec it was made for is over, and the collector is told of the pool as it
// is where Go gives it back (jitRegExpPoolGive). Between the two the arguments are
// made, which may run steps of a mark: the look ahead then found the pool clean
// without the object, the last step passed the pool by, and the pool had the dead
// object for its next.
func TestJITRegExpGivenBackIsTold(t *testing.T) {
	t.Parallel()
	r := lookRuntime(t, true, heap.StepMode{On: true, Every: 1, Objects: 1, Hold: 1 << 20})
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
	run(`"use strict"; globalThis.blk = function (n, at) { let c = 0; for (let i = 0; i < n; i++) if (/a(b)/.test(i === at ? arg() : "xaby")) c++; return c }
		for (let i = 0; i < 60; i++) blk(100, i % 9 === 0 ? 50 : -1)`)
	s, cl := r.jit, r.objFn(run(`blk`).Object()).closure
	e := cl.jitReg
	if e == nil || e.code == nil || e.life == nil || e.invalid {
		t.Fatal("the function has no code")
	}
	var pool *abi.ObjectPool
	for _, l := range e.life.literals {
		if src := (*jitPoolSource)(l.pool.Source); src != nil && src.lit != nil {
			pool = l.pool
		}
	}
	if pool == nil || pool.Count < 2 {
		t.Fatalf("the literal has no pool, or an empty one: %+v", pool)
	}
	call, plain := compileForTest(t, `blk(100, 50)`), compileForTest(t, `blk(100, -1)`)
	steps := func(what string, until func() bool) {
		for n := 0; !until(); n++ {
			if n == 100000 || !r.heap.MarkOpen() && n != 0 {
				t.Fatalf("no step after which %s", what)
			}
			r.heap.CollectMinor()
		}
	}
	// within runs the loop, and until in the turn whose argument Go makes.
	within := func(what string, until func() bool) {
		native, ran := s.rxNative, false
		var had uint64
		during = func() {
			during, ran, had = func() {}, true, pool.Count
			if had == 0 || pool.Refs[had] != 0 {
				t.Fatalf("the pool, of %d objects, has had none taken", had)
			}
			steps(what, until)
			if pool.Count != had {
				t.Fatalf("the pool has %d objects after the collections, %d before", pool.Count, had)
			}
		}
		if _, err := r.Run(call); err != nil {
			t.Fatal(err)
		}
		if !ran || s.rxNative == native || pool.Count != had+1 {
			t.Fatalf("the argument was made: %v; native code ran %d patterns, and left the pool %d objects of %d", ran, s.rxNative-native, pool.Count, had+1)
		}
	}
	for tries := 0; ; tries++ {
		if tries == 50 {
			t.Fatal("no look ahead that comes to the function late enough")
		}
		r.heap.CollectMajor()
		steps("the mark is open", r.heap.MarkOpen)
		if e.majorTraceGen == s.majorTraceGen {
			t.Fatal("the mark has been at the code as it was opened")
		}
		within("the mark has been at the code", func() bool { return e.majorTraceGen == s.majorTraceGen })
		steps("the look ahead has begun", func() bool { return len(s.look.units) != 0 })
		mine := func(u jitUnit) bool { return u.key == e.key && u.of == unitCode }
		if slices.ContainsFunc(s.look.units, mine) {
			within("the look ahead is over", func() bool { return s.look.done == s.majorTraceGen })
			if e.clean != s.majorTraceGen {
				t.Fatal("the look ahead has found something in the code: a test of nothing")
			}
			break
		}
	}
	defer func() {
		if p := recover(); p != nil {
			r.heap.EndCollections()
			t.Errorf("the collection: %v", p)
		}
	}()
	r.heap.CollectMajor()
	if v, err := r.Run(plain); err != nil || v != Int(100) {
		t.Errorf("100 runs after the mark: %v, %v", v, err)
	}
}
