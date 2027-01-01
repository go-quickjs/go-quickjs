//go:build amd64

#include "go_asm.h"
#include "funcdata.h"
#include "textflag.h"

// The native handlers' entry, and their store of a pointer with the write
// barrier (native_run.go): the JIT's enterRaw and storeRef, the
// package's own, so that the handlers need no JIT. Every entry and return
// from Go refreshes the barrier flag in the tag threshold's low byte,
// writing the whole word (tagHi with the flag), in R10 and in the
// context, where the handlers reload it from. R14, where Go keeps its
// goroutine's pointer, has the cage's base in the handlers (nativegen's
// cageReg): each entry and return sets that, and each call of Go sets Go's
// again. So does the entry's return, to a caller by the ABI of assembly.

// nativeEnter enters the code at code, or, where the context's enterAt
// is set, at that address, cleared, the pinned registers loaded as the
// entry at the block's start loads them.
TEXT ·nativeEnter(SB), NOSPLIT|NOFRAME, $0-16
	MOVQ code+0(FP), AX
	MOVQ ctx+8(FP), DI
	MOVQ nativeCtx_wb(DI), R10
	MOVBLZX (R10), R10
	ORQ nativeCtx_tagHi(DI), R10
	MOVQ R10, nativeCtx_tagBase(DI)
	MOVQ nativeCtx_cageBase(DI), R14
	MOVQ nativeCtx_enterAt(DI), CX
	TESTQ CX, CX
	JNE at
	JMP AX
at:
	MOVQ $0, nativeCtx_enterAt(DI)
	MOVQ nativeCtx_ip(DI), BX
	MOVQ nativeCtx_regs(DI), R12
	MOVQ nativeCtx_table(DI), R13
	MOVQ nativeCtx_ic(DI), R15
	MOVQ nativeCtx_budget(DI), R11
	JMP CX

// nativeStoreRef stores the pointer in CX at the slot in AX, in Go's heap,
// by nativeStoreRefGo, with Go's write barrier, and goes on at R11. It
// keeps BX, DI, R12, R13 and R15, as nativeRememberObj does, and refreshes
// R10.
TEXT ·nativeStoreRef(SB), NOSPLIT|NOFRAME, $0-0
	ADJSP $72
	NO_LOCAL_POINTERS
	MOVQ AX, 0(SP)
	MOVQ CX, 8(SP)
	MOVQ DI, 16(SP)
	MOVQ R11, 24(SP)
	MOVQ BX, 32(SP)
	MOVQ R12, 40(SP)
	MOVQ R13, 48(SP)
	MOVQ R15, 56(SP)
	MOVQ TLS, R14
	MOVQ 0(R14)(TLS*1), R14
	XORPS X15, X15
	CALL ·nativeStoreRefGo(SB)
	MOVQ 56(SP), R15
	MOVQ 48(SP), R13
	MOVQ 40(SP), R12
	MOVQ 32(SP), BX
	MOVQ 16(SP), DI
	MOVQ 24(SP), AX
	ADJSP $-72
	MOVQ nativeCtx_wb(DI), R10
	MOVBLZX (R10), R10
	ORQ nativeCtx_tagHi(DI), R10
	MOVQ R10, nativeCtx_tagBase(DI)
	MOVQ nativeCtx_cageBase(DI), R14
	JMP AX

TEXT ·nativeStoreRefAddr(SB), NOSPLIT, $0-8
	LEAQ ·nativeStoreRef(SB), AX
	MOVQ AX, ret+0(FP)
	RET

