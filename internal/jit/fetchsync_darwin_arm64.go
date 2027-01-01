//go:build quickjs_jit && !android && !ios

package jit

import (
	"fmt"
	"runtime"
	"syscall"
	"unsafe"
)

// syncsFetch is true: MAP_JIT memory is executable from its making, for
// every thread that does not write it, so code in it always waits for the
// threads to be synchronized (seal).
const syncsFetch = true

func fetchSyncReady() bool { return true }

// syncThreads has every thread of the process pass a context
// synchronization event. darwin has no call for that; it has
// thread_get_state, which stops a thread that runs, so that it is switched
// in anew, and returns to user space by an exception's return, before it
// goes on. A thread that does not run now, or is not made yet, starts the
// same way, and the calling thread synchronizes itself.
//
// It visits all the threads of the process, a host's among them, and each
// that runs loses the CPU for a moment. One that has ended meanwhile needs
// nothing. Each thread's port, and the list, are given back.
//
// It runs under fetchSyncs' lock, which guards threadState.
func syncThreads() error {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	s := &threadState
	if s.task == 0 {
		s.task = machCall(libc_task_self_trap_trampoline_addr, 0, 0, 0, 0)
	}
	s.list, s.threads = nil, 0
	if r := machCall(libc_task_threads_trampoline_addr, uintptr(s.task), uintptr(unsafe.Pointer(&s.list)), uintptr(unsafe.Pointer(&s.threads)), 0); r != kernSuccess {
		return fmt.Errorf("synchronize instruction fetch: task_threads: %#x", r)
	}
	var err error
	reached := 0
	for _, thread := range unsafe.Slice(s.list, s.threads) {
		r := uint32(kernAborted)
		for r == kernAborted {
			// Aborted is the wait for the thread to stop, by a signal of
			// this one's.
			s.words = uint32(len(s.state))
			r = machCall(libc_thread_get_state_trampoline_addr, uintptr(thread), armThreadState64, uintptr(unsafe.Pointer(&s.state)), uintptr(unsafe.Pointer(&s.words)))
		}
		switch r {
		case kernSuccess:
			reached++
		case kernTerminated, kernInvalidArgument, machSendInvalidDest:
			// The thread has ended.
		default:
			if err == nil {
				err = fmt.Errorf("synchronize instruction fetch: thread_get_state: %#x", r)
			}
		}
		machCall(libc_mach_port_deallocate_trampoline_addr, uintptr(s.task), uintptr(thread), 0, 0)
	}
	machCall(libc_vm_deallocate_trampoline_addr, uintptr(s.task), uintptr(unsafe.Pointer(s.list)), uintptr(s.threads)*unsafe.Sizeof(*s.list), 0)
	s.list = nil
	if err == nil && reached == 0 {
		// This thread at least has not ended: the call itself is refused.
		err = fmt.Errorf("synchronize instruction fetch: thread_get_state reaches no thread")
	}
	instructionBarrier()
	return err
}

// threadState is what syncThreads has the kernel write, and the task's
// port, which it asks for once.
var threadState struct {
	task    uint32
	threads uint32
	list    *uint32
	words   uint32
	state   [68]uint32 // ARM_THREAD_STATE64_COUNT
}

// Mach's values (mach/arm/thread_status.h, mach/kern_return.h,
// mach/message.h).
const (
	armThreadState64    = 6
	kernSuccess         = 0
	kernInvalidArgument = 4
	kernAborted         = 14
	kernTerminated      = 37
	machSendInvalidDest = 0x10000003
)

// machCall calls a libSystem function by its trampoline, and returns its
// kern_return_t or port.
func machCall(fn, a1, a2, a3, a4 uintptr) uint32 {
	r, _, _ := syscall_syscall6(fn, a1, a2, a3, a4, 0, 0)
	return uint32(r)
}

//go:linkname syscall_syscall6 syscall.syscall6
func syscall_syscall6(fn, a1, a2, a3, a4, a5, a6 uintptr) (r1, r2 uintptr, err syscall.Errno)

// instructionBarrier is an isb (flush_darwin_arm64.s).
//
//go:noescape
func instructionBarrier()

var libc_task_self_trap_trampoline_addr uintptr

//go:cgo_import_dynamic libc_task_self_trap task_self_trap "/usr/lib/libSystem.B.dylib"

var libc_task_threads_trampoline_addr uintptr

//go:cgo_import_dynamic libc_task_threads task_threads "/usr/lib/libSystem.B.dylib"

var libc_thread_get_state_trampoline_addr uintptr

//go:cgo_import_dynamic libc_thread_get_state thread_get_state "/usr/lib/libSystem.B.dylib"

var libc_mach_port_deallocate_trampoline_addr uintptr

//go:cgo_import_dynamic libc_mach_port_deallocate mach_port_deallocate "/usr/lib/libSystem.B.dylib"

var libc_vm_deallocate_trampoline_addr uintptr

//go:cgo_import_dynamic libc_vm_deallocate vm_deallocate "/usr/lib/libSystem.B.dylib"
