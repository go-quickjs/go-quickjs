//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import "reflect"

func init() {
	// The lists a prune left are compared with, by their arrays, never read.
	deadPassed[reflect.TypeFor[jitPruneMark]()] = true
	first := func(r *Runtime) {
		r.SetJITWarmUp(1, 1)
		r.SetJITBackground(false)
	}
	deadNameModes = append(deadNameModes, []struct {
		name  string
		cfg   Config
		setUp func(r *Runtime)
	}{
		{"optimizing", Config{JIT: true}, first},
		{"baseline", Config{JIT: true}, func(r *Runtime) { r.SetJITBaselineFirst(true) }},
	}...)
}
