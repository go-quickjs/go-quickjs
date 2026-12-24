//go:build quickjs_verify

package vm

// verifyShapes is set by the quickjs_verify build tag; see verifyPropCache.
const verifyShapes = true

// verifyWindows is set by the quickjs_verify build tag; see
// checkCompactSlots.
const verifyWindows = true

// verifyMark is a mark the verifier's build keeps (globalCell's recorded).
type verifyMark bool

func (m *verifyMark) set(on bool) { *m = verifyMark(on) }

func (m verifyMark) on() bool { return bool(m) }
