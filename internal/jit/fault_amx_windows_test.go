//go:build quickjs_jit && amd64 && !android && !ios

package jit

import (
	"os"
	"testing"
	"unsafe"
)

// amxEnabled reports whether the CPU has AMX and the system has enabled it: an
// exception's state is some 11 KB then, which the system writes on the stack of the
// goroutine that faulted, where Go leaves 5. QJS_TEST_NATIVEFAULT_AMX=1 has it found
// on any CPU.
func amxEnabled(t *testing.T) bool {
	if os.Getenv("QJS_TEST_NATIVEFAULT_AMX") != "" {
		return true
	}
	code, err := PlaceRaw(NewArena(), []byte{
		0xb8, 1, 0, 0, 0, // MOVL $1, AX
		0x0f, 0xa2, // CPUID
		0x0f, 0xba, 0xe1, 27, // BTL $27, CX: OSXSAVE, without which there is no XGETBV
		0x73, 20, // JCC ret
		0xb8, 7, 0, 0, 0, // MOVL $7, AX
		0x31, 0xc9, // XORL CX, CX
		0x0f, 0xa2, // CPUID
		0x89, 0x17, // MOVL DX, (DI): bit 24 is AMX-TILE
		0x31, 0xc9, // XORL CX, CX
		0x0f, 0x01, 0xd0, // XGETBV
		0x48, 0x89, 0x47, 0x08, // MOVQ AX, 8(DI): XCR0, bits 17 and 18 of it AMX's state
		0xc3, // ret: RET
	})
	if err != nil {
		t.Fatal(err)
	}
	defer code.Close()
	var ctx [2]uint64
	code.Enter(unsafe.Pointer(&ctx))
	return ctx[0]&(1<<24) != 0 && ctx[1]>>17&3 == 3
}

// faultShort is faultAt(16) with 1 KB of the stack left, which has no room for the
// state of any CPU.
func faultShort() []byte {
	// MOVQ (R14), AX -- the stack's end, g's first word; ADDQ $1024, AX; MOVQ AX, SP
	return append([]byte{0x49, 0x8b, 0x06, 0x48, 0x05, 0, 4, 0, 0, 0x48, 0x89, 0xc4}, faultAt(16)...)
}
