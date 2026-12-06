//go:build quickjs_jit && !android && !ios && (linux || windows)

#include "go_asm.h"
#include "textflag.h"

// jitLevelEnter is where the native loop enters a level of the optimizing
// tier's code that it drives (nativeLevelGoOn), through nativeEnter and the
// handlers' context's enterAt: the code at the level's context's LevelAt,
// the context its In words' LevelArg names in the context register, as
// enterSSA enters it. The code's exits return to nativeEnter's caller, as the
// handlers' do.
TEXT ·jitLevelEnter(SB), NOSPLIT|NOFRAME, $0-0
	MOVQ nativeCtx_jitCtx(DI), DI
	MOVQ const_jitLevelAtOff(DI), AX
	MOVQ const_jitLevelInOff(DI), DI
	MOVQ const_jitLevelArgOff(DI), DI
	JMP AX

// jitLevelEnterAddr is jitLevelEnter's address.
TEXT ·jitLevelEnterAddr(SB), NOSPLIT, $0-8
	LEAQ ·jitLevelEnter(SB), AX
	MOVQ AX, ret+0(FP)
	RET
