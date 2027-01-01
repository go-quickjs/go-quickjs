//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"reflect"
	"strings"
	"testing"
)

// Every test of the package checks the end of a built-in's call whose
// put-off levels no frame was made of: the depth below which Go makes
// frames it puts back is jitLazyDone's (jitCheckLazyTop).
func init() { jitCheckLazyTop = true }

// regDepthSrc makes calls of Go from register code's native callees deep
// in recursions of native calls (jitRegGoCallNested): a built-in's call at
// the bottom of down's recursion; a stack trace taken there, and an error a
// built-in throws there, caught by the run or by a level between, whose
// stacks read the levels' frames, which the call put off (jitLazyLevels);
// and a reviver that runs script from the call, which changes what the
// levels below read and recurses natively again, the levels' code found
// wanting and its function, called by Go, asked to be compiled again while
// they wait for the call -- which their contexts hold off
// (jitRegLevelsOf).
const regDepthSrc = `
function bottom(k) { return JSON.stringify([k]).length }
function down(n, k) { return n == 0 ? bottom(k) : down(n - 1, k) + 1 }
function calls(n, m) { var s = 0; for (var i = 0; i < m; i++) s += down(n, i); return s }
function stackAt(k) { return new Error("at " + k).stack }
function downStack(n, k) { return n == 0 ? stackAt(k) : downStack(n - 1, k) }
function stacks(n, m) { var s = ""; for (var i = 0; i < m; i++) s = downStack(n, i); return s }
function parses(k) { return JSON.parse(k % 3 == 2 ? "{" : "[" + k + "]")[0] }
function downThrow(n, k) { return n == 0 ? parses(k) : downThrow(n - 1, k) + 1 }
function catchAt(n, k) { try { return downThrow(n, k) } catch (e) { return -1000 - n } }
function midThrow(n, k) { return n == 0 ? catchAt(10, k) : midThrow(n - 1, k) + 1 }
function throws(n, m) {
	var s = 0, msg = "";
	for (var i = 0; i < m; i++) {
		try { s += downThrow(n, i) } catch (e) { msg = e.name + ": " + e.message + " " + e.stack }
		s += midThrow(n, i);
	}
	return s + " " + msg;
}
var o = { v: 1 };
function revive(k) {
	return JSON.parse("[" + k + "]", function (key, v) {
		if (key === "0" && v % 4 == 3) {
			o = v % 8 == 3 ? { w: 0, v: 2 } : { v: "s" };
			var t = 0;
			for (var j = 0; j < 2000; j++) t += downRe(3, 0.5);
			return v + t + downRe(5, v + 1);
		}
		return v;
	})[0];
}
function downRe(n, k) { return n == 0 ? revive(k) : downRe(n - 1, k) + o.v }
function reenters(n, m) { var s = ""; for (var i = 0; i < m; i++) s += downRe(n, i) + ","; return s }
`

