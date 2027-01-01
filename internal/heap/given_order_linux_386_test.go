package heap

import (
	"testing"
	"unsafe"

	"golang.org/x/sys/unix"
)

// reserveAt has size bytes of addresses at base taken.
func reserveAt(t *testing.T, base, size uintptr) {
	t.Helper()
	p, err := unix.MmapPtr(-1, 0, unsafe.Add(nil, base), size, unix.PROT_NONE, unix.MAP_PRIVATE|unix.MAP_ANON|unix.MAP_FIXED_NOREPLACE)
	if err != nil || uintptr(p) != base {
		t.Fatalf("%#x is not free: %#x, %v", base, uintptr(p), err)
	}
}

// releaseAt has them free again.
func releaseAt(t *testing.T, base, size uintptr) {
	t.Helper()
	if err := unix.MunmapPtr(unsafe.Add(nil, base), size); err != nil {
		t.Fatal(err)
	}
}
