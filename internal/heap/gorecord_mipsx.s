//go:build gc && (mips || mipsle)

#include "textflag.h"

// func goRecord() uintptr
TEXT ·goRecord(SB), NOSPLIT, $0-4
	MOVW g, ret+0(FP)
	RET
