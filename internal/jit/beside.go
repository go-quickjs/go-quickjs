//go:build quickjs_jit && !android && !ios && (((linux || windows) && amd64) || ((darwin || linux) && arm64))

package jit

import "github.com/go-quickjs/go-quickjs/internal/gopace"

// Neither Go nor an engine heap counts the arenas' chunks, and a limit that a
// host sets for Go's memory is for them too.
func init() { gopace.Beside = func() uint64 { return uint64(max(MappedBytes(), 0)) } }
