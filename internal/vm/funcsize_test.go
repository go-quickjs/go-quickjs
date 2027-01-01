package vm

import (
	"testing"
	"unsafe"

	"github.com/go-quickjs/go-quickjs/internal/heap"
)

// TestClosureSizes pins what a function takes on a 64-bit platform: its
// object's header in the engine's heap, and Go's allocation where it has data
// of its own (ownFunc), in the size class of 128 bytes. A field that moves it
// into the next class fails here.
func TestClosureSizes(t *testing.T) {
	t.Parallel()
	if unsafe.Sizeof(uintptr(0)) != 8 {
		t.Skip("the sizes are a 64-bit platform's")
	}
	for _, c := range []struct {
		name      string
		size, max uintptr
	}{
		{"FunctionHeader", unsafe.Sizeof(heap.FunctionHeader{}), heap.FunctionHdrSize},
		{"funcExtra", unsafe.Sizeof(funcExtra{}), 24},
		{"funcRare", unsafe.Sizeof(funcRare{}), 80},
		{"boundExtra", unsafe.Sizeof(boundExtra{}), 112},
		{"funcData", unsafe.Sizeof(funcData{}), 96},
		{"closure", unsafe.Sizeof(closure{}), 48},
		{"ownFunc", unsafe.Sizeof(ownFunc{}), 128},
	} {
		if c.size > c.max {
			t.Errorf("%s is %d bytes, past %d", c.name, c.size, c.max)
		}
	}
}

// TestPromiseSizes pins what a promise takes of Go's heap in blocks of its own, by the
// size classes of the allocator there: a program has them by the hundred thousand, a job
// at each settled then and await.
func TestPromiseSizes(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name       string
		size       uintptr
		on64, on32 uintptr
	}{
		{"job", unsafe.Sizeof(job{}), 80, 64},
		{"reaction", unsafe.Sizeof(reaction{}), 48, 48},
		{"promiseData", unsafe.Sizeof(promiseData{}), 48, 48},
		{"combinatorState", unsafe.Sizeof(combinatorState{}), 128, 80},
	} {
		most := c.on64
		if unsafe.Sizeof(uintptr(0)) != 8 {
			most = c.on32
		}
		if c.size > most {
			t.Errorf("%s is %d bytes, past %d", c.name, c.size, most)
		}
	}
}

// An arrow made inside a method shares the method's class part, which
// says its super, rather than making one at each (funcData's classPart).
func TestArrowSharesClassPart(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{})
	defer r.Close()
	if _, err := r.Run(compileForTest(t, `class A { m() { return () => super.toString === Object.prototype.toString } }
		var m = A.prototype.m, f = new A().m()`)); err != nil {
		t.Fatal(err)
	}
	m := r.objFn(r.objGetOwn(r.global, r.atoms.intern("m")).value().Object())
	f := r.objFn(r.objGetOwn(r.global, r.atoms.intern("f")).value().Object())
	if m.cls == nil || f.cls != m.cls {
		t.Error("an arrow made in a method has a class part of its own")
	}
	if v, err := r.Run(compileForTest(t, `f()`)); err != nil || !r.Truthy(v) {
		t.Errorf("the arrow's super: %v, %v", v, err)
	}
}

// TestGeneratorSizes verifies the size of the generator state struct on
// 64-bit platforms.
func TestGeneratorSizes(t *testing.T) {
	t.Parallel()
	if unsafe.Sizeof(uintptr(0)) != 8 {
		t.Skip("the sizes are a 64-bit platform's")
	}
	if n := unsafe.Sizeof(generator{}); n != 88 {
		t.Errorf("a generator's state is %d bytes, want 88", n)
	}
}
