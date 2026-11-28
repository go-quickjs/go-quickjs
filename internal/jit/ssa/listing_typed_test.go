package ssa

import (
	"strings"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/jit/ir"
)

// A listing names the typed arrays' element type an element read or
// write is compiled for (typedSite), which a compile again for a type
// native code learned (GoTypedSeen) changes: without it, a compile
// learning one had listed the same as the one before it.
func TestListingNamesTypedKind(t *testing.T) {
	f := &Func{}
	blk := f.newBlock(0)
	one := f.newValue(blk, OpElemRead, Float64)
	one.Const, one.Key = ir.Value{Kind: ir.Opaque, Bits: 0x1000}, 1+1
	any := f.newValue(blk, OpElemWrite, None)
	any.Const = ir.Value{Kind: ir.Opaque, Bits: 0x1008}
	plain := f.newValue(blk, OpElemRead, Float64)
	blk.Kind, blk.Control = BlockReturn, plain
	got := f.String()
	if !strings.Contains(got, "elemread f64 typed=1") || !strings.Contains(got, "elemwrite none typed=any") || strings.Count(got, "typed=") != 2 {
		t.Fatalf("listing:\n%s", got)
	}
}
