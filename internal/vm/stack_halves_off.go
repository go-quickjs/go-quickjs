//go:build !quickjs_verify

package vm

// checkHalves, fillFree and fillFrom are nothing without the tag quickjs_verify
// (stack_halves_on.go).
func checkHalves(*Runtime, string) {}
func fillFree(*Runtime)            {}
func fillFrom(*Runtime, int)       {}
