//go:build (arm64 && !quickjs_blgen_amd64) || quickjs_blgen_arm64

package baseline

import (
	"slices"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
)

// TestSetPropDictAsksRoutinesInOrder holds a set_prop at a dictionary
// site to the order its code asks the routines in: the dictionary
// write's before the store's, which the routines' jumps are laid in
// (rused), whether or not the own entry's stamp could serve a site of
// another kind.
func TestSetPropDictAsksRoutinesInOrder(t *testing.T) {
	t.Parallel()
	l := *stampLayout
	l.SharedSize = 8
	l.Props.CtxDictShape = 200
	for i := range l.Routines {
		l.Routines[i] = 0x7000000000 + uint64(i)*64
	}
	code := []bytecode.RInstr{
		bytecode.MakeR(bytecode.RSetProp, 0, 1, 2, 0),
		bytecode.RInstr(uint64(bytecode.RRet) | 1<<16),
	}
	for _, kind := range []uint8{ICOwn, ICDict} {
		tm := Template{
			Code: code, CodeAddr: 0x6200000000, Lattice: make([]uint8, len(code)), LatticeAddr: 0x6300000000,
			EdgesAddr: 0x6400000000, ICAddr: 0x6500000000, ICSites: 1, UsedAddr: 0x6100000000,
			ICKinds: []uint8{kind}, SiteKeys: []uint32{77},
		}
		// Without stamps: the stamps are the process's, recorded for the
		// first layout that asks (stampOf), which is the stamps' tests'.
		var c Compiler
		c.NoStamps()
		if _, _, _, err := c.Compile(&l, &tm); err != nil {
			t.Fatalf("kind %d: %v", kind, err)
		}
		used := slices.Clone(c.rused)
		c.Release()
		set, dict := slices.Index(used, rSet), slices.Index(used, rDictW)
		if set < 0 {
			t.Fatalf("kind %d: the store's routine not asked (%v)", kind, used)
		}
		if kind == ICDict && !(dict >= 0 && dict < set) {
			t.Errorf("dictionary site: routines asked in the order %v, want the dictionary write's (%d) before the store's (%d)", used, rDictW, rSet)
		}
	}
}
