//go:build arm64

#include "go_asm.h"
#include "funcdata.h"
#include "textflag.h"

// The native handlers' entry, their store of a pointer with the write
// barrier and their call of a Go handler on arm64 (native_run.go),
// amd64's in arm64's convention. The code never touches R28 (g), R29 (the
// frame pointer) or R30, which holds nativeEnter's return to nativeRun
// from the entry on: nativeStoreRef and nativeCallH are functions
// nativeRun called, to the Go runtime, as the JIT's callGo is, their
// return address saved where a frame's is. Neither writes the word below
// the stack pointer they are entered with, which holds nativeRun's
// caller's frame pointer (Go's arm64 frames save it at -8(RSP)).

// nativeEnter is amd64's: the code entered at code, or at the context's
// enterAt, cleared, with the entry's reload (nativegen's reload(true)):
// the barrier's flag, and the pinned registers.
TEXT ·nativeEnter(SB), NOSPLIT|NOFRAME, $0-16
	MOVD code+0(FP), R16
	MOVD ctx+8(FP), R25
	MOVD nativeCtx_enterAt(R25), R17
	CBNZ R17, at
	JMP (R16)
at:
	MOVD ZR, nativeCtx_enterAt(R25)
	MOVD nativeCtx_wb(R25), R7
	MOVBU (R7), R7
	MOVD nativeCtx_ip(R25), R19
	MOVD nativeCtx_regs(R25), R20
	MOVD nativeCtx_table(R25), R21
	MOVD nativeCtx_ic(R25), R22
	MOVD nativeCtx_budget(R25), R23
	MOVD nativeCtx_tagBase(R25), R24
	MOVD nativeCtx_cageBase(R25), R14
	MOVD nativeCtx_objBits(R25), R13
	JMP (R17)

// nativeStoreRef stores the pointer in R1 at the slot in R0 by
// nativeStoreRefGo, with the write barrier, and goes on at R16, R19 to R25
// kept and the barrier flag in R7 refreshed.
TEXT ·nativeStoreRef(SB), NOSPLIT|NOFRAME, $0-0
	SUB $96, RSP
	NO_LOCAL_POINTERS
	MOVD R30, 0(RSP)
	STP (R0, R1), 8(RSP)
	STP (R25, R16), 24(RSP)
	STP (R19, R20), 40(RSP)
	STP (R21, R22), 56(RSP)
	STP (R23, R24), 72(RSP)
	BL ·nativeStoreRefGo(SB)
	LDP 72(RSP), (R23, R24)
	LDP 56(RSP), (R21, R22)
	LDP 40(RSP), (R19, R20)
	LDP 24(RSP), (R25, R16)
	MOVD 0(RSP), R30
	ADD $96, RSP
	MOVD nativeCtx_wb(R25), R7
	MOVBU (R7), R7
	MOVD nativeCtx_cageBase(R25), R14
	MOVD nativeCtx_objBits(R25), R13
	JMP (R16)

TEXT ·nativeStoreRefAddr(SB), NOSPLIT, $0-8
	MOVD $·nativeStoreRef(SB), R0
	MOVD R0, ret+0(FP)
	RET

// nativeStoreRefClobber is nativeStoreRef with junk first in every register
// but its arguments', those it keeps and those the code never touches.
TEXT ·nativeStoreRefClobber(SB), NOSPLIT|NOFRAME, $0-0
	MOVD $0x7ff5a5a5a5a5a5a5, R2
	MOVD R2, R3
	MOVD R2, R4
	MOVD R2, R5
	MOVD R2, R6
	MOVD R2, R7
	MOVD R2, R8
	MOVD R2, R9
	MOVD R2, R10
	MOVD R2, R11
	MOVD R2, R12
	MOVD R2, R13
	MOVD R2, R14
	MOVD R2, R15
	MOVD R2, R17
	MOVD R2, R26
	FMOVD R2, F0
	FMOVD R2, F1
	FMOVD R2, F2
	FMOVD R2, F3
	FMOVD R2, F4
	FMOVD R2, F5
	FMOVD R2, F6
	FMOVD R2, F7
	FMOVD R2, F8
	FMOVD R2, F9
	FMOVD R2, F10
	FMOVD R2, F11
	FMOVD R2, F12
	FMOVD R2, F13
	FMOVD R2, F14
	FMOVD R2, F15
	FMOVD R2, F16
	FMOVD R2, F17
	FMOVD R2, F18
	FMOVD R2, F19
	FMOVD R2, F20
	FMOVD R2, F21
	FMOVD R2, F22
	FMOVD R2, F23
	FMOVD R2, F24
	FMOVD R2, F25
	FMOVD R2, F26
	FMOVD R2, F27
	FMOVD R2, F28
	FMOVD R2, F29
	FMOVD R2, F30
	FMOVD R2, F31
	JMP ·nativeStoreRef(SB)

TEXT ·nativeStoreRefClobberAddr(SB), NOSPLIT, $0-8
	MOVD $·nativeStoreRefClobber(SB), R0
	MOVD R0, ret+0(FP)
	RET

TEXT ·nativeHandlersAddr(SB), NOSPLIT, $0-8
	MOVD $·regNativeHandlers(SB), R0
	MOVD R0, ret+0(FP)
	RET

TEXT ·nativeTableAddr(SB), NOSPLIT, $0-8
	MOVD $·regNativeTable(SB), R0
	MOVD R0, ret+0(FP)
	RET