// TestJITRegGoCallDepth makes regDepthSrc's calls of Go from native code
// one level below the run's and thirty below it, and compares the answers
// with a runtime's with no JIT: a call of Go, a built-in's, finds no level,
// whatever the depth (RegNativeStats' Levels), putting off the calling
// level and those below until one is read, which none is (LevelsMade);
// stack traces
// and errors thrown there are the interpreter's, to the text; and the
// levels' code, compiled again while they wait, is not let go from under
// them. The collector idle and marking.
func TestJITRegGoCallDepth(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	for _, marking := range []bool{false, true} {
		t.Run(fmt.Sprintf("marking=%v", marking), func(t *testing.T) {
			if marking {
				jitMarkingForTest(t)
			}
			// The levels called, none inlined: the native calls are what it
			// is about.
			regNoInline(t)
			rts := regNativeRuntimes(t, regDepthSrc)
			rts[0].SetJITWarmUp(1, 1)
			call := func(name string, args ...Value) string {
				t.Helper()
				var got [2]string
				for i, r := range rts {
					fn, _ := r.GetProp(Obj(r.Global()), r.Intern(name))
					v, err := r.Call(fn, Undefined, args)
					got[i] = regNativeShow(r, v, err)
				}
				if got[0] != got[1] {
					t.Errorf("%s%v: with the JIT %q, without %q", name, args, got[0], got[1])
				}
				return got[0]
			}
			r := rts[0]
			// Counted where the code runs as compiled: no stress's
			// thresholds, deoptimizations or compiles in the background
			// (QJS_JIT_STRESS), which the answers below are checked under.
			stress := r.jitStress
			r.jitStress = jitStressConfig{}
			const m = 200
			for _, depth := range []int{1, 30} {
				// Compiled, its contexts grown and what it calls learned.
				for range 6 {
					call("calls", Float(float64(depth)), Float(m))
				}
				before := r.RegNativeStats()
				got := call("calls", Float(float64(depth)), Float(m))
				// Each down(depth, i) answers depth plus the length of
				// "[i]".
				want := 0
				for i := range m {
					want += depth + 2 + len(fmt.Sprint(i))
				}
				if got != fmt.Sprint(want) {
					t.Errorf("calls(%d, %d) = %s, want %d", depth, m, got, want)
				}
				after := r.RegNativeStats()
				nested, levels := after.NestedGoCalls-before.NestedGoCalls, after.Levels-before.Levels
				putOff, made := after.LevelsPutOff-before.LevelsPutOff, after.LevelsMade-before.LevelsMade
				// No level found for any call of Go, a built-in's: the
				// calling level's frame put off with those below it
				// (jitRegBuiltinPutOff), at either depth; none unwound, none
				// made.
				if nested < m/2 || levels != 0 || made != 0 || after.Unwound != before.Unwound {
					t.Errorf("depth %d: %d calls of Go from native callees, %d levels found, %d made for a read, %d unwound; want %d or more, 0, 0, 0",
						depth, nested, levels, made, after.Unwound-before.Unwound, m/2)
				}
				// The levels of each, the calling one's and down's below it,
				// put off: more than depth of them, by whichever level the
				// run is entered at.
				if putOff <= nested*uint64(depth) {
					t.Errorf("depth %d: %d levels put off by %d calls", depth, putOff, nested)
				}
			}
			// Stack traces taken deep in native recursion: the levels' frames
			// made, each of its function, at its call.
			for _, depth := range []int{1, 30} {
				for range 3 {
					call("stacks", Float(float64(depth)), Float(20))
				}
				before := r.RegNativeStats()
				st := call("stacks", Float(float64(depth)), Float(20))
				if after := r.RegNativeStats(); after.LevelsMade == before.LevelsMade && depth > 1 {
					t.Errorf("depth %d: no levels made for the stack traces", depth)
				}
				// The error's line, stackAt's, downStack's depth+1, stacks':
				// ten frames at most.
				if n := strings.Count(st, "downStack"); n != min(depth+1, 9) {
					t.Errorf("depth %d: downStack %d times in %q", depth, n, st)
				}
			}
			r.jitStress = stress
			for _, depth := range []int{1, 30} {
				for range 4 {
					call("throws", Float(float64(depth)), Float(30))
				}
				call("reenters", Float(float64(depth)), Float(60))
				call("reenters", Float(float64(depth)), Float(60))
			}
		})
	}
}

// lazyProbeSrc's leaf, a native callee four levels down, calls a built-in
// its site learned, Reflect.apply, whose call of probe reads the levels the
// call put off (jitLazyLevels): a stack trace through them, and leaf's
// caller, rec, which Function.caller finds below the built-in's frame.
const lazyProbeSrc = `
function probe(l) { realmCheck(l); return new Error('p').stack.split('\n').slice(1, 9).join('|') + '#' + (l.caller && l.caller.name) }
function leaf(i) { return Reflect.apply(probe, undefined, [leaf]) }
function rec(d, i) { return d > 0 ? rec(d - 1, i) : leaf(i) }
function loop(n) { var out = ''; for (var i = 0; i < n; i++) out = rec(3, i); return out }
`

