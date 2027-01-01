//go:build gc

#include "textflag.h"

// func goRecord() uintptr
TEXT ·goRecord(SB), NOSPLIT, $0-8
	MOVD g, ret+0(FP)
	RET

// func framePointer() (record, border uintptr)
TEXT ·framePointer(SB), NOSPLIT, $0-16
	MOVD g, record+0(FP)
	MOVD R29, border+8(FP)
	RET

// func clearBelow(low uintptr)
TEXT ·clearBelow(SB), NOSPLIT, $0-8
	MOVD low+0(FP), R0
	MOVD RSP, R1   // the caller's frame begins here
	SUB  $16, R1   // but for its caller's frame pointer, below it
	SUB  $65536, R1, R2
	CMP  R2, R0
	CSEL HS, R0, R2, R0
	ADD  $15, R0
	AND  $~15, R0
loop:
	CMP  R1, R0
	BHS  done
	STP.P (ZR, ZR), 16(R0)
	B    loop
done:
	RET
