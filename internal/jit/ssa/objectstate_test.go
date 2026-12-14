package ssa

import (
	"testing"
	"unsafe"

	"github.com/go-quickjs/go-quickjs/internal/jit/ir"
)

// The chosen array has a phi for its source. Poll on the back edge,
// after the guard and the peeled iteration, and recover that very array.
func TestLoopObjectState(t *testing.T) {
	t.Parallel()
	f := lowerJS(t, "function f(a,b,n,k){let p=k?a:b,s=p[0];for(let i=0;i<n;i++){s+=p[i]}return s}")
	Optimize(f)
	if err := Check(f); err != nil {
		t.Fatal(err)
	}
	slot, pc := -1, uint32(0)
	for _, b := range f.Blocks {
		if b.Header == nil {
			continue
		}
		for i, x := range b.Header.All() {
			if x.Op == OpBoxObject {
				slot, pc = i, b.Header.PC
			}
		}
	}
	if slot < 0 {
		t.Fatalf("no checked pointer in a loop header:\n%s", f)
	}
	var data [5][2]uint64
	view := ir.ArrayView{Data: unsafe.Pointer(&data[0]), DenseLength: 5, Length: 5, NumberLimit: ^uint64(0)}
	for i := range 2 {
		slots := make([]ir.Value, f.Locals+f.StackSize)
		a, b := ir.Value{Kind: ir.Opaque}, ir.Value{Kind: ir.Opaque, Bits: 1}
		slots[paramSlot], slots[paramSlot+1] = a, b
		slots[paramSlot+2], slots[paramSlot+3] = ir.Float(5), ir.Bool(i == 0)
		want := slots[paramSlot+i]
		exit, err := EvaluateArrays(f, 0, slots, []ir.ArrayView{view, view}, 3)
		if err != nil || exit.Kind != ir.BudgetExit || exit.State.PC != pc || slots[slot] != want {
			t.Fatalf("phi input %d: exit %+v, error %v, recovered %+v, want pc %d and input %+v", i, exit, err, slots[slot], pc, want)
		}
	}
}
