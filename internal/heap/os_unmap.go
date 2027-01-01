//go:build darwin || freebsd || netbsd || openbsd || dragonfly || solaris

package heap

import (
	"unsafe"

	"golang.org/x/sys/unix"
)

// osDecommit returns mem's pages to the system and leaves mem inaccessible,
// by mapping it anew. What madvise offers on these systems frees pages when
// the system comes to need them, if at all, so that a region taken again may
// have its old contents, and the allocator takes it for zeros.
func osDecommit(mem []byte) error {
	if len(mem) == 0 {
		return nil
	}
	_, err := unix.MmapPtr(-1, 0, unsafe.Pointer(unsafe.SliceData(mem)), uintptr(len(mem)),
		unix.PROT_NONE, unix.MAP_PRIVATE|unix.MAP_ANON|unix.MAP_FIXED|mapNoReserve)
	return err
}

// osDiscard returns the pages of mem, which stays accessible, to the system: what is
// read there next is zeros. It maps mem anew, as osDecommit does.
func osDiscard(mem []byte) error {
	if len(mem) == 0 {
		return nil
	}
	_, err := unix.MmapPtr(-1, 0, unsafe.Pointer(unsafe.SliceData(mem)), uintptr(len(mem)),
		unix.PROT_READ|unix.PROT_WRITE, unix.MAP_PRIVATE|unix.MAP_ANON|unix.MAP_FIXED)
	return err
}

// osFence is osDecommit, which leaves mem unreadable.
func osFence(mem []byte) error { return osDecommit(mem) }
