//go:build unix

package vm

import "syscall"

// processCPU is the CPU time the process has used, in user mode and in
// the system, in seconds; 0 where it cannot be read.
func processCPU() (user, system float64) {
	var ru syscall.Rusage
	if syscall.Getrusage(syscall.RUSAGE_SELF, &ru) != nil {
		return 0, 0
	}
	tv := func(t syscall.Timeval) float64 { return float64(t.Sec) + float64(t.Usec)/1e6 }
	return tv(ru.Utime), tv(ru.Stime)
}
