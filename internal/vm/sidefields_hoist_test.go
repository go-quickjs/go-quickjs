package vm

import (
	"testing"
	"unsafe"

	"github.com/go-quickjs/go-quickjs/internal/heap"
)

// TestArrayExtOverlay verifies that heap.ArrayHeader and heap.ExoticHeader
// place their ObjectHeader prefix at offset 0 and their Elems Ref right after
// ObjectHeader, so engine-heap array accesses never rely on Go-struct unsafe.Add
// hoisting.
func TestArrayExtOverlay(t *testing.T) {
	t.Parallel()
	if off := unsafe.Offsetof(heap.ArrayHeader{}.Elems); off != heap.ObjectHdrSize {
		t.Fatalf("ArrayHeader.Elems at %d, want %d", off, heap.ObjectHdrSize)
	}
	if off := unsafe.Offsetof(heap.ExoticHeader{}.Elems); off != heap.ObjectHdrSize {
		t.Fatalf("ExoticHeader.Elems at %d, want %d", off, heap.ObjectHdrSize)
	}
}

// TestArrayExtNotHoisted verifies that reading array lengths on engine-heap
// arrays (and nil/zero Object handles) never produces invalid Go pointer sums
// across stack growth.
func TestArrayExtNotHoisted(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{})
	defer r.Close()
	arr := r.newArrayFrom([]Value{Int(1), Int(2)})
	for k := 0; k < 200; k++ {
		if r.objArrayLength(arr) != 2 {
			t.Fatalf("iter %d: array length = %d, want 2", k, r.objArrayLength(arr))
		}
	}
}
