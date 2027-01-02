#include "textflag.h"

// func state() (features uint32, xcr0 uint64)
TEXT ·state(SB), NOSPLIT, $0-16
	MOVL $0, features+0(FP)
	MOVQ $0, xcr0+8(FP)
	MOVL $1, AX
	XORL CX, CX
	CPUID
	BTL  $27, CX // OSXSAVE, without which there is no XGETBV
	JCC  done
	MOVL $7, AX
	XORL CX, CX
	CPUID
	MOVL DX, features+0(FP)
	XORL CX, CX
	XGETBV
	SHLQ $32, DX
	ORQ  DX, AX
	MOVQ AX, xcr0+8(FP)

done:
	RET
