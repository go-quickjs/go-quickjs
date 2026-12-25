//go:build quickjs_verify

package vm

// stackFilled reports whether v is the free stack's fill (fillFree), which
// is nothing a script or the engine left there.
func stackFilled(v Value) bool { return v.sameBits(halvesFill) }
