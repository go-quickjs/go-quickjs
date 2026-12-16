//go:build quickjs_jit && !android && !ios && linux && (amd64 || arm64)

package jit

import "golang.org/x/sys/unix"

// reserveCode reserves size bytes of address space for an arena's code
// range (coderange.go): no access, and no memory committed or counted
// against the system's commit limit until a chunk of it is committed.
func reserveCode(size int) ([]byte, error) {
	return unix.Mmap(-1, 0, size, unix.PROT_NONE, unix.MAP_PRIVATE|unix.MAP_ANON|unix.MAP_NORESERVE)
}

// commitCode makes a reserved chunk's pages readable and writable, zeroed
// as they are first touched.
func commitCode(mem []byte) error {
	return unix.Mprotect(mem, unix.PROT_READ|unix.PROT_WRITE)
}

// decommitCode gives a chunk's pages back to the system and makes them
// inaccessible again: a read of them faults, which the walk never makes
// (CodeWord reads only chunks in use). fault is a test's (sysFault).
func decommitCode(mem []byte, fault sysFault) error {
	if err := fault.at(sysDiscard, mem); err != nil {
		return err
	}
	if err := unix.Madvise(mem, unix.MADV_DONTNEED); err != nil {
		return err
	}
	if err := fault.at(sysNoAccess, mem); err != nil {
		return err
	}
	return unix.Mprotect(mem, unix.PROT_NONE)
}

// releaseCode gives a code range back.
func releaseCode(mem []byte) error { return unix.Munmap(mem) }

// protectCode makes whole pages executable and not writable, or writable
// and not executable.
func protectCode(pages []byte, executable bool) error {
	if executable {
		return unix.Mprotect(pages, unix.PROT_READ|unix.PROT_EXEC)
	}
	return unix.Mprotect(pages, unix.PROT_READ|unix.PROT_WRITE)
}

// prefaults says an arena keeps spare chunks (coderange.go): their pages
// written before code is placed in them.
const prefaults = true
