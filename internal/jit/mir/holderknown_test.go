package mir

import (
	"bytes"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/jit/asm/amd64"
	"github.com/go-quickjs/go-quickjs/internal/jit/asm/arm64"
	"github.com/go-quickjs/go-quickjs/internal/jit/ssa"
)

// A read whose layouts are all known, by checks that need not depend on the
// chain's cell, takes the table's address only as it notes the cell itself:
// a table moves with no layout changed. Without a cell it loads the address
// from the holder, as it does where it is given no table.
func TestHolderKnownNotesTheTablesCell(t *testing.T) {
	t.Parallel()

	const object, table, cell = 0x4000, 0x4100, 0x1000
	read := func(table uint32, cell uintptr) *ssa.Value {
		h := &ssa.HolderChain{Table: table}
		h.Holders[0] = ssa.Holder{Object: object, Shape: 0x2000, Cell: cell}
		return &ssa.Value{Op: ssa.OpPropRead, Index: 3, Known: true, IC: &ssa.InlineCache{Holders: h}}
	}
	for _, arch := range []struct {
		name string
		lay  func(v *ssa.Value) (*core, []byte, int32)
	}{
		{"amd64", func(v *ssa.Value) (*core, []byte, int32) {
			c := &compiler{core: &core{f: &ssa.Func{}, useFlags: []byte{0}}, a: &amd64.Asm{}}
			c.enc.ValueSize = 8
			disp := c.holder(v, guardTo{})
			code, err := c.a.Finish()
			if err != nil {
				t.Fatal(err)
			}
			return c.core, code, disp
		}},
		{"arm64", func(v *ssa.Value) (*core, []byte, int32) {
			c := &a64Compiler{core: &core{f: &ssa.Func{}, useFlags: []byte{0}}, a: &arm64.Asm{}}
			c.enc.ValueSize = 8
			c.holder(v, int32(v.Index), a64Guard{})
			code, err := c.a.Finish()
			if err != nil {
				t.Fatal(err)
			}
			return c.core, code, 0
		}},
	} {
		direct, code, disp := arch.lay(read(table, cell))
		if len(direct.cells) != 1 || direct.cells[0] != cell {
			t.Errorf("%s: the code depends on %x, want the chain's cell", arch.name, direct.cells)
		}
		if arch.name == "amd64" && disp != (table-object+3)*8 {
			t.Errorf("amd64: the slot is %d bytes past the holder, want %d", disp, (table-object+3)*8)
		}
		loads, loaded, _ := arch.lay(read(0, cell))
		if len(loads.cells) != 0 || len(loaded) <= len(code) {
			t.Errorf("%s: %d bytes that load the table and depend on %x, %d that know it", arch.name, len(loaded), loads.cells, len(code))
		}
		if c, b, _ := arch.lay(read(table, 0)); len(c.cells) != 0 || !bytes.Equal(b, loaded) {
			t.Errorf("%s: with no cell the table is not loaded from the holder", arch.name)
		}
	}
}