// The frames a native callee's call of a built-in put off are made, when
// read, as the interpreter's frames are: a stack trace through the levels
// and Function.caller below the built-in's frame give the interpreter's
// answers, idle and with native code seeing the collector mark, and so do
// the levels of a run in another realm, entered from this realm's code,
// whose frames are made in their own realm (jitLazyRealm).
func TestJITPutOffFramesMade(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	for _, marking := range []bool{false, true} {
		t.Run(fmt.Sprintf("marking=%v", marking), func(t *testing.T) {
			t.Parallel()
			if marking {
				jitMarkingForTest(t)
			}
			regNoInline(t)
			var checks, wrong int
			check := func(r *Runtime, this Value, args []Value) (Value, error) {
				if r.jit == nil || len(r.jit.lazy) == 0 || len(args) == 0 || !args[0].IsObject() {
					return Undefined, nil
				}
				checks++
				if fd := r.objFn(args[0].Object()); fd == nil || fd.closure == nil || r.jitLazyRealm(&r.jit.lazy[len(r.jit.lazy)-1]) != fd.closure.realm {
					wrong++
				}
				return Undefined, nil
			}
			rts := regNativeRuntimesWith(t, lazyProbeSrc, func(r *Runtime) {
				r.objSetOwnRaw(r.global, r.atoms.intern("realmCheck"), r.NewFunction("realmCheck", 1, check), propDefault)
			})
			// The same functions in a realm of their own, called from this
			// realm's loop.
			for _, r := range rts {
				re := keepRealm(t, r)
				fn, _ := r.GetProp(Obj(r.Global()), r.Intern("realmCheck"))
				if err := r.SetProp(Obj(re.Global()), r.Intern("realmCheck"), fn); err != nil {
					t.Fatal(err)
				}
				if _, err := r.RunIn(re, compileForTest(t, lazyProbeSrc)); err != nil {
					t.Fatal(err)
				}
				// The other realm's leaf calls this realm's probe.
				probe, _ := r.GetProp(Obj(r.Global()), r.Intern("probe"))
				if err := r.SetProp(Obj(re.Global()), r.Intern("probe"), probe); err != nil {
					t.Fatal(err)
				}
				other, err := r.RunIn(re, compileForTest(t, "loop"))
				if err != nil {
					t.Fatal(err)
				}
				if err := r.SetProp(Obj(r.Global()), r.Intern("otherLoop"), other); err != nil {
					t.Fatal(err)
				}
				if _, err := r.Run(compileForTest(t, `function outer(n) { var out = ''; for (var i = 0; i < n; i++) out = otherLoop(2) + '/' + i; return out }`)); err != nil {
					t.Fatal(err)
				}
			}
			call := func(name string, n int) string {
				t.Helper()
				var got [2]string
				for i, r := range rts {
					fn, _ := r.GetProp(Obj(r.Global()), r.Intern(name))
					v, err := r.Call(fn, Undefined, []Value{Float(float64(n))})
					got[i] = regNativeShow(r, v, err)
				}
				if got[0] != got[1] {
					t.Fatalf("%s(%d): with the JIT %q, without %q", name, n, got[0], got[1])
				}
				return got[0]
			}
			r := rts[0]
			for _, name := range []string{"loop", "outer"} {
				for range 6 {
					call(name, 200)
				}
				before := r.RegNativeStats()
				got := call(name, 200)
				after := r.RegNativeStats()
				if !strings.Contains(got, "#rec") || !strings.Contains(got, "at rec") {
					t.Errorf("%s: %q: want the stack through rec's levels and leaf.caller rec", name, got)
				}
				putOff, made := after.LevelsPutOff-before.LevelsPutOff, after.LevelsMade-before.LevelsMade
				t.Logf("%s: %d levels put off, %d made for a read", name, putOff, made)
				if putOff == 0 || made == 0 {
					t.Errorf("%s: %d levels put off, %d made for a read: want the levels put off by the built-in's call and made for the reads", name, putOff, made)
				}
			}
			if checks == 0 || wrong != 0 {
				t.Errorf("%d of %d put-off levels' realms not their code's", wrong, checks)
			}
		})
	}
}

// The record of a call's put-off levels holds no pointer, so that a call
// writes it in place with no write barrier and its end keeps nothing alive
// past the list's length (jitPushLazy, jitLazyDone).
func TestJITLazyRecordHoldsNoPointer(t *testing.T) {
	t.Parallel()
	var walk func(t reflect.Type) string
	walk = func(t reflect.Type) string {
		switch t.Kind() {
		case reflect.Pointer, reflect.UnsafePointer, reflect.Map, reflect.Chan, reflect.Func, reflect.Interface, reflect.Slice, reflect.String:
			return t.String()
		case reflect.Array:
			if t.Len() == 0 {
				return ""
			}
			return walk(t.Elem())
		case reflect.Struct:
			for i := range t.NumField() {
				if p := walk(t.Field(i).Type); p != "" {
					return t.Field(i).Name + " " + p
				}
			}
		}
		return ""
	}
	if p := walk(reflect.TypeFor[jitLazyLevels]()); p != "" {
		t.Fatalf("jitLazyLevels holds a pointer: %s", p)
	}
}

