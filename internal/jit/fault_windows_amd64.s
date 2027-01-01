//go:build quickjs_jit && !android && !ios

#include "textflag.h"

// faultHandler is a vectored exception handler: the system calls it on the stack of
// the goroutine that faulted, with the exception's record and context in CX. An
// access violation below address 4096, which is what the Go runtime makes a panic
// of, at an instruction in a code range (codeSpans) becomes one at nativeFault, for
// the runtime's handler, which is asked next. Native code never moves SP, so the
// stack is as the Go function that entered the code had it, and the panic is that
// function's. It returns EXCEPTION_CONTINUE_SEARCH, and writes no register that the
// system's convention keeps.
//
// It is asked of every exception of the process, on any thread, C's too. Of one that
// is not ours it reads the code, the address, the instruction pointer and the list,
// takes no lock, allocates nothing and writes nothing. An access violation of the
// processor's has two parameters, the second the address. One that a program raises
// (RaiseException) may have fewer, and the word is then what was there: it lies in the
// record all the same, and the instruction is the system's, in no code range.
TEXT ·faultHandler(SB), NOSPLIT|NOFRAME, $0-0
	MOVQ 0(CX), AX              // EXCEPTION_RECORD
	MOVQ 8(CX), DX              // CONTEXT
	CMPL 0(AX), $0xC0000005     // EXCEPTION_ACCESS_VIOLATION
	JNE  search
	CMPQ 40(AX), $4096          // the address it was at
	JCC  search
	MOVQ 0xF8(DX), R8           // Rip
	MOVQ ·codeSpans(SB), R9

next:
	TESTQ R9, R9
	JEQ   search
	MOVQ  R8, R11
	SUBQ  8(R9), R11
	CMPQ  R11, 16(R9)
	JCS   found
	MOVQ  0(R9), R9
	JMP   next

found:
	// The system wrote the processor's state on the goroutine's stack, 4 KB and, with
	// AMX, about 12: it may have passed the stack's end, the first word of g, or have
	// left the runtime's handler less than the 800 bytes that the linker holds it to
	// before it goes on on another stack. The process ends then.
	MOVQ  TLS, R10
	MOVQ  0(R10)(TLS*1), R10
	TESTQ R10, R10
	JEQ   search
	MOVQ  SP, R11
	SUBQ  0(R10), R11
	CMPQ  R11, $800
	JLT   search
	LEAQ  ·nativeFault(SB), R11
	MOVQ  R11, 0xF8(DX)

search:
	XORL AX, AX
	RET

// nativeFault is where the Go runtime sees a fault in native code. Nothing runs it.
TEXT ·nativeFault(SB), NOSPLIT|NOFRAME, $0-0
	INT $3
	RET

TEXT ·faultHandlerAddr(SB), NOSPLIT, $0-8
	LEAQ ·faultHandler(SB), AX
	MOVQ AX, ret+0(FP)
	RET
