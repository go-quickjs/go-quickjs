//go:build darwin || freebsd || netbsd || dragonfly || solaris

package heap

import (
	"math"

	"golang.org/x/sys/unix"
)

// osAddressSpace is half of the most bytes the process may map, the other
// taken for mapped.
func osAddressSpace() uint64 {
	var lim unix.Rlimit
	if err := unix.Getrlimit(unix.RLIMIT_AS, &lim); err != nil || lim.Cur <= 0 {
		return math.MaxUint64
	}
	return uint64(lim.Cur) / 2
}
