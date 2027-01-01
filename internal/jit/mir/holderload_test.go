package mir

import (
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/jit/ssa"
)

// A virtual receiver has no address or shape operand. Its holder
// still needs a single adjacent load before it can supply the word.
func TestPairedHolderLoad(t *testing.T) {
	t.Parallel()
	cell := &ssa.Value{Op: ssa.OpHolderCell}
	load := &ssa.Value{Op: ssa.OpLoadCell, Args: []*ssa.Value{cell}, Shadow: cell}
	values := []*ssa.Value{cell, load}
	if !pairedPropertyLoad(values, []int32{1}) {
		t.Fatal("the holder's own load did not pair")
	}
	if pairedPropertyLoad(values, []int32{2}) {
		t.Fatal("another use needs the address")
	}
	load.Shadow = nil
	if pairedPropertyLoad(values, []int32{1}) {
		t.Fatal("paired a load without its source")
	}
}
