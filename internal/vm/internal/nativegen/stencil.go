package nativegen

import (
	"fmt"
	"go/format"
	"slices"
	"strings"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
)

// TODO: to be removed (docs/jit-design.md, "To be removed: the stencils"):
// no runtime copies the stencils. The constants and blUnfused written with
// them are used and stay.
//
// The baseline tier's stencils (internal/jit/README.md, "The baseline
// tier"): each operation's handler of the feedback dispatcher -- its
// feedback variant's part and plain's body -- emitted again by the same
// emitter, as machine code with holes, which package vm's baseline
// compiler copies in a function's order and patches. What the emitter
// makes otherwise in a stencil:
//
//   - the instruction is in RAX from the stencil's first instruction,
//     movabs RAX, its word (holeWord), where the dispatch had loaded it,
//     so that the handler's code decodes its operands as it does;
//   - next adds 8 to RBX, as the handler does, and jumps to the next
//     instruction's code (holeNext), which follows: the compiler drops the
//     jump that ends the stencil's own path;
//   - a branch taken moves RBX to its target as the handler does and jumps
//     to the target's code (holeBranchSC, holeBranchBC), its offset the
//     instruction's field the handler read it from;
//   - a miss -- the handler's exit, taken before it writes anything --
//     reloads RAX and jumps through the baseline table to plain's handler
//     of the operation (stencilMissSlot), which does what the interpreter
//     does and dispatches, through the baseline table, back into baseline
//     code;
//   - its out-of-line code is its cold part, which the compiler lays after
//     the function's code: the jumps between the two parts are relocated
//     (holeRel).
//
// RBX stays the instruction's address throughout, as in the handlers, so
// that what reads it -- the lattice's byte, an exit, the barrier's
// routine -- reads what it reads in the interpreter.

// The holes' kinds.
const (
	// holeWord is a movabs's 64-bit immediate: the instruction's word.
	holeWord = 1 + iota
	// holeNext is a jump's rel32 to the next instruction's code.
	holeNext
	// holeBranchSC and holeBranchBC are a jump's rel32 to the code of the
	// instruction int16(SC) or int32(BC) past the next.
	holeBranchSC
	holeBranchBC
	// holeRel is a rel32 between the stencil's parts: its arg is the
	// target's offset in the stencil.
	holeRel
	// holeNext2 is a jump's rel32 to the code of the instruction after
	// the next, past a fused operation's partner.
	holeNext2
	// holeA16, holeB16 and holeC16 are a mov's 32-bit immediate: the
	// register A, B or C times 16, its offset in the window; holeSB,
	// holeSC and holeBC, sign-extended: B or C as a signed 16-bit
	// immediate, BC as a signed 32-bit one.
	holeA16
	holeB16
	holeC16
	holeSB
	holeSC
	holeBC
	// holeLattice is a movabs's 64-bit immediate: the address of the
	// instruction's byte of its template's operand lattice, plus arg.
	holeLattice
	// holeMiss is the stencil's miss, eleven bytes: a reload of RAX and a
	// jump through the baseline table's slot arg, which a compile that
	// counts the misses sends through a count of its own.
	holeMiss
)

// Stencil is an operation's stencil: its code, the first Hot bytes the
// part on the function's own path, the rest its cold part, and its holes.
type Stencil struct {
	Op    bytecode.ROp
	Code  []byte
	Hot   int
	Holes []Hole
}

// Hole is a stencil's hole: where it is, its kind, and its kind's
// argument.
type Hole struct {
	At   int32
	Kind uint8
	Arg  int32
}

