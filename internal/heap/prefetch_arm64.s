#include "textflag.h"

#define TWO(at) \
	LDPW at(R1), (R2, R3) \
	ADD R2<<3, R0, R2 \
	ADD R3<<3, R0, R3 \
	PRFM (R2), PLDL1KEEP \
	PRFM (R3), PLDL1KEEP \
	PRFM 56(R2), PLDL1KEEP \
	PRFM 56(R3), PLDL1KEEP

// func prefetch(base unsafe.Pointer, refs *[8]Ref)
//
// The first line of each object and the one its first 64 bytes may run into.
TEXT ·prefetch(SB), NOSPLIT, $0-16
	MOVD base+0(FP), R0
	MOVD refs+8(FP), R1
	TWO(0)
	TWO(8)
	TWO(16)
	TWO(24)
	RET
