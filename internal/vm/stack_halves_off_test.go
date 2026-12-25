//go:build !quickjs_verify

package vm

// stackFilled reports whether v is the free stack's fill, of which there is
// none without the tag quickjs_verify.
func stackFilled(Value) bool { return false }
