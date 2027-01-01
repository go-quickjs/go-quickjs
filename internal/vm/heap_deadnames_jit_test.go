//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import "reflect"

func init() {
	// The lists a prune left are compared with, by their arrays, never read.
	deadPassed[reflect.TypeFor[jitPruneMark]()] = true
	// A compile in the background is its worker's until it is done, its
	// workspace too. It is waited for, not installed, and walked as it is; one
	// that no worker is given is nobody's to write.
	deadStill = func(r *Runtime) {
		if r.jit == nil {
			return
		}
		for _, j := range r.jit.regJobs {
			if !j.unstarted {
				<-j.done
			}
		}
		for _, j := range r.jit.blJobs {
			<-j.done
		}
	}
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
