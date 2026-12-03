//go:build windows && (amd64 || arm64)

package zone

import (
	"unsafe"

	"golang.org/x/sys/windows"
)

// mapMem maps n bytes, readable and writable, at least, rounded up to
// pages.
func mapMem(n int) []byte {
	n = (n + 4095) &^ 4095
	addr, err := windows.VirtualAlloc(0, uintptr(n), windows.MEM_COMMIT|windows.MEM_RESERVE, windows.PAGE_READWRITE)
	if err != nil {
		panic("zone: " + err.Error())
	}
	// The system's memory, not a Go object: an address made a pointer by
	// arithmetic on nil.
	return unsafe.Slice((*byte)(unsafe.Add(unsafe.Pointer(nil), addr)), n)
}

// unmapMem gives back mapMem's mem.
func unmapMem(mem []byte) {
	if err := windows.VirtualFree(uintptr(unsafe.Pointer(unsafe.SliceData(mem))), 0, windows.MEM_RELEASE); err != nil {
		panic("zone: " + err.Error())
	}
}

// mapped says chunks are mappings of the system's, which spares keep.
const mapped = true