// stencilOps are the operations the baseline tier has stencils of: those
// whose fast path is short and runs often. Every other operation's
// instruction runs its handler, entered from baseline code and back into
// it. An operation of the list whose stencil the generator cannot make
// (stencilGen's checks) is a generation error.
var stencilOps = []bytecode.ROp{
	bytecode.RNop, bytecode.RMove, bytecode.RLoadConst, bytecode.RGetGlobal,
	bytecode.RLoadInt, bytecode.RLoadUndef, bytecode.RLoadNull, bytecode.RLoadTrue,
	bytecode.RLoadFalse, bytecode.RLoadUninit, bytecode.RLoadEmpty,
	bytecode.RGetUpval, bytecode.RSetUpval, bytecode.RJLtU, bytecode.RSetGlobal,
	bytecode.RAddProp, bytecode.RAddPropI,
	bytecode.RJNLtU, bytecode.RJLeU, bytecode.RJNLeU, bytecode.RJEq, bytecode.RJNe,
	bytecode.RAdd, bytecode.RSub, bytecode.RMul, bytecode.RAddI, bytecode.RSubI,
	bytecode.RInc, bytecode.RDec, bytecode.RPostInc,
	bytecode.RAndI, bytecode.ROrI, bytecode.RShlI, bytecode.RShrI, bytecode.RBitAnd,
	bytecode.RJmp, bytecode.RJLt, bytecode.RJNLt, bytecode.RJNGt, bytecode.RJGe, bytecode.RJNGe,
	bytecode.RJLtI, bytecode.RJNLtI, bytecode.RJLeI, bytecode.RJNLeI,
	bytecode.RJGtI, bytecode.RJNGtI, bytecode.RJGeI, bytecode.RJNGeI, bytecode.RJNeI,
	bytecode.RJmpF, bytecode.RJmpT, bytecode.RJEqI, bytecode.RUnary,
	bytecode.RJNull, bytecode.RJNotNull,
	bytecode.RJSEqI, bytecode.RJSEq, bytecode.RJSNe, bytecode.RJSNeI,
	bytecode.RGetProp, bytecode.RGetMethod, bytecode.RSetProp,
	bytecode.RGetIndex, bytecode.RGetIndexI,
	bytecode.RSetIndex, bytecode.RSetIndexI,
	bytecode.RTypeof, bytecode.RGetLength,
	bytecode.RBitOr, bytecode.RBitXor, bytecode.RShl, bytecode.RShr, bytecode.RUShr,
	bytecode.RXorI, bytecode.RUShrI, bytecode.RJLe, bytecode.RJNLe, bytecode.RJGt,
	bytecode.RPostDec,
	bytecode.RJTypeof,
	bytecode.RMulI, bytecode.RAddI32, bytecode.RSubI32, bytecode.RAddII32,
	bytecode.RStepJLt, bytecode.RStepJLe, bytecode.RStepJLtI, bytecode.RStepJGtI, bytecode.RStepJGeI,
	bytecode.RStepJLeU,
}

// The baseline table (regNativeBaselineTable): what R13 is in a frame
// whose template has baseline code. Its operations' entries are the resume
// stub (amd64_feedback.go's blResume), which finds the code of the
// instruction at RBX by the template's pc map; past them, the feedback
// variant's table's slots after its operations' (slotExit, slotExitRet,
// slotPlain, slotBL), so that a feedback handler run from baseline code
// finds plain's code where it does in its own table; then the feedback
// table's operations' entries, which an instruction with no stencil runs
// (blSlotHandler); then the feedback table's own address, which the
// resume stub goes back to where the template's code is gone
// (blSlotInterp). The feedback table's last slot, slotBL, is the baseline
// table's address, which its handlers switch R13 to where a frame's
// template has baseline code.

// blSlotBL is the feedback table's slot of the baseline table's address,
// its last.
func blSlotBL() int { return variantSlots + len(feedbackVariant().overrides) }

// blSlotHandler is the baseline table's slot of op's feedback handler.
func blSlotHandler(op bytecode.ROp) int { return blSlotBL() + 1 + int(op) }

// blSlotInterp is the baseline table's slot of the feedback table's
// address.
func blSlotInterp() int { return blSlotBL() + 1 + 256 }

// blTableSize is the baseline table's size in bytes.
func blTableSize() int { return 8 * (blSlotInterp() + 1) }

// feedbackVariant is the feedback variant.
func feedbackVariant() *variant { return variants[1] }

// stencilMissSlot is the baseline table's slot a stencil of op misses to:
// plain's handler of op, past the feedback variant's record, which the
// stencil has made (a lattice's or a mark's again would be harmless, a
// count's not).
func stencilMissSlot(op bytecode.ROp) int {
	if fb := feedbackVariant(); fb.has(op) {
		return fb.slotPlain(op)
	}
	return blSlotHandler(op)
}

