package nativegen

import (
	"fmt"
	"slices"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
)

// handlerOps are the operations the native handlers answer, in the order
// every architecture's emitter lays their handlers out (inOrder): an
// architecture may leave some out, whose table entries are then its exit
// stub's. What came later goes last, so that it moves none of the code before
// it.
var handlerOps = slices.Concat(usedOps, otherOps)

// usedOps are the operations programs spend their time in, by the share of the
// handlers' instructions they have in Web Tooling, which counts half, and in
// the V8 suite, Octane and Are We Fast Yet, a sixth each: a loop's handlers
// then lie near one another, and seldom have more lines a multiple of 4 KB
// apart than a set of AMD Zen 2's op cache holds. amd64's begin a line of the
// cache each, which leaves the fewest lines to a stretch of their code
// (docs/optimizing.md, "The order of the native handlers").
var usedOps = []bytecode.ROp{
	bytecode.RCallMW, bytecode.RGetProp, bytecode.RGetIndex, bytecode.RGetMethodW, bytecode.RNewArrayK,
	bytecode.RAdd, bytecode.RCallW, bytecode.RJmp, bytecode.RGetUpval, bytecode.RGetGlobal,
	bytecode.RRet, bytecode.RSetIndex, bytecode.RGetPropNext, bytecode.RCharCodeAt, bytecode.RMove,
	bytecode.RJmpF, bytecode.RSetProp, bytecode.RJNLtI, bytecode.RSwitch, bytecode.RJNGt,
	bytecode.RMul, bytecode.RLoadInt, bytecode.RJNGtI, bytecode.RJLt, bytecode.RGetLength,
	bytecode.RJmpT, bytecode.RJNotNull, bytecode.RJSNe, bytecode.RJSEq, bytecode.RRetUndef,
	bytecode.RStepJLt, bytecode.RSubI, bytecode.RNewW, bytecode.RJNGe, bytecode.RShrI, bytecode.RAddI,
	bytecode.RBitAnd, bytecode.RSub, bytecode.RLoadConst, bytecode.RJNLe, bytecode.RBin,
	bytecode.RGetIndexPre, bytecode.RAddPropI, bytecode.RShlI, bytecode.RAndI, bytecode.RNewObjectLit,
	bytecode.RGetGlobalInstanceOf, bytecode.RGetIndexI, bytecode.RGetIndexPost, bytecode.RLoadNull,
	bytecode.RInc, bytecode.RJNe, bytecode.RLoadFalse, bytecode.RJGe, bytecode.RJNLt, bytecode.RJLe,
	bytecode.RSetUpval, bytecode.RStepJLtI, bytecode.RInstanceOfNext, bytecode.RBitOr, bytecode.RJNeI,
	bytecode.RIterNext, bytecode.RJSNeI, bytecode.RBitXor, bytecode.RJSEqI, bytecode.RStepJLeU,
	bytecode.RApplyArgs, bytecode.RJBool, bytecode.RAddIndexI, bytecode.RUnary, bytecode.RAddI32,
	bytecode.RJEq, bytecode.RLoadTrue, bytecode.RAppend, bytecode.RClosureW, bytecode.RMulI,
	bytecode.RStepJLe, bytecode.RStepJGeI, bytecode.RJTypeof, bytecode.RCallMWT, bytecode.RJNull,
	bytecode.RLoadUndef, bytecode.RJEqI, bytecode.RAddII32, bytecode.RPostInc, bytecode.RJGeI,
	bytecode.RNewArrayE, bytecode.RJNGeI, bytecode.RSetGlobal, bytecode.RShr, bytecode.RJLtI,
	bytecode.RJGtI, bytecode.RShl, bytecode.ROrI, bytecode.RAddProp, bytecode.RJLtU,
	bytecode.RLoadEmpty, bytecode.RUShrI, bytecode.RArgsIndex, bytecode.RJLeI,
}

// linesBefore are the operations amd64's handlers have lines of nops before,
// which nothing runs, and how many: found by opcache -pads for the code as it is,
// so that no loop of the handlers alone fills a set.
// A handler that has become longer or shorter wants them found again
// (docs/optimizing.md, "The order of the native handlers").
var linesBefore = map[bytecode.ROp]int{bytecode.RGetMethodW: 11, bytecode.RNewArrayK: 7, bytecode.RGetGlobal: 3, bytecode.RJTypeof: 10, bytecode.RJGeI: 11, bytecode.RSetGlobal: 14, bytecode.RDerivedRet: 2}

// otherOps have less than one instruction in 5,000 each.
var otherOps = []bytecode.ROp{
	bytecode.RNop, bytecode.RLoadUninit, bytecode.RJNLtU, bytecode.RJLeU, bytecode.RJNLeU,
	bytecode.RKeyOfBase, bytecode.RDec, bytecode.RJNLeI, bytecode.RGetMethod, bytecode.RSetIndexI,
	bytecode.RTypeof, bytecode.RIn, bytecode.RUShr, bytecode.RXorI, bytecode.RJGt, bytecode.RPostDec,
	bytecode.RCallWT, bytecode.RAddIndex, bytecode.RAddIndexK, bytecode.RGetPrivate,
	bytecode.RSetPrivate, bytecode.RYield, bytecode.RCloseRegs, bytecode.RStrFreeze, bytecode.RStrPart,
	bytecode.RGenEntry, bytecode.RStepJGtI, bytecode.RSubI32, bytecode.RInstanceOf,
	bytecode.RSuperCall, bytecode.RSuperForward, bytecode.RDerivedRet, bytecode.RIterClose,
	bytecode.RIterStep, bytecode.RDefineIndex, bytecode.RArgsLen, bytecode.RLit, bytecode.RWithGetThis,
	bytecode.RWithGet, bytecode.RWithPop,
	// A class's field and a private one, by their site's entries
	// (fieldDefine).
	bytecode.RDefineField, bytecode.RDefinePrivate,
}

// inOrder are the operations arch's emitter has bodies for, in handlerOps' order,
// all of which it must name.
func inOrder(arch string, bodies map[bytecode.ROp]func()) ([]bytecode.ROp, error) {
	var order []bytecode.ROp
	for _, op := range handlerOps {
		if bodies[op] != nil {
			order = append(order, op)
		}
	}
	if len(order) != len(bodies) {
		for op := range bodies {
			if !slices.Contains(order, op) {
				return nil, fmt.Errorf("nativegen: %s's handler for %s is not in handlerOps", arch, op)
			}
		}
	}
	return order, nil
}
