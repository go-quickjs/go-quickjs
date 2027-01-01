package hostaccess

import "runtime"

// Go's figures of memory (runtime.MemStats) see nothing of what lies on a
// runtime's own heap: a script's objects, strings, arrays and closures. The
// module's tests of what a script takes or keeps ask for both by these.

// Made is how many bytes have been allocated so far, by the process on Go's
// heap and by rt, a *quickjs.Runtime, on its own.
func Made(rt any) uint64 {
	var m runtime.MemStats
	runtime.ReadMemStats(&m)
	VM(rt).BeginUse()
	defer VM(rt).EndUse()
	return m.TotalAlloc + VM(rt).Heap().TotalAllocatedBytes()
}

// Live is how many bytes are alive on Go's heap and on that of rt, a
// *quickjs.Runtime, once both have been collected.
func Live(rt any) int64 {
	VM(rt).BeginUse()
	defer VM(rt).EndUse()
	h := VM(rt).Heap()
	h.CollectAll() // first: what it frees lets go of memory of Go's
	runtime.GC()
	runtime.GC()
	var m runtime.MemStats
	runtime.ReadMemStats(&m)
	return int64(m.HeapAlloc-h.OfGos()) + int64(h.MemoryStats().LastMajorLiveBytes)
}
