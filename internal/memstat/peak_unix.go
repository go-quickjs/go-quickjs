//go:build unix

package memstat

import (
	"bytes"
	"fmt"
	"os"
	"runtime"
	"syscall"
)

// PeakRSS is the most memory the process has had resident, in bytes: its
// maximum resident set (getrusage's maxrss, which Linux counts in KB and
// Darwin in bytes). It is 0 where the system does not say.
//
// Linux has a program's maxrss begin at what the process that started it had
// resident, so that a small child of a large process reads as large: there
// the peak is that of the program's own memory (VmHWM).
func PeakRSS() uint64 {
	if runtime.GOOS == "linux" {
		status, _ := os.ReadFile("/proc/self/status")
		if _, line, ok := bytes.Cut(status, []byte("\nVmHWM:")); ok {
			var kb uint64
			if _, err := fmt.Sscan(string(line[:min(len(line), 32)]), &kb); err == nil && kb != 0 {
				return kb << 10
			}
		}
	}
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

// PeakCommit is 0: memory that nothing has touched costs the process nothing
// here, or the system does not say.
func PeakCommit() uint64 { return 0 }
