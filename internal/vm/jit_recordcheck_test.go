//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"math"
	"strings"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
)

// The check of every frame record Go reads the closure and call words of
// (nativeRecordCheck): its continuation is no optimized code's, whose
// calls write no closure and, for the call, their operands' first.
func init() {
	nativeRecordCheck = func(r *Runtime, wb int) {
		if wb < bytecode.RFrameRecRegs || r.jit == nil {
			return
		}
		ret := uintptr(math.Float64bits(r.stack[wb-bytecode.RFrameRecRegs].num))
		if ret == 0 {
			return
		}
		for _, e := range r.jit.regSelves {
			if e != nil && e.code != nil && e.code.Contains(ret) {
				panic("vm: Go read the closure and call words of a frame record an optimized call wrote, which writes no closure and its operands' first for the call")
			}
		}
	}
}

// TestRecordCheckFindsOptimizedRecords holds the check to its word: a
// record whose continuation lies in a function's optimized code is one Go
// may not read the closure and call words of.
func TestRecordCheckFindsOptimizedRecords(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	r := newTestRuntime(t, Config{JIT: true}.withNative(true))
	t.Cleanup(func() { r.Close(); r.ReleaseClosed() })
	r.SetJITWarmUp(1, 1)
	r.SetJITBackground(false)
	cl := jitClosureOfForTest(t, r, "function sq(x) { return x * x }; for (var i = 0; i < 5000; i++) sq(i); sq")
	e := cl.closureCode.jitReg
	if e == nil || e.code == nil || e.code.CallEntry() == 0 {
		t.Skip("sq has no optimized code with a call entry")
	}
	const wb = 16
	saved := r.stack[wb-bytecode.RFrameRecRegs]
	defer func() { r.stack[wb-bytecode.RFrameRecRegs] = saved }()
	r.stack[wb-bytecode.RFrameRecRegs].num = math.Float64frombits(uint64(e.code.CallEntry()))
	defer func() {
		p := recover()
		if s, _ := p.(string); !strings.Contains(s, "an optimized call wrote") {
			t.Errorf("nativeRecord of an optimized call's record: %v, want the check's panic", p)
		}
	}()
	r.nativeRecord(wb)
}
