//go:build unix && (amd64 || arm64)

package zone

import "golang.org/x/sys/unix"

// mapMem maps n bytes, readable and writable, at least, rounded up to
// pages.
func mapMem(n int) []byte {
	page := unix.Getpagesize()
	n = (n + page - 1) &^ (page - 1)
	mem, err := unix.Mmap(-1, 0, n, unix.PROT_READ|unix.PROT_WRITE, unix.MAP_PRIVATE|unix.MAP_ANON)
	if err != nil {
		panic("zone: " + err.Error())
	}
	return mem
}

// unmapMem gives back mapMem's mem.
func unmapMem(mem []byte) {
	if err := unix.Munmap(mem); err != nil {
		panic("zone: " + err.Error())
	}
}

// mapped says chunks are mappings of the system's, which spares keep.
const mapped = true
