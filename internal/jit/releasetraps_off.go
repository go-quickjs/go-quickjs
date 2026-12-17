//go:build !quickjs_verify

package jit

// releaseTraps is set by the quickjs_verify build tag (releasetraps_on.go).
const releaseTraps = false

// fillReleased is releasetraps_on.go's; without the tag nothing is kept to
// fill.
func (a *Arena) fillReleased() {}
