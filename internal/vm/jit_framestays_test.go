//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"runtime"
	"testing"
)

// frameStaysSrc is NavierStokes' project and lin_solve, cut down: project,
// called once with a long loop, runs in code for that loop's frame alone
// (jitRegEntry's frameOnly), and calls lin_solve's stand-in, lin, between
// its loops; lin, called once too, runs in code for its own loop alone,
// which has no call entry, so project's call of it is Go's, which compiles
// lin's own code. From inside,
// lin calls project again -- the call of a function whose code is for a
// frame alone, which compiles and installs the function's code -- and then
// zap(b), the test's, and, for b 2, makes p.x, which project's loops
// read as a number, a string. lin is called before from the script, on
// arrays of three with b -2, which zap ignores, and by a short run of
// project, as lin_solve is from NavierStokes' other steps, so that its
// code is for its loop's frames alone when project calls it -- and so
// that project's call of lin, and lin's of project and zap, are fed when
// they are compiled: a call neither the interpreter nor native code has
// made deoptimizes the code at its first arrival
// (TestJITUnfedCallDeoptimizes), as NavierStokes' first project does at
// its first call of lin_solve, and the frame would leave its code there
// rather than make the call from it.
const frameStaysSrc = `
var u = [], v = [], p = { x: 1 }
function fill(n) { for (var i = 0; i < n; i++) { u.push(i % 7); v.push(i % 5) } }
fill(20000)
lin(-2, [0, 0, 0], [0, 0, 0], 1, 4)
project(1, 0, -1)
function lin(b, x, x0, a, c) {
	var s = 0
	for (var k = 0; k < 10; k++)
		for (var i = 1; i < x.length - 1; i++) {
			x[i] = (x0[i] + a * (x[i - 1] + x[i + 1])) / c
			s += x[i]
		}
	if (b !== -1) {
		s += project(10, -1, 0)
		zap(b)
		if (b === 2) p.x = "2"
	}
	return s
}
function project(n, k, b) {
	var s = 0
	for (var i = 0; i < n; i++) s = (s + i * 5 + p.x) | 0
	if (k >= 0) s = (s + (lin(b, u, v, 1, 4) | 0)) | 0
	for (var j = 0; j < n; j++) s = (s ^ (j * 3 + p.x)) | 0
	return s
}
function callee(n, a, b, c, d) {
	var s = 0
	for (var i = 0; i < n; i++) s = (s + i * a + b) | 0
	s = (s * 3 + c) | 0; s = (s ^ (s >>> 3)) | 0; s = (s * 5 + d) | 0; s = (s ^ (s >>> 5)) | 0
	s = (s * 3 + c) | 0; s = (s ^ (s >>> 3)) | 0; s = (s * 5 + d) | 0; s = (s ^ (s >>> 5)) | 0
	s = (s * 3 + c) | 0; s = (s ^ (s >>> 3)) | 0; s = (s * 5 + d) | 0; s = (s ^ (s >>> 5)) | 0
	s = (s * 3 + c) | 0; s = (s ^ (s >>> 3)) | 0; s = (s * 5 + d) | 0; s = (s ^ (s >>> 5)) | 0
	s = (s * 3 + c) | 0; s = (s ^ (s >>> 3)) | 0; s = (s * 5 + d) | 0; s = (s ^ (s >>> 5)) | 0
	s = (s * 3 + c) | 0; s = (s ^ (s >>> 3)) | 0; s = (s * 5 + d) | 0; s = (s ^ (s >>> 5)) | 0
	return s
}
function caller(n) { var s = 0; for (var i = 0; i < n; i++) s = (s + callee(i % 8, 1, 2, 3, 4)) | 0; return s }
`

// frameStaysRuntime is a runtime, the JIT's or the interpreter's, that has
// run frameStaysSrc, its zap calling hook where it is the JIT's: the JIT's
// own thresholds, compiles on the spot.
func frameStaysRuntime(t *testing.T, jit bool, hook func(r *Runtime, b int)) *Runtime {
	t.Helper()
	r := newTestRuntime(t, Config{JIT: jit})
	t.Cleanup(func() { r.Close(); r.ReleaseClosed() })
	jitDefaultsForTest(r)
	r.jitStress.background = false
	r.SetJITWarmUp(10, 10)
	r.objSetOwnRaw(r.global, r.atoms.intern("zap"), Obj(r.newNativeFunc("zap", 1, func(rt *Runtime, _ Value, args []Value) (Value, error) {
		if hook != nil && jit && len(args) == 1 && args[0].Number() >= 0 {
			hook(rt, int(args[0].Number()))
		}
		return Undefined, nil
	})), propDefault)
	if _, err := r.Run(compileForTest(t, frameStaysSrc)); err != nil {
		t.Fatal(err)
	}
	return r
}

// frameStaysCall is name(args...) on r, shown.
func frameStaysCall(r *Runtime, name string, args ...Value) string {
	fv, _ := r.GetProp(Obj(r.Global()), r.Intern(name))
	v, err := r.Call(fv, Undefined, args)
	return regNativeShow(r, v, err)
}

