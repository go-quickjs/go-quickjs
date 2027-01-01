//go:build amd64 || arm64

package heap

import "unsafe"

// prefetch asks for the first 64 bytes of the objects refs names, from the
// cage's base, which it does not wait for. An entry past a batch's end is an
// older one's, or RefNull.
//
//go:noescape
func prefetch(base unsafe.Pointer, refs *[aheadBatch]Ref)
