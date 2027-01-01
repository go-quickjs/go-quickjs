package vm

// onHeap is a pointer to a copy of v on the heap, for a block a context
// names by its address, a uintptr: its In words, a call's state. The
// address neither makes the block escape nor follows a goroutine's stack as
// it moves, so that one of a test's own frame was left behind with the old
// stack, however long it was kept alive. A value returned by a function
// that is not inlined is always on the heap.
//
//go:noinline
func onHeap[T any](v T) *T { return &v }
