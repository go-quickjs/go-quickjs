package jit

import (
	"testing"
	"time"
	"unsafe"
)

// spareAt reports whether address is in one of a's spare chunks
// (coderange.go): a released chunk kept, writable.
func spareAt(a *Arena, address uintptr) bool {
	a.mem.mu.Lock()
	defer a.mem.mu.Unlock()
	for _, c := range a.mem.spares {
		base := c.r.base + uintptr(c.i*chunkBytes)
		if address >= base && address < base+chunkBytes {
			return true
		}
	}
	return false
}

// waitFill waits for a's goroutine that fills its spares to end.
func waitFill(t *testing.T, a *Arena) {
	t.Helper()
	for deadline := time.Now().Add(10 * time.Second); ; {
		a.mem.mu.Lock()
		filling := a.mem.filling
		a.mem.mu.Unlock()
		if !filling {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("the arena's goroutine still fills spares after 10s")
		}
		time.Sleep(time.Millisecond)
	}
}

// noSpares has a keep no spare chunk: its goroutine done, its spares
// decommitted by two idle flushes, so that a chunk it lets go of next is
// kept as a spare.
func noSpares(t *testing.T, a *Arena) {
	t.Helper()
	waitFill(t, a)
	a.DropIdleSpares()
	a.DropIdleSpares()
	a.mem.mu.Lock()
	n := len(a.mem.spares)
	a.mem.mu.Unlock()
	if n != 0 {
		t.Fatalf("%d spares after two idle flushes", n)
	}
}

// committedOf is the bytes of a's committed chunks.
func committedOf(a *Arena) int64 {
	a.mem.mu.Lock()
	defer a.mem.mu.Unlock()
	return a.mem.committed
}

// unsafePointerOf is mem's first byte's address.
func unsafePointerOf(mem []byte) uintptr { return uintptr(unsafe.Pointer(unsafe.SliceData(mem))) }
