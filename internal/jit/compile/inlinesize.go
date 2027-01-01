package compile

import (
	"github.com/go-quickjs/go-quickjs/internal/bytecode"
	"github.com/go-quickjs/go-quickjs/internal/jit/ir"
)

// regByteSizes is each operation's estimate by opcode, every value of one
// a table: inlineBytes, and, for typed code, typedBytes of a typed
// operation, which InlineSize and RegBytes read for each instruction.
var regByteSizes = func() [2][256]uint8 {
	var sizes [2][256]uint8
	for i := range sizes[0] {
		op := bytecode.ROp(i)
		sizes[0][i] = uint8(inlineBytes(op))
		sizes[1][i] = sizes[0][i]
		if op.Typed() {
			sizes[1][i] = uint8(typedBytes(op))
		}
	}
	return sizes
}()

// InlineabilityOf is what fn's register code rc alone decides of its
// inlining (ir.Inlineability), within inlining's bounds: maxSize the
// largest a callee may be, maxLoop the largest a callee with a loop may be
// where its own calls decide it (ssa's MaxInline and MaxInlineLoop), each
// in InlineSize's unit. These are the refusals of the program lowered of
// rc that the code decides exactly: the program's size is InlineSize(rc),
// its handlers rc's, a derived constructor its kind's, and its reachable
// instructions those of rc that rc's start reaches (regReachable,
// typedReach), so that a loop -- a reachable instruction that goes on at
// or before itself -- is the program's. Code that does not lower, whose
// reach is not known, is Inlineable: its lowering refuses it. What needs
// the program or the call's feedback -- globals, captured locals, the
// operations an inlined frame cannot make, how many calls a loop leaves
// to Go -- the build decides, of the program.
func InlineabilityOf(rc *bytecode.RegCode, fn *bytecode.Function, maxSize, maxLoop int) ir.Inlineability {
	if rc == nil || fn == nil {
		return ir.Inlineable
	}
	size := InlineSize(rc)
	switch {
	case size > maxSize:
		return ir.TooLarge
	case len(rc.Handlers) != 0:
		return ir.HasHandlers
	case fn.Kind == bytecode.KindDerivedConstructor:
		return ir.DerivedConstructor
	case size > maxLoop && regLoops(rc):
		return ir.LoopTooLarge
	}
	return ir.Inlineable
}

// regLoops reports whether rc has a loop that its start reaches: a
// reachable instruction that goes on at or before itself; false where its
// reach is not known.
func regLoops(rc *bytecode.RegCode) bool {
	var sbuf [4]int
	succ := func(pc int) []int { return regSuccessorsInto(rc, pc, rc.Code[pc], sbuf[:0]) }
	reach, err := []bool(nil), error(nil)
	if rc.Typed {
		reach, err = typedReach(rc)
		succ = func(pc int) []int { return typedSuccessors(rc, pc) }
	} else {
		reach, err = regReachable(rc)
	}
	if err != nil {
		return false
	}
	for pc := range rc.Code {
		if !reach[pc] {
			continue
		}
		for _, t := range succ(pc) {
			if t <= pc {
				return true
			}
		}
	}
	return false
}

// LoopNesting fills out (grown or reused to len(rc.Code)) with the number of
// loops holding each register pc in rc: a loop is a header targeted by a
// backward edge and the code from it to the furthest such edge, matching
// ssa's loopNesting.
func LoopNesting(rc *bytecode.RegCode, out []int32) []int32 {
	n := len(rc.Code)
	if cap(out) < n {
		out = make([]int32, n)
	} else {
		out = out[:n]
		clear(out)
	}
	if n == 0 {
		return out
	}
	// First pass: find the furthest back-edge end for each header.
	var sbuf [4]int
	anyBack := false
	for pc := range rc.Code {
		var succs []int
		if rc.Typed {
			succs = typedSuccessors(rc, pc)
		} else {
			succs = regSuccessorsInto(rc, pc, rc.Code[pc], sbuf[:0])
		}
		for _, t := range succs {
			if t >= 0 && t <= pc {
				if int32(pc+1) > out[t] {
					out[t] = int32(pc + 1)
				}
				anyBack = true
			}
		}
	}
	if !anyBack {
		return out
	}
	// Second pass: convert header end-marks into loop nesting depths.
	ends := make([]int32, n)
	for pc, end := range out {
		if end != 0 {
			ends[end-1]++
		}
		out[pc] = end
	}
	open := int32(0)
	for pc := range out {
		if out[pc] != 0 {
			open++
		}
		out[pc] = open
		open -= ends[pc]
	}
	return out
}

// InlineSize is the size of register code rc in the unit inlining's
// bounds count (ssa's maxInline): the bytes of V8's bytecode for the same
// function, which V8's inlining bounds count, estimated operation by
// operation (inlineBytes, and typedBytes for typed code's own).
func InlineSize(rc *bytecode.RegCode) int {
	if rc == nil {
		return 0
	}
	sizes := &regByteSizes[0]
	if rc.Typed {
		sizes = &regByteSizes[1]
	}
	n := 0
	for _, w := range rc.Code {
		n += int(sizes[w.Op()])
	}
	return n
}

