//go:build quickjs_jit && !android && !ios && (darwin || linux)

#include "go_asm.h"
#include "funcdata.h"
#include "textflag.h"

// jitLeafFast is amd64's: native code's context in R0, the call's
// description in R17, where the call goes on in R15, SP and the link
// register as the Go function that entered the code left them, as jit's
// callGo takes them; the result's number word comes back in R16.
TEXT ·jitLeafFast(SB), NOSPLIT|NOFRAME, $0-0
	SUB $64, RSP
	NO_LOCAL_POINTERS
	MOVD R30, 0(RSP)
	MOVD R0, 48(RSP)
	MOVD R0, 8(RSP)
	MOVD R17, 16(RSP)
	MOVD R15, 24(RSP)
	BL ·jitLeafGo(SB)
	MOVD 32(RSP), R15
	MOVD 40(RSP), R16
	MOVD 48(RSP), R0
	MOVD 0(RSP), R30
	ADD $64, RSP
	JMP (R15)

// jitLeafFastAddr is jitLeafFast's address.
TEXT ·jitLeafFastAddr(SB), NOSPLIT, $0-8
	MOVD $·jitLeafFast(SB), R0
	MOVD R0, ret+0(FP)
	RET

// jitGoFast is amd64's: the context in R0, the description in R17, where
// the call goes on in R15.
TEXT ·jitGoFast(SB), NOSPLIT|NOFRAME, $0-0
	SUB $48, RSP
	NO_LOCAL_POINTERS
	MOVD R30, 0(RSP)
	MOVD R0, 40(RSP)
	MOVD R0, 8(RSP)
	MOVD R17, 16(RSP)
	MOVD R15, 24(RSP)
	BL ·jitGoDirect(SB)
	MOVD 32(RSP), R15
	MOVD 40(RSP), R0
	MOVD 0(RSP), R30
	ADD $48, RSP
	JMP (R15)

// jitGoFastAddr is jitGoFast's address.
TEXT ·jitGoFastAddr(SB), NOSPLIT, $0-8
	MOVD $·jitGoFast(SB), R0
	MOVD R0, ret+0(FP)
	RET

// MATH_STUB is amd64's: the operands in F0 and F1, where the call goes on
// in R15, the context in R0, SP and the link register as the Go function
// that entered the code left them; the result comes back in F0.
#define MATH_STUB(name, fn) \
TEXT name(SB), NOSPLIT|NOFRAME, $0-0; \
	SUB $64, RSP; \
	NO_LOCAL_POINTERS; \
	MOVD R30, 0(RSP); \
	MOVD R0, 48(RSP); \
	MOVD R15, 40(RSP); \
	MOVD R0, 8(RSP); \
	FMOVD F0, 16(RSP); \
	FMOVD F1, 24(RSP); \
	BL fn(SB); \
	FMOVD 32(RSP), F0; \
	MOVD 40(RSP), R15; \
	MOVD 48(RSP), R0; \
	MOVD 0(RSP), R30; \
	ADD $64, RSP; \
	JMP (R15)

MATH_STUB(·jitPowStub, ·jitPowGo)
MATH_STUB(·jitModStub, ·jitModGo)
MATH_STUB(·jitAtan2Stub, ·jitAtan2Go)
MATH_STUB(·jitHypotStub, ·jitHypotGo)

// jitMathStub is amd64's: which function in R17.
TEXT ·jitMathStub(SB), NOSPLIT|NOFRAME, $0-0
	SUB $64, RSP
	NO_LOCAL_POINTERS
	MOVD R30, 0(RSP)
	MOVD R0, 48(RSP)
	MOVD R15, 40(RSP)
	MOVD R0, 8(RSP)
	FMOVD F0, 16(RSP)
	MOVD R17, 24(RSP)
	BL ·jitMathGo(SB)
	FMOVD 32(RSP), F0
	MOVD 40(RSP), R15
	MOVD 48(RSP), R0
	MOVD 0(RSP), R30
	ADD $64, RSP
	JMP (R15)

// GO_STUB is amd64's: the description in R17, where the call goes on in
// R15, the context in R0, the operands in its GoArgs.
#define GO_STUB(name, fn) \
TEXT name(SB), NOSPLIT|NOFRAME, $0-0; \
	SUB $48, RSP; \
	NO_LOCAL_POINTERS; \
	MOVD R30, 0(RSP); \
	MOVD R0, 40(RSP); \
	MOVD R0, 8(RSP); \
	MOVD R17, 16(RSP); \
	MOVD R15, 24(RSP); \
	BL fn(SB); \
	MOVD 32(RSP), R15; \
	MOVD 40(RSP), R0; \
	MOVD 0(RSP), R30; \
	ADD $48, RSP; \
	JMP (R15)

// Extend the most recent ASCII builder when its keep cell already roots it.
TEXT ·jitAppendStub(SB), NOSPLIT|NOFRAME, $0-0
	MOVD const_appendHost(R0), R1
	MOVBU const_appendSetsPC(R17), R2
	CBNZ R2, slow
	// A runtime that waits while the collector marks takes Go's way
	// while it marks (jitStubMarking); the flag is the context's.
	MOVBU const_appendYield(R1), R2
	CBZ R2, unmarked
	MOVD const_appendMarking(R0), R2
	MOVBU (R2), R2
	CBNZ R2, slow
