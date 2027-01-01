//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"errors"
	"fmt"
	"math"
	"strings"
	"sync/atomic"
	"testing"
	"unsafe"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
	"github.com/go-quickjs/go-quickjs/internal/jit/abi"
)

// Where the handlers run a callee for a level of optimized code (jitIn,
// jitCall, linkIn, linkTail), the level may be a native callee's of the run
// whose frame the handlers go by: the call's place, in the callee's code, is
// no address of the frame's. Every test of the package runs with these
// checked, where Go reads what the handlers left:
//
//   - each frame record's call lies in the code of the closure the record
//     names (checkRecordsCall);
//   - at each instruction native code calls Go for, the context's code is
//     the top frame's, and its ip in it (checkLoopsCode);
//   - a throw whose direct caller has a handler (directCatch) finds that
//     caller by a level's record only where the level is the run's own, its
//     call made from no callee inlined (checkThrowsCaller).
func init() {
	loopOf = func(st *regState) *nativeCtx {
		if s := st.r.jit; s != nil && s.inNC != 0 {
			if n := (*nativeCtx)(nativePtr(&s.inNC)); n.topOK != 0 && n.top == st {
				return n
			}
		}
		return nil
	}
	checkThrow = checkThrowsCaller
}

// checkThrowsCaller panics where directCatch takes the frame below f, the
// top frame, for the one that called it by the record of a level's call
// that is not the run's own level's.
func checkThrowsCaller(st *regState) {
	r, f := st.r, st.f
	if r.jit == nil || f.base < bytecode.RFrameRecRegs || !jitLevelsRecord(uintptr(math.Float64bits(r.stack[f.base-bytecode.RFrameRecRegs].Number()))) {
		return
	}
	s := r.jit
	if s.jitInL == 0 {
		return
	}
	ctx := s.jitInCtx(s.jitInL)
	own := ctx.Ins().InDepth == ctx.Ins().InDepth0 && (ctx.GoState == 0 || (*abi.GoCallState)(nativePtr(&ctx.GoState)).Inline == 0)
	taken := r.directCatch(f)
	if taken && !own {
		panic("vm: a throw's direct caller taken from the record of a native callee's level's call")
	}
	switch {
	case !own:
		jitCalleesThrows.Add(1)
	case taken:
		jitOwnThrows.Add(1)
	}
}

// jitCalleesThrows and jitOwnThrows count, over the process, the throws of
// callees the handlers run for a native callee's level, and those for the
// run's own whose caller is found.
var jitCalleesThrows, jitOwnThrows atomic.Uint64

// callPlaceSetupForTest is live, a short function, whose native callees low
// and deep -- pad statements before each call, so that its place is past
// live's code's end -- make each kind of call the handlers make for a level:
// a comparison's valueOf (jitCall), a method the JIT does not take (jitIn),
// a call of functions whose code is let go of (linkIn) and one in tail
// position (linkTail, which makes it as deep's own, in step's place). Each
// callee has an instruction native code calls Go for. The callees' nth call
// of note from where on is n takes a stack trace.
func callPlaceSetupForTest(pad int) string {
	return `"use strict";
var gone = {}, on = 0, traces = [];
function note() { if (on > 0 && --on === 0) { traces.push(new Error("x").stack) } return 1 }
class V {
	valueOf() { let t = 0; for (let i = 0; i < 2; i++) t += i; delete gone.x; return t + note() }
	meth() { let t = 0; for (let i = 0; i < 2; i++) t += i; delete gone.x; return t + note() }
}
const v = new V;
function h0(x) { delete gone.x; return x + note() }
function h1(x) { var t = 0; for (var k = 0; k < 3; k++) t += x; delete gone.x; return t + note() }
function h2(x) { delete gone.x; return x - note() }
var hs = [h0, h1, h2]
function low(x, kind) {
	let s = 0;
	` + strings.Repeat("s = (s + x) | 0;\n", pad) + `
	for (let i = 0; i < 6; i++) {
		if (kind === 0) { if (v < 5) s++ }
		else if (kind === 1) s += v.meth();
		else s += hs[i % 3](i);
	}
	return s;
}
function step(i) { return hs[i % 3](i) }
function deep(d, i) {
	if (d > 0) { let r = deep(d - 1, i); return r + 0 }
	let s = 0;
	` + strings.Repeat("s = (s + i) | 0;\n", pad) + `
	let w = step(i);
	return w + (s & 0);
}
function live(x, k) { return k === 3 ? deep(40, x) : low(x, k) }
function run(n, k, traced) { let s = 0; for (let i = 0; i < n; i++) { if (traced) on = traced; s += live(i, k) } return s }`
}

