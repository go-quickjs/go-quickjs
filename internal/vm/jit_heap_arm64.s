//go:build quickjs_jit && !android && !ios && (darwin || linux)

#include "funcdata.h"
#include "textflag.h"

// jitRememberObj calls jitRememberObjGo(ctx, owner) for the StickyImmix
// object barrier when FlagLogged is 0. Context in R0, owner Ref in R17,
// return address in R16. Preserves R0 and R30 (matching jit.storeRef).
TEXT ·jitRememberObj(SB), NOSPLIT|NOFRAME, $0-0
	SUB $48, RSP
	NO_LOCAL_POINTERS
	MOVD R30, 0(RSP)
	MOVD R0, 8(RSP)
	MOVD R17, 16(RSP)
	MOVD R0, 24(RSP)
	MOVD R16, 32(RSP)
	BL ·jitRememberObjGo(SB)
	MOVD 32(RSP), R16
	MOVD 24(RSP), R0
	MOVD 0(RSP), R30
	ADD $48, RSP
	JMP (R16)

// jitRememberObjAddr returns jitRememberObj's address.
TEXT ·jitRememberObjAddr(SB), NOSPLIT, $0-8
	MOVD $·jitRememberObj(SB), R0
	MOVD R0, ret+0(FP)
	RET

// jitElemBarrier calls jitElemBarrierGo(ctx, store, idx) for the StickyImmix
// element barrier on ValueArray / PropStore. Context in R0, store Ref in R15,
// element index in R17, return address in R16. Preserves R0 and R30.
TEXT ·jitElemBarrier(SB), NOSPLIT|NOFRAME, $0-0
	SUB $64, RSP
	NO_LOCAL_POINTERS
	MOVD R30, 0(RSP)
	MOVD R0, 8(RSP)
	MOVD R15, 16(RSP)
	MOVD R17, 24(RSP)
	MOVD R0, 32(RSP)
	MOVD R16, 40(RSP)
	BL ·jitElemBarrierGo(SB)
	MOVD 40(RSP), R16
	MOVD 32(RSP), R0
	MOVD 0(RSP), R30
	ADD $64, RSP
	JMP (R16)

// jitElemBarrierAddr returns jitElemBarrier's address.
TEXT ·jitElemBarrierAddr(SB), NOSPLIT, $0-8
	MOVD $·jitElemBarrier(SB), R0
	MOVD R0, ret+0(FP)
	RET
