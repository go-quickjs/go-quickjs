//go:build gc && (ppc64 || ppc64le)

#include "textflag.h"

// func goRecord() uintptr
TEXT ·goRecord(SB), NOSPLIT, $0-8
	MOVD g, ret+0(FP)
	RET
