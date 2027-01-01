//go:build gc

#include "textflag.h"

// func goRecord() uintptr
TEXT ·goRecord(SB), NOSPLIT, $0-8
	MOVQ (TLS), AX
	MOVQ AX, ret+0(FP)
	RET

// func framePointer() (record, border uintptr)
TEXT ·framePointer(SB), NOSPLIT, $0-16
	MOVQ (TLS), AX
	MOVQ AX, record+0(FP)
	MOVQ BP, border+8(FP)
	RET

// func clearBelow(low uintptr)
TEXT ·clearBelow(SB), NOSPLIT, $0-8
	MOVQ low+0(FP), DI
	MOVQ SP, CX    // at the return address
	LEAQ -65536(CX), DX
	CMPQ DI, DX
	JAE  from
	MOVQ DX, DI
from:
	SUBQ DI, CX
	JLS  done
	SHRQ $3, CX
	XORL AX, AX
	REP; STOSQ
done:
	RET
