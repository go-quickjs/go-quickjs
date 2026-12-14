package vm

import (
	"syscall"
	"unsafe"
)

// readMachineMemory is Windows's GlobalMemoryStatusEx: the physical memory
// and what of it is available.
func readMachineMemory() machineMemory {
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
		return machineMemory{}
	}
	return machineMemory{total: st.totalPhys, available: st.availPhys, known: true}
}
