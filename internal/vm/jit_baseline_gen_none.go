//go:build quickjs_nativelayout && !(quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64)))

package vm

// BaselineRoutines is nothing in a build without the baseline tier
// (jit_baseline_gen.go's).
func BaselineRoutines() (code []byte, off []uint32) { return nil, nil }
