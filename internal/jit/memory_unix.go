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
// as they are first touched where the system has them (decommitCode).
func commitCode(mem []byte) error {
	return unix.Mprotect(mem, unix.PROT_READ|unix.PROT_WRITE)
}

// decommitCode makes a chunk's pages inaccessible again and gives them
// back to the system: a read of them faults, which the walk never makes
// (CodeWord reads only chunks in use). They are made inaccessible first:
// that failing, the chunk is as it was, its code intact, and its caller
// keeps it in use. Their giving back failing after it -- pages the process
// locked in memory, say -- leaves them inaccessible and the process's,
// which is the chunk decommitted all the same: committed again, it has
// its old bytes rather than zeros, which nothing reads before code is
// placed over them. fault is a test's (sysFault).
func decommitCode(mem []byte, fault sysFault) error {
	if err := fault.at(sysNoAccess, mem); err != nil {
		return err
	}
	if err := unix.Mprotect(mem, unix.PROT_NONE); err != nil {
		return err
	}
	if fault.at(sysDiscard, mem) == nil {
		_ = unix.Madvise(mem, unix.MADV_DONTNEED)
	}
	return nil
}

// discardCode gives back to the system pages of a chunk in use that hold
// no code any more, which no code is placed in again until the chunk is
// given back (Arena's discardFreed): MADV_DONTNEED, which leaves their
// protection as it is, so that the walk, which reads any address of a
// chunk in use (CodeWord), reads zeros there, and the chunk stays one
// mapping. Made read-only, each run of them had split the chunk's mapping
// in three, which a process of many runtimes counts against the system's
// limit of mappings (vm.max_map_count) that chunks are there to spare.
func discardCode(pages []byte) error { return unix.Madvise(pages, unix.MADV_DONTNEED) }

// undiscardCode has pages discardCode gave back counted as the process's
// again before they are written: nothing to do here, where a write of them
// takes a page as any first write does.
func undiscardCode([]byte) {}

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
