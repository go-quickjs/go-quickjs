//go:build !gc || (!amd64 && !arm64)

package heap

import "unsafe"

// clearBelow writes zeros on the goroutine's stack below its caller's frame,
// in a frame of its own: 32 KB, or 8 where so much does not fit above low, for
// which the stack may grow, once.
//
//go:noinline
//go:nocheckptr
func clearBelow(low uintptr) {
	var here uintptr
	if uintptr(unsafe.Pointer(&here))-low > 33<<10 {
		clear32K()
	} else {
		clear8K()
	}
}

//go:noinline
func clear32K() {
	var a [32 << 10 / wordSize]uintptr
	clearFrame(a[:])
}

//go:noinline
func clear8K() {
	var a [8 << 10 / wordSize]uintptr
	clearFrame(a[:])
}

// clearFrame is not inlined, so that its caller's array is in the frame.
//
//go:noinline
func clearFrame(a []uintptr) { clear(a) }
