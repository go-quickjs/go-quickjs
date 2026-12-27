package vm

import (
	"fmt"
	"runtime"
	"strings"
	"testing"
	"time"
)

// A function of more bindings than an instruction names registers has the
// rest past its temporaries (mov_far). What a loop keeps in them, a number, an
// object and an array, is there after a back edge that follows a collection,
// which clears the frame's stale temporaries (sweepStaleSlots): the sum had
// been NaN, its variable cleared with them, and the loop had ended early.
func TestFarRegistersOverCollections(t *testing.T) {
	// Serial: forces collections and waits for their count.
	if testing.Short() {
		t.Skip("compiles a function of 65,600 bindings")
	}
	heavy(t)
	var src strings.Builder
	src.WriteString("function big(p) {\n")
	for i := range 65600 {
		// Each is read, or it would have no register.
		fmt.Fprintf(&src, "var v%d = v%d + v%d + v%d + v%d;\n", i, i, i, i, i)
	}
	src.WriteString(`var sum = 0, o = { a: 5 }, list = [];
	for (var i = 0; i < p; i++) {
		sum += 1;
		if (i % 10000 === 0) { collect(); list.push(i); o = { a: o.a + 1 } }
	}
	return [sum, i, o.a, list.join("/"), v65599].join();
}
big(40000)`)
	fn := compileForTest(t, src.String())
	for _, native := range []bool{false, true} {
		if native && !jitBuilt {
			continue
		}
		r := newTestRuntime(t, Config{JIT: native})
		r.global.setOwnRaw(r.atoms.intern("collect"), Obj(r.newNativeFunc("collect", 0,
			func(r *Runtime, _ Value, _ []Value) (Value, error) {
				e := gcEpoch.Load()
				runtime.GC()
				for end := time.Now().Add(10 * time.Second); gcEpoch.Load() == e && time.Now().Before(end); {
					time.Sleep(time.Millisecond)
				}
				return Undefined, nil
			})), propDefault)
		v, err := r.Run(fn)
		if err != nil {
			t.Errorf("jit=%v: %v", native, err)
		} else if got, want := v.String().Go(), "40000,40000,9,0/10000/20000/30000,NaN"; got != want {
			t.Errorf("jit=%v: %s, want %s", native, got, want)
		}
		r.Close()
	}
}
