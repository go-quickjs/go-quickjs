//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"testing"
	"unsafe"

	"github.com/go-quickjs/go-quickjs/internal/jit/ssa"
)

// TestJITLeafWritesSaid fails for a leaf the VM may hand to native code of
// which it does not say what its call writes (jitLeafWrites): each
// frameless application there is, and each function of a new realm that has
// one or that the compiler takes for a leaf by itself. An unsaid leaf
// counts as one that writes anything, right but slower; one said to write
// nothing that does has native code read a value from a cell it has left.
func TestJITLeafWritesSaid(t *testing.T) {
	t.Parallel()
	for op := uint8(1); op < elemLeafEnd; op++ {
		if jitLeafWrites(op) == ssa.LeafWritesUnsaid {
			t.Errorf("leaf %d: nothing says what its call writes", op)
		}
	}
	if w := jitLeafWrites(elemLeafEnd); w != ssa.LeafWritesUnsaid {
		t.Errorf("no leaf: said to write %d", w)
	}
	r := jitRuntimeForTest(t, Config{JIT: true})
	fb := &jitFeedback{r: r}
	fns := append([]*Object{r.strReplaceFn, r.strReplaceAllFn, r.strMatchFn, r.strSplitFn, r.strSearchFn, r.arrJoinFn, r.regexpExecFn, r.regexpTestFn}, r.leafFns...)
	if len(fns) < 60 {
		t.Errorf("%d leaves in a realm, want 60 and more", len(fns))
	}
	want := map[uint8]ssa.LeafWrites{elemWeakMapSet: ssa.LeafWritesAny, elemPush: ssa.LeafWritesElements, elemPop: ssa.LeafWritesElements}
	for _, o := range fns {
		w, ok := want[o.fn().elemOp]
		if !ok {
			w = ssa.LeafWritesNothing
		}
		if _, got := fb.LeafKind(uintptr(unsafe.Pointer(o))); got != w {
			t.Errorf("%s: said to write %d, want %d", o.fn().name.text(), got, w)
		}
	}
}