// stencilFile writes the stencils of goarch as package vm's data
// (jit_stencils_<goarch>.go), built with the JIT alone: blStencilCode, every
// stencil's code in one string, and blStencils, each operation's stencil
// by its offset in it, its length, its hot part's and its holes in
// blStencilHoles. An architecture with none yet writes an empty set.
func stencilFile(goarch string, set []Stencil) File {
	var s strings.Builder
	fmt.Fprintf(&s, "// Code generated by nativegen (internal/vm/internal/nativegen). DO NOT EDIT.\n\n")
	fmt.Fprintf(&s, "//go:build %s && %s\n\n", jitBuild, goarch)
	s.WriteString("package vm\n\n")
	fmt.Fprintf(&s, "// blHandlerBase is the baseline table's slot of the first operation's\n// feedback handler (nativegen's blSlotHandler).\nconst blHandlerBase = %d\n\n", blSlotHandler(0))
	fmt.Fprintf(&s, "// blTypedHandlerBase is the typed baseline table's slot of the first\n// operation's typed handler (nativegen's typedBLHandlerBase).\nconst blTypedHandlerBase = %d\n\n", typedBLHandlerBase())
	s.WriteString("// blUnfused is, of each fused operation the feedback dispatcher runs\n" +
		"// unfused, the operation whose handler runs it (feedbackUnfused): its own\n" +
		"// entry of the feedback table jumps through the table's entry of that one,\n" +
		"// which the baseline table's is not.\nvar blUnfused = [256]uint8{\n")
	var fused []bytecode.ROp
	for op := range feedbackUnfused {
		fused = append(fused, op)
	}
	slices.Sort(fused)
	for _, op := range fused {
		fmt.Fprintf(&s, "\t%d: %d, // %s: %s\n", int(op), int(feedbackUnfused[op]), op, feedbackUnfused[op])
	}
	s.WriteString("}\n\n")
	size := 0
	for _, st := range set {
		size += len(st.Code)
	}
	fmt.Fprintf(&s, "// blStencilCode is the baseline tier's stencils on %s, %d operations' in\n", goarch, len(set))
	fmt.Fprintf(&s, "// %d bytes (nativegen's stencil.go).\n", size)
	s.WriteString("const blStencilCode = \"\" +\n")
	var all []byte
	for _, st := range set {
		all = append(all, st.Code...)
	}
	for i := 0; i < len(all); i += 32 {
		line := all[i:min(i+32, len(all))]
		s.WriteString("\t\"")
		for _, c := range line {
			fmt.Fprintf(&s, "\\x%02x", c)
		}
		s.WriteString("\"")
		if i+32 < len(all) {
			s.WriteString(" +")
		}
		s.WriteString("\n")
	}
	if len(all) == 0 {
		s.WriteString("\t\"\"\n")
	}
	s.WriteString("\n// blStencilHoles are the stencils' holes, each stencil's in a run.\n")
	s.WriteString("var blStencilHoles = [...]blHole{\n")
	n := 0
	for _, st := range set {
		for _, h := range st.Holes {
			fmt.Fprintf(&s, "\t{at: %d, kind: %d, arg: %d},\n", h.At, h.Kind, h.Arg)
			n++
		}
	}
	if n == 0 {
		s.WriteString("\t{},\n")
	}
	s.WriteString("}\n\n")
	s.WriteString("// blStencils are the stencils by operation: where each is in\n// blStencilCode, its length, its hot part's, and its holes' run in\n// blStencilHoles. An operation with none has length 0.\n")
	s.WriteString("var blStencils = [256]blStencil{\n")
	off, hole := 0, 0
	for _, st := range set {
		fmt.Fprintf(&s, "\t%d: {off: %d, n: %d, hot: %d, holes: %d, nholes: %d}, // %s\n",
			int(st.Op), off, len(st.Code), st.Hot, hole, len(st.Holes), st.Op)
		off += len(st.Code)
		hole += len(st.Holes)
	}
	s.WriteString("}\n")
	data, err := format.Source([]byte(s.String()))
	if err != nil {
		panic("nativegen: the stencils' file: " + err.Error())
	}
	return File{Name: "jit_stencils_" + goarch + ".go", Data: data}
}

// stencilSet orders set by operation.
func stencilSet(set []Stencil) []Stencil {
	slices.SortFunc(set, func(a, b Stencil) int { return int(a.Op) - int(b.Op) })
	return set
}
