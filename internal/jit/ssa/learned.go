package ssa

import (
	"fmt"
	"slices"

	"github.com/go-quickjs/go-quickjs/internal/jit/ir"
)

// What a site learned is what its next code is built from. A guard that
// deoptimizes (ir.GuardExit) invalidates the code, on the promise that the
// code compiled next does not fail there again: its site's failure is
// learned (Feedback's Generic), and the site built generic. An operation
// the builder made with such a guard whatever its site had learned broke
// that promise unseen: compiled again, the code failed at the same guard at
// its next entry, for as long as the program ran it.
//
// checkLearned holds the builder to it, in a build that checks its passes
// (CheckPasses, Workspace's CheckLearned) or has quickjs_verify: a value or
// a block that deoptimizes at an instruction its feedback answers Generic
// for is a panic, a bug of the build's, but for the guards of
// learnedExempt.

// learnedExempt are the deoptimizing guards that may stay at a site built
// generic: of any of ops, or a block's exit where ops is nil, at any of the
// operations at, or at any where at is nil. why says what ends their
// deoptimizations in place of Generic.
var learnedExempt = []struct {
	ops []Op
	at  []ir.Op
	why string
}{
	{[]Op{OpTruth}, nil,
		"it decides every value but the uninitialized marker, which the read before it has checked for"},
	{[]Op{OpObjectOf, OpPropCell, OpPropRead, OpPropWrite, OpHolderCell, OpChainCheck}, []ir.Op{ir.PropertyRead, ir.PropertyWrite, ir.ReferenceRead},
		"a property site's cases: each failure adds a shape, and past the last the site is megamorphic, whose guards leave to Go"},
	{nil, []ir.Op{ir.PropertyRead, ir.PropertyWrite, ir.ReferenceRead},
		"a property site of no feedback, which the failure gives a shape or a mark"},
	{[]Op{OpObjectOf, OpSameObject, OpBigLow}, []ir.Op{ir.Binary, ir.Unary},
		"a BigInt operator made on its low bits, for the call that wraps it: a failure marks the operator, made on its low bits no more"},
}

// exempt reports whether a deoptimizing guard of op, or a block's exit
// where block, may stay at a site built generic of the operation at.
func exempt(op Op, block bool, at ir.Op) bool {
	return slices.ContainsFunc(learnedExempt, func(x struct {
		ops []Op
		at  []ir.Op
		why string
	}) bool {
		if block != (x.ops == nil) || !block && !slices.Contains(x.ops, op) {
			return false
		}
		return x.at == nil || slices.Contains(x.at, at)
	})
}

// checksLearned reports whether the build marks the states of what its
// feedback answers Generic for (FrameState's learned).
func (b *builder) checksLearned() bool {
	return verifyLiveness || b.f.ws != nil && b.f.ws.CheckLearned
}

// markLearned marks s, the state of the instruction at pc of the frame being
// translated, where its site is one to build generic.
func (b *builder) markLearned(s *FrameState, pc int) {
	if b.checksLearned() && b.fb != nil && b.fb.Generic(pc) {
		s.learned = true
		s.learnedAt = b.p.Code[pc].Op
	}
}

// checkLearned panics where f deoptimizes at a site built generic
// (learnedExempt).
func checkLearned(f *Func) {
	var bad []string
	note := func(what string, s *FrameState) {
		bad = append(bad, fmt.Sprintf("%s of ir op %d at pc %d", what, s.learnedAt, s.PC))
	}
	for _, b := range f.Blocks {
		for _, v := range b.Values {
			if v.State != nil && v.State.learned && v.Op.isGuard() && ir.ExitKind(v.Aux) == ir.GuardExit && !exempt(v.Op, false, v.State.learnedAt) {
				note(v.Op.String(), v.State)
			}
		}
		if b.Kind == BlockExit && b.ExitKind == ir.GuardExit && b.State != nil && b.State.learned && !exempt(0, true, b.State.learnedAt) {
			note("a block's exit", b.State)
		}
	}
	if len(bad) == 0 {
		return
	}
	slices.Sort(bad)
	bad = slices.Compact(bad)
	panic(fmt.Sprintf("ssa: a site built generic deoptimizes: %v", bad))
}
