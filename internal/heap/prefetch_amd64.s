#include "textflag.h"

// func prefetch(base unsafe.Pointer, refs *[8]Ref)
//
// The first line of each object and the one its bytes 8 to 63 may run into.
TEXT ·prefetch(SB), NOSPLIT, $0-16
	MOVQ base+0(FP), AX
	MOVQ refs+8(FP), BX
	MOVL 0(BX), CX
	MOVL 4(BX), DX
	MOVL 8(BX), SI
	MOVL 12(BX), DI
	PREFETCHT0 (AX)(CX*8)
	PREFETCHT0 (AX)(DX*8)
	PREFETCHT0 (AX)(SI*8)
	PREFETCHT0 (AX)(DI*8)
	PREFETCHT0 63(AX)(CX*8)
	PREFETCHT0 63(AX)(DX*8)
	PREFETCHT0 63(AX)(SI*8)
	PREFETCHT0 63(AX)(DI*8)
	MOVL 16(BX), CX
	MOVL 20(BX), DX
	MOVL 24(BX), SI
	MOVL 28(BX), DI
	PREFETCHT0 (AX)(CX*8)
	PREFETCHT0 (AX)(DX*8)
	PREFETCHT0 (AX)(SI*8)
	PREFETCHT0 (AX)(DI*8)
	PREFETCHT0 63(AX)(CX*8)
	PREFETCHT0 63(AX)(DX*8)
	PREFETCHT0 63(AX)(SI*8)
	PREFETCHT0 63(AX)(DI*8)
	RET
