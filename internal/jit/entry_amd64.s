//go:build quickjs_jit && !android && !ios && (linux || windows)

#include "funcdata.h"
#include "textflag.h"

// enterSSA tail-jumps to a function compiled by the new pipeline, with the
// context block in DI. The code returns directly to enterSSA's Go caller.
TEXT ·enterSSA(SB), NOSPLIT|NOFRAME, $0-16
	MOVQ code+0(FP), AX
	MOVQ ctx+8(FP), DI
	JMP AX

// enterRaw is enterSSA for code another compiler made (RawCode), with a
// context of its maker's own in DI.
TEXT ·enterRaw(SB), NOSPLIT|NOFRAME, $0-16
	MOVQ code+0(FP), AX
	MOVQ ctx+8(FP), DI
	JMP AX

// callGo is where native code calls Go (abi.Context's GoOp). Native code
// jumps here, its context in DI, the stack as the Go function that entered
// it left it -- native code never moves SP -- so that, to the Go runtime,
// this is a function that one called: its frame and the return address
// above it are all a traceback, a stack scan or the stack's growth meets.
// It calls goCall, which may do whatever Go does, and goes on in the code
// where goCall says, its frame given back first.
TEXT ·callGo(SB), NOSPLIT|NOFRAME, $0-0
	ADJSP $24
	NO_LOCAL_POINTERS
	MOVQ DI, 16(SP)
	MOVQ DI, 0(SP)
	CALL ·goCall(SB)
	MOVQ 8(SP), AX
	MOVQ 16(SP), DI
	ADJSP $-24
	JMP AX

// storeRef is where native code stores a pointer of Go's while Go's collector
// marks (abi.Encoding's StoreRef): the word's address in AX, the pointer in
// CX, where to go on in R11, its context in DI. It is a function that the
// Go function that entered the code called, as callGo is, calling
// storeRefGo, which stores with the write barrier; it gives back DI, and
// nothing else: its caller saved what it keeps.
TEXT ·storeRef(SB), NOSPLIT|NOFRAME, $0-0
	ADJSP $40
	NO_LOCAL_POINTERS
	MOVQ AX, 0(SP)
	MOVQ CX, 8(SP)
	MOVQ DI, 16(SP)
	MOVQ R11, 24(SP)
	CALL ·storeRefGo(SB)
	MOVQ 16(SP), DI
	MOVQ 24(SP), AX
	ADJSP $-40
	JMP AX

// stackRoom is where native code asks for more of the VM's stack, for a call
// that found no room (abi.Encoding's StackRoom): the slot it needs in R11, where
// to go on with it there in AX, its context in DI, and in the context's ExitBack
// where to go without. It is a function that the Go function that entered the
// code called, as callGo is, calling stackRoomGo, which says where to go on; it
// gives back every register but R11, so that no code saves one for it.
//
// The registers in its frame are not pointers to Go (NO_LOCAL_POINTERS), as
// what code keeps in its spill slots over callGo is none that Go's collector
// sees: of what the code holds over a call (ssa.Type), a value is in the VM's
// own heap, and an address of Go's memory is of something that the code, the
// context or the VM holds as well. The call that asks is made again from its
// start, or fails, so that nothing its checks had in a scratch register is
// used after.
TEXT ·stackRoom(SB), NOSPLIT|NOFRAME, $0-0
	ADJSP $248
	NO_LOCAL_POINTERS
	MOVQ DI, 32(SP)
	MOVQ AX, 40(SP)
	MOVQ CX, 48(SP)
	MOVQ DX, 56(SP)
	MOVQ SI, 64(SP)
	MOVQ BX, 72(SP)
	MOVQ R8, 80(SP)
	MOVQ R9, 88(SP)
	MOVQ R10, 96(SP)
	MOVQ R12, 104(SP)
	MOVQ R13, 112(SP)
	MOVQ R15, 120(SP)
	MOVSD X0, 128(SP)
	MOVSD X1, 136(SP)
	MOVSD X2, 144(SP)
	MOVSD X3, 152(SP)
	MOVSD X4, 160(SP)
	MOVSD X5, 168(SP)
	MOVSD X6, 176(SP)
	MOVSD X7, 184(SP)
	MOVSD X8, 192(SP)
	MOVSD X9, 200(SP)
	MOVSD X10, 208(SP)
	MOVSD X11, 216(SP)
	MOVSD X12, 224(SP)
	MOVSD X13, 232(SP)
	MOVSD X14, 240(SP)
	MOVQ DI, 0(SP)
	MOVQ R11, 8(SP)
	MOVQ AX, 16(SP)
	CALL ·stackRoomGo(SB)
	MOVQ 24(SP), R11
	MOVQ 32(SP), DI
	MOVQ 40(SP), AX
	MOVQ 48(SP), CX
	MOVQ 56(SP), DX
	MOVQ 64(SP), SI
	MOVQ 72(SP), BX
	MOVQ 80(SP), R8
	MOVQ 88(SP), R9
	MOVQ 96(SP), R10
	MOVQ 104(SP), R12
	MOVQ 112(SP), R13
	MOVQ 120(SP), R15
	MOVSD 128(SP), X0
	MOVSD 136(SP), X1
	MOVSD 144(SP), X2
	MOVSD 152(SP), X3
	MOVSD 160(SP), X4
	MOVSD 168(SP), X5
	MOVSD 176(SP), X6
	MOVSD 184(SP), X7
	MOVSD 192(SP), X8
	MOVSD 200(SP), X9
	MOVSD 208(SP), X10
	MOVSD 216(SP), X11
	MOVSD 224(SP), X12
	MOVSD 232(SP), X13
	MOVSD 240(SP), X14
	ADJSP $-248
	JMP R11

