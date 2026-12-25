//go:build amd64 || arm64

package baseline

import (
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
)

// TestTypedMakesNoScriptCall holds that typed code has Go make no read or
// write of a property and no comparison, the calls of Go baseline code
// waits for in its own code that may run script: the same template not
// typed has all three.
func TestTypedMakesNoScriptCall(t *testing.T) {
	t.Parallel()
	for _, typed := range []bool{false, true} {
		c := &Compiler{
			l: &Layout{BLPropFn: 1, BLCompareFn: 1, ExitSlot: 8, SharedSize: 1},
			t: &Template{Typed: typed, Code: make([]bytecode.RInstr, 4), SiteKeys: []uint32{1}, ICKinds: []uint8{0x80}},
		}
		get := c.megaProp(0, bytecode.MakeR(bytecode.RGetProp, 0, 0, 0, 0), 0)
		set := c.megaProp(0, bytecode.MakeR(bytecode.RSetProp, 0, 0, 0, 0), 0)
		cmp := c.goCompareOK(bytecode.MakeR(bytecode.RJLt, 0, 0, 0, 0))
		if get == typed || set == typed || cmp == typed {
			t.Errorf("typed %v: a read is Go's %v, a write %v, a comparison %v; want %v each", typed, get, set, cmp, !typed)
		}
	}
}
