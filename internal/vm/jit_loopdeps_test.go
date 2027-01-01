//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"testing"
	"unsafe"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
	weak "github.com/go-quickjs/go-quickjs/internal/weakref"
)

// loopDepsSrc's work runs a loop which, at each turn, pushes onto a new
// array, asks in of a hole of another and reads the hole by index -- what
// native code makes taking Array.prototype and Object.prototype to hold no
// element (the no-elements protector) -- after calling brk, which, at turn
// at, gives Array.prototype a setter and a getter at index 3: the turns
// after it call the setter at the push, and read the getter's value.
const loopDepsSrc = `
var calls = 0;
function brk(i, at) {
	if (i === at) Object.defineProperty(Array.prototype, 3, { get: function () { calls++; return 'g' }, set: function (v) { calls += 100 }, configurable: true });
}
function work(n, at) {
	var s = 0;
	for (var i = 0; i < n; i++) {
		brk(i, at);
		var a = [0, 1, 2];
		a.push(i);
		var b = [0, 1, 2, , 4];
		s += (a.hasOwnProperty(3) ? 1 : 10) + a.length + (3 in b ? 100 : 1000) + (b[3] === 'g' ? 10000 : 100000);
	}
	return s;
}
`

// loopDepsWarm compiles work's code of short runs, which have its loop's
// turns few: code with no entry at the loop, whose frame waiting there has
// code for the loop compiled (jitRegLoopCode).
const loopDepsWarm = "for (var j = 0; j < 300; j++) work(3, -1); ''"

// TestJITLoopCodeDependencies has work's function's code, compiled with no
// entry at its loop, and its code for its loop, kept as the function's as
// a frame waiting at the loop has it compiled (jitRegLoopCode,
// regKeepOSR), both taking the prototypes to hold no element, and breaks
// the protector in a long run: at turn at, brk -- inlined and not -- gives
// Array.prototype an indexed accessor, idle and while the collector marks.
// The loop's code depends on the protector as the function's does, and its
// install lists it there (jitDepsCommit), so the break invalidates it too:
// code for a loop had been installed listed on nothing, and kept as the
// function's, valid, after the protector broke. The answers are the Go
// table's.
func TestJITLoopCodeDependencies(t *testing.T) {
	t.Parallel()
	const n, at = 200000, 150000
	run := fmt.Sprintf("'' + work(%d, %d) + ',' + calls", n, at)
	ref := newTestRuntime(t, Config{}.withNative(false))
	defer ref.Close()
	if _, err := ref.Run(compileForTest(t, loopDepsSrc+loopDepsWarm)); err != nil {
		t.Fatal(err)
	}
	wv, err := ref.Run(compileForTest(t, run))
	if err != nil {
		t.Fatal(err)
	}
	want := ref.strGo(wv.String())
	for _, way := range []string{"callee", "inlined"} {
		t.Run(way, func(t *testing.T) {
			t.Parallel()
			regBothMarking(t, func(t *testing.T) {
				jitTestSwitch(t, func(jc *jitTestConfig) {
					jc.noInline = func(fn *bytecode.Function) bool { return way == "callee" && fn.Name == "brk" }
				})
				r, cl, e := loopDepsRuntime(t)
				o := r.jitRegCompile(cl, cl.reg, e.key, false, e.unentered[0], e)
				if o == nil || o.code == nil || !o.code.NoElements() {
					t.Fatalf("work's code for its loop: %+v, want it compiled, depending on the protector", o)
				}
				r.jit.regKeepOSR(cl, o)
				if !o.keptLoopCode() || o.invalid {
					t.Fatalf("work's code for its loop not kept valid: %+v", o)
				}
				gv, err := r.Run(compileForTest(t, run))
				if err != nil {
					t.Fatal(err)
				}
				if !o.invalid {
					t.Errorf("work's code for its loop is valid after the protector it depends on broke")
				}
				if got := r.strGo(gv.String()); got != want {
					t.Errorf("%s, want the Go table's %s", got, want)
				}
			})
		})
	}
}

// loopDepsRuntime is a runtime of the JIT that has compiled work's code of
// short runs (loopDepsWarm), with no entry at its loop, depending on the
// no-elements protector: the runtime, work's closure and its code.
func loopDepsRuntime(t *testing.T) (*Runtime, *closure, *jitRegEntry) {
	t.Helper()
	r := newTestRuntime(t, Config{JIT: true}.withNative(true))
	t.Cleanup(func() { r.Close(); r.ReleaseClosed() })
	jitDefaultsForTest(r)
	if _, err := r.Run(compileForTest(t, loopDepsSrc+loopDepsWarm)); err != nil {
		t.Fatal(err)
	}
	_, e := jitNamedForTest(r, "work")
	if e == nil || e.code == nil || e.invalid || len(e.unentered) != 1 || !e.code.NoElements() {
		t.Fatalf("work's code: %+v, want it valid, depending on the protector, with no entry at its loop", e)
	}
	return r, jitGlobalClosure(r, "work"), e
}

