//go:build quickjs_jit && !android && !ios && (linux || windows)

#include "go_asm.h"
#include "funcdata.h"
#include "textflag.h"

// jitLeafFast is where native code jumps for a leaf's call (abi.Encoding's
// LeafFast), as it jumps to jit's callGo: its context in DI, the call's
// description in CX, where the call goes on in AX. To the Go runtime it
// is, as callGo is, a function the Go function that entered the code
// called. It calls jitLeafGo and goes where it says, the result's number
// word in R11 and DI as it found it.
TEXT ·jitLeafFast(SB), NOSPLIT|NOFRAME, $0-0
	ADJSP $48
	NO_LOCAL_POINTERS
	MOVQ DI, 40(SP)
	MOVQ DI, 0(SP)
	MOVQ CX, 8(SP)
	MOVQ AX, 16(SP)
	CALL ·jitLeafGo(SB)
	MOVQ 24(SP), AX
	MOVQ 32(SP), R11
	MOVQ 40(SP), DI
	ADJSP $-48
	JMP AX

// jitLeafFastAddr is jitLeafFast's address.
TEXT ·jitLeafFastAddr(SB), NOSPLIT, $0-8
	LEAQ ·jitLeafFast(SB), AX
	MOVQ AX, ret+0(FP)
	RET

// jitGoFast is where native code jumps for any other call of Go whose
// site saves its live registers (abi.Encoding's GoFast): as jitLeafFast,
// the call's description in CX and where it goes on in AX. It calls
// jitGoDirect and goes where it says, DI as it found it.
TEXT ·jitGoFast(SB), NOSPLIT|NOFRAME, $0-0
	ADJSP $40
	NO_LOCAL_POINTERS
	MOVQ DI, 32(SP)
	MOVQ DI, 0(SP)
	MOVQ CX, 8(SP)
	MOVQ AX, 16(SP)
	CALL ·jitGoDirect(SB)
	MOVQ 24(SP), AX
	MOVQ 32(SP), DI
	ADJSP $-40
	JMP AX

// jitGoFastAddr is jitGoFast's address.
TEXT ·jitGoFastAddr(SB), NOSPLIT, $0-8
	LEAQ ·jitGoFast(SB), AX
	MOVQ AX, ret+0(FP)
	RET

// MATH_STUB is the routine of a Math function's call of Go
// (abi.Encoding's GoStubs, abi.GoStub): its operands in X0 and X1, where
// the call goes on in AX, its context in DI. To the Go runtime it is, as
// jitLeafFast is, a function the Go function that entered the code called.
// It calls fn and goes back, the result in X0 and DI as it found it.
#define MATH_STUB(name, fn) \
TEXT name(SB), NOSPLIT|NOFRAME, $0-0; \
	ADJSP $48; \
	NO_LOCAL_POINTERS; \
	MOVQ DI, 40(SP); \
	MOVQ AX, 32(SP); \
	MOVQ DI, 0(SP); \
	MOVSD X0, 8(SP); \
	MOVSD X1, 16(SP); \
	CALL fn(SB); \
	MOVSD 24(SP), X0; \
	MOVQ 32(SP), AX; \
	MOVQ 40(SP), DI; \
	ADJSP $-48; \
	JMP AX

MATH_STUB(·jitPowStub, ·jitPowGo)
MATH_STUB(·jitModStub, ·jitModGo)
MATH_STUB(·jitAtan2Stub, ·jitAtan2Go)
MATH_STUB(·jitHypotStub, ·jitHypotGo)

// jitMathStub is MATH_STUB's for Math's function of one (abi.GoStubMath),
// which function in CX.
TEXT ·jitMathStub(SB), NOSPLIT|NOFRAME, $0-0
	ADJSP $48
	NO_LOCAL_POINTERS
	MOVQ DI, 40(SP)
	MOVQ AX, 32(SP)
	MOVQ DI, 0(SP)
	MOVSD X0, 8(SP)
	MOVQ CX, 16(SP)
	CALL ·jitMathGo(SB)
	MOVSD 24(SP), X0
	MOVQ 32(SP), AX
	MOVQ 40(SP), DI
	ADJSP $-48
	JMP AX

// GO_STUB is the routine of another call of Go with one of its own
// (abi.GoStub): as jitGoFast, the call's description in CX and where it
// goes on in AX, its operands in the context's GoArgs. It calls fn, the
// operation's own Go, and goes where fn says, DI as it found it.
#define GO_STUB(name, fn) \
TEXT name(SB), NOSPLIT|NOFRAME, $0-0; \
	ADJSP $40; \
	NO_LOCAL_POINTERS; \
	MOVQ DI, 32(SP); \
	MOVQ DI, 0(SP); \
	MOVQ CX, 8(SP); \
	MOVQ AX, 16(SP); \
	CALL fn(SB); \
	MOVQ 24(SP), AX; \
	MOVQ 32(SP), DI; \
	ADJSP $-40; \
	JMP AX

