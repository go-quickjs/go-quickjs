//go:build quickjs_jit && !android && !ios && (linux || windows)

#include "funcdata.h"
#include "textflag.h"

// jitRememberObj calls jitRememberObjGo(ctx, owner) for the StickyImmix
// object barrier when FlagLogged is 0. Context in DI, owner Ref in CX,
// return address in R11. Preserves DI (caller saves live registers, matching
// jit.storeRef).
TEXT ·jitRememberObj(SB), NOSPLIT|NOFRAME, $0-0
	ADJSP $40
	NO_LOCAL_POINTERS
	MOVQ DI, 0(SP)
	MOVQ CX, 8(SP)
	MOVQ DI, 16(SP)
	MOVQ R11, 24(SP)
	XORPS X15, X15
	CALL ·jitRememberObjGo(SB)
	MOVQ 16(SP), DI
	MOVQ 24(SP), AX
	ADJSP $-40
	JMP AX

// jitRememberObjAddr returns jitRememberObj's address.
TEXT ·jitRememberObjAddr(SB), NOSPLIT, $0-8
	LEAQ ·jitRememberObj(SB), AX
	MOVQ AX, ret+0(FP)
	RET

// jitElemBarrier calls jitElemBarrierGo(ctx, store, idx) for the StickyImmix
// element barrier on ValueArray / PropStore. Context in DI, store Ref in AX,
// element index in CX, return address in R11. Preserves DI.
TEXT ·jitElemBarrier(SB), NOSPLIT|NOFRAME, $0-0
	ADJSP $48
	NO_LOCAL_POINTERS
	MOVQ DI, 0(SP)
	MOVQ AX, 8(SP)
	MOVQ CX, 16(SP)
	MOVQ DI, 24(SP)
	MOVQ R11, 32(SP)
	XORPS X15, X15
	CALL ·jitElemBarrierGo(SB)
	MOVQ 24(SP), DI
	MOVQ 32(SP), AX
	ADJSP $-48
	JMP AX

// jitElemBarrierAddr returns jitElemBarrier's address.
TEXT ·jitElemBarrierAddr(SB), NOSPLIT, $0-8
	LEAQ ·jitElemBarrier(SB), AX
	MOVQ AX, ret+0(FP)
	RET
