package compile

import (
	"slices"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/jit/ir"
)

// TestJoined pins which instructions a forward pass forgets at: each kind
// of target, and what follows an instruction that does not go on.
func TestJoined(t *testing.T) {
	t.Parallel()
	p := &ir.Program{
		Code: []ir.Instruction{
			0:  {Op: ir.Nop},
			1:  {Op: ir.Branch, Target: 6},
			2:  {Op: ir.Nop},
			3:  {Op: ir.IterStep, Target: 8},
			4:  {Op: ir.Nop},
			5:  {Op: ir.IterStep, When: true, Target: 7},
			6:  {Op: ir.Nop},
			7:  {Op: ir.Nop},
			8:  {Op: ir.Jump, Target: 12},
			9:  {Op: ir.Nop},
			10: {Op: ir.Return},
			11: {Op: ir.Nop},
			12: {Op: ir.Nop},
			13: {Op: ir.Nop},
			14: {Op: ir.Nop},
			15: {Op: ir.Nop},
			16: {Op: ir.Nop},
		},
		Handlers: []ir.Handler{{PC: 14}},
		Entries:  []int{16},
	}
	var got []int
	for pc, j := range joined(p) {
		if j {
			got = append(got, pc)
		}
	}
	if want := []int{0, 6, 8, 9, 11, 12, 14, 16}; !slices.Equal(got, want) {
		t.Errorf("joined %v, want %v", got, want)
	}
}
