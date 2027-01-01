//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"runtime"
	"testing"
	"unsafe"

	weak "github.com/go-quickjs/go-quickjs/internal/weakref"
)

// TestBaselineAdoptMakesNoHandle has a template's first run ask for its
// function's baseline code where the runtime has code for other functions
// alone: the ask makes no weak handle of its register code, nor allocates
// anything. Its key into the runtime's baseline codes had made one for
// every function each one-shot script ran (SmallEval's 5,000 a run).
func TestBaselineAdoptMakesNoHandle(t *testing.T) {
	// Serial: counts the process's allocations (testing.AllocsPerRun).
	if !blArch() || nativeBaselineTable == 0 {
		t.Skip("no baseline code in this build")
	}
	setTestSwitch(t, func(c *testConfig) { c.jit.baselineTier = true })
	r := newTestRuntime(t, Config{JIT: true}.withNative(true))
	t.Cleanup(func() { r.Close(); r.ReleaseClosed() })
	s := r.jitState()
	// Code for another function, as an install notes it (blInstalled).
	other := &regCode{}
	u := &blUse{at: uintptr(unsafe.Pointer(other))}
	s.blCodes = map[weak.Pointer[regCode]]*blUse{weak.Make(other): u}
	s.blAt = map[uintptr]struct{}{u.at: {}}
	codes := make([]*regCode, 64)
	for i := range codes {
		codes[i] = &regCode{}
	}
	ccs := make([]*closureCode, len(codes))
	for i := range ccs {
		ccs[i] = &closureCode{}
	}
	i := 0
	// Go's alone: the ask is the JIT's and runs no script.
	if n := testing.AllocsPerRun(len(codes)-1, func() {
		if r.blAdopt(ccs[i], codes[i]) {
			t.Fatal("given code of another function")
		}
		i++
	}); n != 0 {
		t.Errorf("a first run's ask allocated %v times", n)
	}
	if _, ok := s.blAt[uintptr(unsafe.Pointer(other))]; !ok {
		t.Fatal("the other function's code not noted")
	}
	runtime.KeepAlive(other)
}