// stackRoomAddr is stackRoom's address.
TEXT ·stackRoomAddr(SB), NOSPLIT, $0-8
	LEAQ ·stackRoom(SB), AX
	MOVQ AX, ret+0(FP)
	RET

// framePointer is its caller's frame pointer, BP: a frameless function's
// is its caller's.
TEXT ·framePointer(SB), NOSPLIT|NOFRAME, $0-8
	MOVQ BP, ret+0(FP)
	RET

// storeRefAddr is storeRef's address.
TEXT ·storeRefAddr(SB), NOSPLIT, $0-8
	LEAQ ·storeRef(SB), AX
	MOVQ AX, ret+0(FP)
	RET

// storeRefClobber is storeRef with junk in every register native code may
// keep but DI first, which a test gives native code (StoreRefClobber) to see
// that it saves what it keeps across a store.
TEXT ·storeRefClobber(SB), NOSPLIT|NOFRAME, $0-0
	MOVQ $0x7ff5a5a5a5a5a5a5, BX
	MOVQ BX, DX
	MOVQ BX, SI
	MOVQ BX, R8
	MOVQ BX, R9
	MOVQ BX, R10
	MOVQ BX, R12
	MOVQ BX, R13
	MOVQ BX, R15
	MOVQ BX, X0
	MOVQ BX, X1
	MOVQ BX, X2
	MOVQ BX, X3
	MOVQ BX, X4
	MOVQ BX, X5
	MOVQ BX, X6
	MOVQ BX, X7
	MOVQ BX, X8
	MOVQ BX, X9
	MOVQ BX, X10
	MOVQ BX, X11
	MOVQ BX, X12
	MOVQ BX, X13
	MOVQ BX, X14
	JMP ·storeRef(SB)

// storeRefClobberAddr is storeRefClobber's address.
TEXT ·storeRefClobberAddr(SB), NOSPLIT, $0-8
	LEAQ ·storeRefClobber(SB), AX
	MOVQ AX, ret+0(FP)
	RET

// storeRefCounting is storeRef, counted in storeRefCalls first, which a
// test gives native code (StoreRefCounting) to see which stores reach Go's
// write barrier. It changes only the flags, which storeRef's call of Go
// does too.
TEXT ·storeRefCounting(SB), NOSPLIT|NOFRAME, $0-0
	INCQ ·storeRefCalls(SB)
	JMP ·storeRef(SB)

// storeRefCountingAddr is storeRefCounting's address.
TEXT ·storeRefCountingAddr(SB), NOSPLIT, $0-8
	LEAQ ·storeRefCounting(SB), AX
	MOVQ AX, ret+0(FP)
	RET

// callGoAddr is callGo's address (abi.Encoding's CallGo).
TEXT ·callGoAddr(SB), NOSPLIT, $0-8
	LEAQ ·callGo(SB), AX
	MOVQ AX, ret+0(FP)
	RET

// callGoClobber is callGo with junk in every register native code may keep
// but DI first, which a test gives native code (CallGoClobber) to see that
// it saves what it keeps across a call of Go -- whatever Go's code left in
// them.
TEXT ·callGoClobber(SB), NOSPLIT|NOFRAME, $0-0
	MOVQ $0x7ff5a5a5a5a5a5a5, BX
	MOVQ BX, DX
	MOVQ BX, SI
	MOVQ BX, R8
	MOVQ BX, R9
	MOVQ BX, R10
	MOVQ BX, R12
	MOVQ BX, R13
	MOVQ BX, R15
	MOVQ BX, X0
	MOVQ BX, X1
	MOVQ BX, X2
	MOVQ BX, X3
	MOVQ BX, X4
	MOVQ BX, X5
	MOVQ BX, X6
	MOVQ BX, X7
	MOVQ BX, X8
	MOVQ BX, X9
	MOVQ BX, X10
	MOVQ BX, X11
	MOVQ BX, X12
	MOVQ BX, X13
	MOVQ BX, X14
	JMP ·callGo(SB)

// callGoClobberAddr is callGoClobber's address.
TEXT ·callGoClobberAddr(SB), NOSPLIT, $0-8
	LEAQ ·callGoClobber(SB), AX
	MOVQ AX, ret+0(FP)
	RET
