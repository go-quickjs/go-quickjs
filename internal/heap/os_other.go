//go:build !linux && !darwin && !freebsd && !netbsd && !openbsd && !dragonfly && !solaris && !windows

package heap

import (
	"errors"
	"math"
)

// Where the system's memory is not asked for page by page -- WebAssembly,
// whose memory only grows, and the systems this package has no calls for --
// a heap's memory is Go's, which the collector neither scans nor moves. On
// WebAssembly a heap is of chunks of it, taken as it grows and let go of when
// they are empty; elsewhere, where addresses have 64 bits, it lies in one
// block, and what the heap gives back there is cleared and stays the
// program's.

const osReserveAlign = 64 << 10

// goMemory is whether a heap's memory is of Go's heap, whose collector is then
// paced by it as by the rest, so that package gopace is told nothing of it.
const goMemory = true

const commitCounts = false

// memHold keeps memory of Go's, of which else there is the address alone.
type memHold []byte

func holdMem(mem []byte) memHold { return mem }

// osPage is the page of Go's allocator: a large object's memory is a number of
// these, where WebAssembly's own are 64 KB.
func osPage() int { return 8 << 10 }

// osAddressSpace bounds a heap to half as much. One block is allocated at
// once; on WebAssembly it is what maxCage32 says.
func osAddressSpace() uint64 {
	if is64Bit == 1 {
		return 512 << 20
	}
	return math.MaxUint64
}

func osReserve(size uint64) ([]byte, error)  { return make([]byte, size), nil }
func osMapChunk(size uint64) ([]byte, error) { return make([]byte, size), nil }
func osCommit(mem []byte) error              { return nil }
func osDecommit(mem []byte) error            { clear(mem); return nil }
func osProtectReadOnly(mem []byte) error     { return nil }
func osRelease(uintptr, uint64) error        { return nil }

// osDiscard keeps mem: it is Go's.
func osDiscard(mem []byte) error { return nil }

// osFence is asked of no memory of Go's (canFence).
func osFence(mem []byte) error { return errors.ErrUnsupported }
