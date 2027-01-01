//go:build gc && (amd64 || arm64)

package heap

// EndsStack says that HostEnters finds where the stack ends for the entry: each frame has
// a word with the address of the same word of its caller's, up to the goroutine's first.
const EndsStack = true

// framePointer is the goroutine's record (goRecord), and the address of that word of its
// caller's frame, or, where its caller has none, of the next one's.
//
//go:noescape
func framePointer() (record, border uintptr)
