//go:build quickjs_jit && !android && !ios && (darwin || linux)

#include "funcdata.h"
#include "textflag.h"

// enterSSA tail-jumps to a function compiled by the new pipeline, with the
// context block in R0. The code returns through the link register directly
// to enterSSA's Go caller.
TEXT ·enterSSA(SB), NOSPLIT|NOFRAME, $0-16
	MOVD code+0(FP), R16
	MOVD ctx+8(FP), R0
	JMP (R16)

// enterRaw is enterSSA for code another compiler made (RawCode), with a
// context of its maker's own in R0.
TEXT ·enterRaw(SB), NOSPLIT|NOFRAME, $0-16
	MOVD code+0(FP), R16
	MOVD ctx+8(FP), R0
	JMP (R16)

// callGo is where native code calls Go, as amd64's is: native code jumps
// here, its context in R0, SP and the link register as the Go function that
// entered it left them -- native code touches neither -- so that, to the Go
// runtime, this is a function that one called, its return address saved
// where a frame's is. Its frame's top word, just below the SP it is entered
// with, it leaves alone: there the Go function that entered the code keeps
// its caller's frame pointer (arm64's frame layout, the frame pointer saved
// at -8 from the SP of the function that saves it), which it restores as it
// returns -- written there, its caller had gone on with the context's
// address for a frame pointer.
TEXT ·callGo(SB), NOSPLIT|NOFRAME, $0-0
	SUB $48, RSP
	NO_LOCAL_POINTERS
	MOVD R30, 0(RSP)
	MOVD R0, 24(RSP)
	MOVD R0, 8(RSP)
	BL ·goCall(SB)
	MOVD 16(RSP), R16
	MOVD 24(RSP), R0
	MOVD 0(RSP), R30
	ADD $48, RSP
	JMP (R16)

// storeRef is amd64's: the word's address in R15, the pointer in R17,
// where to go on in R16, its context in R0, which it gives back, with the
// link register; nothing else.
TEXT ·storeRef(SB), NOSPLIT|NOFRAME, $0-0
	SUB $48, RSP
	NO_LOCAL_POINTERS
	MOVD R30, 0(RSP)
	MOVD R15, 8(RSP)
	MOVD R17, 16(RSP)
	MOVD R0, 24(RSP)
	MOVD R16, 32(RSP)
	BL ·storeRefGo(SB)
	MOVD 32(RSP), R16
	MOVD 24(RSP), R0
	MOVD 0(RSP), R30
	ADD $48, RSP
	JMP (R16)

// storeRefAddr is storeRef's address.
TEXT ·storeRefAddr(SB), NOSPLIT, $0-8
	MOVD $·storeRef(SB), R0
	MOVD R0, ret+0(FP)
	RET

// storeRefClobber is amd64's: junk in every register native code may keep
// but R0 and the link register, then storeRef.
TEXT ·storeRefClobber(SB), NOSPLIT|NOFRAME, $0-0
	MOVD $0x7ff5a5a5a5a5a5a5, R1
	MOVD R1, R2
	MOVD R1, R3
	MOVD R1, R4
	MOVD R1, R5
	MOVD R1, R6
	MOVD R1, R7
	MOVD R1, R8
	MOVD R1, R9
	MOVD R1, R10
	MOVD R1, R11
	MOVD R1, R12
	MOVD R1, R13
	MOVD R1, R14
	MOVD R1, R19
	MOVD R1, R20
	MOVD R1, R21
	MOVD R1, R22
	MOVD R1, R23
	MOVD R1, R24
	MOVD R1, R25
	FMOVD R1, F0
	FMOVD R1, F1
	FMOVD R1, F2
	FMOVD R1, F3
	FMOVD R1, F4
	FMOVD R1, F5
	FMOVD R1, F6
	FMOVD R1, F7
	FMOVD R1, F8
	FMOVD R1, F9
	FMOVD R1, F10
	FMOVD R1, F11
	FMOVD R1, F12
	FMOVD R1, F13
	FMOVD R1, F14
	FMOVD R1, F15
	FMOVD R1, F16
	FMOVD R1, F17
	FMOVD R1, F18
	FMOVD R1, F19
	FMOVD R1, F20
	FMOVD R1, F21
	FMOVD R1, F22
	FMOVD R1, F23
	FMOVD R1, F24
	FMOVD R1, F25
	FMOVD R1, F26
	FMOVD R1, F27
	FMOVD R1, F28
	FMOVD R1, F29
	FMOVD R1, F30
	FMOVD R1, F31
	JMP ·storeRef(SB)

