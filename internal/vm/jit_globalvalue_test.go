//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"slices"
	"strings"
	"testing"
	"unsafe"
)

// TestJITGlobalsOldValueIsNotReadAgain: a changed global's old value is not
// read again. The global, which compiled code took to be constant, changes in
// a call the code makes, of a function or of Go: what the code has read
// before the call is its own, and what follows the call reads the binding as
// it now is, as the interpreter does, whatever has been collected meanwhile.
func TestJITGlobalsOldValueIsNotReadAgain(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	const program = `
		globalThis.G = { v: 1, s: "ab", f(x) { return this.v + x } };
		function touch(i, at) { try { return change(i, at, end) } finally { calls++ } }
		var calls = 0;
		function end() { END }
		function use(a, b) { return a.v + b }
		function f(n, at) { var s = 0; for (var i = 0; i < n; i++) { BODY } return s }
		for (var k = 0; k < 40; k++) f(20, -1);
		var out; try { out = String(f(60, 50)) } catch (e) { out = e.name }
		out`
	ends := []string{
		"G = { v: 2 }", "delete globalThis.G", "G = null", "G = 7",
		"Object.defineProperty(globalThis, 'G', { value: { v: 2 }, configurable: true })",
	}
	if testing.Short() {
		ends = ends[:3] // the lanes that collect at every safepoint take a hundred times as long
	}
	bodies := []string{
		"s += use(G, CALL) + 1",
		"s += G.v + CALL + (i < 50 ? G.v : 0)",
		"var g = G; s += CALL + g.v",
		"s += [G, CALL][0].v",
		"s += `${G.s}${CALL}`.length",
		"s += G.f(CALL)",
		"s += CALL ? 0 : G === G ? 1 : 2",
	}
	// run is the program's answer with end for the change and body for the
	// value's use round the call, made as call says, a major or a minor
	// collection after the change; interpreted where call is "".
	run := func(end, body, call string, major bool) string {
		jit := call != ""
		if !jit {
			call = "touch(i, at)"
		}
		r := newTestRuntime(t, Config{JIT: jit})
		defer r.Close()
		jitDefaultsForTest(r)
		r.jitStress.threshold = true
		r.objSetOwnRaw(r.global, r.Intern("change"), Obj(r.newNativeFunc("change", 3, func(r *Runtime, _ Value, args []Value) (Value, error) {
			if args[0].Number() != args[1].Number() {
				return Int(0), nil
			}
			if jit {
				e := codeStaysRun(r, "f", false)
				if e == nil {
					e = codeStaysRun(r, "f", true)
				}
				if e == nil || e.invalid || !slices.Contains(e.code.Bindings(), unsafe.Pointer(r.globalCellsOf(r.global).cells[r.Intern("G")])) {
					t.Errorf("%s in %s: f does not run in code that takes the global to be constant", body, call)
				}
			}
			if _, err := r.Call(args[2], Undefined, nil); err != nil {
				return Undefined, err
			}
			if major {
				collectBelow(r, r.heap.CollectMajor)
			} else {
				collectBelow(r, r.heap.CollectMinor)
			}
			for range 200 {
				r.NewObject()
			}
			return Int(0), nil
		})), propDefault)
		v, err := r.Run(compileForTest(t, strings.NewReplacer("END", end, "BODY", strings.ReplaceAll(body, "CALL", call)).Replace(program)))
		if err != nil {
			t.Fatal(err)
		}
		return r.strGo(v.String())
	}
	for i, end := range ends {
		for j, body := range bodies {
			want := run(end, body, "", true)
			for k, call := range []string{"touch(i, at)", "(i % 10 ? 0 : change(i, at, end))"} {
				major := (i+j+k)%2 == 0
				if got := run(end, body, call, major); got != want {
					t.Errorf("%s, %s in %s, major %v: %s, want %s", end, body, call, major, got, want)
				}
			}
		}
	}
}
