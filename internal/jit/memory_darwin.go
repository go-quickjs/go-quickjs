//go:build quickjs_jit && !android && !ios && darwin && arm64

package jit

import (
	"os"
	"runtime"
	"sync"
	"sync/atomic"
	"syscall"
	"unsafe"

	"golang.org/x/sys/unix"
)

// On darwin code lives in MAP_JIT memory, readable, writable and
// executable at once, as V8's and JavaScriptCore's does: a thread writes it
// in a window of its own, which pthread_jit_write_protect_np(0) opens for
// that thread alone -- every other thread goes on executing the arena's
// code meanwhile -- and pthread_jit_write_protect_np(1) closes, the
// written range published to instruction fetch by sys_icache_invalidate.
// A placing in pages that hold code is a window and a flush, not an mprotect
// of its pages each way, and the window is the thread's: the goroutine keeps
// its thread (runtime.LockOSThread) while it is open, so that nothing else
// runs on that thread then, and Go code never executes the arena's.
//
// A range is mapped readable and writable alone, and a page of it is made
// executable, for good, as the first code in it is sealed: code in pages
// that never were executable waits for no thread (fetchsync.go). XNU gives a
// MAP_JIT mapping the right to be made so later, and never takes it back:
// vm_map_protect lets memory mapped for a JIT be writable and executable at
// once, and refuses any change of pages that are (osfmk/vm/vm_map.c). Apple
// does not promise the first, so the process tries it once, on a page of its
// own (executableLater); where that is refused, a range is mapped executable
// whole, and all code in it waits (arenaMem's reserve).
//
// MAP_JIT needs no entitlement in a process without the hardened runtime,
// which an unsigned or ad-hoc-signed binary is (Go's linker signs darwin
// arm64 binaries ad hoc). A hardened-runtime app with the
// com.apple.security.cs.allow-jit entitlement may map one MAP_JIT region
// alone, and each arena maps its own (reserveCode), so executablePolicy
// refuses a hardened process, entitled or not (policy_darwin.go).

// writeWindows says code is written in a thread's window (protectCode with
// executable false opens it), and that pages once executable stay so.
const writeWindows = true

// chunkBytes is a megabyte: a placing rarely maps memory anew, each map a
// call of the kernel's, and the 16 KB pages a chunk is made of are
// touched only where code is placed.
const chunkBytes = 1 << 20

// reserveCode maps size bytes as MAP_JIT memory for an arena's code range
// (coderange.go), at once, readable and writable, not yet executable
// (makeExecutable). Its pages take memory only as they are first written.
func reserveCode(size int) ([]byte, error) {
	return unix.Mmap(-1, 0, size, unix.PROT_READ|unix.PROT_WRITE, unix.MAP_PRIVATE|unix.MAP_ANON|unix.MAP_JIT)
}

// reserveExecutable maps size bytes as reserveCode does, executable too from
// the start.
func reserveExecutable(size int) ([]byte, error) {
	return unix.Mmap(-1, 0, size, unix.PROT_READ|unix.PROT_WRITE|unix.PROT_EXEC, unix.MAP_PRIVATE|unix.MAP_ANON|unix.MAP_JIT)
}

// makeExecutable makes pages reserveCode mapped, and that are not executable
// yet, so. They stay writable, by a thread that opens its window. The system
// refuses pages that are executable already.
func makeExecutable(pages []byte) error {
	return unix.Mprotect(pages, unix.PROT_READ|unix.PROT_WRITE|unix.PROT_EXEC)
}

// commitCode takes back a chunk's pages decommitted before (MADV_FREE_REUSE),
// so that they count as the process's again; fresh pages need nothing.
func commitCode(mem []byte) error { return unix.Madvise(mem, unix.MADV_FREE_REUSE) }

// decommitCode lets the system take a chunk's pages back
// (MADV_FREE_REUSABLE). They stay mapped, readable: the walk reads only
// chunks in use all the same (CodeWord). fault is a test's (sysFault).
func decommitCode(mem []byte, fault sysFault) error {
	if err := fault.at(sysDiscard, mem); err != nil {
		return err
	}
	return unix.Madvise(mem, unix.MADV_FREE_REUSABLE)
}

