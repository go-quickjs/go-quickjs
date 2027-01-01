package mir

import (
	"slices"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/jit/asm/amd64"
	"github.com/go-quickjs/go-quickjs/internal/jit/asm/arm64"
)

// No register the emitters write as scratch, or keep for the frame and the
// context, is one the allocator gives a value or a loop's budget: a routine
// that writes scratch registers alone (numberStringCall) keeps every value.
func TestScratchRegistersAreNotAllocated(t *testing.T) {
	t.Parallel()
	for _, r := range []amd64.Reg{scratchA, scratchB, scratchC, regCtx, regLocals, regStack} {
		if slices.Contains(amd64Regs.gprs, int(r)) {
			t.Errorf("amd64's general register %d is allocated", r)
		}
	}
	for _, r := range []amd64.XReg{xScratch0, xScratch1, xScratch2} {
		if slices.Contains(amd64Regs.fprs, int(r)) {
			t.Errorf("amd64's float register %d is allocated", r)
		}
	}
	for _, r := range []arm64.Reg{a64A, a64B, a64C, a64Ctx, a64Locals, a64Stack} {
		if slices.Contains(arm64Regs.gprs, int(r)) {
			t.Errorf("arm64's general register %d is allocated", r)
		}
	}
	for _, r := range []arm64.FReg{a64F0, a64F1, a64F2} {
		if slices.Contains(arm64Regs.fprs, int(r)) {
			t.Errorf("arm64's float register %d is allocated", r)
		}
	}
}
