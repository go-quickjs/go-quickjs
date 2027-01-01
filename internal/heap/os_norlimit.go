//go:build openbsd || windows

package heap

import "math"

// osAddressSpace is the most bytes the process may map, where the system
// sets a limit it tells.
func osAddressSpace() uint64 { return math.MaxUint64 }
