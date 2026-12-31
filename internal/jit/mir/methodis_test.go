package mir

import (
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/jit/ssa"
)

// The word a property's load gives is known to be the protected method only
// of the load of one layout's property, which exits for any other, through a
// chain the code depends on, and only that method.
func TestMethodIs(t *testing.T) {
	t.Parallel()

	const method, cell = 0x40, 0x1000
	chain := func() *ssa.HolderChain {
		h := &ssa.HolderChain{Method: method}
		h.Holders[0] = ssa.Holder{Object: 0x20, Shape: 0x2000, Cell: cell}
		return h
	}
	load := func(ic *ssa.InlineCache) *ssa.Value {
		return &ssa.Value{Op: ssa.OpLoadCell, Args: []*ssa.Value{{Op: ssa.OpPropCell, IC: ic}}}
	}
	nocell, unknown := chain(), chain()
	nocell.Holders[0].Cell = 0
	unknown.Method = 0
	for _, tc := range []struct {
		name string
		load *ssa.Value
		want bool
	}{
		{"one layout", load(&ssa.InlineCache{Holders: chain()}), true},
		{"kept", &ssa.Value{Op: ssa.OpKept, Args: []*ssa.Value{{}, load(&ssa.InlineCache{Holders: chain()})}}, true},
		{"own property", load(nil), false},
		{"a second layout", load(&ssa.InlineCache{Holders: chain(), Cases: make([]ssa.PropertyCase, 1)}), false},
		{"any layout", load(&ssa.InlineCache{Holders: chain(), Mega: true}), false},
		{"no property", load(&ssa.InlineCache{Holders: chain(), Try: true}), false},
		{"layouts compared", load(&ssa.InlineCache{Holders: nocell}), false},
		{"not protected", load(&ssa.InlineCache{Holders: unknown}), false},
		{"another value", &ssa.Value{Op: ssa.OpPhi}, false},
		{"another kept", &ssa.Value{Op: ssa.OpKept, Args: []*ssa.Value{load(&ssa.InlineCache{Holders: chain()}), {Op: ssa.OpPhi}}}, false},
	} {
		c := &core{f: &ssa.Func{}}
		if got := c.methodIs(tc.load, method); got != tc.want {
			t.Errorf("%s: %v, want %v", tc.name, got, tc.want)
		}
		if tc.want && (len(c.cells) != 1 || c.cells[0] != cell) {
			t.Errorf("%s: the code depends on %x, want the chain's cell", tc.name, c.cells)
		}
		for _, other := range []uint64{0, method + 8} {
			if c.methodIs(tc.load, other) {
				t.Errorf("%s: taken for the object %x", tc.name, other)
			}
		}
	}
}
