//go:build quickjs_jit && !android && !ios && ((linux && amd64) || ((darwin || linux) && arm64))

package jit

import "testing"

// amxEnabled is of no matter: a signal's state goes on a stack of its own.
func amxEnabled(*testing.T) bool { return false }

func faultShort() []byte { return nil }
