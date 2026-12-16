//go:build quickjs_jit && !android && !ios && arm64

package jit

import (
	"fmt"
	"os"
	"sync"
	"syscall"
	"unsafe"

	"golang.org/x/sys/unix"
)

// executablePolicy asks once: a process's code-signing flags are set when
// it starts, and every arena placement asks.
var executablePolicy = sync.OnceValue(readExecutablePolicy)

func readExecutablePolicy() error {
	// CS_OPS_STATUS writes p_csflags. A process under the hardened runtime
	// or code-signing enforcement is refused before anything is mapped or
	// run, entitled or not: with com.apple.security.cs.allow-jit it may
	// map MAP_JIT memory, but one region only, and the tier maps one for
	// each arena (memory_darwin.go's reserveCode) -- each runtime's, each
	// reusing arena's, and more as a range fills -- so every arena after
	// the first would fail.
	const forbidden = 0x00000100 | 0x00001000 | 0x00010000 // CS_HARD, CS_ENFORCEMENT, CS_RUNTIME
	var flags uint32
	_, _, err := syscall.Syscall6(unix.SYS_CSOPS, uintptr(os.Getpid()), 0,
		uintptr(unsafe.Pointer(&flags)), unsafe.Sizeof(flags), 0, 0)
	if err != 0 {
		return fmt.Errorf("read executable code-signing policy: %w", err)
	}
	if flags&forbidden != 0 {
		return fmt.Errorf("executable code-signing policy %#x: a hardened process maps one MAP_JIT region, and each arena maps its own", flags)
	}
	return nil
}