// frameStaysProject runs project(300000, 0, b) on the interpreter and on
// the JIT, zap calling hook, and fails where their answers differ; it
// returns the JIT's runtime.
func frameStaysProject(t *testing.T, b int, hook func(r *Runtime, b int)) *Runtime {
	t.Helper()
	args := []Value{Float(300000), Float(0), Float(float64(b))}
	want := frameStaysCall(frameStaysRuntime(t, false, nil), "project", args...)
	r := frameStaysRuntime(t, true, hook)
	if got := frameStaysCall(r, "project", args...); got != want {
		t.Fatalf("project = %s, interpreter %s", got, want)
	}
	return r
}

// frameStaysRunOf is the entry the run of name's frame runs in context
// order, the outermost first, or nil.
func frameStaysRunOf(r *Runtime, name string) *jitRegEntry {
	for i := range r.jit.regRuns {
		if e := r.jit.regRuns[i].e; e != nil && e.frameOnly && e.key.Value().Name == name {
			return e
		}
	}
	return nil
}

// frameStaysModes runs body idle and with native code seeing the collector
// mark (jitMarkingModes).
func frameStaysModes(t *testing.T, body func(t *testing.T)) {
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	for _, marking := range jitMarkingModes() {
		t.Run(map[bool]string{false: "idle", true: "marking"}[marking], func(t *testing.T) {
			if marking {
				jitMarkingForTest(t)
			}
			body(t)
		})
	}
}

// A frame running in code for its loop alone, whose call of a function
// that has code for a loop's frames alone too Go makes, goes on natively
// after the call though the function's code was installed during it: the
// frame's code stays valid for the frame, and the function's code runs from
// the next call on. Left for the function's code at the call's return, the
// frame had no entry to go on at, its function was compiled again for one,
// and the frame finished in the interpreter: NavierStokes' project, at its
// call of lin_solve, in most first runs in the background.
func TestJITFrameOnlyCallerStaysNative(t *testing.T) {
	frameStaysModes(t, func(t *testing.T) {
		linFrameOnly := false
		r := frameStaysProject(t, 0, func(r *Runtime, b int) {
			if e := frameStaysRunOf(r, "project"); e == nil {
				t.Error("project's frame runs in no code for its loop alone")
			}
			linFrameOnly = jitRegEntryNamedForTest(r, "lin") != nil
		})
		if !linFrameOnly {
			t.Fatal("zap never ran, or lin had no code")
		}
		e := jitRegEntryNamedForTest(r, "project")
		if e == nil || e.frameOnly || e.invalid {
			t.Fatalf("project's code after its run: %+v, want the function's", e)
		}
		if l := e.life; l.ssaSerial != 1 || l.reopts != 0 || l.deopts != 0 || l.starts == 0 {
			t.Errorf("project's code compiled %d times, %d again, %d deoptimizations, %d starts: want once, at its inner call, none, none, that call's",
				l.ssaSerial, l.reopts, l.deopts, l.starts)
		}
		if s := r.jit; s.interpreted != 0 || s.hosts != 0 || s.guards != 0 {
			t.Errorf("%d runs finished in the interpreter, %d exits to Go, %d guards failed: want none", s.interpreted, s.hosts, s.guards)
		}
		if len(r.jit.regRetired) != 0 {
			t.Errorf("%d codes left retired after the run", len(r.jit.regRetired))
		}
	})
}

// A deoptimization still takes the frame out of its code for its loop: the
// callee makes a property the frame's loop reads as a number after the
// call a string, and the frame's code, whose guard fails, is left to the
// interpreter. Gone on in the function's code at the call's return, the
// frame had never run its own code's guard.
func TestJITFrameOnlyCallerDeopts(t *testing.T) {
	frameStaysModes(t, func(t *testing.T) {
		var e *jitRegEntry
		r := frameStaysProject(t, 2, func(r *Runtime, b int) { e = frameStaysRunOf(r, "project") })
		if e == nil {
			t.Fatal("project's frame ran in no code for its loop alone at the call")
		}
		if r.jit.guards == 0 || !e.invalid {
			t.Fatalf("%d guards failed, the frame's code invalid %v: want its guard of p.x failed", r.jit.guards, e.invalid)
		}
	})
}

// Code for a loop's frame invalidated while the frame runs in it, after
// the function's code replaced it, takes the frame out at its next exit:
// here the return of the call of Go during which it was invalidated.
func TestJITFrameOnlyCallerInvalidated(t *testing.T) {
	frameStaysModes(t, func(t *testing.T) {
		var zapped *jitRegEntry
		r := frameStaysProject(t, 1, func(r *Runtime, b int) {
			if b != 1 {
				return
			}
			zapped = frameStaysRunOf(r, "project")
			if zapped == nil {
				t.Error("project's frame runs in no code for its loop alone")
				return
			}
			if ne := jitRegEntryNamedForTest(r, "project"); ne == nil || ne == zapped || ne.frameOnly {
				t.Errorf("project's code in the cache: %+v, want the function's, installed by the inner call", ne)
			}
			r.jitRegInvalidate(jitGlobalClosure(r, "project"), zapped, "test", jitTierSite{nil, -1, -1})
		})
		if zapped == nil {
			t.Fatal("zap never ran")
		}
		if !zapped.invalid {
			t.Fatal("the frame's code is valid after its invalidation")
		}
		if r.jit.interpreted+r.jit.hosts == 0 {
			t.Fatal("the frame stayed in its code after the code was invalidated")
		}
	})
}

