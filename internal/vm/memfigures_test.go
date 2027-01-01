package vm

import (
	"math"
	"runtime"
	"testing"
)

// Go's figures of memory (runtime.MemStats, testing.AllocsPerRun) see nothing
// of what lies on a runtime's own heap: a script's objects, strings, arrays
// and closures. A test of what a script takes, keeps or does not make asks for
// both by the functions here. One that is of what lies on Go's heap alone, as
// the JIT's compiler's work, says "Go's alone:" and why
// (TestTestsAskBothHeaps).

// figures is what has been allocated: Go's objects and their bytes, by the
// process, and the bytes of the engine's heap, by one runtime.
type figures struct{ mallocs, bytes, engine uint64 }

// anyBytes has figures.since check nothing.
const anyBytes = math.MaxUint64

// few is the bytes of the engine's heap that a run of thousands of turns may
// take which is to make nothing in any of them: what the run itself makes.
const few = 4 << 10

// figuresOf is what has been allocated so far.
func figuresOf(r *Runtime) figures {
	var m runtime.MemStats
	runtime.ReadMemStats(&m)
	return figures{m.Mallocs, m.TotalAlloc, r.heap.TotalAllocatedBytes()}
}

// since is what has been allocated since at. It fails t where that is more
// than most bytes of the engine's heap.
func (at figures) since(t testing.TB, r *Runtime, most uint64) figures {
	t.Helper()
	now := figuresOf(r)
	made := figures{now.mallocs - at.mallocs, now.bytes - at.bytes, now.engine - at.engine}
	if made.engine > most {
		countErrorf(t, "%d bytes of the engine's heap were allocated, want at most %d", made.engine, most)
	}
	return made
}

// allocsPerRun is testing.AllocsPerRun of f, Go's allocations a call of it. It
// fails t where a call takes more than most bytes of r's heap.
func allocsPerRun(t testing.TB, r *Runtime, runs int, most uint64, f func()) float64 {
	t.Helper()
	at := r.heap.TotalAllocatedBytes()
	n := testing.AllocsPerRun(runs, f)
	if got := (r.heap.TotalAllocatedBytes() - at) / uint64(runs+1); got > most {
		countErrorf(t, "%d bytes of the engine's heap a run, want at most %d", got, most)
	}
	return n
}

// liveBytes is what is alive on Go's heap and on r's, once both have been
// collected.
func liveBytes(r *Runtime) int64 {
	r.heap.CollectAll() // first: what it frees lets go of memory of Go's
	runtime.GC()
	runtime.GC()
	var m runtime.MemStats
	runtime.ReadMemStats(&m)
	return int64(m.HeapAlloc-r.heap.OfGos()) + int64(r.heap.MemoryStats().LastMajorLiveBytes)
}