// callPlaceKinds are the calls callPlaceSetupForTest makes, by kind, and
// the count of the ones the handlers made for a level.
var callPlaceKinds = []struct {
	name  string
	count func(s *jitState) uint64
}{
	{"comparison", func(s *jitState) uint64 { return s.jitCmpCalls }},
	{"method", func(s *jitState) uint64 { return s.jitIns }},
	{"call", func(s *jitState) uint64 { return s.linkIns }},
	{"tail call", func(s *jitState) uint64 { return s.linkTails }},
}

// callPlaceRuntime is a runtime with callPlaceSetupForTest's functions
// compiled as kind's calls meet them, nothing inlined, and the callees'
// code let go of, but valueOf's, whose calls ask the bridge.
func callPlaceRuntime(t *testing.T, kind, pad int, guarded bool) *Runtime {
	r := newTestRuntime(t, Config{JIT: true}.withNative(true))
	r.jitStress = jitStressConfig{}
	r.SetJITWarmUp(1, 1)
	r.SetJITBackground(false)
	must := func(src string) *closure {
		v, err := r.Run(compileForTest(t, src))
		if err != nil {
			t.Fatal(err)
		}
		if v.IsObject() && r.objFn(v.Object()) != nil {
			return r.objFn(v.Object()).closure
		}
		return nil
	}
	must(callPlaceSetupForTest(pad))
	must("V.prototype.meth").closureCode.jitRegRefused = true
	must(fmt.Sprintf("run(6, %d, 0)", kind))
	short := []*regCode{must("live").reg, must("run").reg}
	for _, c := range short {
		if !guarded {
			break
		}
		// Its code moved to the end of memory with none after it.
		code, size := c.rc.Code, 1<<16
		mem, err := jitGuardedMemory(size, 1<<20)
		if err != nil {
			t.Fatal(err)
		}
		at := unsafe.Pointer(&mem[size-len(code)*8])
		copy(unsafe.Slice((*bytecode.RInstr)(at), len(code)), code)
		c.code = at
	}
	for range 6 {
		must(fmt.Sprintf("run(60, %d, 0)", kind))
	}
	for range 3 {
		for _, n := range []string{"h0", "h1", "h2"} {
			cl := must(n)
			if e := regEntryNamedForTest(r, n); e != nil {
				r.jit.regLetGo(r.jitRegKeyOf(cl), e)
			}
			// Nor compiled again; but a callee of a call in tail position
			// is the handlers' only where it may be.
			cl.closureCode.jitRegRefused = kind != 3
		}
		r.SetJITWarmUp(0xffff, 0xffff)
		must(fmt.Sprintf("run(60, %d, 0)", kind))
	}
	// The level's calls' places are past the ends of live's and run's code.
	caller := "low"
	if kind == 3 {
		caller = "deep"
	}
	place := 0
	for pc, w := range must(caller).reg.rc.Code {
		if op := w.Op(); pc > len(short[0].rc.Code)+len(short[1].rc.Code) && place == 0 && (op == bytecode.RCallW || op == bytecode.RCallMW || op == bytecode.RCallMWT) {
			place = pc
		}
	}
	for _, c := range short {
		if place == 0 {
			t.Fatalf("no call of %s's past the %d instructions of the run's code: the test tests nothing", caller, len(c.rc.Code))
		}
	}
	return r
}