// Code for a loop's frame that the function's code replaced is kept while
// the frame runs in it, through a flush of the cache and a collection
// during the call: the frame finishes in it, its answer the interpreter's.
func TestJITFrameOnlyCallerKeptThroughFlush(t *testing.T) {
	frameStaysModes(t, func(t *testing.T) {
		setEpoch := jitFlushForTest(t)
		epoch := uint64(1000)
		ran := false
		r := frameStaysProject(t, 3, func(r *Runtime, b int) {
			if b != 3 {
				return
			}
			ran = true
			e := frameStaysRunOf(r, "project")
			if e == nil {
				t.Error("project's frame runs in no code for its loop alone")
				return
			}
			epoch += 4 * jitFlushAge
			setEpoch(epoch)
			r.jit.flush()
			runtime.GC()
			if e.code == nil {
				t.Error("the frame's code was closed while the frame runs in it")
			}
		})
		if !ran {
			t.Fatal("zap never ran")
		}
		if s := r.jit; s.interpreted != 0 || s.guards != 0 {
			t.Errorf("%d runs finished in the interpreter, %d guards failed: want none", s.interpreted, s.guards)
		}
		if len(r.jit.regRetired) != 0 {
			t.Errorf("%d codes left retired after the run", len(r.jit.regRetired))
		}
	})
}

// One call site meets its callee with code for a loop's frames alone, which
// has no call entry -- Go makes the call, which compiles the function's
// code -- and then with the function's code, which it calls natively: the
// caller's code is not left nor compiled again for either.
func TestJITFrameOnlyThenFunctionCodeAtOneSite(t *testing.T) {
	frameStaysModes(t, func(t *testing.T) {
		var got, want [2]string
		var r *Runtime
		for k, jit := range []bool{false, true} {
			rt := frameStaysRuntime(t, jit, nil)
			got[k] = frameStaysCall(rt, "callee", Float(400000), Float(1), Float(2), Float(3), Float(4))
			want[k] = frameStaysCall(rt, "caller", Float(200000))
			if jit {
				r = rt
			}
		}
		if got[0] != got[1] || want[0] != want[1] {
			t.Fatalf("callee, caller = %s, %s; interpreter %s, %s", got[1], want[1], got[0], want[0])
		}
		ce, link, _ := jitCodeOfForTest(r, jitGlobalClosure(r, "callee"))
		if ce == nil || link == nil || link.in == 0 {
			t.Fatalf("callee's calls never made natively: %+v, %+v", ce, link)
		}
		if e := jitRegEntryNamedForTest(r, "callee"); e == nil || e.frameOnly {
			t.Fatalf("callee's code: %+v, want the function's", e)
		}
		ke := jitRegEntryNamedForTest(r, "caller")
		if ke == nil || ke.life.reopts != 0 || ke.life.deopts != 0 || ke.life.ssaStats.hosts != 0 {
			t.Fatalf("caller's code: %+v, want code never compiled again, deoptimized or left", ke)
		}
		if s := r.jit; s.interpreted != 0 || s.guards != 0 {
			t.Errorf("%d runs finished in the interpreter, %d guards failed: want none", s.interpreted, s.guards)
		}
	})
}

// A script's top-level loop calling a function whose code is for a loop's
// frames alone goes on in its code: Go makes the first call, which compiles
// the function's code, which the loop's later calls call natively.
func TestJITFrameOnlyCalleeOfTopLevel(t *testing.T) {
	frameStaysModes(t, func(t *testing.T) {
		const src = `callee(400000, 1, 2, 3, 4)
var t = 0
for (var i = 0; i < 200000; i++) t = (t + callee(i % 8, 1, 2, 3, 4)) | 0
t`
		var got [2]string
		var r *Runtime
		for k, jit := range []bool{false, true} {
			rt := frameStaysRuntime(t, jit, nil)
			v, err := rt.Run(compileForTest(t, src))
			got[k] = regNativeShow(rt, v, err)
			if jit {
				r = rt
			}
		}
		if got[0] != got[1] {
			t.Fatalf("t = %s, interpreter %s", got[1], got[0])
		}
		ce, link, _ := jitCodeOfForTest(r, jitGlobalClosure(r, "callee"))
		if ce == nil || link == nil || link.in == 0 {
			t.Fatalf("callee's calls never made natively: %+v, %+v", ce, link)
		}
		if s := r.jit; s.interpreted != 0 || s.guards != 0 {
			t.Errorf("%d runs finished in the interpreter, %d guards failed: want none", s.interpreted, s.guards)
		}
	})
}