// nativeStoreRefClobber is nativeStoreRef with junk first in every register
// but its arguments' and those it keeps.
TEXT ·nativeStoreRefClobber(SB), NOSPLIT|NOFRAME, $0-0
	MOVQ $0x7ff5a5a5a5a5a5a5, DX
	MOVQ DX, SI
	MOVQ DX, R8
	MOVQ DX, R9
	MOVQ DX, R10
	MOVQ DX, X0
	MOVQ DX, X1
	MOVQ DX, X2
	MOVQ DX, X3
	MOVQ DX, X4
	MOVQ DX, X5
	MOVQ DX, X6
	MOVQ DX, X7
	MOVQ DX, X8
	MOVQ DX, X9
	MOVQ DX, X10
	MOVQ DX, X11
	MOVQ DX, X12
	MOVQ DX, X13
	MOVQ DX, X14
	JMP ·nativeStoreRef(SB)

TEXT ·nativeStoreRefClobberAddr(SB), NOSPLIT, $0-8
	LEAQ ·nativeStoreRefClobber(SB), AX
	MOVQ AX, ret+0(FP)
	RET

TEXT ·nativeHandlersAddr(SB), NOSPLIT, $0-8
	LEAQ ·regNativeHandlers(SB), AX
	MOVQ AX, ret+0(FP)
	RET

TEXT ·nativeTableAddr(SB), NOSPLIT, $0-8
	LEAQ ·regNativeTable(SB), AX
	MOVQ AX, ret+0(FP)
	RET

// On windows, where its TLS load makes nativeCallH 96 bytes, nativeCallHAddr
// comes before it, so that nativeCallH starts where it did at 64 bytes.
#ifdef GOOS_windows
TEXT ·nativeCallHAddr(SB), NOSPLIT, $0-8
	LEAQ ·nativeCallH(SB), AX
	MOVQ AX, ret+0(FP)
	RET

#endif

// nativeCallH calls the Go handler whose func value is in DX for native
// code, which jumps here: its arguments in AX, BX, CX and SI, the context
// in DI, the stack as nativeEnter's caller left it, so that to the Go
// runtime this is a function that one called, as the JIT's callGo is. The
// handler's arguments' spill room is the frame's first 32 bytes. It goes
// on at the context's after, the result in AX and the context in DI.
TEXT ·nativeCallH(SB), NOSPLIT|NOFRAME, $0-0
	ADJSP $40
	NO_LOCAL_POINTERS
	MOVQ DI, 32(SP)
	MOVQ SI, DI
	MOVQ TLS, R14
	MOVQ 0(R14)(TLS*1), R14
	XORPS X15, X15
	CALL 0(DX)
	MOVQ 32(SP), DI
	ADJSP $-40
	MOVQ nativeCtx_wb(DI), R10
	MOVBLZX (R10), R10
	ORQ nativeCtx_tagHi(DI), R10
	MOVQ R10, nativeCtx_tagBase(DI)
	MOVQ nativeCtx_cageBase(DI), R14
	JMP nativeCtx_after(DI)

#ifndef GOOS_windows
TEXT ·nativeCallHAddr(SB), NOSPLIT, $0-8
	LEAQ ·nativeCallH(SB), AX
	MOVQ AX, ret+0(FP)
	RET

#endif

// nativeBridgeNo is the bridge's check where there is no bridge (vm's
// nativeBridgeFor): back at R8, the call Go's (DX 0).
TEXT ·nativeBridgeNoCode(SB), NOSPLIT|NOFRAME, $0-0
	XORL DX, DX
	JMP R8

TEXT ·nativeBridgeNoAddr(SB), NOSPLIT, $0-8
	LEAQ ·nativeBridgeNoCode(SB), AX
	MOVQ AX, ret+0(FP)
	RET

