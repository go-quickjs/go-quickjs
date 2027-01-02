//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"math"
	"testing"
	"unsafe"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
	"github.com/go-quickjs/go-quickjs/internal/jit"
	"github.com/go-quickjs/go-quickjs/internal/jit/abi"
)

// closedFrame is the frame layout the descriptions of a closed code's calls
// have in the package's tests: no code's, and with no encoding, so that what
// reads a frame by it fails.
var closedFrame = new(abi.ExitFrame)

// In the package's tests the descriptions of a code's calls are overwritten as
// it is closed, with what no call's holds, and no context names one from then
// on.
func init() {
	jitClosedCheck = func(s *jitState, code *jit.SSACode) {
		for _, st := range code.CallStates() {
			*st = abi.CallState{PC: math.MaxUint32, Depth: math.MaxUint32, Frame: closedFrame}
		}
		for _, st := range code.GoCallStates() {
			*st = abi.GoCallState{Op: math.MaxUint64, PC: math.MaxUint32, Depth: math.MaxUint32, Frame: closedFrame}
		}
		checkClosedCalls(s)
	}
}

// checkClosedCalls panics if a word of a context names a call of closed code.
func checkClosedCalls(s *jitState) {
	for i := range callNameWords {
		w := &callNameWords[i]
		for _, c := range s.allContextsForTest() {
			at := w.of(c)
			if at == nil || *at < 4096 { // none, or jitTopCallTest's of no state
				continue
			}
			frame := closedFrame
			if w.native {
				frame = (*abi.CallState)(nativePtr(at)).Frame
			} else {
				frame = (*abi.GoCallState)(nativePtr(at)).Frame
			}
			if frame == closedFrame {
				panic(fmt.Sprintf("vm: %s of context %d names a call of closed code", w.name, jitLevelOf(c).Index()))
			}
		}
	}
}

// allContextsForTest is every context s has.
func (s *jitState) allContextsForTest() []*abi.Context {
	all := append([]*abi.Context(nil), s.ssaCtxs...)
	if s.rtCtx != nil {
		all = append(all, s.rtCtx)
	}
	return all
}

// callNameWords are the words of a context that name a call's description: a
// native call's, or a call of Go's.
var callNameWords = []struct {
	name   string
	native bool
	of     func(c *abi.Context) *uintptr
}{
	{"CallState", true, func(c *abi.Context) *uintptr { return &c.CallState }},
	{"CallLast", true, func(c *abi.Context) *uintptr { return &c.CallLast }},
	{"GoState", false, func(c *abi.Context) *uintptr { return &c.GoState }},
	{"GoLast", false, func(c *abi.Context) *uintptr { return &c.GoLast }},
	{"FrameMap", false, func(c *abi.Context) *uintptr { return &c.FrameMap }},
	{"InLevel's CallState", true, func(c *abi.Context) *uintptr {
		if c.In == 0 {
			return nil
		}
		return &c.Ins().InLevel[abi.InLevelCallState]
	}},
	{"InLevel's GoState", false, func(c *abi.Context) *uintptr {
		if c.In == 0 {
			return nil
		}
		return &c.Ins().InLevel[abi.InLevelGoState]
	}},
	{"InCmpSt", false, func(c *abi.Context) *uintptr {
		if c.In == 0 {
			return nil
		}
		return &c.Ins().InCmpSt
	}},
}

// closedCallsRuntime is a runtime whose functions each have code of their own,
// none inlined, made at once.
func closedCallsRuntime(t *testing.T) *Runtime {
	jitTestSwitch(t, func(jc *jitTestConfig) { jc.noInline = func(*bytecode.Function) bool { return true } })
	r := newTestRuntime(t, Config{JIT: true}.withNative(true))
	t.Cleanup(r.Close)
	r.jitStress = jitStressConfig{}
	r.SetJITWarmUp(1, 1)
	r.SetJITBackground(false)
	return r
}

// codeForTest is the code of r's function name.
func codeForTest(t *testing.T, r *Runtime, name string) *jitRegEntry {
	t.Helper()
	e := jitClosureOfForTest(t, r, name).closureCode.jitReg
	if e == nil || e.code == nil {
		countFatalf(t, "%s has no code", name)
	}
	return e
}

// closeCodeForTest lets go of r's code e, which is closed at once.
func closeCodeForTest(t *testing.T, r *Runtime, e *jitRegEntry) {
	t.Helper()
	r.jit.dropReg(e.key, e)
	if e.code != nil {
		t.Fatal("the code is not closed")
	}
}

// callsForTest is the addresses of the descriptions of the calls of e's code,
// the native calls' first.
func callsForTest(e *jitRegEntry) (calls []uintptr) {
	for _, st := range e.code.CallStates() {
		calls = append(calls, uintptr(unsafe.Pointer(st)))
	}
	for _, st := range e.code.GoCallStates() {
		calls = append(calls, uintptr(unsafe.Pointer(st)))
	}
	return calls
}

