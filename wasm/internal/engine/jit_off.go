//go:build !(quickjs_jit && !android && !ios && ((amd64 && (linux || windows)) || (arm64 && (darwin || linux))))

package engine

// Without the tag, or without a backend, there is no native code: the hooks
// the interpreter calls are constants and empty types, compiled out.

const jitBuilt = false

type codeJIT struct{}

// codeJITTest is codeTest's for the JIT: nothing, without one.
type codeJITTest struct{}

// setTest makes t what a test compiles and runs c with.
func (c *Code) setTest(t *codeTest) { c.test = t }

type nativeFn struct{}

type jitExec struct{}

type jitInstance struct{}

func jitAvailable() bool { return false }

func (c *Code) enableJIT(int) bool { return false }

func (c *Code) jitFromEnv() {}

func (c *Code) nativeFirst() bool { return false }

func (c *Code) setOSRThreshold(int) {}

func (c *Code) setOptThreshold(int) {}

func (c *Code) setOptBackground(bool) {}

func (c *Code) enterLoopsForTest() {}

func (c *Code) setOSRCalls(int8) {}

func osrBudget(*Code, *compiled) int32 { return 0 }

func (x *exec) osr(*frame, uint32, uint32) (int32, bool) { return 0, false }

func (x *exec) runNative(*Function, *compiled, []uint64, []Ref) (int32, bool) { return 0, false }

func (x *exec) jitLevel() int { return 0 }

func (x *exec) setJITLevel(int) {}

func (c *Code) setJITBudget(*JITBudget) {}

func (c *Code) jitMemory() JITMemory { return JITMemory{} }

func jitTrack(*exec) {}

// CheckRunsForTest does nothing: there is no native code to check.
func CheckRunsForTest() {}
