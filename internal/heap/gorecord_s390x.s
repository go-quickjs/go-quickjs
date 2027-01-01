//go:build gc

#include "textflag.h"

// func goRecord() uintptr
TEXT ·goRecord(SB), NOSPLIT, $0-8
	MOVD g, ret+0(FP)
	RET
