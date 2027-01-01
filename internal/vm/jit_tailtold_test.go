//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
	"github.com/go-quickjs/go-quickjs/internal/heap"
)

// Of what a function learns at the exit of a tail call, a built-in that it calls
// through call(), the collector is told: a minor collection, where the built-in is
// young, and the last step of a mark in steps, which passes by what a look ahead has
// found clean. Untold, the learning named the built-in still once it had died, and
// what came to lie in its place would have been taken for it.
func TestJITTailExitTellsOfItsLeaf(t *testing.T) {
	t.Parallel()
	for _, marking := range []bool{false, true} {
		t.Run(fmt.Sprintf("mark open %v", marking), func(t *testing.T) {
			t.Parallel()
			steps := heap.StepMode{}
			if marking {
				steps = heap.StepMode{On: true, Every: 1, Objects: 1 << 20, Hold: 1 << 20}
			}
			r := lookRuntime(t, true, steps)
			noGoCycles(t, r)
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
			run(`"use strict"; globalThis.tail = function (g, x) { return g.call(undefined, x) }
				for (let i = 0; i < 90; i++) tail(function (y) { return y }, i)`)
			// A built-in that nothing else has: Map.prototype.get once more.
			get := r.objFn(run(`Map.prototype.get`).Object())
			leafMade := func() Object {
				o := r.NewFunction("get", 1, get.native).Object()
				r.objFn(o).elemOp = get.elemOp
				return o
			}
			hold := func(o Object) {
				v := Undefined
				if o != 0 {
					v = Obj(o)
				}
				if err := r.SetProp(Obj(r.global), r.atoms.intern("held"), v); err != nil {
					t.Fatal(err)
				}
			}
			// Its reference inverted, which looks like none to a mark that reads the
			// goroutine's stack.
			var hidden uint64
			if marking {
				// Old before the mark is opened, and nobody's by then.
				func() { hold(leafMade()) }()
				r.heap.CollectMajor()
				func() { hidden = ^uint64(globalObject(r, "held")) }()
				hold(0)
			}
			s, cl := r.jit, r.objFn(run(`tail`).Object()).closure
			e, at := cl.jitReg, -1
			if e == nil || e.code == nil || e.life == nil || e.invalid {
				t.Fatal("the function has no code")
			}
			for pc := range cl.reg.rc.Code {
				if regAt(cl.reg.code, pc).Op() == bytecode.RCallMWT {
					at = pc
				}
			}
			if at < 0 {
				t.Fatal("the function has no call through call() in tail position")
			}
			if marking {
				for n := 0; s.look.done == 0 || s.look.done != s.majorTraceGen; n++ {
					if n == 1000 {
						t.Fatal("no look ahead ends")
					}
					r.heap.CollectMinor()
				}
			} else {
				r.heap.CollectMinor() // which forgets what the warm-up listed
				func() { hidden = ^uint64(leafMade()) }()
				if !r.heap.IsYoung(heap.Ref(^hidden)) {
					t.Fatal("the built-in is old: a test of nothing")
				}
			}
			if l := e.life; l.young != 0 || marking && l.clean != s.majorTraceGen {
				t.Fatalf("the learning is listed (%d), or not clean (%d, want %d): a test of nothing", l.young, l.clean, s.majorTraceGen)
			}
			r.jitRegTailExitSeen(cl, cl.reg, e, at, Obj(r.callFn), Obj(Object(^hidden)), 0)
			if l := e.life.viaLeaves; len(l) != 1 || l[0].obj != Object(^hidden) {
				t.Fatalf("the function has learned %v", l)
			}
			defer func() {
				if p := recover(); p != nil {
					r.heap.EndCollections()
					t.Errorf("the collection: %v", p)
				}
			}()
			if marking {
				r.heap.CollectMajor()
			} else {
				r.heap.CollectMinor()
			}
		})
	}
}
