//go:build quickjs_verify

package vm

// verifyShapes is set by the quickjs_verify build tag; see verifyPropCache.
const verifyShapes = true

// verifyWindows is set by the quickjs_verify build tag; see
// checkCompactSlots.
const verifyWindows = true
