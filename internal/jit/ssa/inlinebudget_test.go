package ssa

import "testing"

// The inlining budget's bounds are V8's JSInliningHeuristic's, in its
// unit (flag-definitions.h's max_inlined_bytecode_size,
// max_inlined_bytecode_size_cumulative, max_inlined_bytecode_size_absolute,
// max_inlined_bytecode_size_small, max_inlined_bytecode_size_small_total,
// reserve_inline_budget_scale_factor; js-inlining.cc's
// kMaxDepthForInlining): a callee not small is taken while the function's
// budget holds it with a fifth to spare, and none once the function has
// inlined the absolute bound; a small one whatever the function has
// inlined, while the small ones' own budget lasts. (TestInlineSizeRegister
// holds the reserve's rounding.)
func TestInlineBudgetBounds(t *testing.T) {
	for _, c := range []struct {
		name      string
		got, want int
	}{
		{"max_inlined_bytecode_size", maxInline, 460},
		{"max_inlined_bytecode_size_cumulative", maxInlineTotal, 920},
		{"max_inlined_bytecode_size_absolute", maxInlineAbsolute, 4600},
		{"max_inlined_bytecode_size_small", maxInlineSmall, 30},
		{"max_inlined_bytecode_size_small_total", maxInlineSmallTotal, 30000},
		{"reserve_inline_budget_scale_factor (tenths)", inlineReserve, 12},
		{"kMaxDepthForInlining", maxInlineDepth, 50},
	} {
		if c.got != c.want {
			t.Errorf("%s: %d, V8's %d", c.name, c.got, c.want)
		}
	}
	for _, c := range []struct {
		inlined, own int
		want         bool
	}{
		{0, 460, true},   // 460 x 1.2 = 552 of 920
		{368, 460, true}, // 368 + 552 = 920
		{369, 460, false},
		{920, 31, false},
		{920, 30, true}, // small
		{maxInlineAbsolute, 31, false},
		{maxInlineAbsolute, 30, true}, // small, past the absolute bound too
	} {
		b := inlineBudget{inlined: c.inlined}
		if got := b.fits(c.own, 0, false); got != c.want {
			t.Errorf("a function that inlined %d takes a callee of %d: %v, want %v", c.inlined, c.own, got, c.want)
		}
	}
}
