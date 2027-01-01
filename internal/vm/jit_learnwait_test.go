//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"testing"
	"unsafe"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
	"github.com/go-quickjs/go-quickjs/internal/jit"
	"github.com/go-quickjs/go-quickjs/internal/jit/abi"
)

// learnWaitSrc are runs whose calls of Go native code learned to make
// natively, its compile for them pending: a loop stepping a generator its
// code was compiled before it learned to resume (busy, micro
// generator_busy's); and f's call of g, which the guard's test asks
// about.
const learnWaitSrc = `
function* busyGen(n) { var i, s = 0; for (i = 0; i < n; i++) { s = (s + i * 3) | 0; if ((i & 255) == 0) yield s } return s }
function busy(n) { var v, sum = 0; for (v of busyGen(n * 1000)) sum ^= v; return sum }
function g(x) { return x + 1 }
function f(x) { var v = g(x); return v + 1 }
`

// learnLife is what the function name's code has of its judgment.
func learnLife(t *testing.T, r *Runtime, name string) *jitEntry {
	t.Helper()
	fn, _ := r.GetProp(Obj(r.Global()), r.Intern(name))
	e := r.objFn(fn.Object()).closure.closureCode.jitReg
	if e == nil || e.life == nil {
		t.Fatalf("%s has no code", name)
	}
	return e.life
}

// TestJITLearnedCallsNotJudged checks that a run's calls of Go its code
// learned to make natively, while the compile for them is pending, are
// left out of the run's judgment: the loop is not judged slow for them,
// and goes on in the code compiled for what it learned. Judged, each
// shape's loop was found slow at its first calls of Go and left to the
// interpreter, the code compiled for them never entered by the frame.
func TestJITLearnedCallsNotJudged(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		n    float64
	}{{"busy", 1000}}
	test := func(t *testing.T) {
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				rts := regNativeRuntimes(t, learnWaitSrc)
				tailGiveRun(t, rts, tc.name, Float(tc.n))
				if l := learnLife(t, rts[0], tc.name); l.loopSlow || l.entrySlow {
					t.Errorf("judged slow for the calls it learned (loop %v, entries %v)", l.loopSlow, l.entrySlow)
				}
			})
		}
	}
	t.Run("native", func(t *testing.T) { regBothMarking(t, test) })
	t.Run("nonative", func(t *testing.T) {
		nativeForTest(t, false)
		regBothMarking(t, test)
	})
}

// TestJITLearnedCallsGuard checks which calls of Go jitRegGoLearned leaves
// out of the judgments: a call of the function the code learned since it
// was compiled, while the compile for it is pending -- not once that
// compile is refused (reopt cleared), put off for want of room
// (reoptStuck), or the code invalidated; not a call the code was compiled
// knowing (learned before its compile), nor one of a function not
// learned (the control).
func TestJITLearnedCallsGuard(t *testing.T) {
	t.Parallel()
	rts := regNativeRuntimes(t, learnWaitSrc)
	r := rts[0]
	f, g := fwdClosure(r, "f"), fwdClosure(r, "g")
	c := r.regOf(f)
	rpc := -1
	for pc, w := range c.rc.Code {
		if w.Op() == bytecode.RCallW {
			rpc = pc
		}
	}
	if rpc < 0 {
		t.Fatal("no call_w in f")
	}
	gObj, _ := r.GetProp(Obj(r.Global()), r.Intern("g"))
	fObj, _ := r.GetProp(Obj(r.Global()), r.Intern("f"))
	ctx := &abi.Context{}
	set := func(v Value) { *(*Value)(unsafe.Pointer(&ctx.GoArgs[0])) = v }
	learned := func() *jitRegEntry {
		life := &jitEntry{jitLearned: &jitLearned{reg: true}}
		life.reopt = true
		e := &jitRegEntry{life: life, code: &jit.SSACode{}}
		life.nativeCalls = append(life.nativeCalls, jitLearn(int32(rpc), g, gObj.Object()))
		return e
	}
	cases := []struct {
		name string
		edit func(e *jitRegEntry)
		arg  Value
		want bool
	}{
		{"pending", func(*jitRegEntry) {}, gObj, true},
		{"control: not learned", func(*jitRegEntry) {}, fObj, false},
		{"refused", func(e *jitRegEntry) { e.life.reopt = false }, gObj, false},
		{"put off", func(e *jitRegEntry) { e.life.reoptStuck = true }, gObj, false},
		{"invalidated", func(e *jitRegEntry) { e.invalid = true }, gObj, false},
		{"compiled with it", func(e *jitRegEntry) { e.learnedCalls = len(e.life.nativeCalls) }, gObj, false},
	}
	for _, tc := range cases {
		e := learned()
		tc.edit(e)
		set(tc.arg)
		if got := r.jitRegGoLearned(e, c, ctx, rpc); got != tc.want {
			t.Errorf("%s: left out %v, want %v", tc.name, got, tc.want)
		}
	}
}

// TestJITGoCallsFunction holds which calls of Go jitRegGoLearned looks at
// though no compile is asked for: those a call's instruction makes, of any
// form, a function's among their operands.
func TestJITGoCallsFunction(t *testing.T) {
	t.Parallel()
	for kind := range uint64(abi.GoCallOperate + 1) {
		want := kind == 0 || kind == abi.GoCallMethod || kind == abi.GoCallWhole
		for _, more := range []uint64{0, abi.GoOpWindow, 3 << abi.GoOpArgcShift} {
			if got := jitGoCallsFunction(kind<<abi.GoOpKindShift | more); got != want {
				t.Errorf("kind %d, %#x: %v, want %v", kind, more, got, want)
			}
		}
	}
}