// TestNativeEntriesReadTheirCode has each kind of call the handlers make
// for a native callee's level made with no memory to read after the run's
// function's code, while the call's place in the callee's code is past its
// end: the handlers may read no instruction there, and the answers are the
// interpreter's. The bridge's check had read one on its way back to the
// comparison's call: the process ended by the fault, or read whatever lay
// after the code.
func TestNativeEntriesReadTheirCode(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	for kind, k := range callPlaceKinds {
		t.Run(k.name, func(t *testing.T) {
			t.Parallel()
			regNoInline(t)
			// A trace at each turn, whose call of Go has the run's level
			// taken over from the bridge, as the handlers' calls for its
			// native callees ask; but for the calls in tail position, few
			// of which are the handlers' then.
			src := fmt.Sprintf(`"" + run(200, %d, %d)`, kind, map[bool]int{false: 4, true: 0}[kind == 3])
			want := jitInWantForTest(t, callPlaceSetupForTest(90), src)
			r := callPlaceRuntime(t, kind, 90, true)
			before := k.count(r.jit)
			v, err := r.Run(compileForTest(t, src))
			if err != nil {
				t.Fatal(err)
			}
			if got := r.strGo(v.String()); got != want {
				t.Errorf("got %s, want %s", got, want)
			}
			n := k.count(r.jit) - before
			if n < 100 {
				countErrorf(t, "%d calls made by the handlers, want 100 or more: the test tests nothing", n)
			}
			t.Logf("%d calls made by the handlers", n)
		})
	}
}

// TestNativeCallsPlaceInATrace has a stack trace taken in a callee the
// handlers run for a level -- the run's own, and a native callee's, of
// functions whose call is at the start and far from it -- name the lines the
// interpreter's names: the frame of the run has the place of its own call,
// whichever level's the handlers' is.
func TestNativeCallsPlaceInATrace(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	for kind, k := range callPlaceKinds {
		t.Run(k.name, func(t *testing.T) {
			t.Parallel()
			regNoInline(t)
			setup := callPlaceSetupForTest(90)
			// low called by the script's code is the run's own level. A
			// call in tail position is the handlers' deep in the stack
			// alone, never the run's own level's, and in a run of many.
			take := func(own bool) string {
				src, f := "traces = []; ", "live"
				if own {
					f = "low"
				}
				for i := range 6 {
					if kind == 3 {
						src += fmt.Sprintf("on = %d; run(60, 3, 0); ", 50+i)
					} else {
						src += fmt.Sprintf("on = %d; %s(%d, %d); ", i+1, f, i, kind)
					}
				}
				return src + `traces.join("\n--\n")`
			}
			r := callPlaceRuntime(t, kind, 90, false)
			for _, own := range []bool{true, false} {
				if own && kind == 3 {
					continue
				}
				want := jitInWantForTest(t, setup, take(own))
				before := k.count(r.jit)
				v, err := r.Run(compileForTest(t, take(own)))
				if err != nil {
					t.Fatal(err)
				}
				if got := r.strGo(v.String()); got != want {
					t.Errorf("own level %v: got\n%s\nwant\n%s", own, got, want)
				}
				n := k.count(r.jit) - before
				if n == 0 {
					countErrorf(t, "own level %v: no call made by the handlers: the test tests nothing", own)
				}
				t.Logf("own level %v: %d calls made by the handlers", own, n)
			}
		})
	}
}

