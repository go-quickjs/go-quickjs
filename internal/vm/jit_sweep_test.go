//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"runtime"
	"testing"
	"time"
	"unsafe"

	"github.com/go-quickjs/go-quickjs/internal/jit/abi"
)

// jitSweptValue is what the package's tests leave in each slot and context
// a poll's sweep cleared (jitTestConfig's pollSwept): an object by its tag,
// whose ref is null (0), so that Go that reads it as a value faults and
// native code that does is sent to Go with it. Written over it is no more
// than any stale value is.
//
// jitSweptSlot is that as native code has it: made once, since a value whose
// address is taken at each sweep is an allocation under checkptr, which the
// tests that count them found.
var (
	jitSweptValue = Value(objectBits)
	jitSweptSlot  = abi.Slot{Num: uint64(jitSweptValue)}
)

// jitPollSwept is the package's tests' runtimes' check of each sweep at a
// poll native code goes on after, which they make at every one: that the
// slots cleared begin at the end of what the polling level has on the
// stack, by the records and its code (jitPollTop), and that nothing cleared
// is read again, by leaving jitSweptObject there.
func jitPollSwept(r *Runtime, v *abi.Context, high, from int) {
	if err := jitPollTop(r, v); err != nil {
		panic("vm: a poll's sweep: " + err.Error())
	}
	if r.meter != nil {
		// Which counts what the slots hold.
		return
	}
	for i := r.stackTop; i < high; i++ {
		r.stack[i] = jitSweptValue
	}
	for i := from; i < len(r.jit.ssaCtxs); i++ {
		c := r.jit.ssaCtxs[i]
		if jitLevelOf(c).Live() != 0 {
			panic(fmt.Sprintf("vm: a poll's sweep let go of context %d, whose level a call has yet to end", i))
		}
		if i >= from+4 {
			// The rest were let go of alike: a deep recursion's are
			// thousands.
			break
		}
		c.This, c.RetValue, c.Instance = jitSweptSlot, jitSweptSlot, jitSweptSlot
	}
}

// jitPollTop checks that the stack's top at a poll of the level whose words
// v holds is its frame's end, by its code's frame, or the end of the
// registers' snapshot past it (mir's savingCall).
func jitPollTop(r *Runtime, v *abi.Context) error {
	s := r.jit
	lv := jitLevelOf(v)
	var e *jitRegEntry
	switch idx := int(lv.Index()); {
	case lv.Live() == abi.LiveCall:
		e = r.jitRegCodeNamed(v)
	case lv.Live() != 0 || idx >= len(s.regRuns) || s.regRuns[idx].f == nil || s.ssaCtxs[idx] != v:
	case r.jitRegRunCallee(v):
		var l jitRegLevel
		if _, _, ok := r.jitRegRunTop(v, idx, &l); ok {
			e = l.e
		} else if id := v.CodeID(); id != 0 && id < uint64(len(s.regSelves)) && s.regSelves[id] != nil {
			named := s.regSelves[id]
			if named.code.GenEntry() != 0 {
				// A generator's level, resumed natively, whose frame is its
				// generator's own: the stack's top is its resumer's.
				return nil
			}
			// jitRegRunTop refuses a level whose function's register code has
			// been made anew since its code was compiled, and only a test
			// makes it so (TestJITRunTopRefusesOtherRegCode): the frame is
			// laid out by the code the context names all the same.
			if p := jitHeaderIn(v, named.code.Frame(), abi.LevelClosure); p != nil {
				if cl := *(**closure)(unsafe.Pointer(p)); cl != nil && cl.reg != nil && cl.reg.rc != named.rc && jitKeyIsFn(named.key, cl) {
					e = named
				}
			}
		}
	default:
		e = s.regRuns[idx].e
	}
	if e == nil || e.code == nil || lv.Stack() == nil {
		return fmt.Errorf("no code found for the level in context %d that polls", lv.Index())
	}
	end := r.jitLevelTop(v, e)
	if n := e.snapshot; n != 0 && r.stackTop == end+n {
		if link := jitSlotWord(&r.stack[end+n-1]); link != uint64(end) {
			return fmt.Errorf("the snapshot's link names slot %d, the level's frame ends at %d", link, end)
		}
		return nil
	}
	if r.stackTop != end {
		return fmt.Errorf("the stack's top is at %d, the polling level's frame ends at %d", r.stackTop, end)
	}
	return nil
}

func init() {
	testDefaults = append(testDefaults, func(c *testConfig) { c.jit.pollSwept = jitPollSwept })
}

// pollSweepSrc's run calls one of its functions with an object kept()
// makes, from native code, and then loops with no call: the loops' budgets
// run out natively, and nothing but their polls can let go of what the call
// left. The call is made deep enough (call), and the object handed on deep
// enough below it, that the slots they left lie past the loops' frame: one
// within a running frame that its code never writes is the frame's to keep,
// below the stack's top. done() reads whether the object is gone.
const pollSweepSrc = `
function args(n, o) { return n === 0 ? arguments.length + o.v : args(n - 1, o) + 1 }
function plain(n, o) { return n === 0 ? o.v : plain(n - 1, o) + 1 }
class C { constructor(n, o) { this.o = o; this.d = n === 0 ? null : new C(n - 1, o) } depth(n) { return n === 0 ? this.o.v : this.d.depth(n - 1) + 1 } }
function made(n, o) { return new C(n, o).depth(n) }
function spin(n) { var s = 0; for (var i = 0; i < n; i++) s = (s + i) & 0xffff; return s }
function call(f, keep, n) { return n === 0 ? f(12, keep ? kept() : { v: 1 }) : call(f, keep, n - 1) }
function run(f, keep, n) {
	var s = call(f, keep, 8);
	if (keep) for (var i = 0; i < 2; i++) { collect(); s += spin(n) }
	if (keep) { collect(); return done() }
	return s + spin(n)
}
var fns = { args, plain, made }
`