// nativeCallH calls the Go handler whose func value is in R26 for native
// code, which jumps here: its arguments in R0 to R3, by Go's internal
// convention (ABIInternal), the context in R25. The handler's arguments'
// spill room is 8(RSP) to 40(RSP), the context is kept at 48(RSP), and
// 56(RSP) is left alone (above). It goes on at the context's after, the
// result in R0, the context in R25 and the refreshed barrier flag in R7.
TEXT ·nativeCallH(SB), NOSPLIT|NOFRAME, $0-0
	SUB $64, RSP
	NO_LOCAL_POINTERS
	MOVD R30, 0(RSP)
	MOVD R25, 48(RSP)
	MOVD 0(R26), R16
	CALL (R16)
	MOVD 48(RSP), R25
	MOVD 0(RSP), R30
	ADD $64, RSP
	MOVD nativeCtx_wb(R25), R7
	MOVBU (R7), R7
	MOVD nativeCtx_cageBase(R25), R14
	MOVD nativeCtx_objBits(R25), R13
	MOVD nativeCtx_after(R25), R16
	JMP (R16)

TEXT ·nativeCallHAddr(SB), NOSPLIT, $0-8
	MOVD $·nativeCallH(SB), R0
	MOVD R0, ret+0(FP)
	RET

// nativeBridgeNo is amd64's: back at R17, the call Go's (R2 0).
TEXT ·nativeBridgeNoCode(SB), NOSPLIT|NOFRAME, $0-0
	MOVD ZR, R2
	JMP (R17)

TEXT ·nativeBridgeNoAddr(SB), NOSPLIT, $0-8
	MOVD $·nativeBridgeNoCode(SB), R0
	MOVD R0, ret+0(FP)
	RET

// nativeRememberObj calls nativeRememberObjGo(ctx, owner) for the StickyImmix
// object barrier when FlagLogged is 0. owner Ref is in R1, return address in
// R16, context in R25. Preserves R19-R25, R30 and refreshes R7.
TEXT ·nativeRememberObj(SB), NOSPLIT|NOFRAME, $0-0
	SUB $96, RSP
	NO_LOCAL_POINTERS
	MOVD R30, 0(RSP)
	STP (R25, R1), 8(RSP)
	STP (R25, R16), 24(RSP)
	STP (R19, R20), 40(RSP)
	STP (R21, R22), 56(RSP)
	STP (R23, R24), 72(RSP)
	BL ·nativeRememberObjGo(SB)
	LDP 72(RSP), (R23, R24)
	LDP 56(RSP), (R21, R22)
	LDP 40(RSP), (R19, R20)
	LDP 24(RSP), (R25, R16)
	MOVD 0(RSP), R30
	ADD $96, RSP
	MOVD nativeCtx_wb(R25), R7
	MOVBU (R7), R7
	MOVD nativeCtx_cageBase(R25), R14
	MOVD nativeCtx_objBits(R25), R13
	JMP (R16)

TEXT ·nativeRememberObjAddr(SB), NOSPLIT, $0-8
	MOVD $·nativeRememberObj(SB), R0
	MOVD R0, ret+0(FP)
	RET

// nativeElemBarrier is heap.ElementBarrierRef: it marks the card of slot idx
// of a store that the collector is told of already, and has
// nativeElemBarrierGo(ctx, store, idx) tell it of another. store Ref is in R0,
// idx in R1, return address in R16, context in R25. Preserves R19-R25, R30
// and refreshes R7.
TEXT ·nativeElemBarrier(SB), NOSPLIT|NOFRAME, $0-0
	MOVD nativeCtx_cageBase(R25), R2
	ADD R0.UXTW<<3, R2, R2 // both are 32 bits, as Go takes them
	MOVBU const_elemStoreFlags(R2), R3
	AND $const_elemStoreTold, R3, R4
	CMP $const_elemStoreTold, R4
	BNE first
	TST $const_elemStoreAge, R3
	BEQ young
	MOVWU const_elemStoreCap(R2), R3
	ADD R3<<3, R2, R2
	LSRW $const_elemCardShift, R1, R1
	AND $7, R1, R3
	MOVD $1, R4
	LSL R3, R4, R4
	ADD R1>>3, R2, R2
	MOVBU const_elemStoreHead(R2), R3
	ORR R4, R3, R3
	MOVB R3, const_elemStoreHead(R2)
young:
	JMP (R16)
first:
	SUB $112, RSP
	NO_LOCAL_POINTERS
	MOVD R30, 0(RSP)
	MOVD R25, 8(RSP)
	STP (R0, R1), 16(RSP)
	STP (R25, R16), 32(RSP)
	STP (R19, R20), 48(RSP)
	STP (R21, R22), 64(RSP)
	STP (R23, R24), 80(RSP)
	BL ·nativeElemBarrierGo(SB)
	LDP 80(RSP), (R23, R24)
	LDP 64(RSP), (R21, R22)
	LDP 48(RSP), (R19, R20)
	LDP 32(RSP), (R25, R16)
	MOVD 0(RSP), R30
	ADD $112, RSP
	MOVD nativeCtx_wb(R25), R7
	MOVBU (R7), R7
	MOVD nativeCtx_cageBase(R25), R14
	MOVD nativeCtx_objBits(R25), R13
	JMP (R16)

TEXT ·nativeElemBarrierAddr(SB), NOSPLIT, $0-8
	MOVD $·nativeElemBarrier(SB), R0
	MOVD R0, ret+0(FP)
	RET
