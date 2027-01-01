package vm

import (
	"testing"
	"unsafe"

	"github.com/go-quickjs/go-quickjs/internal/heap"
)

// TestArraySizes verifies the engine-heap header sizes for arrays and exotic
// objects and that JS arrays carry objHasExt without objHasData.
func TestArraySizes(t *testing.T) {
	t.Parallel()
	if unsafe.Sizeof(uintptr(0)) != 8 {
		t.Skip("the sizes are a 64-bit platform's")
	}
	for _, c := range []struct {
		name       string
		size, want uintptr
	}{
		{"ObjectHeader", unsafe.Sizeof(heap.ObjectHeader{}), heap.ObjectHdrSize},
		{"ArrayHeader", unsafe.Sizeof(heap.ArrayHeader{}), heap.ArrayHdrSize},
		{"ExoticHeader", unsafe.Sizeof(heap.ExoticHeader{}), heap.ExoticHdrSize},
		{"FunctionHeader", unsafe.Sizeof(heap.FunctionHeader{}), heap.FunctionHdrSize},
	} {
		if c.size != c.want {
			t.Errorf("%s is %d bytes, want %d", c.name, c.size, c.want)
		}
	}
	r := newTestRuntime(t, Config{})
	defer r.Close()
	v, err := r.Run(compileForTest(t, `[1, 2, 3]`))
	if err != nil {
		t.Fatal(err)
	}
	if a := v.Object(); r.objFlags(a)&objHasExt == 0 || r.objFlags(a)&objHasData != 0 || r.objData(a) != nil {
		t.Errorf("an array's flags %#x: want side fields with no data", r.objFlags(a))
	}
}