// typedBytes is inlineBytes for typed code's own operations, an asm.js
// function's (bytecode.ROp's Typed): V8's bytes for the same function, the
// operation with the coercions its operands and its result have in the
// source, which typed code folds in -- a parameter's (a = a|0, +a) a
// typed conversion, a return's a box of none -- fitted as inlineBytes is,
// the ordinary operations among them counted as it counts them, to 198
// functions of Octane's zlib, the asm.js micro-benchmarks and the typed
// tests' modules: half of them within 11% of V8's length, where a flat 6
// bytes an operation had been 13 to 18% large on the median and 17 to 21%
// off on half.
func typedBytes(op bytecode.ROp) int {
	switch op {
	case bytecode.TIBox, bytecode.TUBox, bytecode.TFBox:
		return 0
	case bytecode.TGGetI, bytecode.TGSetI, bytecode.TGGetF, bytecode.TGSetF:
		return 2
	case bytecode.TIConst, bytecode.TFConst,
		bytecode.TFAdd, bytecode.TFSub, bytecode.TFMul, bytecode.TFDiv, bytecode.TFMod:
		return 4
	case bytecode.TI2FS, bytecode.TI2FU, bytecode.TF2I:
		return 5
	case bytecode.TAdd, bytecode.TSub, bytecode.TMul, bytecode.TAnd, bytecode.TOr, bytecode.TXor,
		bytecode.TShl, bytecode.TShr, bytecode.TUShr:
		return 6
	case bytecode.TJLtS, bytecode.TJLeS, bytecode.TJLtU, bytecode.TJLeU, bytecode.TJEq, bytecode.TJNe,
		bytecode.TJLtSI, bytecode.TJLeSI, bytecode.TJGtSI, bytecode.TJGeSI, bytecode.TJEqI, bytecode.TJNeI,
		bytecode.TJZ, bytecode.TJNZ,
		bytecode.TJFLt, bytecode.TJFNLt, bytecode.TJFLe, bytecode.TJFNLe, bytecode.TJFEq, bytecode.TJFNe:
		return 7
	case bytecode.TConvI, bytecode.TConvF,
		bytecode.TAddI, bytecode.TAndI, bytecode.TOrI, bytecode.TXorI, bytecode.TShlI, bytecode.TShrI, bytecode.TUShrI,
		bytecode.TSt8, bytecode.TSt16, bytecode.TSt32, bytecode.TStF32, bytecode.TStF64, bytecode.TTabGet:
		return 8
	case bytecode.TDivS, bytecode.TDivU, bytecode.TRemS, bytecode.TRemU,
		bytecode.TLtS, bytecode.TLeS, bytecode.TLtU, bytecode.TLeU, bytecode.TEq, bytecode.TNe,
		bytecode.TFLt, bytecode.TFLe, bytecode.TFEq, bytecode.TFNe:
		return 9
	case bytecode.TLd8S, bytecode.TLd8U, bytecode.TLd16S, bytecode.TLd16U, bytecode.TLd32, bytecode.TLdF32, bytecode.TLdF64:
		return 10
	}
	// tmov, the operations of one operand and min and max.
	return 6
}