// Extend the most recent ASCII builder when its keep cell already roots it.
TEXT ·jitAppendStub(SB), NOSPLIT|NOFRAME, $0-0
	MOVQ const_appendHost(DI), SI
	CMPB const_appendSetsPC(CX), $0
	JNE slow
	// A runtime that waits while the collector marks takes Go's way
	// while it marks (jitStubMarking); the flag is the context's.
	CMPB const_appendYield(SI), $0
	JEQ unmarked
	MOVQ const_appendMarking(DI), R8
	CMPB (R8), $0
	JNE slow
unmarked:
	CMPQ const_appendHook(SI), $0
	JNE slow
	CMPQ Runtime_meter(SI), $0
	JNE slow
	// Both operands are strings. The left is an owned ASCII builder,
	// the right a short flat ASCII string.
	MOVQ $const_appendTag, R8
	CMPQ const_appendArgs(DI), R8
	JNE slow
	CMPQ const_appendArgs+16(DI), R8
	JNE slow
	MOVQ const_appendArgs+8(DI), R9
	CMPB String_building(R9), $0
	JE slow
	CMPB String_ascii(R9), $0
	JE slow
	CMPQ String_length(R9), $const_appendCeiling
	JAE slow
	MOVQ const_appendArgs+24(DI), R10
	CMPQ String_left(R10), $0
	JNE slow
	CMPB String_ascii(R10), $0
	JE slow
	MOVQ String_s+8(R10), R13
	DECQ R13
	CMPQ R13, $(const_nativeAppendMax-1)
	JA slow
	INCQ R13
	// The result already roots the left operand. Match it against the
	// runtime's last builder and its flat tail before touching the buffer.
	MOVQ const_appendSiteKeep(CX), R11
	SHLQ $4, R11
	LEAQ const_appendKeep(DI)(R11*1), R11
	CMPQ 8(R11), R9
	JNE slow
	MOVQ const_appendJIT(SI), SI
	MOVQ jitState_builders+8(SI), DX
	TESTQ DX, DX
	JE slow
	DECQ DX
	IMULQ $jitBuilder__size, DX
	ADDQ jitState_builders(SI), DX
	CMPQ jitBuilder_s(DX), R9
	JNE slow
	MOVQ jitBuilder_buf+8(DX), BX
	ADDQ BX, R13
	CMPQ R13, jitBuilder_buf+16(DX)
	JA slow
	// All guards passed. Only scalar stores follow.
	MOVQ String_s(R10), R10
	MOVQ jitBuilder_buf(DX), R12
copyByte:
	MOVBLZX (R10), R8
	MOVB R8, (R12)(BX*1)
	INCQ R10
	INCQ BX
	CMPQ BX, R13
	JNE copyByte
	MOVQ $const_appendTag, R8
	MOVQ BX, R10
	SUBQ jitBuilder_buf+8(DX), R10
	ADDQ R10, String_length(R9)
	MOVQ BX, jitBuilder_buf+8(DX)
	MOVQ jitBuilder_tail(DX), R10
	MOVQ BX, String_s+8(R10)
	MOVQ BX, String_length(R10)
	INCQ jitState_appended(SI)
	MOVQ R8, (R11)
	MOVQ CX, const_appendLast(DI)
	MOVQ $0, const_appendState(DI)
	MOVQ $0, const_appendStatus(DI)
	MOVQ const_appendSiteOp(CX), DX
	MOVQ DX, const_appendOp(DI)
	MOVQ const_appendSiteKeep(CX), DX
	MOVQ DX, const_appendKeepIndex(DI)
	JMP AX
slow:
	JMP ·jitAppendSlowStub(SB)

GO_STUB(·jitAppendSlowStub, ·jitAppendGo)
GO_STUB(·jitAddStub, ·jitAddGo)
GO_STUB(·jitConcatStub, ·jitConcatGo)
GO_STUB(·jitDeleteStub, ·jitDeleteGo)
GO_STUB(·jitIndexOfStub, ·jitIndexOfGo)
GO_STUB(·jitIndexStub, ·jitIndexGo)
GO_STUB(·jitKeyedWriteStub, ·jitKeyedWriteGo)
GO_STUB(·jitHasStub, ·jitHasGo)
GO_STUB(·jitSetStub, ·jitSetGo)
GO_STUB(·jitForOfStub, ·jitForOfGo)
GO_STUB(·jitRestStub, ·jitRestGo)
GO_STUB(·jitStepStub, ·jitStepGo)
GO_STUB(·jitForInStub, ·jitForInGo)
GO_STUB(·jitCompareGoStub, ·jitCompareGo)
GO_STUB(·jitCompareRestStub, ·jitCompareRestGo)

