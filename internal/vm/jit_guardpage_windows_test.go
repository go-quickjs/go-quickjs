//go:build quickjs_jit && !android && !ios && amd64

package vm

import (
	"unsafe"

	"golang.org/x/sys/windows"
)

// jitGuardedMemory is size bytes, whole pages of them, the memory of guard
// bytes after them unreadable: a read there faults. It stays the process's.
func jitGuardedMemory(size, guard int) ([]byte, error) {
	at, err := windows.VirtualAlloc(0, uintptr(size+guard), windows.MEM_RESERVE, windows.PAGE_NOACCESS)
	if err != nil {
		return nil, err
	}
	if _, err := windows.VirtualAlloc(at, uintptr(size), windows.MEM_COMMIT, windows.PAGE_READWRITE); err != nil {
		return nil, err
	}
	return unsafe.Slice((*byte)(*(*unsafe.Pointer)(unsafe.Pointer(&at))), size), nil
}
