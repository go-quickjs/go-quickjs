//go:build amd64 || arm64

package baseline

import (
	"github.com/go-quickjs/go-quickjs/internal/bytecode"
)

// The typed mode compiles a template's typed code (Template.Typed: asm.js's
// T, docs/register-interpreter.md, "Typed code"): every register of one
// kind for the whole function -- an I register an int32 in its number
// word's low 32 bits, an F register a float64 of any NaN, a V register a
// Value -- so its operations need no tags and miss nowhere but where the
// typed handlers leave to Go: a conversion of a Value that is no number, a
// box into a slot holding a pointer, a module variable that holds none.
// Each operation's template is the typed handler's (nativegen's
// amd64_typed.go) over its slots' fixed offsets: the operands loaded, the
// result stored, nothing held across instructions. The ordinary
// operations typed code holds -- calls, returns, upvalues -- run by their
// handlers through the typed baseline table, whose resume stub finds each
// frame's code.

// typedJumps are the typed compare-and-branches: by SC.
var typedJumps = map[bytecode.ROp]bool{
	bytecode.TJLtS: true, bytecode.TJLeS: true, bytecode.TJLtU: true, bytecode.TJLeU: true,
	bytecode.TJEq: true, bytecode.TJNe: true,
	bytecode.TJLtSI: true, bytecode.TJLeSI: true, bytecode.TJGtSI: true, bytecode.TJGeSI: true,
	bytecode.TJEqI: true, bytecode.TJNeI: true, bytecode.TJZ: true, bytecode.TJNZ: true,
	bytecode.TJFLt: true, bytecode.TJFNLt: true, bytecode.TJFLe: true, bytecode.TJFNLe: true,
	bytecode.TJFEq: true, bytecode.TJFNe: true,
}

// typedTemplated reports whether typedOp has a template for op.
func typedTemplated(op bytecode.ROp) bool {
	switch op {
	case bytecode.RNop, bytecode.RJmp,
		bytecode.TMov, bytecode.TIConst, bytecode.TFConst, bytecode.TConvI, bytecode.TConvF,
		bytecode.TIBox, bytecode.TUBox, bytecode.TFBox,
		bytecode.TAdd, bytecode.TSub, bytecode.TMul, bytecode.TDivS, bytecode.TDivU, bytecode.TRemS, bytecode.TRemU,
		bytecode.TAnd, bytecode.TOr, bytecode.TXor, bytecode.TShl, bytecode.TShr, bytecode.TUShr,
		bytecode.TAddI, bytecode.TAndI, bytecode.TOrI, bytecode.TXorI, bytecode.TShlI, bytecode.TShrI, bytecode.TUShrI,
		bytecode.TNeg, bytecode.TNot, bytecode.TLNot,
		bytecode.TLtS, bytecode.TLeS, bytecode.TLtU, bytecode.TLeU, bytecode.TEq, bytecode.TNe,
		bytecode.TFAdd, bytecode.TFSub, bytecode.TFMul, bytecode.TFDiv, bytecode.TFNeg, bytecode.TFAbs,
		bytecode.TFSqrt, bytecode.TFRound, bytecode.TFLt, bytecode.TFLe, bytecode.TFEq, bytecode.TFNe,
		bytecode.TI2FS, bytecode.TI2FU, bytecode.TF2I,
		bytecode.TLd8S, bytecode.TLd8U, bytecode.TLd16S, bytecode.TLd16U, bytecode.TLd32, bytecode.TLdF32, bytecode.TLdF64,
		bytecode.TSt8, bytecode.TSt16, bytecode.TSt32, bytecode.TStF32, bytecode.TStF64,
		bytecode.TGGetI, bytecode.TGGetF, bytecode.TGSetI, bytecode.TGSetF:
		return true
	}
	return typedJumps[op]
}
