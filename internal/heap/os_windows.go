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

// commitCounts is whether the system sets memory aside as it is committed, touched or
// not: all processes' together may be no more than there is, with the page file.
const commitCounts = true

// memHold is nothing where memory is the system's: an address says where it is.
type memHold struct{}

func holdMem([]byte) memHold { return memHold{} }

// osPage is the unit memory is asked for by.
func osPage() int { return os.Getpagesize() }

func osReserve(size uint64) ([]byte, error) {
	addr, err := windows.VirtualAlloc(0, uintptr(size), windows.MEM_RESERVE, windows.PAGE_NOACCESS)
	if err != nil {
		return nil, err
	}
	return memAt(addr, size), nil
}

func osMapChunk(size uint64) ([]byte, error) {
	addr, err := windows.VirtualAlloc(0, uintptr(size), windows.MEM_RESERVE|windows.MEM_COMMIT, windows.PAGE_READWRITE)
	if err != nil {
		return nil, err
	}
	return memAt(addr, size), nil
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

func osRelease(base uintptr, _ uint64) error {
	return windows.VirtualFree(base, 0, windows.MEM_RELEASE)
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