// storeRefClobberAddr is storeRefClobber's address.
TEXT ·storeRefClobberAddr(SB), NOSPLIT, $0-8
	MOVD $·storeRefClobber(SB), R0
	MOVD R0, ret+0(FP)
	RET

// storeRefCounting is amd64's: storeRef, counted in storeRefCalls first,
// with R1 and R2, which storeRef's call of Go may change too.
TEXT ·storeRefCounting(SB), NOSPLIT|NOFRAME, $0-0
	MOVD $·storeRefCalls(SB), R1
	MOVD (R1), R2
	ADD $1, R2
	MOVD R2, (R1)
	JMP ·storeRef(SB)

// storeRefCountingAddr is storeRefCounting's address.
TEXT ·storeRefCountingAddr(SB), NOSPLIT, $0-8
	MOVD $·storeRefCounting(SB), R0
	MOVD R0, ret+0(FP)
	RET

// stackRoom is amd64's: the slot in R16, where to go on in R15, its context in
// R0; it gives back every register but R15, R16 and R17. Its frame's top word is
// left alone, as callGo's.
TEXT ·stackRoom(SB), NOSPLIT|NOFRAME, $0-0
	SUB $496, RSP
	NO_LOCAL_POINTERS
	MOVD R30, 0(RSP)
	MOVD R0, 40(RSP)
	MOVD R1, 48(RSP)
	MOVD R2, 56(RSP)
	MOVD R3, 64(RSP)
	MOVD R4, 72(RSP)
	MOVD R5, 80(RSP)
	MOVD R6, 88(RSP)
	MOVD R7, 96(RSP)
	MOVD R8, 104(RSP)
	MOVD R9, 112(RSP)
	MOVD R10, 120(RSP)
	MOVD R11, 128(RSP)
	MOVD R12, 136(RSP)
	MOVD R13, 144(RSP)
	MOVD R14, 152(RSP)
	MOVD R19, 160(RSP)
	MOVD R20, 168(RSP)
	MOVD R21, 176(RSP)
	MOVD R22, 184(RSP)
	MOVD R23, 192(RSP)
	MOVD R24, 200(RSP)
	MOVD R25, 208(RSP)
	MOVD R26, 216(RSP)
	FMOVD F0, 224(RSP)
	FMOVD F1, 232(RSP)
	FMOVD F2, 240(RSP)
	FMOVD F3, 248(RSP)
	FMOVD F4, 256(RSP)
	FMOVD F5, 264(RSP)
	FMOVD F6, 272(RSP)
	FMOVD F7, 280(RSP)
	FMOVD F8, 288(RSP)
	FMOVD F9, 296(RSP)
	FMOVD F10, 304(RSP)
	FMOVD F11, 312(RSP)
	FMOVD F12, 320(RSP)
	FMOVD F13, 328(RSP)
	FMOVD F14, 336(RSP)
	FMOVD F15, 344(RSP)
	FMOVD F16, 352(RSP)
	FMOVD F17, 360(RSP)
	FMOVD F18, 368(RSP)
	FMOVD F19, 376(RSP)
	FMOVD F20, 384(RSP)
	FMOVD F21, 392(RSP)
	FMOVD F22, 400(RSP)
	FMOVD F23, 408(RSP)
	FMOVD F24, 416(RSP)
	FMOVD F25, 424(RSP)
	FMOVD F26, 432(RSP)
	FMOVD F27, 440(RSP)
	FMOVD F28, 448(RSP)
	FMOVD F29, 456(RSP)
	FMOVD F30, 464(RSP)
	FMOVD F31, 472(RSP)
	MOVD R0, 8(RSP)
	MOVD R16, 16(RSP)
	MOVD R15, 24(RSP)
	BL ·stackRoomGo(SB)
	MOVD 32(RSP), R16
	MOVD 40(RSP), R0
	MOVD 48(RSP), R1
	MOVD 56(RSP), R2
	MOVD 64(RSP), R3
	MOVD 72(RSP), R4
	MOVD 80(RSP), R5
	MOVD 88(RSP), R6
	MOVD 96(RSP), R7
	MOVD 104(RSP), R8
	MOVD 112(RSP), R9
	MOVD 120(RSP), R10
	MOVD 128(RSP), R11
	MOVD 136(RSP), R12
	MOVD 144(RSP), R13
	MOVD 152(RSP), R14
	MOVD 160(RSP), R19
	MOVD 168(RSP), R20
	MOVD 176(RSP), R21
	MOVD 184(RSP), R22
	MOVD 192(RSP), R23
	MOVD 200(RSP), R24
	MOVD 208(RSP), R25
	MOVD 216(RSP), R26
	FMOVD 224(RSP), F0
	FMOVD 232(RSP), F1
	FMOVD 240(RSP), F2
	FMOVD 248(RSP), F3
	FMOVD 256(RSP), F4
	FMOVD 264(RSP), F5
	FMOVD 272(RSP), F6
	FMOVD 280(RSP), F7
	FMOVD 288(RSP), F8
	FMOVD 296(RSP), F9
	FMOVD 304(RSP), F10
	FMOVD 312(RSP), F11
	FMOVD 320(RSP), F12
	FMOVD 328(RSP), F13
	FMOVD 336(RSP), F14
	FMOVD 344(RSP), F15
	FMOVD 352(RSP), F16
	FMOVD 360(RSP), F17
	FMOVD 368(RSP), F18
	FMOVD 376(RSP), F19
	FMOVD 384(RSP), F20
	FMOVD 392(RSP), F21
	FMOVD 400(RSP), F22
	FMOVD 408(RSP), F23
	FMOVD 416(RSP), F24
	FMOVD 424(RSP), F25
	FMOVD 432(RSP), F26
	FMOVD 440(RSP), F27
	FMOVD 448(RSP), F28
	FMOVD 456(RSP), F29
	FMOVD 464(RSP), F30
	FMOVD 472(RSP), F31
	MOVD 0(RSP), R30
	ADD $496, RSP
	JMP (R16)

