//go:build !amd64 && !arm64

package vm

// The Go table's loop makes each frame, and notes each frame's pc
// (heap_stack_native.go).

func (r *Runtime) nativeStackFrames(*stackWalk, int) {}

func (r *Runtime) sampleCalls() {}
