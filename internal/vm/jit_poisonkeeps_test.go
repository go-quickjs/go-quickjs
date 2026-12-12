//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

// The package's tests' runtimes poison the keep cells of each frame Go
// makes whole for the interpreter (jitTestConfig's poisonKeeps): a word a
// description named by a keep cell's address, read after the frame was
// laid for the interpreter, fails instead of reading what the cell held.
func init() {
	testDefaults = append(testDefaults, func(c *testConfig) { c.jit.poisonKeeps = true })
}
