package memstat

import (
	"os"
	"syscall"
	"unsafe"
)

// PeakHeld is the most memory the process has held, in bytes: the highest footprint
// that the system has counted for it (proc_pid_rusage's ri_lifetime_max_phys_footprint),
// or PeakRSS where the system does not say.
//
// The resident set, whose maximum PeakRSS is, has here what the process has given back as
// well: Go's heap and the JIT give pages back by MADV_FREE_REUSABLE, and they stay resident
// until the system, short of memory, takes them. The footprint is without them from the
// moment they are given back. It is without the program's own pages too, as they are read
// from its file, and with what the system has compressed.
func PeakHeld() uint64 {
	if _, peak := footprint(); peak != 0 {
		return peak
	}
	return PeakRSS()
}

// footprint is the process's footprint now and the highest it has been, in bytes, or
// zeros where the system refuses to tell.
func footprint() (now, peak uint64) {
	// struct rusage_info_v4 of <sys/resource.h>: a UUID, then words of 64 bits.
	var info struct {
		uuid  [16]byte
		words [35]uint64
	}
	const (
		pidRusage   = 9 // PROC_INFO_CALL_PIDRUSAGE
		rusageV4    = 4 // RUSAGE_INFO_V4
		current     = 7 // ri_phys_footprint
		lifetimeMax = 28
	)
	_, _, err := syscall.Syscall6(syscall.SYS_PROC_INFO, pidRusage, uintptr(os.Getpid()), rusageV4, 0, uintptr(unsafe.Pointer(&info)), 0)
	if err != 0 {
		return 0, 0
	}
	return info.words[current], info.words[lifetimeMax]
}
