package vm

import (
	"fmt"
	"runtime"
	"testing"
	"time"
	"weak"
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
// that called it runs.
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
			var objs []weak.Pointer[Object]
			set := func(name string, f func(r *Runtime) Value) {
				r.global.setOwnRaw(r.atoms.intern(name), Obj(r.newNativeFunc(name, 0,
					func(r *Runtime, _ Value, _ []Value) (Value, error) { return f(r), nil })), propDefault)
			}
			set("kept", func(r *Runtime) Value {
				o := r.NewObject()
				o.setOwnRaw(r.atoms.intern("v"), Int32(1), propDefault)
				objs = append(objs, weak.Make(o))
				return Obj(o)
			})
			set("collect", func(r *Runtime) Value {
				e := gcEpoch.Load()
				runtime.GC()
				for end := time.Now().Add(10 * time.Second); gcEpoch.Load() == e && time.Now().Before(end); {
					time.Sleep(time.Millisecond)
				}
				return Undefined
			})
			set("left", func(r *Runtime) Value {
				n := 0
				for _, o := range objs {
					if o.Value() != nil {
						n++
					}
				}
				return Int32(int32(n))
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
		})
	}
}
