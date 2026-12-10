package mir

import (
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/jit/abi"
	"github.com/go-quickjs/go-quickjs/internal/jit/ir"
	"github.com/go-quickjs/go-quickjs/internal/jit/ssa"
)

// TestNoUnmadeAtNativeExitFires holds noUnmadeAt to what it refuses: an
// exit that writes the frame itself to a state that names an object
// escape analysis left unmade -- a slot the exit writes whose value is
// the constant VirtualWord -- and not one whose constants are other words,
// nor one that names the word only in a slot it leaves as it is. Its
// refusal is ErrUnsupported, named UnmadeAtNativeExit, as a compile's
// panic becomes.
func TestNoUnmadeAtNativeExitFires(t *testing.T) {
	t.Parallel()
	c := keepColorCore(t)
	var st *ssa.FrameState
	slot, at := -1, (*ssa.Value)(nil)
	for _, blk := range c.f.Blocks {
		for _, v := range blk.Values {
			if v.State == nil || st != nil {
				continue
			}
			for i, x := range v.State.All() {
				if x != nil && !(x.Op == ssa.OpLoadSlot && x.Aux == i) && !c.captured(i) {
					st, slot, at = v.State, i, x
					break
				}
			}
		}
	}
	if st == nil {
		t.Fatal("no state writes a slot")
	}
	op, k := at.Op, at.Const
	defer func() { at.Op, at.Const = op, k }()
	refused := func() (err error) {
		defer func() {
			if v := recover(); v != nil {
				// As compileAMD64 and compileARM64 make a panic their error.
				err = fmt.Errorf("%w: %v", ErrUnsupported, v)
			}
		}()
		c.noUnmadeAt(st)
		return nil
	}
	at.Op, at.Const = ssa.OpConst, ir.Value{Kind: ir.Word, Bits: 0x7ff8000000000000}
	if err := refused(); err != nil {
		t.Fatalf("a state of a NaN's word at slot %d: refused, %v", slot, err)
	}
	at.Const.Bits = abi.VirtualWord(3, 2)
	err := refused()
	if err == nil {
		t.Fatalf("a state naming an unmade object at slot %d: not refused", slot)
	}
	if !errors.Is(err, ErrUnsupported) || !strings.Contains(err.Error(), UnmadeAtNativeExit) {
		t.Fatalf("refused with %v, want ErrUnsupported naming %q", err, UnmadeAtNativeExit)
	}
	// The word in a slot the exit leaves as it is: its load of itself.
	defer func(aux int) { at.Aux = aux }(at.Aux)
	at.Op, at.Aux = ssa.OpLoadSlot, slot
	if err := refused(); err != nil {
		t.Fatalf("slot %d left as it is: refused, %v", slot, err)
	}
}
