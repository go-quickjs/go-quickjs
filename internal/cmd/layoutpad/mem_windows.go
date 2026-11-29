package main

import (
	"syscall"
	"unsafe"
)

// freeMemory is the memory free for more processes: the lesser of the
// physical memory available and the commit left before the limit, 0 if
// it cannot be read.
func freeMemory() int64 {
	var st struct {
		length                                  uint32
		load                                    uint32
		totalPhys, availPhys                    uint64
		totalPageFile, availPageFile            uint64
		totalVirtual, availVirtual, availExtVir uint64
	}
	st.length = uint32(unsafe.Sizeof(st))
	proc := syscall.NewLazyDLL("kernel32.dll").NewProc("GlobalMemoryStatusEx")
	if r, _, _ := proc.Call(uintptr(unsafe.Pointer(&st))); r == 0 {
		return 0
	}
	return int64(min(st.availPhys, st.availPageFile))
}
