//go:build quickjs_jit && !android && !ios && amd64

package jit

import (
	"unsafe"

	"golang.org/x/sys/windows"
)

var flushInstructionCache = windows.NewLazySystemDLL("kernel32.dll").NewProc("FlushInstructionCache")

func executablePolicy() error { return nil }

// reserveCode reserves size bytes of address space for an arena's code
// range (coderange.go): no access, nothing committed.
func reserveCode(size int) ([]byte, error) {
	address, err := windows.VirtualAlloc(0, uintptr(size), windows.MEM_RESERVE, windows.PAGE_NOACCESS)
	if err != nil {
		return nil, err
	}
	return foreignBytes(address, size), nil
}

// commitCode commits a reserved chunk's pages, zeroed, readable and
// writable.
func commitCode(mem []byte) error {
	_, err := windows.VirtualAlloc(uintptr(unsafe.Pointer(&mem[0])), uintptr(len(mem)), windows.MEM_COMMIT, windows.PAGE_READWRITE)
	return err
}

// decommitCode gives a chunk's pages back, reserved still: a read of them
// faults, which the walk never makes (CodeWord reads only chunks in use).
// fault is a test's (sysFault).
func decommitCode(mem []byte, fault sysFault) error {
	if err := fault.at(sysDiscard, mem); err != nil {
		return err
	}
	return windows.VirtualFree(uintptr(unsafe.Pointer(&mem[0])), uintptr(len(mem)), windows.MEM_DECOMMIT)
}

// protectCode makes whole pages executable and not writable, or writable
// and not executable.
func protectCode(pages []byte, executable bool) error {
	protect := uint32(windows.PAGE_READWRITE)
	if executable {
		protect = windows.PAGE_EXECUTE_READ
	}
	var old uint32
	return windows.VirtualProtect(uintptr(unsafe.Pointer(&pages[0])), uintptr(len(pages)), protect, &old)
}

func flushCode(code []byte) error {
	ok, _, err := flushInstructionCache.Call(uintptr(windows.CurrentProcess()), uintptr(unsafe.Pointer(&code[0])), uintptr(len(code)))
	if ok == 0 {
		return err
	}
	return nil
}

// releaseCode gives a code range back.
func releaseCode(mem []byte) error {
	return windows.VirtualFree(uintptr(unsafe.Pointer(&mem[0])), 0, windows.MEM_RELEASE)
}

// foreignBytes represents a VirtualAlloc allocation as a slice. Its address
// refers to OS-owned memory, not a Go object recovered from a uintptr.
//
//go:noescape
func foreignBytes(address uintptr, size int) []byte

// prefaults says an arena keeps spare chunks (coderange.go): their pages
// written before code is placed in them.
const prefaults = true