// regNativeRuntimesWith is regNativeRuntimes with setup called on each
// runtime before src runs.
func regNativeRuntimesWith(t *testing.T, src string, setup func(*Runtime)) [2]*Runtime {
	t.Helper()
	prog := compileForTest(t, src)
	var rts [2]*Runtime
	for i := range rts {
		rts[i] = newTestRuntime(t, Config{JIT: i == 0})
		t.Cleanup(func() { rts[i].Close(); rts[i].ReleaseClosed() })
		jitDefaultsForTest(rts[i])
		rts[i].jitStress.background = false
		setup(rts[i])
		if _, err := rts[i].Run(prog); err != nil {
			t.Fatal(err)
		}
	}
	return rts
}

// putOffDropSrc's rec calls zap, the test's built-in, at the bottom of its
// recursion: a call of Go from a native callee's level, its levels put
// off (jitRegBuiltinPutOff). The warm-up's rounds call zap with b -1, which
// does nothing, so that the site is fed and settled when rec is compiled.
const putOffDropSrc = `
function rec(d, i, at, b) {
	if (d > 0) return rec(d - 1, i, at, b) + 1
	zap(i === at ? b : -1)
	return (i * 7) | 0
}
function deep(n, at, b) {
	var s = 0
	for (var i = 0; i < n; i++) s = (s + rec(3, i, at, b)) | 0
	return s
}
`

// The code of a native callee's level that a built-in's call put off,
// compiled again while the call runs -- its entry dropped -- is closed, or
// kept retired while a level runs it, at the call's end (regClose), as
// before the call's end did it in line for code the run had pinned and
// not dropped (jitRegLevelKept): after the run no code is left open or
// retired, and every answer is the interpreter's. Idle, and with native
// code seeing the collector mark.
func TestJITPutOffDroppedCodeClosed(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	for _, marking := range []bool{false, true} {
		t.Run(fmt.Sprintf("marking=%v", marking), func(t *testing.T) {
			t.Parallel()
			if marking {
				jitMarkingForTest(t)
			}
			var old *jitRegEntry
			putOff := false
			var rts [2]*Runtime
			for k, jit := range []bool{false, true} {
				r := newTestRuntime(t, Config{JIT: jit})
				t.Cleanup(func() { r.Close(); r.ReleaseClosed() })
				if jit {
					jitDefaultsForTest(r)
					r.SetJITWarmUp(10, 10)
				}
				r.objSetOwnRaw(r.global, r.atoms.intern("zap"), Obj(r.newNativeFunc("zap", 1, func(rt *Runtime, _ Value, args []Value) (Value, error) {
					if !jit || len(args) != 1 || args[0].Number() < 0 {
						return Undefined, nil
					}
					s := rt.jit
					putOff = len(s.lazy) != 0 && !s.lazy[len(s.lazy)-1].made
					e := jitRegEntryNamedForTest(rt, "rec")
					cl := jitGlobalClosure(rt, "rec")
					if e == nil || e.code == nil {
						return Undefined, nil
					}
					rt.jitRegReopt(cl, e)
					if ne := rt.jitRegReoptimize(cl, cl.reg, e, -1); ne != nil && ne != e && e.dropped {
						old = e
					}
					return Undefined, nil
				})), propDefault)
				if _, err := r.Run(compileForTest(t, putOffDropSrc)); err != nil {
					t.Fatal(err)
				}
				rts[k] = r
			}
			for i, src := range []string{`deep(100, -1, -1)`, `deep(100, -1, -1)`, `deep(100, -1, -1)`, `deep(3000, 2000, 1)`} {
				var got [2]string
				for k, r := range rts {
					v, err := r.Run(compileForTest(t, "''+("+src+")"))
					got[k] = regNativeShow(r, v, err)
				}
				if got[0] != got[1] {
					t.Fatalf("round %d (%s): %s, interpreter %s", i, src, got[1], got[0])
				}
			}
			if old == nil || !putOff {
				t.Fatalf("rec's code compiled again under a put-off call: %v, the call's levels put off: %v", old != nil, putOff)
			}
			if s := rts[1].jit; old.code != nil || len(s.regRetired) != 0 {
				t.Errorf("the dropped code open %v, %d codes retired, after the run", old.code != nil, len(s.regRetired))
			}
		})
	}
}
