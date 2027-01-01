//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import "github.com/go-quickjs/go-quickjs/internal/gopace"

func init() { jitUnlocked = func() { gopace.Unlocked("the compiles' queue", &jitWorkers.mu) } }