// TestNativeCalleesThrowFindsItsCaller has a callee the handlers run for a
// native callee's level throw a number, where the run's function has, at the
// place of the level's call, a call of its own in a try: the throw is not
// that try's, the caller of the callee having none. It goes on as the
// interpreter's: to a handler of the run's where the level's call is made in
// one, else out of the script, with the frames it was thrown in. So does one
// whose call the level makes in a try of its own, which the record, of the
// run's frame, does not name; the run's own level's call's caller is found by
// it, and the throw keeps no frames (checkThrowsCaller counts both).
func TestNativeCalleesThrowFindsItsCaller(t *testing.T) {
	// Serial: counts the process's throws (jitCalleesThrows, jitOwnThrows).
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	regNoInline(t)
	setup := func(pad int) string {
		return `
var bad = -1;
function q() { return 1 }
class V { meth() { let t = 0; for (let i = 0; i < 2; i++) t += i; if (t === bad) throw 7; return t } }
const v = new V;
function low(x) {
	let s = 0;
	` + strings.Repeat("s = (s + x) | 0;\n", 40+pad) + `
	s += v.meth();
	return s;
}
function own(x) { let s = 0; try { s += v.meth() } catch (e) { s = -e } return s }
function nested(x) { let s = own(x); return s + 1 }
function live(x, k) {
	let s = 0;
	if (k) { try { s = low(x) } catch (e) { s = -e } } else s = low(x);
	try { ` + strings.Repeat("s += q();\n", 60) + ` } catch (e) { s = "wrong " + e }
	return s;
}`
	}
	outcome := func(v Value, err error) string {
		var th *Thrown
		if errors.As(err, &th) {
			return fmt.Sprintf("throws %v %v", th.Value.Number(), th.Stack())
		} else if err != nil {
			return err.Error()
		}
		if v.IsObject() || v.IsString() {
			return "a value"
		}
		return fmt.Sprint(v.Number())
	}
	met := false
	for pad := range 8 {
		r := newTestRuntime(t, Config{JIT: true}.withNative(true))
		r.jitStress = jitStressConfig{}
		r.SetJITWarmUp(1, 1)
		r.SetJITBackground(false)
		w := newTestRuntime(t, Config{}.withNative(false))
		both := func(src string) (string, string) {
			gv, gerr := r.Run(compileForTest(t, src))
			got := outcome(gv, gerr)
			wv, werr := w.Run(compileForTest(t, src))
			return got, outcome(wv, werr)
		}
		both(setup(pad))
		jitClosureOfForTest(t, r, "V.prototype.meth").closureCode.jitRegRefused = true
		for range 4 {
			both("for (let i = 0; i < 50; i++) { live(i, 0); live(i, 1); own(i); nested(i) }")
		}
		// live's instruction at the place of low's call of the method.
		low, live := jitClosureOfForTest(t, r, "low").reg, jitClosureOfForTest(t, r, "live").reg
		place := 0
		for pc, w := range low.rc.Code {
			if w.Op() == bytecode.RCallMW {
				place = pc
			}
		}
		if place == 0 {
			t.Fatal("no call of the method in low")
		}
		at := place < len(live.rc.Code) && live.rc.Code[place].Op() == bytecode.RCallW && live.rc.HandlerAt(place) != nil
		met = met || at
		throws, owns := jitCalleesThrows.Load(), jitOwnThrows.Load()
		for _, src := range []string{"bad = 1; live(3, 0)", "live(3, 1)", "own(3)", "nested(3)", "bad = -1; live(3, 0)"} {
			if got, want := both(src); got != want {
				t.Errorf("pad %d (a call in a try at the place: %v) %s: got %s, want %s", pad, at, src, got, want)
			}
		}
		if jitCalleesThrows.Load() == throws {
			countErrorf(t, "pad %d: no throw of a callee of a native callee's level: the test tests nothing", pad)
		}
		if jitOwnThrows.Load() == owns {
			countErrorf(t, "pad %d: no throw of a callee of the run's own level found its caller (directCatch)", pad)
		}
	}
	if !met {
		t.Error("no instruction of live's at the place of low's call is a call in a try: the test tests nothing")
	}
}
