#include "go_asm.h"
#include "funcdata.h"
#include "textflag.h"

// The native handlers' entry, and their store of a pointer with the write
// barrier (native_run.go): the JIT's enterRaw and storeRef, the
// package's own, so that the handlers need no JIT. Every entry and return
// from Go refreshes the barrier flag in the tag threshold's low byte,
// writing the whole word (tagHi with the flag), in R10 and in the
// context, where the handlers reload it from. R14 keeps Go's goroutine
// pointer.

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

TEXT ·nativeStoreRef(SB), NOSPLIT|NOFRAME, $0-0
	ADJSP $40
	NO_LOCAL_POINTERS
	MOVQ AX, 0(SP)
	MOVQ CX, 8(SP)
	MOVQ DI, 16(SP)
	MOVQ R11, 24(SP)
	CALL ·nativeStoreRefGo(SB)
	MOVQ 16(SP), DI
	MOVQ 24(SP), AX
	ADJSP $-40
	MOVQ nativeCtx_wb(DI), R10
	MOVBLZX (R10), R10
	ORQ nativeCtx_tagHi(DI), R10
	MOVQ R10, nativeCtx_tagBase(DI)
	JMP AX

TEXT ·nativeStoreRefAddr(SB), NOSPLIT, $0-8
	LEAQ ·nativeStoreRef(SB), AX
	MOVQ AX, ret+0(FP)
	RET

// nativeStoreRefClobber is nativeStoreRef with junk first in every register
// but its arguments' and the context's.
TEXT ·nativeStoreRefClobber(SB), NOSPLIT|NOFRAME, $0-0
	MOVQ $0x7ff5a5a5a5a5a5a5, BX
	MOVQ BX, DX
	MOVQ BX, SI
	MOVQ BX, R8
	MOVQ BX, R9
	MOVQ BX, R10
	MOVQ BX, R12
	MOVQ BX, R13
	MOVQ BX, R15
	MOVQ BX, X0
	MOVQ BX, X1
	MOVQ BX, X2
	MOVQ BX, X3
	MOVQ BX, X4
	MOVQ BX, X5
	MOVQ BX, X6
	MOVQ BX, X7
	MOVQ BX, X8
	MOVQ BX, X9
	MOVQ BX, X10
	MOVQ BX, X11
	MOVQ BX, X12
	MOVQ BX, X13
	MOVQ BX, X14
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
