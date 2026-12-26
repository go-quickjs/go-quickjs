//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
	"github.com/go-quickjs/go-quickjs/internal/jit/abi"
	"github.com/go-quickjs/go-quickjs/internal/jit/mir"
)

// rehomeParamForms are functions f of an object a, another, o, the number
// of turns n and a list l, that copy a variable in a loop, assign it and
// use the copy. sloppy says that f assigns a parameter the code writes to
// the frame under WithNodeQuirks, which its polls' states pin; writes, by
// the option, that the loop's polls write another register, last's, which
// the loop assigns too.
var rehomeParamForms = []struct {
	name, src string
	sloppy    bool
	writes    [2]bool
}{
	{"elsewhere", `function f(a, o, n, l) {
		var r = 0
		for (var i = 0; i < n; i++) { var c = a; a = o; r += a.p; if (c !== A) return 'turn ' + i; a = A }
		return r + a.tag
	}`, true, [2]bool{}},
	// The parameter's value is a call's result, which the frame's keep
	// cell holds: the poll writes the others.
	{"call", `function f(a, o, n, l) {
		var r = 0, last = l
		for (var i = 0; i < n; i++) { var c = a; a = o; r += a.p + last.p; if (c.tag !== 'A') return 'turn ' + i; a = same(A); last = same(o) }
		return r + a.tag + last.p
	}`, true, [2]bool{true, true}},
	// It is an object's property, which the poll cannot hold once the
	// registers are written: under the option it writes none.
	{"property", `function f(a, o, n, l) {
		var r = 0, last = l
		for (var i = 0; i < n; i++) { var c = a; a = o; r += a.p + last.p; if (c !== A) return 'turn ' + i; a = box.a; last = box.o }
		return r + a.tag + last.p
	}`, true, [2]bool{true, false}},
	// The copy is carried round the loop, its source the parameter's: the
	// poll makes the copy's register the source of both.
	{"carried", `function f(a, o, n, l) {
		var r = 0, last = l, c = a
		for (var i = 0; i < n; i++) { a = o; r += a.p + last.p; if (c.tag !== 'A') return 'turn ' + i; a = same(A); c = a; last = same(o) }
		return r + a.tag + c.tag + last.p
	}`, true, [2]bool{true, true}},
	{"walk", `function f(a, o, n, l) {
		var r = 0, i = 0
		while (l) { var c = l; l = l.next; if (c.p !== i++) return 'turn ' + i; r += c.p }
		return r + ' ' + i
	}`, true, [2]bool{true, false}},
	{"strict", `function f(a, o, n, l) {
		'use strict'
		var r = 0, last = l
		for (var i = 0; i < n; i++) { var c = a; a = o; r += a.p + last.p; if (c !== A) return 'turn ' + i; a = box.a; last = box.o }
		return r + a.tag + last.p
	}`, false, [2]bool{true, true}},
	// A variable a closure captured is in a cell of its own, which its
	// assignments write and no poll makes a source; its copy is in a
	// register, which polls write.
	{"captured", `function f(a, o, n, l) {
		var r = 0, last = l, v = box.a, c = v, g = () => v
		for (var i = 0; i < n; i++) { v = o; r += v.p + last.p; if (c !== A) return 'turn ' + i; v = box.a; c = v; last = box.o }
		return r + g().tag + last.p
	}`, false, [2]bool{true, true}},
	{"capturedParameter", `function f(a, o, n, l) {
		var r = 0, last = l, c = a, g = () => a
		for (var i = 0; i < n; i++) { a = o; r += a.p + last.p; if (c !== A) return 'turn ' + i; a = box.a; c = a; last = box.o }
		return r + g().tag + last.p
	}`, false, [2]bool{true, true}},
}