// jitCompareStub is a branch's comparison Go makes whole (abi.GoStubCompare):
// where the runs may call by the handlers (abi.Context's Region, the
// jitState), its comparison is the feedback block's routine's (jitState's
// inCmpAt), which calls an operand's valueOf by the handlers; else Go's.
TEXT ·jitCompareStub(SB), NOSPLIT|NOFRAME, $0-0
	MOVQ const_cmpRegion(DI), R8
	TESTQ R8, R8
	JEQ viaGo
	MOVQ jitState_inCmpAt(R8), R8
	TESTQ R8, R8
	JEQ viaGo
	JMP R8
viaGo:
	JMP ·jitCompareGoStub(SB)

// STUB_ADDR is a routine's address.
#define STUB_ADDR(name, stub) \
TEXT name(SB), NOSPLIT, $0-8; \
	LEAQ stub(SB), AX; \
	MOVQ AX, ret+0(FP); \
	RET

STUB_ADDR(·jitPowStubAddr, ·jitPowStub)
STUB_ADDR(·jitModStubAddr, ·jitModStub)
STUB_ADDR(·jitAtan2StubAddr, ·jitAtan2Stub)
STUB_ADDR(·jitHypotStubAddr, ·jitHypotStub)
STUB_ADDR(·jitMathStubAddr, ·jitMathStub)
STUB_ADDR(·jitAppendStubAddr, ·jitAppendStub)
STUB_ADDR(·jitAddStubAddr, ·jitAddStub)
STUB_ADDR(·jitConcatStubAddr, ·jitConcatStub)
STUB_ADDR(·jitDeleteStubAddr, ·jitDeleteStub)
STUB_ADDR(·jitIndexOfStubAddr, ·jitIndexOfStub)
STUB_ADDR(·jitIndexStubAddr, ·jitIndexStub)
STUB_ADDR(·jitKeyedWriteStubAddr, ·jitKeyedWriteStub)
STUB_ADDR(·jitHasStubAddr, ·jitHasStub)
STUB_ADDR(·jitSetStubAddr, ·jitSetStub)
STUB_ADDR(·jitForOfStubAddr, ·jitForOfStub)
STUB_ADDR(·jitRestStubAddr, ·jitRestStub)
STUB_ADDR(·jitStepStubAddr, ·jitStepStub)
STUB_ADDR(·jitForInStubAddr, ·jitForInStub)
STUB_ADDR(·jitCompareStubAddr, ·jitCompareStub)
STUB_ADDR(·jitCompareRestStubAddr, ·jitCompareRestStub)

// jitRegExpRefillStub refills the active realm's matchBlock pool for n
// captures (1..4) from native RegExp glue code: DI holds *jitRegExpScratch,
// CX holds n, AX holds the return address. Preserves DI.
TEXT ·jitRegExpRefillStub(SB), NOSPLIT|NOFRAME, $0-0
	ADJSP $40
	NO_LOCAL_POINTERS
	MOVQ DI, 24(SP)
	MOVQ AX, 32(SP)
	MOVQ DI, 0(SP)
	MOVQ CX, 8(SP)
	CALL ·jitRegExpRefillGo(SB)
	MOVQ 24(SP), DI
	MOVQ 32(SP), AX
	ADJSP $-40
	JMP AX

STUB_ADDR(·jitRegExpRefillStubAddr, ·jitRegExpRefillStub)

// jitStrRefillStub handles cold pool refills and memo state transitions from
// native string routines: DI holds *jitStringScratch, CX holds action code,
// AX holds return address. Preserves DI.
TEXT ·jitStrRefillStub(SB), NOSPLIT|NOFRAME, $0-0
	ADJSP $40
	NO_LOCAL_POINTERS
	MOVQ DI, 24(SP)
	MOVQ AX, 32(SP)
	MOVQ DI, 0(SP)
	MOVQ CX, 8(SP)
	CALL ·jitStrRefillGo(SB)
	MOVQ 24(SP), DI
	MOVQ 32(SP), AX
	ADJSP $-40
	JMP AX

STUB_ADDR(·jitStrRefillStubAddr, ·jitStrRefillStub)
