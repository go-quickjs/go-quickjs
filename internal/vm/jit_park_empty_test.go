//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import "testing"

// TestJITParkEmptyCacheAllocatesNothing has a runtime whose JIT state holds
// no code of the optimizing tier's -- a host's one-shot scripts, the
// baseline tier's code alone -- park at its returns to the host: a parking
// with nothing to park allocates nothing. It had made its look's maps and
// lists at every return, about 1% of SmallEval's run.
func TestJITParkEmptyCacheAllocatesNothing(t *testing.T) {
	// Serial: counts the process's allocations (testing.AllocsPerRun).
	r := newTestRuntime(t, Config{JIT: true}.withNative(true))
	t.Cleanup(func() { r.Close(); r.ReleaseClosed() })
	s := r.jitState()
	if len(s.regCache) != 0 {
		t.Fatalf("%d entries cached before any compile", len(s.regCache))
	}
	before := s.parkings
	// Go's alone: the JIT's cache is Go's.
	if n := testing.AllocsPerRun(100, func() { s.jitRegParkSome(1 << 20) }); n != 0 {
		t.Errorf("a parking with nothing to park allocated %v times", n)
	}
	if s.parkings != before {
		t.Errorf("%d parkings counted with nothing to park", s.parkings-before)
	}
}