// TestJITRehomeLeavesWrittenParameters holds that a poll which brings the
// frame up to date (jit.Rehome) makes no register the code writes itself a
// value's source: under WithNodeQuirks a sloppy function's assigned
// parameter (ir.Program's HomeParams), whose next assignment would change
// what a copy of the value reads. The copies are what they were, as the
// interpreter has them, where polls did write other registers, where they
// could write none, and for captured variables, which no poll writes.
func TestJITRehomeLeavesWrittenParameters(t *testing.T) {
	modes := jitMarkingModes() // before t.Parallel: it may count allocations
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	const setup = `
		var A = { tag: 'A', p: 1 }, o = { p: 2 }, box = { a: A, o: o }
		function same(x) { return x }
		function list(n) { var l = null; while (n--) l = { p: n, next: l }; return l }
		var lists = []
		for (var i = 1; i < 1200; i += 97) lists.push(list(i))
		// Go calls f, whose frame its polls write then.
		function run() {
			var s = ''
			for (var i = 0; i < lists.length; i++) s += Reflect.apply(f, null, [A, o, 97 * i + 1, lists[i]]) + ' '
			return s
		}
	`
	for _, marking := range modes {
		for _, form := range rehomeParamForms {
			for q, quirks := range []bool{false, true} {
				for _, threshold := range []bool{false, true} {
					t.Run(fmt.Sprintf("%s/quirks=%v/threshold=%v/marking=%v", form.name, quirks, threshold, marking), func(t *testing.T) {
						t.Parallel()
						if marking {
							jitMarkingForTest(t)
						}
						// The registers of f's that a poll's state has, and
						// those it pins.
						polls, pinned := 0, 0
						jitTestSwitch(t, func(jc *jitTestConfig) {
							jc.noInline = func(fn *bytecode.Function) bool { return fn.Name == "same" }
							jc.codeHook = func(f JITFunction, _ []byte, code *mir.Code) {
								if f.Name != "f" {
									return
								}
								for _, st := range code.GoCalls {
									if st.Rehome == nil {
										continue
									}
									polls++
									for i, m := range st.Rehome.Marks {
										if m&(abi.RehomeRewire|abi.RehomePinned) == abi.RehomeRewire|abi.RehomePinned && st.Rehome.Slots[i].Slot < st.Rehome.Desc.Frame.FrameLocals {
											pinned++
										}
									}
								}
							}
						})
						mk := func(jit bool) *Runtime {
							r := newTestRuntime(t, Config{JIT: jit, NodeQuirks: quirks})
							t.Cleanup(func() { r.Close(); r.ReleaseClosed() })
							if jit {
								jitDefaultsForTest(r)
								r.jitStress.background = false
								r.jitStress.threshold = threshold
								// A poll every 64 back edges, each bringing
								// the frame up to date.
								r.jitState().stressBudget = 64
								r.jitTest.rehomeEvery = 1
							}
							if _, err := r.Run(compileForTest(t, setup+form.src)); err != nil {
								t.Fatal(err)
							}
							return r
						}
						r, want := mk(true), mk(false)
						// The polls of f's loop alone: run's makes too few.
						before := r.jitState().rehomed
						for i := range 30 {
							var got [2]string
							for k, rt := range []*Runtime{want, r} {
								v, err := rt.Run(compileForTest(t, "run()"))
								if err != nil {
									t.Fatalf("round %d: %v", i, err)
								}
								got[k] = v.String().Go()
							}
							if got[0] != got[1] {
								t.Fatalf("round %d: %q, want %q", i, got[1], got[0])
							}
						}
						rehomed := r.jitState().rehomed - before
						if polls == 0 && form.writes[q] {
							t.Error("no poll of f's may bring its frame up to date")
						}
						if (rehomed != 0) != form.writes[q] {
							t.Errorf("polls wrote %d registers, want some: %v", rehomed, form.writes[q])
						}
						if quirks && form.sloppy && pinned == 0 {
							t.Error("no poll of f's pins the parameter it assigns")
						}
						t.Logf(t.Name()+": polls %d, pinned %d, rehomed %d", polls, pinned, rehomed)
					})
				}
			}
		}
	}
}
