//go:build quickjs_jit && !android && !ios && ((linux && amd64) || ((darwin || linux) && arm64))

package jit

// faultShort is nil: a signal's state goes on a stack of its own, whatever is left of the
// goroutine's.
func faultShort() []byte { return nil }
