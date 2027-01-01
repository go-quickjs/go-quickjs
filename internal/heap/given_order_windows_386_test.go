package heap

import (
	"testing"

	"golang.org/x/sys/windows"
)

// reserveAt has size bytes of addresses at base taken.
func reserveAt(t *testing.T, base, size uintptr) {
	t.Helper()
	if p, err := windows.VirtualAlloc(base, size, windows.MEM_RESERVE, windows.PAGE_NOACCESS); err != nil || p != base {
		t.Fatalf("%#x is not free: %#x, %v", base, p, err)
	}
}

// releaseAt has them free again, as they were reserved.
func releaseAt(t *testing.T, base, _ uintptr) {
	t.Helper()
	if err := windows.VirtualFree(base, 0, windows.MEM_RELEASE); err != nil {
		t.Fatal(err)
	}
}
