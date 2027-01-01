//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

func init() {
	openWaitModes = append(openWaitModes,
		openWaitMode{
			name: "baseline",
			jit:  true,
			test: testConfig{native: switchOn, jit: jitTestConfig{baselineFirst: true, baselineOnly: true}},
			// Each function has such code at its first run.
			compiled: func(r *Runtime) bool { return !r.jitEnabled || r.jit != nil && r.jit.blCompiles != 0 },
		})
	if jitSSABackend {
		openWaitModes = append(openWaitModes, openWaitMode{
			name: "optimizing",
			jit:  true,
			test: testConfig{native: switchOn},
			ready: func(r *Runtime) {
				r.jitStress = jitStressConfig{threshold: true}
				r.jitCallThreshold, r.jitICThreshold = 1, 1
			},
			compiled: func(r *Runtime) bool { return !r.jitEnabled || r.jit != nil && r.jit.entries != 0 },
		})
	}
}
