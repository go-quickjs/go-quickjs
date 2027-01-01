package jit

// onHeap is a pointer to a copy of v on the heap. A context names some
// blocks by their address, a uintptr -- its In words, a call's state, an
// exit's description -- which neither makes a block escape nor is followed
// as a goroutine's stack moves: a block of a test's own frame, kept alive
// all the same, was left behind as the stack grew, the context naming the
// old stack. A value returned by a function that is not inlined is always
// on the heap.
//
//go:noinline
func onHeap[T any](v T) *T { return &v }
