package jit

import "unsafe"

// spareAt reports whether address is in one of the pool's spare chunks
// (chunkpool.go): a released chunk the process keeps, writable.
func spareAt(address uintptr) bool {
	p := &chunkPool
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, mem := range p.free {
		base := uintptr(unsafe.Pointer(unsafe.SliceData(mem)))
		if address >= base && address < base+uintptr(len(mem)) {
			return true
		}
	}
	return false
}

// unsafePointerOf is mem's first byte's address.
func unsafePointerOf(mem []byte) uintptr { return uintptr(unsafe.Pointer(unsafe.SliceData(mem))) }
