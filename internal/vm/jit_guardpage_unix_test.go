//go:build quickjs_jit && !android && !ios && ((linux && amd64) || ((darwin || linux) && arm64))

package vm

import "golang.org/x/sys/unix"

// jitGuardedMemory is size bytes, whole pages of them, the memory of guard
// bytes after them unreadable: a read there faults. It stays the process's.
func jitGuardedMemory(size, guard int) ([]byte, error) {
	mem, err := unix.Mmap(-1, 0, size+guard, unix.PROT_NONE, unix.MAP_PRIVATE|unix.MAP_ANON)
	if err != nil {
		return nil, err
	}
	if err := unix.Mprotect(mem[:size], unix.PROT_READ|unix.PROT_WRITE); err != nil {
		return nil, err
	}
	return mem[:size], nil
}
