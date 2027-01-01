//go:build windows

package heap

import (
	"os"
	"unsafe"

	"golang.org/x/sys/windows"
)

const osReserveAlign = 64 << 10 // Windows VirtualAlloc reservation granularity

// goMemory is whether a heap's memory is of Go's heap.
const goMemory = false

// osPage is the unit memory is asked for by.
func osPage() int { return os.Getpagesize() }

func osReserve(size uint64) ([]byte, error) {
	addr, err := windows.VirtualAlloc(0, uintptr(size), windows.MEM_RESERVE, windows.PAGE_NOACCESS)
	if err != nil {
		return nil, err
	}
	return osBytes(addr, size), nil
}

func osMapChunk(size uint64) ([]byte, error) {
	addr, err := windows.VirtualAlloc(0, uintptr(size), windows.MEM_RESERVE|windows.MEM_COMMIT, windows.PAGE_READWRITE)
	if err != nil {
		return nil, err
	}
	return osBytes(addr, size), nil
}

func osCommit(mem []byte) error {
	if len(mem) == 0 {
		return nil
	}
	_, err := windows.VirtualAlloc(uintptr(unsafe.Pointer(unsafe.SliceData(mem))), uintptr(len(mem)), windows.MEM_COMMIT, windows.PAGE_READWRITE)
	return err
}

func osDecommit(mem []byte) error {
	if len(mem) == 0 {
		return nil
	}
	return windows.VirtualFree(uintptr(unsafe.Pointer(unsafe.SliceData(mem))), uintptr(len(mem)), windows.MEM_DECOMMIT)
}

func osProtectReadOnly(mem []byte) error {
	if len(mem) == 0 {
		return nil
	}
	var old uint32
	return windows.VirtualProtect(uintptr(unsafe.Pointer(unsafe.SliceData(mem))), uintptr(len(mem)), windows.PAGE_READONLY, &old)
}

func osRelease(mem []byte) error {
	if len(mem) == 0 {
		return nil
	}
	return windows.VirtualFree(uintptr(unsafe.Pointer(unsafe.SliceData(mem))), 0, windows.MEM_RELEASE)
}

// osBytes views OS-owned memory at addr as a byte slice without converting a
// uintptr into a Go heap pointer.
func osBytes(addr uintptr, size uint64) []byte {
	p := *(*unsafe.Pointer)(unsafe.Pointer(&addr))
	return unsafe.Slice((*byte)(p), size)
}

var discardVirtualMemory = windows.NewLazySystemDLL("kernel32.dll").NewProc("DiscardVirtualMemory")

// osDiscard returns the pages of mem, which stays accessible, to the system. What is
// read there next is zeros or what was there, page by page.
func osDiscard(mem []byte) error {
	if len(mem) == 0 {
		return nil
	}
	if err := discardVirtualMemory.Find(); err != nil {
		return err
	}
	if rc, _, _ := discardVirtualMemory.Call(uintptr(unsafe.Pointer(unsafe.SliceData(mem))), uintptr(len(mem))); rc != 0 {
		return windows.Errno(rc)
	}
	return nil
}

// osFence is osDecommit, which leaves mem unreadable.
func osFence(mem []byte) error { return osDecommit(mem) }
