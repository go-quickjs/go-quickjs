//go:build windows

package memstat

import (
	"syscall"
	"unsafe"
)

var getProcessMemoryInfo = syscall.NewLazyDLL("kernel32.dll").NewProc("K32GetProcessMemoryInfo")

// processMemoryCounters is PROCESS_MEMORY_COUNTERS.
type processMemoryCounters struct {
	cb                         uint32
	pageFaultCount             uint32
	peakWorkingSetSize         uintptr
	workingSetSize             uintptr
	quotaPeakPagedPoolUsage    uintptr
	quotaPagedPoolUsage        uintptr
	quotaPeakNonPagedPoolUsage uintptr
	quotaNonPagedPoolUsage     uintptr
	pagefileUsage              uintptr
	peakPagefileUsage          uintptr
}

// PeakRSS is the most memory the process has had resident, in bytes: its
// peak working set. It is 0 where the system does not say.
func PeakRSS() uint64 { return uint64(counters().peakWorkingSetSize) }

// PeakCommit is the most memory the system has set aside for the process, in
// bytes, touched or not: its peak commit charge. It is 0 where the system does
// not say.
func PeakCommit() uint64 { return uint64(counters().peakPagefileUsage) }

// counters are all 0 where the system does not say.
func counters() (c processMemoryCounters) {
	h, err := syscall.GetCurrentProcess()
	if err != nil {
		return c
	}
	c.cb = uint32(unsafe.Sizeof(c))
	if r, _, _ := getProcessMemoryInfo.Call(uintptr(h), uintptr(unsafe.Pointer(&c)), uintptr(c.cb)); r == 0 {
		return processMemoryCounters{}
	}
	return c
}