// A loop native code runs lets go, at its polls, of what the calls before
// it left on the stack, in the frames, the saved arguments and the contexts,
// once the collector has run: an object only a call long returned was given
// is collected while the turn that made the call still runs, compiled or
// interpreted.
func TestJITPollSweepLetsGo(t *testing.T) {
	// Serial: forces collections and waits for their count.
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	for _, fn := range []string{"args", "plain", "made"} {
		for _, native := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/jit=%v", fn, native), func(t *testing.T) {
				// Serial: as the test.
				r := newTestRuntime(t, Config{JIT: native})
				defer r.Close()
				jitDefaultsForTest(r)
				r.jitStress.background = false
				// As production sweeps: once the collector has run, with
				// nothing written where it did.
				r.jitTest.pollSwept = nil
				var w *heapWeakObj
				set := func(name string, f func(r *Runtime) Value) {
					r.objSetOwnRaw(r.global, r.atoms.intern(name), Obj(r.newNativeFunc(name, 0,
						func(r *Runtime, _ Value, _ []Value) (Value, error) { return f(r), nil })), propDefault)
				}
				set("kept", func(r *Runtime) Value {
					o := r.NewObject()
					r.objSetOwnRaw(o, r.atoms.intern("v"), Int32(1), propDefault)
					w = watchObject(r, o)
					return Obj(o)
				})
				set("collect", func(r *Runtime) Value {
					e := gcEpoch.Load()
					collectApart(r)
					runtime.GC()
					for end := time.Now().Add(10 * time.Second); gcEpoch.Load() == e && time.Now().Before(end); {
						time.Sleep(time.Millisecond)
					}
					return Undefined
				})
				set("done", func(r *Runtime) Value { return Bool(!w.alive()) })
				if _, err := r.Run(compileForTest(t, pollSweepSrc)); err != nil {
					t.Fatal(err)
				}
				v, err := r.Run(compileForTest(t, `(function () {
					var f = fns.`+fn+`;
					for (var i = 0; i < 400; i++) run(f, false, 300);
					return run(f, true, 400000);
				})()`))
				if err != nil {
					t.Fatal(err)
				}
				if native && r.jit.pollSweeps == 0 {
					t.Error("no poll swept: the loop did not run natively")
				}
				if !v.BoolValue() {
					t.Error("an object only a returned call was given is alive after a loop's polls and a collection")
				}
			})
		}
	}
}

// sweepLevelsSrc's leaf, native levels down, has a built-in call spin, a loop
// native code runs, whose polls come while the frames of the levels below
// the built-in's call are put off.
const sweepLevelsSrc = `
function spin(n) { var s = 0; for (var i = 0; i < n; i++) s = (s + i) & 0xffff; return s }
function leaf(n) { return Reflect.apply(spin, undefined, [n]) }
function rec(d, n) { return d > 0 ? rec(d - 1, n) + 1 : leaf(n) }
function loop(m, n) { var s = 0; for (var i = 0; i < m; i++) s += rec(5, n); return s }
`

// A poll's sweep makes no frame a call of Go put off: it reads the frames'
// records as they lie. One that asked for them (frameAt) made every native
// level below it a frame, once a collector's cycle: ten times the levels Web
// Tooling's uglify-js made.
func TestJITPollSweepMakesNoLevel(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	regNoInline(t)
	rts := regNativeRuntimes(t, sweepLevelsSrc)
	r := rts[0]
	call := func() {
		t.Helper()
		var got [2]string
		for i, r := range rts {
			fn, _ := r.GetProp(Obj(r.Global()), r.Intern("loop"))
			v, err := r.Call(fn, Undefined, []Value{Int32(20), Int32(200000)})
			got[i] = regNativeShow(r, v, err)
		}
		if got[0] != got[1] {
			t.Fatalf("with the JIT %q, without %q", got[0], got[1])
		}
	}
	// Counted where the code runs as compiled, as TestJITRegGoCallDepth
	// counts.
	r.jitStress = jitStressConfig{}
	for range 4 {
		call()
	}
	over := 0
	r.jitTest.pollSwept = func(r *Runtime, v *abi.Context, high, from int) {
		if r.jitLevelsLazyTop() != 0 {
			over++
		}
		jitPollSwept(r, v, high, from)
	}
	before := r.RegNativeStats()
	call()
	after := r.RegNativeStats()
	if over == 0 {
		countErrorf(t, "no poll swept over levels whose frames were put off")
	}
	if made := after.LevelsMade - before.LevelsMade; made != 0 {
		countErrorf(t, "%d levels made with %d sweeps over levels put off, want 0", made, over)
	}
}
