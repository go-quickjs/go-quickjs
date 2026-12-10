package jit

import (
	"testing"
	"unsafe"
)

// ownSpares gives a a pool of spare chunks of its own (Arena's spares),
// which no other code takes from or gives to, so that a test sees where
// a chunk the arena let go of went; the pool's chunks are unmapped as
// the test ends.
func ownSpares(t *testing.T, a *Arena) *chunkSpares {
	t.Helper()
	p := new(chunkSpares)
	a.spares = p
	t.Cleanup(func() {
		p.mu.Lock()
		free := p.free
		p.free = nil
		p.mu.Unlock()
		for _, mem := range free {
			if err := unmapCounted(mem); err != nil {
				t.Error(err)
			}
		}
	})
	return p
}

// spareAt reports whether address is in one of p's spare chunks
// (chunkpool.go): a released chunk kept, writable.
func spareAt(p *chunkSpares, address uintptr) bool {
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
