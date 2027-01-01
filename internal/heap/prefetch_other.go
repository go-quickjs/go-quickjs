//go:build !amd64 && !arm64

package heap

import "unsafe"

// prefetch does nothing: there is no such instruction in Go.
func prefetch(unsafe.Pointer, *[aheadBatch]Ref) {}