// discardCode lets the system take back pages of a chunk in use that hold
// no code any more, which no code is placed in again until the chunk is
// given back (Arena's discardFreed): MADV_FREE_REUSABLE, which leaves them
// mapped and readable, so that the walk, which reads any address of a
// chunk in use (CodeWord), reads them still. MAP_JIT memory keeps its
// protection: a thread's window, not the pages, decides what it may write.
func discardCode(pages []byte) error { return unix.Madvise(pages, unix.MADV_FREE_REUSABLE) }

// undiscardCode takes back pages discardCode let go of (MADV_FREE_REUSE),
// so that they count as the process's again once written, before their
// chunk is made a spare or decommitted.
func undiscardCode(pages []byte) { _ = unix.Madvise(pages, unix.MADV_FREE_REUSE) }

// releaseCode gives a code range back.
func releaseCode(mem []byte) error { return unix.Munmap(mem) }

// enterPages has the system enter pages just made executable in the page
// table as what they are now, by a write of a word of each, what it holds,
// in the thread's open window. Until a page's first access since, it is there
// as before, not executable, and the access's fault changes that. Where two
// threads come at once, macOS 26.5.2 fails one, as if the page were not
// executable: a bus error, in each of 60 processes of TestRunWhileWritten
// without this, in none with it. So no thread knows of the page before.
func enterPages(pages []byte) {
	for at := 0; at < len(pages); at += os.Getpagesize() {
		w := (*uint32)(unsafe.Pointer(&pages[at]))
		atomic.StoreUint32(w, atomic.LoadUint32(w))
	}
}

// executableLater says the system makes pages of MAP_JIT memory executable
// that were not mapped so. It is tried once, and the page it is tried on is
// kept, so that no range has its address after it was executable.
var executableLater = sync.OnceValue(func() bool {
	page, err := reserveCode(os.Getpagesize())
	if err != nil {
		return false
	}
	if makeExecutable(page) != nil {
		_ = releaseCode(page)
		return false
	}
	return true
})

// protectCode opens the calling thread's window onto the arena's code,
// the goroutine kept on its thread until it closes it, or closes it.
// pages are any of the arena's: the window is the thread's, for all of
// them that are executable; those that are not yet need none
// (makeExecutable).
func protectCode(pages []byte, executable bool) error {
	if !executable {
		runtime.LockOSThread()
		jitWriteProtect(false)
		return nil
	}
	jitWriteProtect(true)
	runtime.UnlockOSThread()
	return nil
}

// flushCode publishes code just written to instruction fetch:
// sys_icache_invalidate, once for the range.
func flushCode(code []byte) error {
	libcCall(libc_sys_icache_invalidate_trampoline_addr, uintptr(unsafe.Pointer(&code[0])), uintptr(len(code)))
	runtime.KeepAlive(code)
	return nil
}

// jitWriteProtect is pthread_jit_write_protect_np(on): the calling
// thread's window onto MAP_JIT memory closed (on) or open.
func jitWriteProtect(on bool) {
	v := uintptr(0)
	if on {
		v = 1
	}
	libcCall(libc_pthread_jit_write_protect_np_trampoline_addr, v, 0)
}

// libcCall calls a libSystem function of two arguments by its trampoline,
// as golang.org/x/sys/unix calls libSystem's, with no cgo.
func libcCall(fn, a1, a2 uintptr) {
	syscall_syscall(fn, a1, a2, 0)
}

//go:linkname syscall_syscall syscall.syscall
func syscall_syscall(fn, a1, a2, a3 uintptr) (r1, r2 uintptr, err syscall.Errno)

var libc_pthread_jit_write_protect_np_trampoline_addr uintptr

//go:cgo_import_dynamic libc_pthread_jit_write_protect_np pthread_jit_write_protect_np "/usr/lib/libSystem.B.dylib"

var libc_sys_icache_invalidate_trampoline_addr uintptr

//go:cgo_import_dynamic libc_sys_icache_invalidate sys_icache_invalidate "/usr/lib/libSystem.B.dylib"

// flushInstructionCache is the arm64 flush by instruction cache line
// (flush_darwin_arm64.s), which sys_icache_invalidate replaces on darwin
// but for a test's comparison of the two.
//
//go:noescape
func flushInstructionCache(start *byte, size uintptr)

// prefaults says an arena keeps spare chunks (coderange.go), filled in a
// window of its goroutine's thread.
const prefaults = true
