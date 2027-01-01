//go:build quickjs_jit && amd64 && !android && !ios

package jit

import (
	"os"
	"strconv"
	"testing"
	"unsafe"

	"golang.org/x/sys/windows"
)

// The system writes an exception's state on the stack of the goroutine that
// faulted: the processor's registers, as many as the system has enabled, with the
// exception's record. A Go function leaves some 5 KB of the stack free: enough for
// the 4 KB of a CPU with AVX-512, not for the 11 KB of one with AMX.
const (
	contextAllXState = 0x10005f // CONTEXT_ALL | CONTEXT_XSTATE
	contextLeast     = 1232     // a CONTEXT without it
	// faultRecord is what else the system takes down to faultHandler: the
	// exception's record, the processor's frame, what aligning them takes, and the
	// frames of the functions that call it. 889 bytes on Windows 11.
	faultRecord = 1024
	// faultHandlers is what faultHandler wants left below that.
	faultHandlers = 800
)

// faultRoom is how much of the stack a fault takes on this CPU: the length of the
// registers' state as the system gives it, or as the variable has it instead, for a
// CPU of a larger one, and what goes with it.
func faultRoom(t *testing.T) uint64 {
	if s := os.Getenv("QJS_TEST_NATIVEFAULT_STATE"); s != "" {
		n, err := strconv.ParseUint(s, 10, 32)
		if err != nil {
			t.Fatal(err)
		}
		return n + faultRecord + faultHandlers
	}
	// With no buffer it fails, and says how large one would be.
	var size uint32
	windows.NewLazySystemDLL("kernel32.dll").NewProc("InitializeContext").Call(0, contextAllXState, 0, uintptr(unsafe.Pointer(&size)))
	if size < contextLeast {
		t.Fatalf("the system gives a context's length as %d: want %d or more", size, contextLeast)
	}
	return uint64(size) + faultRecord + faultHandlers
}

// faultShort is faultAt(16) with room bytes of the stack left, which has no room
// for the state of any CPU.
func faultShort() []byte {
	const room = 1024
	// MOVQ (R14), AX; ADDQ $room, AX; MOVQ AX, SP; ANDQ $-16, SP
	return append([]byte{0x49, 0x8b, 0x06, 0x48, 0x05, room & 0xff, room >> 8, 0, 0, 0x48, 0x89, 0xc4, 0x48, 0x83, 0xe4, 0xf0}, faultAt(16)...)
}
