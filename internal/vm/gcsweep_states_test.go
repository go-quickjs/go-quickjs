package vm

import (
	"fmt"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/go-quickjs/go-quickjs/internal/heap"
)

// endedStatesSrc's down recurses n levels, each a call of a closure of its
// own that captures an object of the level's, kept()'s, and leaves an
// instruction to Go, the delete; run then loops until the back edges' budget
// has run out after each collection.
const endedStatesSrc = `
function down(n, keep) {
	var o = keep ? kept() : { v: 1 };
	return (function () { var x = { a: o.v }; delete x.a; return n === 0 ? o.v : down(n - 1, keep) + o.v })();
}
function spin(n) { var s = 0; for (var i = 0; i < n; i++) s = (s + i) & 0xffff; return s }
function run(n, keep) {
	var s = down(n, keep);
	for (var i = 0; keep && i < 2; i++) { collect(); s += spin(400000) }
	if (keep) { collect(); return left() }
	return s;
}
`

// A recursion that has returned keeps none of its levels' closures: the
// states its frames left instructions to Go with (nativeTop) are let go of
// once the collector has run, with the stack's stale slots, while the loop
// that called it runs. Nor does a word an earlier call left in a slot of a frame
// that is still there, from the second collection on
// (TestWaitingFramesKeepNothing), but for one that names one of the thousand by
// chance, in some 3 of 100 runs. What a collection on another goroutine's stack
// leaves alive is held by something of the engine's. What a state holds is the
// closure's Go memory, which that collector does not read: the states are looked
// at themselves (endedStatesLetGo).
func TestSweepLetsEndedStatesGo(t *testing.T) {
	// Serial: forces collections and waits for their count.
	const levels = 1000
	for _, native := range []bool{false, true} {
		if native && !jitBuilt {
			continue
		}
		t.Run(fmt.Sprintf("jit=%v", native), func(t *testing.T) {
			// Serial: as the test.
			r := newTestRuntime(t, Config{JIT: native})
			defer r.Close()
			var objs []*heapWeakObj
			set := func(name string, f func(r *Runtime) Value) {
				r.objSetOwnRaw(r.global, r.atoms.intern(name), Obj(r.newNativeFunc(name, 0,
					func(r *Runtime, _ Value, _ []Value) (Value, error) { return f(r), nil })), propDefault)
			}
			set("kept", func(r *Runtime) Value {
				o := r.NewObject()
				r.objSetOwnRaw(o, r.atoms.intern("v"), Int32(1), propDefault)
				objs = append(objs, watchObject(r, o))
				return Obj(o)
			})
			set("collect", func(r *Runtime) Value {
				e := gcEpoch.Load()
				runtime.GC()
				for end := time.Now().Add(10 * time.Second); gcEpoch.Load() == e && time.Now().Before(end); {
					time.Sleep(time.Millisecond)
				}
				r.Heap().CollectMajor()
				return Undefined
			})
			left := func() (n int) {
				for _, o := range objs {
					if o.alive() {
						n++
					}
				}
				return n
			}
			byChance, states := 0, 0
			set("left", func(r *Runtime) Value {
				for _, n := range r.nativeCtxs {
					for d := int(n.depth); d < len(n.states); d++ {
						if s := n.states[d]; s != nil && s.cl != nil {
							states++
						}
					}
				}
				if byChance = left(); byChance != 0 {
					collectApart(r)
				}
				return Int32(int32(left()))
			})
			if _, err := r.Run(compileForTest(t, endedStatesSrc)); err != nil {
				t.Fatal(err)
			}
			v, err := r.Run(compileForTest(t, fmt.Sprintf(`(function () {
				for (var i = 0; i < 50; i++) run(3, false);
				return run(%d, true);
			})()`, levels-1)))
			if err != nil {
				t.Fatal(err)
			}
			if len(objs) != levels {
				t.Fatalf("%d levels made an object, want %d", len(objs), levels)
			}
			if n := v.Number(); n != 0 {
				t.Errorf("%v of %d levels' objects are alive after a recursion that has returned and a loop with collections", n, levels)
			}
			if states > 3 { // but what the loop's last calls left
				t.Errorf("the states of %d frames that have returned hold their closures", states)
			}
			if byChance > 3 {
				t.Errorf("words of the goroutine's stack keep %d of %d levels' objects at the second collection after, want 3 at most", byChance, levels)
			}
		})
	}
}

