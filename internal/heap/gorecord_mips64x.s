//go:build gc && (mips64 || mips64le)

#include "textflag.h"

// func goRecord() uintptr
TEXT ·goRecord(SB), NOSPLIT, $0-8
	MOVV g, ret+0(FP)
	RET
