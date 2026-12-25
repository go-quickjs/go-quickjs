//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"math"
	"strings"
	"testing"
	"unsafe"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
)

// The check of every frame record Go reads the closure and call words of
// (nativeRecordCheck): its continuation is no optimized code's, whose
// calls write no closure and, for the call, their operands' first; and its
// call lies in the code of the closure it names (checkRecordsCall).
func init() {
	nativeRecordCheck = func(r *Runtime, wb int) {
		if r.jit != nil && jitRecordIn(r, wb) {
			panic("vm: Go read the closure and call words of a frame record an optimized call wrote, which writes no closure and its operands' first for the call")
		}
		checkRecordsCall(r, wb)
	}
}

// jitRecordIn reports whether the frame record of the window at wb is one
// an optimized call wrote: its continuation lies in optimized code.
func jitRecordIn(r *Runtime, wb int) bool {
	if wb < bytecode.RFrameRecRegs {
		return false
	}
	ret := uintptr(math.Float64bits(r.stack[wb-bytecode.RFrameRecRegs].num))
	if ret == 0 {
		return false
	}
	for _, e := range r.jit.regSelves {
		if e != nil && e.code != nil && e.code.Contains(ret) {
			return true
		}
	}
	return false
}

// jitRecordCaller is the window of the caller the frame record of the
// window at wb names, which every record holds, an optimized call's too.
func jitRecordCaller(r *Runtime, wb int) int {
	return int((uintptr(r.stack[wb-1].ref) - uintptr(unsafe.Pointer(&r.stack[0]))) / unsafe.Sizeof(Value{}))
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
	cl := jitClosureOfForTest(t, r, "function sq(x) { var t = 0; for (var k = 0; k < 3; k++) t += x * k; return t }; for (var i = 0; i < 5000; i++) sq(i); sq")
	e := cl.closureCode.jitReg
	if e == nil || e.code == nil || e.code.CallEntry() == 0 {
		t.Fatal("sq has no optimized code with a call entry: the test tests nothing")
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

// TestRecordOfANativeCallBelowALevelGoFinishes has a level that native
// code called leave its code and Go finish it alone (jitUnwindTopBegin):
// a frame of the loop's whose record names its caller, a level still
// native, whose own record an optimized call wrote. The frames below are
// the handlers' again, down to a level the bridge entered (lvl) whose
// calls the handlers make. No code of the engine's reads the caller's
// record: Go has made every frame up to the finished one, and pops that
// one without it (jitLevelEnd). Every read of the engine's is under
// nativeRecordCheck here, and the check of the bridge's levels
// (jitGivenUnmarked), which walks the records itself, steps over it: it had
// read it as the handlers', and panicked.
func TestRecordOfANativeCallBelowALevelGoFinishes(t *testing.T) {
	t.Parallel()
	if !jitSSABackend || !blArch() {
		t.Skip("no SSA backend or no baseline code on this architecture")
	}
	long := strings.Repeat("x=(x*3+1)|0;", jitLongRepeatsForTest(1350))
	setup := `
var rare = 0;
function deep(i, k) { var x = i;` + long + ` if (rare && i % 10 === 3) x = (rare + "y").length + host(1); return x & 7 }
function mid(i, k) { var t = 0, x = i;` + long + ` t = x & 1; for (var j = 0; j < 2; j++) t += deep(i + j, k); return t }
function inner(i, k) { var t = 0, x = i;` + long + ` t = x & 1; for (var j = 0; j < 2; j++) t += mid(i, k); return t }
function run1(i, k) { return (host(0) + inner(i, k)) | 0 }
function side(i, k) { var x = i;` + long + ` return (i & 3) + run1(i, k) }
function lvl(n) { var t = 0; for (var k = 0; k < 3; k++) t += side(n + k, k); return t }
function drive(n) { var s = 0; for (var j = 0; j < n; j++) s = (s + lvl(j)) | 0; return s }`
	steps := []string{"for (var i = 0; i < 2000; i++) inner(i, 0)", "for (var i = 0; i < 2000; i++) run1(i, 0)",
		"drive(100)", "rare = 1; drive(100)", "rare = 0; drive(100)", "rare = 1; drive(100)"}
	run := func(t *testing.T, cfg Config) (out []string, met int) {
		r := newTestRuntime(t, cfg)
		t.Cleanup(func() { r.Close(); r.ReleaseClosed() })
		if cfg.JIT {
			r.SetJITWarmUp(1, 1)
			r.SetJITBackground(false)
			r.jitState().blFirst = true
			r.jitStress = jitStressConfig{}
			r.jitState().stressBudget = 1 << 30
			r.backEdges = 1 << 30
		}
		r.global.setOwnRaw(r.atoms.intern("host"), Obj(r.newNativeFunc("host", 1,
			func(r *Runtime, this Value, args []Value) (Value, error) {
				if r.jit == nil || args[0].Number() == 0 || len(r.jit.bridges) == 0 {
					return Int(1), nil
				}
				b := &r.jit.bridges[0]
				n := (*nativeCtx)(nativePtr(&b.nc))
				wb := int((n.regs - uintptr(unsafe.Pointer(&r.stack[0]))) / unsafe.Sizeof(Value{}))
				for wb > int(b.base) && b.framed != 0 {
					if wb > len(r.stack) {
						t.Errorf("a record's caller has its window at %d, past the stack's %d", wb, len(r.stack))
						break
					}
					if jitRecordIn(r, wb) {
						met++
						break
					}
					wb = jitRecordCaller(r, wb)
				}
				jitBridgeStackCheck(r, false)
				return Int(1), nil
			})), propDefault)
		if _, err := r.Run(compileForTest(t, setup)); err != nil {
			t.Fatal(err)
		}
		if cfg.JIT {
			for _, n := range []string{"drive", "side"} {
				jitClosureOfForTest(t, r, n).closureCode.jitRegRefused = true
			}
		}
		for _, s := range steps {
			v, err := r.Run(compileForTest(t, s))
			if err != nil {
				t.Fatalf("%s: %v", s, err)
			}
			out = append(out, fmt.Sprint(v.Number()))
		}
		return out, met
	}
	want, _ := run(t, Config{})
	got, met := run(t, Config{JIT: true}.withNative(true))
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Errorf("got %v, want %v", got, want)
	}
	t.Logf("host functions called above a native caller's record: %d", met)
	if met == 0 {
		t.Error("no level finished alone above a native caller: the test tests nothing")
	}
}