// TestWaitingFramesKeepNothing has a script drop a few hundred objects, with
// what is behind them, and then wait in a loop of its own, in the program's
// code or in calls. From the second collection on, no word an earlier call left
// in a slot of one of the frames keeps any of the objects, which it would with
// all they reach until the frame returned (docs/engine-heap-design.md, "The
// goroutine's stack", Chance). Of those that deep's 301 calls made each in a
// frame of its own, a fault of the kind keeps one a frame, and chance one or
// two in some 7 of 100 runs: such a slot has what Go's allocator left there,
// say, an address where the payload of a closure came to lie later.
//
// A slot nobody writes can also have a reference that another goroutine left on
// that memory, and a runtime which runs the same program numbers its objects
// alike: this test's own runs beside each other. One that names each's array
// keeps all 300 of its objects, and names it again in every run on this
// goroutine. So a case that keeps too many runs again with its objects elsewhere
// in the heap, where such a word names others; what a call of the program's own
// left is there again.
func TestWaitingFramesKeepNothing(t *testing.T) {
	t.Parallel()
	const src = `
		function drop(n) {
			var s = 0;
			for (var i = 0; i < n; i++) { var o = kept(); o.big = new Array(500).fill(i); s += o.v }
			return s;
		}
		function deep(n) {
			var o = kept();
			return (function () { var x = { a: o.v }; delete x.a; return n === 0 ? o.v : deep(n - 1) + o.v })();
		}
		function each(n) {
			return Array.from({ length: n }, () => { var o = kept(); o.big = [o.v]; return o }).map(o => o.v)
				.sort((a, b) => a - b).length;
		}
		function wait() { collects(true); for (var i = 0, s = 0; i < 30000; i++) s = (s + i) & 0xffff; collects(false); left(); return s }
		`
	var tests []string
	for _, drop := range []string{"drop(300)", "deep(300)", "each(300)"} {
		for _, wait := range []string{"wait()", "(function f(n) { return n ? f(n - 1) + 1 : wait() })(3)"} {
			tests = append(tests, drop+"; "+wait)
		}
	}
	for _, jit := range []bool{false, true} {
		if jit && !jitBuilt {
			continue
		}
		for _, test := range tests {
			t.Run(fmt.Sprintf("jit=%v/%s", jit, test), func(t *testing.T) {
				t.Parallel()
				most := 0
				if strings.HasPrefix(test, "deep") {
					most = 3
				}
				var tries []int
				for len(tries) < 3 {
					kept := keptByWaitingFrames(t, jit, src+test, 5000*len(tries))
					tries = append(tries, kept)
					if kept <= most {
						if len(tries) > 1 || kept != 0 {
							t.Logf("words of the frames that wait keep %d objects", tries)
						}
						return
					}
				}
				t.Errorf("words of the frames that wait keep %d objects, the last two with others before them, want %d at most", tries, most)
			})
		}
	}
}

// keptByWaitingFrames runs src for TestWaitingFramesKeepNothing, after before
// objects that stay, and returns how
// many of its objects are alive while it waits that nothing but the words of its
// frames keeps. What the value stack still has is not counted: a collection on
// another goroutine's stack finds that too.
func keptByWaitingFrames(t *testing.T, jit bool, src string, before int) (kept int) {
	t.Helper()
	r := newTestRuntime(t, Config{JIT: jit})
	if !r.heap.ScansStack() {
		t.Skip("no word of the stack is read")
	}
	var objs []*heapWeakObj
	set := func(name string, f func(r *Runtime, args []Value) Value) {
		r.objSetOwnRaw(r.global, r.atoms.intern(name), Obj(r.newNativeFunc(name, 0,
			func(r *Runtime, _ Value, args []Value) (Value, error) { return f(r, args), nil })), propDefault)
	}
	set("kept", func(r *Runtime, _ []Value) Value {
		o := r.NewObject()
		r.objSetOwnRaw(o, r.atoms.intern("v"), Int32(1), propDefault)
		objs = append(objs, watchObject(r, o))
		return Obj(o)
	})
	var at uint64
	majors := func() uint64 { return uint64(r.heap.MemoryStats().MajorGCs) }
	set("collects", func(r *Runtime, args []Value) Value {
		checks := heapChecksDefault
		checks.Poison = true
		if args[0] == True {
			at = majors()
			checks.Stress, checks.Every = heap.StressMajor, 3000
		}
		r.heap.SetChecks(checks)
		return Undefined
	})
	alive := func() (n int) {
		for _, o := range objs {
			if o.alive() {
				n++
			}
		}
		return n
	}
	waited := false
	set("left", func(r *Runtime, _ []Value) Value {
		if waited {
			return Undefined
		}
		waited = true
		if n := majors() - at; n < 5 {
			t.Errorf("%d collections in the loop, want 5 and more", n)
		}
		n := alive()
		collectApart(r)
		kept = n - alive()
		return Undefined
	})
	src = fmt.Sprintf("var others = []; for (let i = 0; i < %d; i++) others.push({});", before) + src
	if _, err := r.Run(compileForTest(t, src)); err != nil {
		t.Fatal(err)
	}
	if !waited || len(objs) < 300 {
		t.Fatalf("waited %v, %d objects", waited, len(objs))
	}
	return kept
}
