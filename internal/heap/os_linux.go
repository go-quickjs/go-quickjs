package heap

import (
	"fmt"
	"math"
	"os"

	"golang.org/x/sys/unix"
)

// osAddressSpace is how much more the process may map: its limit less what
// it has, of which Go's runtime alone reserves a gigabyte.
func osAddressSpace() uint64 {
	var lim unix.Rlimit
	if err := unix.Getrlimit(unix.RLIMIT_AS, &lim); err != nil || lim.Cur == unix.RLIM_INFINITY {
		return math.MaxUint64
	}
	var pages uint64
	if b, err := os.ReadFile("/proc/self/statm"); err == nil {
		fmt.Sscan(string(b), &pages)
	}
	return lim.Cur - min(lim.Cur, pages*osPageSize)
}

// osDecommit returns mem's pages to the system. They read as zeros when they
// are touched again, and stay accessible: a region of other access rights
// is a mapping of its own on Linux, of which a process has 65,530
// (vm.max_map_count), one for every large object freed between two alive.
func osDecommit(mem []byte) error {
	if len(mem) == 0 {
		return nil
	}
	return unix.Madvise(mem, unix.MADV_DONTNEED)
}

// osDiscard returns the pages of mem, which stays accessible, to the system: what is
// read there next is zeros.
func osDiscard(mem []byte) error { return osDecommit(mem) }

// osFence makes mem, which holds nothing, unreadable until it is committed again.
func osFence(mem []byte) error {
	if err := osDecommit(mem); err != nil || len(mem) == 0 {
		return err
	}
	return unix.Mprotect(mem, unix.PROT_NONE)
}