// B calls C natively, and A calls B, then a function of the host's that lets
// go of B's code, which no call is in any more: the call B made is the last
// any level of the run made, and the run's context named it still as A next
// left for Go in a function the handlers run beneath it.
func TestJITContextNamesNoClosedCall(t *testing.T) {
	t.Parallel()
	r := closedCallsRuntime(t)
	armed := false
	named, looked := 0, 0
	r.objSetOwnRaw(r.global, r.atoms.intern("drop"), r.NewFunction("drop", 1, func(rt *Runtime, _ Value, args []Value) (Value, error) {
		if !armed || named != 0 {
			return Int(0), nil
		}
		e := codeForTest(t, rt, "B")
		for _, c := range rt.jit.allContextsForTest() {
			for _, st := range callsForTest(e) {
				if c.CallState == st {
					named++
				}
			}
		}
		closeCodeForTest(t, rt, e)
		return Int(0), nil
	}), propWritable|propConfigurable)
	jitTopCalls.Store(r, func(run *abi.Context) {
		if named != 0 {
			looked++
			checkClosedCalls(r.jit)
		}
	})
	defer jitTopCalls.Delete(r)
	if _, err := r.Run(compileForTest(t, `
function C(o) { return o.v }
function B(o) { return C(o) + 1 }
function A(o, n) { let s = 0; for (let i = 0; i < n; i++) { s += B(o); drop(i); s += q.w * 2 } return s }
var q = { w: 1 }, o = { v: 1 }
function run() { return A(o, 3) }
for (let i = 0; i < 300; i++) run()`)); err != nil {
		t.Fatal(err)
	}
	jitNativeForTest(t, r, "A")
	jitNativeForTest(t, r, "B")
	armed = true
	v, err := r.Run(compileForTest(t, `q.w = { valueOf() { return 3 } }; run()`))
	if err != nil || v != Int(24) {
		t.Fatalf("run() = %v, %v, want 24", v, err)
	}
	if named == 0 || looked == 0 {
		t.Fatalf("%d contexts named B's call as its code was closed, %d views made after: the test is of nothing", named, looked)
	}
}

// Closing a code clears each word that names one of its calls, in every
// context, and no word that names another code's: closed alone, and with
// another under one look at the cache.
func TestJITForgetCalls(t *testing.T) {
	t.Parallel()
	r := closedCallsRuntime(t)
	for i, w := range callNameWords {
		// The first code alone, then two under one look; g's stays.
		if _, err := r.Run(compileForTest(t, fmt.Sprintf(`
			var C%[1]d = function(o) { return o.v }, o = { v: 1, w: 2 }
			function f%[1]d(o) { return C%[1]d(o) + o.w }
			function g%[1]d(o) { return C%[1]d(o) + o.w }
			function h%[1]d(o) { return C%[1]d(o) + o.w }
			function k%[1]d(o) { return C%[1]d(o) + o.w }
			for (let i = 0; i < 300; i++) { f%[1]d(o); g%[1]d(o); h%[1]d(o); k%[1]d(o) }`, i))); err != nil {
			t.Fatal(err)
		}
		var codes [4]*jitRegEntry
		var names [4]uintptr
		for k, name := range []string{"f", "h", "k", "g"} {
			e := codeForTest(t, r, fmt.Sprintf("%s%d", name, i))
			if len(e.code.CallStates()) == 0 || len(e.code.GoCallStates()) == 0 {
				countFatalf(t, "%s%d has no native call or no call of Go", name, i)
			}
			codes[k] = e
			if names[k] = uintptr(unsafe.Pointer(e.code.GoCallStates()[0])); w.native {
				names[k] = uintptr(unsafe.Pointer(e.code.CallStates()[0]))
			}
		}
		s := r.jit
		ctxs := s.allContextsForTest()
		if len(ctxs) < len(names) {
			t.Fatalf("%d contexts", len(ctxs))
		}
		for k, c := range ctxs {
			*w.of(c) = names[k%len(names)]
		}
		check := func(closed int) {
			t.Helper()
			for k, c := range ctxs {
				want := names[k%len(names)]
				if k%len(names) < closed {
					want = 0
				}
				if at := *w.of(c); at != want {
					t.Errorf("%s of context %d names %#x with %d codes closed, want %#x", w.name, k, at, closed, want)
				}
			}
		}
		closeCodeForTest(t, r, codes[0])
		check(1)
		look := s.regLookBegin()
		closeCodeForTest(t, r, codes[1])
		check(2)
		closeCodeForTest(t, r, codes[2])
		check(3)
		s.regLookEnd(look)
		if !look || len(s.callNames) != 0 {
			t.Errorf("a look of its own %v, %d names kept past it", look, len(s.callNames))
		}
		for _, c := range ctxs {
			*w.of(c) = 0
		}
	}
}
