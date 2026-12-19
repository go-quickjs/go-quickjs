package ast

// Op identifies a unary, update, binary, logical or assignment operator.
type Op uint8

const (
	OpNone Op = iota

	// Binary and unary +/- operators.
	OpAdd
	OpSub
	OpMul
	OpDiv
	OpMod
	OpPow
	OpBitAnd
	OpBitOr
	OpBitXor
	OpShl
	OpShr
	OpUShr
	OpEq
	OpNe
	OpStrictEq
	OpStrictNe
	OpLt
	OpLe
	OpGt
	OpGe
	OpIn
	OpInstanceOf

	// Logical operators.
	OpAnd
	OpOr
	OpNullish

	// Assignment operators.
	OpAssign
	OpAddAssign
	OpSubAssign
	OpMulAssign
	OpDivAssign
	OpModAssign
	OpPowAssign
	OpBitAndAssign
	OpBitOrAssign
	OpBitXorAssign
	OpShlAssign
	OpShrAssign
	OpUShrAssign
	OpAndAssign
	OpOrAssign
	OpNullishAssign

	// Unary-only operators.
	OpNot
	OpBitNot
	OpTypeof
	OpVoid
	OpDelete

	// Update operators.
	OpInc
	OpDec

	OpCount
)

var opStrings = [OpCount]string{
	OpAdd:           "+",
	OpSub:           "-",
	OpMul:           "*",
	OpDiv:           "/",
	OpMod:           "%",
	OpPow:           "**",
	OpBitAnd:        "&",
	OpBitOr:         "|",
	OpBitXor:        "^",
	OpShl:           "<<",
	OpShr:           ">>",
	OpUShr:          ">>>",
	OpEq:            "==",
	OpNe:            "!=",
	OpStrictEq:      "===",
	OpStrictNe:      "!==",
	OpLt:            "<",
	OpLe:            "<=",
	OpGt:            ">",
	OpGe:            ">=",
	OpIn:            "in",
	OpInstanceOf:    "instanceof",
	OpAnd:           "&&",
	OpOr:            "||",
	OpNullish:       "??",
	OpAssign:        "=",
	OpAddAssign:     "+=",
	OpSubAssign:     "-=",
	OpMulAssign:     "*=",
	OpDivAssign:     "/=",
	OpModAssign:     "%=",
	OpPowAssign:     "**=",
	OpBitAndAssign:  "&=",
	OpBitOrAssign:   "|=",
	OpBitXorAssign:  "^=",
	OpShlAssign:     "<<=",
	OpShrAssign:     ">>=",
	OpUShrAssign:    ">>>=",
	OpAndAssign:     "&&=",
	OpOrAssign:      "||=",
	OpNullishAssign: "??=",
	OpNot:           "!",
	OpBitNot:        "~",
	OpTypeof:        "typeof",
	OpVoid:          "void",
	OpDelete:        "delete",
	OpInc:           "++",
	OpDec:           "--",
}

// String returns the operator's source spelling.
func (o Op) String() string {
	if o < OpCount {
		return opStrings[o]
	}
	return ""
}

var compoundBinaryOp = [OpCount]Op{
	OpAddAssign:    OpAdd,
	OpSubAssign:    OpSub,
	OpMulAssign:    OpMul,
	OpDivAssign:    OpDiv,
	OpModAssign:    OpMod,
	OpPowAssign:    OpPow,
	OpBitAndAssign: OpBitAnd,
	OpBitOrAssign:  OpBitOr,
	OpBitXorAssign: OpBitXor,
	OpShlAssign:    OpShl,
	OpShrAssign:    OpShr,
	OpUShrAssign:   OpUShr,
}

// BinaryOp returns the underlying binary operator for a compound assignment
// operator (e.g. OpAddAssign -> OpAdd), or OpNone otherwise.
func (o Op) BinaryOp() Op {
	if o < OpCount {
		return compoundBinaryOp[o]
	}
	return OpNone
}
