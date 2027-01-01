package hostaccess

import (
	"runtime"

	"github.com/go-quickjs/go-quickjs/internal/heap"
)

// Go's figures of memory (runtime.MemStats) see nothing of what lies on a
// runtime's own heap: a script's objects, strings, arrays and closures. The
// module's tests of what a script takes or keeps ask for both by these.

// Made is how many bytes have been allocated so far, by the process on Go's
// heap and by rt, a *quickjs.Runtime, on its own. What a heap that checks
// itself takes for the lists of its objects is taken off, as Live does: they
// grow when a collection comes, by all the objects made since the last.
func Made(rt any) uint64 {
	lists := heap.Ran.Lists.Load()
	var m runtime.MemStats
	runtime.ReadMemStats(&m)
	VM(rt).BeginUse()
	defer VM(rt).EndUse()
	return m.TotalAlloc - lists + VM(rt).Heap().TotalAllocatedBytes()
}

// Live is how many bytes are alive on Go's heap and on that of rt, a
// *quickjs.Runtime, once both have been collected. It is an entry, as Runtime.GC
// is, and not a use: nothing here holds a reference, and a word that an earlier
// call left on the goroutine's stack is not to keep a document alive.
func Live(rt any) int64 {
	g := VM(rt).EnterEntry(true, nil)
	defer g.Exit()
	h := VM(rt).Heap()
	h.CollectAll() // first: what it frees lets go of memory of Go's
	runtime.GC()
	runtime.GC()
	var m runtime.MemStats
	runtime.ReadMemStats(&m)
	live := int64(m.HeapAlloc-h.OfGos()) + int64(h.MemoryStats().LastMajorLiveBytes)
	g.Complete()
	return live
}
