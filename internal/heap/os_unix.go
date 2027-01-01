//go:build linux || darwin || freebsd || netbsd || openbsd || dragonfly || solaris

package heap

import (
	"os"
	"unsafe"

	"golang.org/x/sys/unix"
)

// goMemory is whether a heap's memory is of Go's heap.
const goMemory = false

// commitCounts is false: memory that nothing has touched costs nothing.
const commitCounts = false

// memHold is nothing where memory is the system's: an address says where it is.
type memHold struct{}

func holdMem([]byte) memHold { return memHold{} }

// osPage is the unit memory is asked for by.
func osPage() int { return os.Getpagesize() }

const osReserveAlign = 64 << 10 // 64 KB satisfies 32 KB block alignment everywhere

// osReserve reserves size bytes of virtual address space with PROT_NONE and
// no swap reservation where supported.
func osReserve(size uint64) ([]byte, error) {
	return mapAt(nil, size, unix.PROT_NONE, mapNoReserve)
}

// osMapChunk maps size bytes of readable and writable anonymous OS memory.
func osMapChunk(size uint64) ([]byte, error) {
	return mapAt(nil, size, unix.PROT_READ|unix.PROT_WRITE, 0)
}

// mapAt maps size bytes, at p if it is not nil. By addresses (MmapPtr, MunmapPtr), and not
// with unix.Mmap and unix.Munmap, which note each mapping's slice in a map, a package's
// variable, and take it out only once the memory is unmapped: Go's heap may have the
// address by then, and a mark of its collector finds it in the map, or in what the write
// barrier noted as the entry went (package addrwait).
func mapAt(p unsafe.Pointer, size uint64, prot, flags int) ([]byte, error) {
	p, err := unix.MmapPtr(-1, 0, p, uintptr(size), prot, unix.MAP_PRIVATE|unix.MAP_ANON|flags)
	if err != nil {
		return nil, err
	}
	return unsafe.Slice((*byte)(p), size), nil
}

// osCommit makes a previously reserved or decommitted region readable and writable.
func osCommit(mem []byte) error {
	if len(mem) == 0 {
		return nil
	}
	return unix.Mprotect(mem, unix.PROT_READ|unix.PROT_WRITE)
}

// osProtectReadOnly makes mem read-only (immortal pages).
func osProtectReadOnly(mem []byte) error {
	if len(mem) == 0 {
		return nil
	}
	return unix.Mprotect(mem, unix.PROT_READ)
}

// osRelease unmaps the size bytes at base, a whole mapping of osReserve's or osMapChunk's.
func osRelease(base uintptr, size uint64) error {
	return unix.MunmapPtr(*(*unsafe.Pointer)(unsafe.Pointer(&base)), uintptr(size))
}
