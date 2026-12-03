//go:build unix && (amd64 || arm64)

package zone

import (
	"unsafe"

	"golang.org/x/sys/unix"
)

// mapMem maps n bytes, readable and writable, at least, rounded up to
// pages. By the mapping's address (MmapPtr), not unix.Mmap, which notes
// each mapping in a map of the Go heap: a compile that maps a chunk
// allocates nothing there.
func mapMem(n int) []byte {
	page := unix.Getpagesize()
	n = (n + page - 1) &^ (page - 1)
	p, err := unix.MmapPtr(-1, 0, nil, uintptr(n), unix.PROT_READ|unix.PROT_WRITE, unix.MAP_PRIVATE|unix.MAP_ANON)
	if err != nil {
		panic("zone: " + err.Error())
	}
	return unsafe.Slice((*byte)(p), n)
}

// unmapMem gives back mapMem's mem.
func unmapMem(mem []byte) {
	if err := unix.MunmapPtr(unsafe.Pointer(unsafe.SliceData(mem)), uintptr(len(mem))); err != nil {
		panic("zone: " + err.Error())
	}
}

// mapped says chunks are mappings of the system's, which spares keep.
const mapped = true
