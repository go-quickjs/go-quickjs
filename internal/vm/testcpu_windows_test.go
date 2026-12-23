//go:build windows

package vm

import "syscall"

// processCPU is the CPU time the process has used, in user mode and in
// the system, in seconds; 0 where it cannot be read.
func processCPU() (user, system float64) {
	h, err := syscall.GetCurrentProcess()
	if err != nil {
		return 0, 0
	}
	var c, e, k, u syscall.Filetime
	if syscall.GetProcessTimes(h, &c, &e, &k, &u) != nil {
		return 0, 0
	}
	ft := func(f syscall.Filetime) float64 {
		return float64(uint64(f.HighDateTime)<<32|uint64(f.LowDateTime)) / 1e7
	}
	return ft(u), ft(k)
}
