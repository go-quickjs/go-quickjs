//go:build linux || darwin || freebsd || netbsd || openbsd || dragonfly || solaris

package heap

import (
	"os"

	"golang.org/x/sys/unix"
)

// goMemory is whether a heap's memory is of Go's heap.
const goMemory = false

// osPage is the unit memory is asked for by.
func osPage() int { return os.Getpagesize() }

const osReserveAlign = 64 << 10 // 64 KB satisfies 32 KB block alignment everywhere

// osReserve reserves size bytes of virtual address space with PROT_NONE and
// no swap reservation where supported.
func osReserve(size uint64) ([]byte, error) {
	return unix.Mmap(-1, 0, int(size), unix.PROT_NONE, unix.MAP_PRIVATE|unix.MAP_ANON|mapNoReserve)
}

// osMapChunk maps size bytes of readable and writable anonymous OS memory.
func osMapChunk(size uint64) ([]byte, error) {
	return unix.Mmap(-1, 0, int(size), unix.PROT_READ|unix.PROT_WRITE, unix.MAP_PRIVATE|unix.MAP_ANON)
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

// osRelease unmaps an entire OS mapping returned by osReserve or osMapChunk.
func osRelease(mem []byte) error {
	if len(mem) == 0 {
		return nil
	}
	return unix.Munmap(mem)
}
