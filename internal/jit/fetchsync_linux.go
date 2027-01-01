//go:build quickjs_jit && !android && (amd64 || arm64)

package jit

import (
	"fmt"
	"runtime"
	"sync"
	"sync/atomic"
	"syscall"

	"golang.org/x/sys/unix"
)

// syncsFetch says code waits for the process's threads to be synchronized
// (seal): on arm64. amd64 keeps instruction fetch coherent itself; the
// checking builds do it there all the same.
const syncsFetch = runtime.GOARCH == "arm64" || checksFetch

// membarrier's commands (include/uapi/linux/membarrier.h).
const (
	membarrierQuery            = 0
	membarrierSyncCore         = 1 << 5 // PRIVATE_EXPEDITED_SYNC_CORE
	membarrierRegisterSyncCore = 1 << 6 // REGISTER_PRIVATE_EXPEDITED_SYNC_CORE
)

func membarrier(cmd uintptr) (uintptr, syscall.Errno) {
	r, _, errno := syscall.Syscall(unix.SYS_MEMBARRIER, cmd, 0, 0)
	return r, errno
}

// membarrierRefusal is why the system cannot synchronize a process's
// threads, from its answer to membarrier's query, or nil: a kernel before
// 4.16, a sandbox that has not the call, a filter that refuses it.
func membarrierRefusal(cmds uintptr, errno syscall.Errno) error {
	const needs = membarrierSyncCore | membarrierRegisterSyncCore
	if errno != 0 {
		return fmt.Errorf("the system does not synchronize instruction fetch: membarrier: %w", errno)
	}
	if cmds&needs != needs {
		return fmt.Errorf("the system does not synchronize instruction fetch: membarrier has commands %#x", cmds)
	}
	return nil
}

// registration is the process's registration for membarrierSyncCore. It
// waits for every CPU to have passed through the scheduler
// (synchronize_rcu), milliseconds, so it is made on a goroutine of its own,
// and not before some placing is about to need it (fetchSyncReady): a
// process that ends meanwhile is not gone before the call returns.
var registration struct {
	mu   sync.Mutex
	done atomic.Bool
	// asked says the goroutine was started.
	asked atomic.Bool
}

func registerSync() error {
	registration.mu.Lock()
	defer registration.mu.Unlock()
	if registration.done.Load() {
		return nil
	}
	if _, errno := membarrier(membarrierRegisterSyncCore); errno != 0 {
		return fmt.Errorf("register for the synchronization of instruction fetch: %w", errno)
	}
	registration.done.Store(true)
	return nil
}

// fetchSyncReady reports whether syncThreads can go ahead at once. It has
// that seen to where it cannot; if it fails there, syncThreads tries again
// and says so.
func fetchSyncReady() bool {
	if registration.done.Load() {
		return true
	}
	if registration.asked.CompareAndSwap(false, true) {
		go registerSync()
	}
	return false
}

// syncThreads returns once every thread of the process has had a context
// synchronization event since the call: membarrier interrupts the CPUs that
// run one now, and the others synchronize as the kernel starts them.
func syncThreads() error {
	if !registration.done.Load() {
		if err := registerSync(); err != nil {
			return err
		}
	}
	if _, errno := membarrier(membarrierSyncCore); errno != 0 {
		return fmt.Errorf("synchronize instruction fetch: %w", errno)
	}
	return nil
}
