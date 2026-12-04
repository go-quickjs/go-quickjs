//go:build unix

package memstat

import (
	"runtime"
	"syscall"
)

// PeakRSS is the most memory the process has had resident, in bytes: its
// maximum resident set (getrusage's maxrss, which Linux counts in KB and
// Darwin in bytes). It is 0 where the system does not say.
func PeakRSS() uint64 {
	var ru syscall.Rusage
	if syscall.Getrusage(syscall.RUSAGE_SELF, &ru) != nil {
		return 0
	}
	n := uint64(ru.Maxrss)
	if runtime.GOOS != "darwin" && runtime.GOOS != "ios" {
		n *= 1024
	}
	return n
}
