package vm

import (
	"fmt"
	"strings"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/heap"
)

// TestFarRegistersOverCollections: a function of more bindings than an
// instruction names registers has the rest past its temporaries (mov_far).
// What a loop keeps in them, numbers and objects, is there after a back edge
// that follows a collection, which clears the frame's stale temporaries
// (sweepStaleSlots), and after the memory limit's measure has let go of its
// dead registers. The sum had been NaN, its variable cleared with them.
func TestFarRegistersOverCollections(t *testing.T) {
	t.Parallel()
	if testing.Short() {
		t.Skip("compiles a function of 65,600 bindings")
	}
	heavy(t)
	var src strings.Builder
	src.WriteString("function big(p) {\n")
	for i := range 65600 {
		fmt.Fprintf(&src, "var v%d = v%d + v%d + v%d + v%d;\n", i, i, i, i, i)
	}
	src.WriteString(`var sum = 0, o = { a: 5 }, list = [];
		for (var i = 0; i < p; i++) {
			sum += i;
			list.push({ i: i });
			letGo();
			for (var j = 0; j < 2; j++) o = { a: o.a + j };
		}
		return [sum, i, j, o.a, list.length, list[p - 1].i].join();
	}
	big(6) + ';' + big(6)`)
	fn := compileForTest(t, src.String())
	for _, m := range stressModes {
		for _, stress := range []heap.Stress{heap.StressMinor, heap.StressMajor} {
			r := newTestRuntime(t, m.cfg(Config{}))
			if m.made != nil {
				m.made(r)
			}
			r.objSetOwnRaw(r.global, r.atoms.intern("letGo"), Obj(r.newNativeFunc("letGo", 0,
				func(r *Runtime, _ Value, _ []Value) (Value, error) { r.letGoOfDeadRegisters(); return Undefined, nil })), propDefault)
			r.heap.SetChecks(heap.Checks{Stress: stress, VerifyHeap: true})
			v, err := r.Run(fn)
			if err != nil {
				t.Fatalf("%s, stress %d: %v", m.name, stress, err)
			}
			if got, want := r.strGo(v.String()), "15,6,2,11,6,5;15,6,2,11,6,5"; got != want {
				t.Errorf("%s, stress %d: %s, want %s", m.name, stress, got, want)
			}
		}
	}
}

// TestFarRegistersInALongLoop is the same of a loop that runs for long
// enough to be compiled, a collection asked for every ten thousand turns: the
// loop had ended early.
func TestFarRegistersInALongLoop(t *testing.T) {
	t.Parallel()
	if testing.Short() {
		t.Skip("compiles a function of 65,600 bindings")
	}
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
		r.objSetOwnRaw(r.global, r.atoms.intern("collect"), Obj(r.newNativeFunc("collect", 0,
			func(r *Runtime, _ Value, _ []Value) (Value, error) {
				r.heap.RequestMajorGC()
				return Undefined, nil
			})), propDefault)
		v, err := r.Run(fn)
		if err != nil {
			t.Errorf("jit=%v: %v", native, err)
		} else if got, want := r.strGo(v.String()), "40000,40000,9,0/10000/20000/30000,NaN"; got != want {
			t.Errorf("jit=%v: %s, want %s", native, got, want)
		}
		if n := r.heap.MemoryStats().MajorGCs; n < 4 {
			t.Errorf("jit=%v: %d major collections, want the 4 asked for", native, n)
		}
		r.Close()
	}
}
