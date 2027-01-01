//go:build quickjs_jit && !android && !ios && ((linux && amd64) || ((darwin || linux) && arm64))

package jit

import "testing"

// faultRoom is none of the goroutine's stack: a signal has one of its own.
func faultRoom(*testing.T) uint64 { return 0 }

func faultShort() []byte { return nil }
