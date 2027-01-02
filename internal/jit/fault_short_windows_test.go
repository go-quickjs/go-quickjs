//go:build quickjs_jit && amd64 && !android && !ios

package jit

// faultShort is faultAt(16) with 1 KB of the stack left, which has no room for the
// state of any CPU.
func faultShort() []byte {
	// MOVQ (R14), AX -- the stack's end, g's first word; ADDQ $1024, AX; MOVQ AX, SP
	return append([]byte{0x49, 0x8b, 0x06, 0x48, 0x05, 0, 4, 0, 0, 0x48, 0x89, 0xc4}, faultAt(16)...)
}
