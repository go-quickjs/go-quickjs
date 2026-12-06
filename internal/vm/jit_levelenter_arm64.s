//go:build quickjs_jit && !android && !ios && (darwin || linux)

#include "go_asm.h"
#include "textflag.h"

// jitLevelEnter is amd64's: the code at the level's context's LevelAt, the
// context its In words' LevelArg names in R0, where enterSSA puts it; the link
// register still nativeEnter's return, which the code's exits return by.
TEXT ·jitLevelEnter(SB), NOSPLIT|NOFRAME, $0-0
	MOVD nativeCtx_jitCtx(R25), R0
	MOVD const_jitLevelAtOff(R0), R16
	MOVD const_jitLevelInOff(R0), R0
	MOVD const_jitLevelArgOff(R0), R0
	JMP (R16)

// jitLevelEnterAddr is jitLevelEnter's address.
TEXT ·jitLevelEnterAddr(SB), NOSPLIT, $0-8
	MOVD $·jitLevelEnter(SB), R0
	MOVD R0, ret+0(FP)
	RET
