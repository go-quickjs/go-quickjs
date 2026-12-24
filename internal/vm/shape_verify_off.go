//go:build !quickjs_verify

package vm

// verifyShapes is set by the quickjs_verify build tag; see verifyPropCache.
const verifyShapes = false

// verifyWindows is set by the quickjs_verify build tag; see
// checkCompactSlots.
const verifyWindows = false

// verifyMark is a mark the verifier's build keeps (globalCell's recorded):
// here it has no size, and setting it is nothing.
type verifyMark struct{}

func (*verifyMark) set(bool) {}

func (verifyMark) on() bool { return false }