// inlineBytes is the bytes of V8's bytecode that register operation op
// stands for, on the average: what V8's interpreter emits for the same
// operation -- an accumulator machine, a value moved in and out of it by
// Ldar and Star, a constant folded into the operation that uses it --
// fitted to the lengths of V8 14.6's bytecode for the 3,790 functions of
// 8 to 1,000 bytes of Are We Fast Yet, Octane, Octane's zlib and the
// micro-benchmarks whose names are unique in their file in both engines,
// each function's sum against V8's length, each file weighed alike, the
// operations of the same form tied, those the corpus has few of held near
// the length of V8's sequence for them. The median function's size is
// then V8's, and half of them within 7% of it, where the flat
// count it replaces, 3.1 bytes a lowered instruction, had been 10% small
// on the median and 20% off on half; fitted to all but one suite,
// the fit is within 10% on half of that suite's. A loop's step and branch
// (step_jlt), one instruction, counts 13 bytes, Ldar, Inc, Star, a
// compare's Ldar and test, and JumpLoop; for-of's protocol, V8's in its
// bytecode, 90. An operation the corpus does not have counts 4, about the
// median of all.
func inlineBytes(op bytecode.ROp) int {
	switch op {
	case bytecode.RNop,
		// undefined, null, a boolean, the hole: folded into what uses it,
		// as V8's LdaTrue into a Return or a test.
		bytecode.RLoadUndef, bytecode.RLoadNull, bytecode.RLoadTrue, bytecode.RLoadFalse,
		bytecode.RLoadEmpty, bytecode.RLoadThis, bytecode.RLoadUninit,
		// A literal: its boilerplate holds the constant fields and
		// elements that register code defines one by one, which count.
		bytecode.RNewObject, bytecode.RNewObjectLit, bytecode.RNewArray, bytecode.RNewArrayE,
		bytecode.RNewArrayK:
		return 0
	case bytecode.RLoadInt, bytecode.RRet, bytecode.RRetUndef:
		// A small integer: an AddSmi's or a compare's operand, often.
		return 1
	case bytecode.RLoadConst, bytecode.RJmp, bytecode.RJmpF, bytecode.RJmpT, bytecode.RThrow,
		bytecode.RArguments, bytecode.RCheckRef, bytecode.RDefineIndex, bytecode.RToPropertyKey:
		return 2
	case bytecode.RMove, bytecode.RMovFar, bytecode.RMovToFar,
		bytecode.RGetGlobal, bytecode.RGetGlobalOpt,
		bytecode.RGetUpval, bytecode.RSetUpval:
		return 3
	case bytecode.RGetProp, bytecode.RGetPropNext, bytecode.RGetLength, bytecode.RArgsLen,
		bytecode.RGetMethod, bytecode.RGetMethodW,
		bytecode.RSetGlobal, bytecode.RUnary, bytecode.RJNull, bytecode.RJNotNull:
		return 4
	case bytecode.RGetIndex, bytecode.RGetIndexI, bytecode.RArgsIndex,
		// x op y: Ldar, the operation, Star.
		bytecode.RAdd, bytecode.RSub, bytecode.RMul, bytecode.RBin, bytecode.RBitAnd, bytecode.RBitOr,
		bytecode.RBitXor, bytecode.RShl, bytecode.RShr, bytecode.RUShr,
		bytecode.RInc, bytecode.RDec, bytecode.RCallW, bytecode.RCallWT, bytecode.RCallMWT, bytecode.RClosureW,
		bytecode.RStrPart, bytecode.RConcat, bytecode.RAppend, bytecode.RStrFreeze,
		bytecode.RInstanceOf, bytecode.RInstanceOfNext, bytecode.RGetGlobalInstanceOf, bytecode.RIn,
		// x === true: LdaTrue, TestReferenceEqual, the jump.
		bytecode.RJBool, bytecode.RDelete:
		return 5
	case bytecode.RSetProp, bytecode.RDefineField, bytecode.RDefinePrivate, bytecode.RSetIndex, bytecode.RSetIndexI,
		// x op k: Ldar, the operation's Smi form, Star.
		bytecode.RAddI, bytecode.RSubI, bytecode.RMulI, bytecode.RAndI, bytecode.ROrI, bytecode.RXorI,
		bytecode.RShlI, bytecode.RShrI, bytecode.RUShrI,
		bytecode.RCallMW, bytecode.RJTypeof:
		return 6
	case
		// A compare and its branch: Ldar, the test, the jump.
		bytecode.RJLt, bytecode.RJNLt, bytecode.RJLe, bytecode.RJNLe, bytecode.RJGt, bytecode.RJNGt,
		bytecode.RJGe, bytecode.RJNGe, bytecode.RJSEq, bytecode.RJSNe, bytecode.RJEq, bytecode.RJNe,
		bytecode.RJLtI, bytecode.RJNLtI, bytecode.RJLeI, bytecode.RJNLeI, bytecode.RJGtI, bytecode.RJNGtI,
		bytecode.RJGeI, bytecode.RJNGeI, bytecode.RJSEqI, bytecode.RJSNeI, bytecode.RJEqI, bytecode.RJNeI:
		return 7
	case bytecode.RNewW, bytecode.RApplyArgs, bytecode.RPostInc, bytecode.RPostDec:
		return 8
	case
		// (x op y) | 0: the operation and a BitwiseOrSmi.
		bytecode.RAddI32, bytecode.RSubI32, bytecode.RAddII32,
		bytecode.RJLtU, bytecode.RJNLtU, bytecode.RJLeU, bytecode.RJNLeU:
		return 9
	case
		// A read, an operation and a write: o.k += v, a[i]++, a[i++].
		bytecode.RAddProp, bytecode.RAddPropI, bytecode.RAddIndex, bytecode.RAddIndexK, bytecode.RAddIndexI,
		bytecode.RGetIndexPre, bytecode.RGetIndexPost, bytecode.RCharCodeAt:
		return 11
	case bytecode.RStepJLt, bytecode.RStepJLe, bytecode.RStepJLtI, bytecode.RStepJGtI, bytecode.RStepJGeI,
		bytecode.RStepJLeU:
		return 13
	case bytecode.RSwitch, bytecode.RSwitchTypeof:
		return 20
	case bytecode.RIterNext, bytecode.RIterClose, bytecode.RIterCloseThrow, bytecode.RIterResult:
		return 10
	case bytecode.REndParams:
		return 15
	case bytecode.RAsyncIterNext, bytecode.RAsyncIterClose:
		return 20
	case bytecode.RForInStart:
		return 25
	case bytecode.RIterStep, bytecode.RIterRest, bytecode.RGenEntry, bytecode.RYield, bytecode.RAwait:
		return 30
	case bytecode.RForOfStart:
		return 90
	case bytecode.RYieldStar:
		return 100
	case bytecode.RForAwaitOfStart:
		return 120
	}
	return 4
}