unmarked:
	MOVD const_appendHook(R1), R2
	CBNZ R2, slow
	MOVD Runtime_meter(R1), R2
	CBNZ R2, slow
	// Both operands are strings. The left is an owned ASCII builder,
	// the right a short flat ASCII string.
	MOVD $const_appendTag, R3
	MOVD const_appendArgs(R0), R2
	CMP R2, R3
	BNE slow
	MOVD const_appendArgs+16(R0), R2
	CMP R2, R3
	BNE slow
	MOVD const_appendArgs+8(R0), R4
	MOVBU String_building(R4), R2
	CBZ R2, slow
	MOVBU String_ascii(R4), R2
	CBZ R2, slow
	MOVD String_length(R4), R2
	MOVD $const_appendCeiling, R5
	CMP R5, R2
	BHS slow
	MOVD const_appendArgs+24(R0), R5
	MOVD String_left(R5), R2
	CBNZ R2, slow
	MOVBU String_ascii(R5), R2
	CBZ R2, slow
	MOVD String_s+8(R5), R10
	SUB $1, R10, R2
	CMP $(const_nativeAppendMax-1), R2
	BHI slow
	// The result already roots the left operand. Match it against the
	// runtime's last builder and its flat tail before touching the buffer.
	MOVD const_appendSiteKeep(R17), R6
	ADD R6<<4, R0, R7
	MOVD const_appendKeep+8(R7), R2
	CMP R4, R2
	BNE slow
	MOVD const_appendJIT(R1), R1
	MOVD jitState_builders+8(R1), R2
	CBZ R2, slow
	SUB $1, R2
	MOVD $jitBuilder__size, R8
	MUL R8, R2
	MOVD jitState_builders(R1), R8
	ADD R2, R8
	MOVD jitBuilder_s(R8), R2
	CMP R4, R2
	BNE slow
	MOVD jitBuilder_buf+8(R8), R2
	MOVD jitBuilder_buf+16(R8), R9
	ADD R2, R10, R10
	CMP R9, R10
	BHI slow
	// All guards passed. Only scalar stores follow.
	MOVD String_s(R5), R5
	MOVD jitBuilder_buf(R8), R9
copyByte:
	MOVBU.P 1(R5), R12
	MOVB R12, (R9)(R2)
	ADD $1, R2
	CMP R10, R2
	BNE copyByte
	MOVD jitBuilder_buf+8(R8), R9
	SUB R9, R2, R10
	MOVD String_length(R4), R9
	ADD R10, R9
	MOVD R9, String_length(R4)
	MOVD R2, jitBuilder_buf+8(R8)
	MOVD jitBuilder_tail(R8), R10
	MOVD R2, String_s+8(R10)
	MOVD R2, String_length(R10)
	MOVD jitState_appended(R1), R2
	ADD $1, R2
	MOVD R2, jitState_appended(R1)
	MOVD R3, const_appendKeep(R7)
	MOVD R17, const_appendLast(R0)
	MOVD ZR, const_appendState(R0)
	MOVD ZR, const_appendStatus(R0)
	MOVD const_appendSiteOp(R17), R2
	MOVD R2, const_appendOp(R0)
	MOVD R6, const_appendKeepIndex(R0)
	JMP (R15)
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

// jitCompareStub is amd64's: the feedback block's routine where the runs
// may call by the handlers, R30 as native code left it; else Go's.
TEXT ·jitCompareStub(SB), NOSPLIT|NOFRAME, $0-0
	MOVD const_cmpRegion(R0), R1
	CBZ R1, viaGo
	MOVD jitState_inCmpAt(R1), R1
	CBZ R1, viaGo
	JMP (R1)
viaGo:
	JMP ·jitCompareGoStub(SB)

// STUB_ADDR is a routine's address.
#define STUB_ADDR(name, stub) \
TEXT name(SB), NOSPLIT, $0-8; \
	MOVD $stub(SB), R0; \
	MOVD R0, ret+0(FP); \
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

// jitRegExpRefillStub is amd64's: R0 holds *jitRegExpScratch, R17 holds n,
// R15 holds the return address. Preserves R0 and R30.
TEXT ·jitRegExpRefillStub(SB), NOSPLIT|NOFRAME, $0-0
	SUB $48, RSP
	NO_LOCAL_POINTERS
	MOVD R30, 0(RSP)
	MOVD R0, 24(RSP)
	MOVD R15, 32(RSP)
	MOVD R0, 8(RSP)
	MOVD R17, 16(RSP)
	BL ·jitRegExpRefillGo(SB)
	MOVD 24(RSP), R0
	MOVD 32(RSP), R15
	MOVD 0(RSP), R30
	ADD $48, RSP
	JMP (R15)

STUB_ADDR(·jitRegExpRefillStubAddr, ·jitRegExpRefillStub)

// jitStrRefillStub is amd64's: R0 holds *jitStringScratch, R17 holds action
// code, R15 holds return address. Preserves R0 and R30.
TEXT ·jitStrRefillStub(SB), NOSPLIT|NOFRAME, $0-0
	SUB $48, RSP
	NO_LOCAL_POINTERS
	MOVD R30, 0(RSP)
	MOVD R0, 24(RSP)
	MOVD R15, 32(RSP)
	MOVD R0, 8(RSP)
	MOVD R17, 16(RSP)
	BL ·jitStrRefillGo(SB)
	MOVD 24(RSP), R0
	MOVD 32(RSP), R15
	MOVD 0(RSP), R30
	ADD $48, RSP
	JMP (R15)

STUB_ADDR(·jitStrRefillStubAddr, ·jitStrRefillStub)