// stackRoomAddr is stackRoom's address.
TEXT ·stackRoomAddr(SB), NOSPLIT, $0-8
	MOVD $·stackRoom(SB), R0
	MOVD R0, ret+0(FP)
	RET

// framePointer is its caller's frame pointer, R29: a frameless function's
// is its caller's.
TEXT ·framePointer(SB), NOSPLIT|NOFRAME, $0-8
	MOVD R29, ret+0(FP)
	RET

// callGoAddr is callGo's address (abi.Encoding's CallGo).
TEXT ·callGoAddr(SB), NOSPLIT, $0-8
	MOVD $·callGo(SB), R0
	MOVD R0, ret+0(FP)
	RET

// callGoClobber is amd64's: junk in every register native code may keep but
// R0 and the link register, then callGo.
TEXT ·callGoClobber(SB), NOSPLIT|NOFRAME, $0-0
	MOVD $0x7ff5a5a5a5a5a5a5, R1
	MOVD R1, R2
	MOVD R1, R3
	MOVD R1, R4
	MOVD R1, R5
	MOVD R1, R6
	MOVD R1, R7
	MOVD R1, R8
	MOVD R1, R9
	MOVD R1, R10
	MOVD R1, R11
	MOVD R1, R12
	MOVD R1, R13
	MOVD R1, R14
	MOVD R1, R19
	MOVD R1, R20
	MOVD R1, R21
	MOVD R1, R22
	MOVD R1, R23
	MOVD R1, R24
	MOVD R1, R25
	FMOVD R1, F0
	FMOVD R1, F1
	FMOVD R1, F2
	FMOVD R1, F3
	FMOVD R1, F4
	FMOVD R1, F5
	FMOVD R1, F6
	FMOVD R1, F7
	FMOVD R1, F8
	FMOVD R1, F9
	FMOVD R1, F10
	FMOVD R1, F11
	FMOVD R1, F12
	FMOVD R1, F13
	FMOVD R1, F14
	FMOVD R1, F15
	FMOVD R1, F16
	FMOVD R1, F17
	FMOVD R1, F18
	FMOVD R1, F19
	FMOVD R1, F20
	FMOVD R1, F21
	FMOVD R1, F22
	FMOVD R1, F23
	FMOVD R1, F24
	FMOVD R1, F25
	FMOVD R1, F26
	FMOVD R1, F27
	FMOVD R1, F28
	FMOVD R1, F29
	FMOVD R1, F30
	FMOVD R1, F31
	JMP ·callGo(SB)

// callGoClobberAddr is callGoClobber's address.
TEXT ·callGoClobberAddr(SB), NOSPLIT, $0-8
	MOVD $·callGoClobber(SB), R0
	MOVD R0, ret+0(FP)
	RET