// TestJITLoopCodeRefusedAtInstall breaks the protector between the compile
// of work's code for its loop and its install: the install finds the
// dependency broken and the code invalid (jitDepsCommit), as the
// function's code's install does, and keeps it so: the frame that asks for
// it goes on in the interpreter.
func TestJITLoopCodeRefusedAtInstall(t *testing.T) {
	t.Parallel()
	regBothMarking(t, func(t *testing.T) {
		r, cl, e := loopDepsRuntime(t)
		o := r.jitRegCompile(cl, cl.reg, e.key, false, e.unentered[0], e)
		if o == nil || o.code == nil || !o.code.NoElements() {
			t.Fatalf("work's code for its loop: %+v, want it compiled, depending on the protector", o)
		}
		if _, err := r.Run(compileForTest(t, "Object.prototype[0] = 'x'; ''")); err != nil {
			t.Fatal(err)
		}
		refused := r.jit.depRefused
		r.jit.regKeepOSR(cl, o)
		if !o.invalid || r.jit.depRefused == refused {
			t.Fatalf("work's code for its loop installed valid, its dependency broken before (invalid %v)", o.invalid)
		}
		if got := r.jitRegLoopCode(nil, cl.reg, e, o.osrAt, nil); got == o {
			t.Fatal("a frame at the loop is given its invalid code")
		}
	})
}

// TestJITInstallsCommitDependencies is the audit of every way compiled
// code comes to run, each committing its code's dependencies or refusing
// code whose dependency broke meanwhile:
//   - on the spot, the function's code (jitRegCached) and code for a loop
//     (regKeepOSR): TestJITDepsBreakLazy's install case and
//     TestJITLoopCodeRefusedAtInstall;
//   - in the background (jitRegInstall), the function's code: here, a
//     dependency broken between the compile's handing over and its
//     install; code for a loop installs through regKeepOSR as on the spot;
//   - re-optimization (jitRegReoptimize), baseline code's tier-up and a
//     native callee's compile (jitRegNativeCalleeN, jitRegHot) compile
//     through jitRegCompileFor, which installs through jitRegCached, and
//     give a template no code invalid at its install;
//   - unparking (regUnpark): here, code parked, its dependency broken
//     while it was, refused at its unparking;
//   - the handlers' bridge enters no invalid code (jitBridgeTake's
//     condition), and every entry from Go checks the code's validity
//     (jitRegEntersAt and the calls').
func TestJITInstallsCommitDependencies(t *testing.T) {
	t.Parallel()
	t.Run("background", func(t *testing.T) {
		t.Parallel()
		dep := &jitDeps{}
		jitTestSwitch(t, func(jc *jitTestConfig) {
			jc.deps = func(cl *closure) *jitDeps {
				if cl.fn.Name == "sum" {
					return dep
				}
				return nil
			}
		})
		r := jitBackgroundForTest(t, 2)
		cl := jitGlobalClosure(r, "sum")
		jitCallForTest(t, r, "sum(10)", 45)
		if len(r.jit.regJobs) == 0 && len(r.jit.regPendingJobs) == 0 {
			t.Fatalf("no compile handed over (%s)", jitBackgroundStateForTest(r, cl))
		}
		r.jitDepsBreak(dep, "test")
		refused := r.jit.depRefused
		for range 8 {
			jitCallForTest(t, r, "sum(10)", 45)
		}
		if r.jit.depRefused == refused {
			t.Fatal("the background's install found no dependency broken")
		}
		if e := jitRegOfForTest(r, cl); e != nil && e.code != nil && !e.invalid {
			t.Fatal("sum's template holds valid code its broken dependency was compiled with")
		}
	})
	t.Run("unpark", func(t *testing.T) {
		t.Parallel()
		r, _, e := loopDepsRuntime(t)
		s := r.jit
		key := e.key
		if s.regCache[key] != e || s.regInUse(e) {
			t.Fatalf("work's code not cached, or in use")
		}
		s.regParkEntry(key, e, s.flushNow(), map[unsafe.Pointer]weak.Pointer[byte]{}, nil)
		if e.parked == nil {
			t.Fatal("work's code not parked")
		}
		if _, err := r.Run(compileForTest(t, "Object.prototype[0] = 'x'; ''")); err != nil {
			t.Fatal(err)
		}
		if !e.invalid {
			t.Error("parked code valid after the protector it depends on broke")
		}
		if s.jitRegUnpark(e) {
			t.Error("parked code unparked, a dependency of its broken while it was parked")
		}
	})
}