// nativeRememberObj calls nativeRememberObjGo(ctx, owner) for the StickyImmix
// object barrier when FlagLogged is 0. owner Ref is in CX, return address in
// R11, context in DI. Preserves BX, DI, R12, R13, R15 and refreshes R10.
TEXT ·nativeRememberObj(SB), NOSPLIT|NOFRAME, $0-0
	ADJSP $72
	NO_LOCAL_POINTERS
	MOVQ DI, 0(SP)
	MOVQ CX, 8(SP)
	MOVQ DI, 16(SP)
	MOVQ R11, 24(SP)
	MOVQ BX, 32(SP)
	MOVQ R12, 40(SP)
	MOVQ R13, 48(SP)
	MOVQ R15, 56(SP)
	MOVQ TLS, R14
	MOVQ 0(R14)(TLS*1), R14
	XORPS X15, X15
	CALL ·nativeRememberObjGo(SB)
	MOVQ 56(SP), R15
	MOVQ 48(SP), R13
	MOVQ 40(SP), R12
	MOVQ 32(SP), BX
	MOVQ 16(SP), DI
	MOVQ 24(SP), AX
	ADJSP $-72
	MOVQ nativeCtx_wb(DI), R10
	MOVBLZX (R10), R10
	ORQ nativeCtx_tagHi(DI), R10
	MOVQ R10, nativeCtx_tagBase(DI)
	MOVQ nativeCtx_cageBase(DI), R14
	JMP AX

TEXT ·nativeRememberObjAddr(SB), NOSPLIT, $0-8
	LEAQ ·nativeRememberObj(SB), AX
	MOVQ AX, ret+0(FP)
	RET

// nativeElemBarrier is heap.ElementBarrierRef: it marks the card of slot idx
// of a store that the collector is told of already, and has
// nativeElemBarrierGo(ctx, store, idx) tell it of another. store Ref is in AX,
// idx in CX, return address in R11, context in DI. Preserves BX, DI, R12,
// R13, R15 and refreshes R10.
TEXT ·nativeElemBarrier(SB), NOSPLIT|NOFRAME, $0-0
	MOVQ nativeCtx_cageBase(DI), DX
	MOVL AX, AX // both are 32 bits, as Go takes them
	LEAQ (DX)(AX*8), DX
	MOVBLZX const_elemStoreFlags(DX), SI
	MOVL SI, R8
	ANDL $const_elemStoreTold, R8
	CMPL R8, $const_elemStoreTold
	JNE  first
	TESTL $const_elemStoreAge, SI
	JEQ  young
	MOVL const_elemStoreCap(DX), AX
	LEAQ const_elemStoreHead(DX)(AX*8), DX
	SHRL $const_elemCardShift, CX
	MOVL CX, AX
	SHRL $3, AX
	ANDL $7, CX // the card's bit
	MOVL $1, SI
	SHLL CX, SI
	ORB  SI, (DX)(AX*1)
young:
	JMP  R11
first:
	// Its first since a collection, or it has no cards.
	ADJSP $80
	NO_LOCAL_POINTERS
	MOVQ DI, 0(SP)
	MOVQ AX, 8(SP)
	MOVQ CX, 16(SP)
	MOVQ DI, 24(SP)
	MOVQ R11, 32(SP)
	MOVQ BX, 40(SP)
	MOVQ R12, 48(SP)
	MOVQ R13, 56(SP)
	MOVQ R15, 64(SP)
	MOVQ TLS, R14
	MOVQ 0(R14)(TLS*1), R14
	XORPS X15, X15
	CALL ·nativeElemBarrierGo(SB)
	MOVQ 64(SP), R15
	MOVQ 56(SP), R13
	MOVQ 48(SP), R12
	MOVQ 40(SP), BX
	MOVQ 24(SP), DI
	MOVQ 32(SP), AX
	ADJSP $-80
	MOVQ nativeCtx_wb(DI), R10
	MOVBLZX (R10), R10
	ORQ nativeCtx_tagHi(DI), R10
	MOVQ R10, nativeCtx_tagBase(DI)
	MOVQ nativeCtx_cageBase(DI), R14
	JMP AX

TEXT ·nativeElemBarrierAddr(SB), NOSPLIT, $0-8
	LEAQ ·nativeElemBarrier(SB), AX
	MOVQ AX, ret+0(FP)
	RET
