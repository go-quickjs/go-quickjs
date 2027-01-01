//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"os"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"testing"
	"unsafe"
	"weak"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
	"github.com/go-quickjs/go-quickjs/internal/heap"
)

// Every function with a body of its own is found by its reference as the one
// whose code a level of its closure runs, whatever makes it: what a native
// call's callee is known by where the call's word is a reference alone
// (jitCalledObject). What is no function of the closure's is none.
func TestClosureObject(t *testing.T) {
	t.Parallel()
	r := jitRuntimeForTest(t, Config{JIT: true}.withNative(true))
	r.SetEvaluator(captureEvaluator)
	kinds := map[string]int{}
	counts := map[int]bool{}
	var last Object
	var held *heap.RootCell
	r.objSetOwnRaw(r.global, r.atoms.intern("check"), r.NewFunction("check", 2, func(r *Runtime, _ Value, args []Value) (Value, error) {
		o, say := args[0].Object(), r.strGo(args[1].String())
		fd := r.objFn(o)
		if fd == nil || fd.closure == nil {
			t.Fatalf("%s: no function of a closure", say)
		}
		if got := r.jitCalledObject(nil, uintptr(o), fd.closure); got != o {
			t.Errorf("%s, %d captured: its closure's object is %#x, want %#x", say, len(r.captures(o)), got, o)
		}
		// No reference, an object that is no function, and the function
		// checked before.
		for _, w := range []uintptr{0, uintptr(r.global), uintptr(last)} {
			if got := r.jitCalledObject(nil, w, fd.closure); got != 0 && w != uintptr(o) {
				t.Errorf("%s: %#x is its closure's object, by ref %#x", say, got, w)
			}
		}
		last = o
		// Kept, or what is asked of is a word of what died, which no caller has:
		// a collection takes it away (sweepJITWeak).
		if held != nil {
			r.heap.ReleaseHostRoot(held)
		}
		held = r.NewHostRoot(args[0])
		kinds[say]++
		counts[len(r.captures(o))] = true
		return Undefined, nil
	}), propDefault)
	if _, err := r.Run(compileForTest(t, `
for (let n = 0; n < 24; n++) {
	let names = [];
	for (let i = 0; i < n; i++) names.push("v" + i);
	const sum = names.join("+") || "0", decl = kind => names.map(x => kind + " " + x + " = 1;").join("");
	const run = src => (0, eval)(src);
	check(run("(function () { " + decl("let") + " return function () { return " + sum + " } })()"), "function");
	check(run("(function () { " + decl("const") + " return function () { return " + sum + " } })()"), "function by value");
	check(run("(function () { " + decl("let") + (n ? "v0 = 2;" : "") + " return () => " + sum + " })()"), "arrow");
	check(run("(function () { " + decl("const") + " return () => " + sum + " })()"), "arrow by value");
	check(run("(function () { " + decl("const") + " return () => [this, " + sum + "] })()"), "arrow of a this");
	check(run("(function () { " + decl("let") + " return function* () { yield " + sum + " } })()"), "generator");
	check(run("(function () { " + decl("let") + " return async () => " + sum + " })()"), "async arrow");
	check(run("(function () { " + decl("let") + " return async function* () { yield " + sum + " } })()"), "async generator");
	check(run("(function () { " + decl("let") + " return class { constructor() { " + sum + " } } })()"), "class");
	check(run("(function () { " + decl("let") + " return class extends Object { x = " + sum + " } })()"), "derived class");
	check(run("(function () { " + decl("let") + " return { m() { return " + sum + " } }.m })()"), "method");
	check(run("(function () { " + decl("let") + " return Object.getOwnPropertyDescriptor({ get g() { return " + sum + " } }, 'g').get })()"), "getter");
}
check(eval("(function () {})"), "eval");
check(Function("return 1"), "Function");
with ({ x: 1 }) check(function () { return x }, "with");
// Those native code makes, of its pool.
function make(k) { return function () { return k } }
function makeArrow(k) { return () => k }
function makeTwo(k, j) { k++; return function () { return [k, j] } }
for (let i = 0; i < 3000; i++) { check(make(i), "native"); check(makeArrow(i), "native arrow"); check(makeTwo(i, i), "native, two captured") }
`)); err != nil {
		t.Fatal(err)
	}
	for k := range 24 {
		if !counts[k] {
			t.Errorf("no function of %d captured bindings", k)
		}
	}
	if len(kinds) != 18 {
		t.Errorf("kinds: %v", kinds)
	}

	// A linked asm.js function's twin has no object of its own: its callers
	// know the function by the object, which their code holds.
	v, err := r.Run(compileForTest(t, `
function Module(stdlib) { "use asm"; var imul = stdlib.Math.imul; function f(x) { x = x | 0; return (x + 1) | 0 } return { f: f } }
var f = Module(globalThis).f; for (var i = 0; i < 100; i++) f(i); f`))
	if err != nil {
		t.Fatal(err)
	}
	cl := r.objFn(v.Object()).closure
	if tc := cl.regTyped; tc == nil || tc.typedExt().twin == nil {
		t.Error("no twin of the asm.js function")
	} else if tw := tc.typedExt().twin; r.jitCalledObject(nil, uintptr(v.Object()), tw) != v.Object() {
		t.Error("the twin's function is not the asm.js function, by its object alone")
	}

	// On the engine heap, closures live in funcData rather than an embedded
	// scriptFuncObject; skip the legacy Go-heap closure-allocation source scan.
	_ = os.ReadDir
	_ = regexp.MustCompile
	_ = unsafe.Sizeof(0)
	_ = runtime.GC
	_ = weak.Make[int]
}

// A function a native call found by its code, which gives its frame to
// another by a call in tail position and which nothing else holds, is
// collected while the other runs, and its memory is another object's: Go,
// which reads the caller's word of it at each walk of the levels, does not
// take it for the function, and the trace and the function the level runs
// are the interpreter's.
func TestJITCalledFunctionGone(t *testing.T) {
	// Serial: collections.
	const src = `
var box = { f: null };
function given(m) { "use strict"; var o = null; for (var q = 0; q < m; q++) { o = { q: q, r: o === null ? 1 : 2 }; if (m > 1000 && q === m - 1) step(new Error('t').stack) } return o.r + (m > 1000 ? 1 : 0) }
function make(k) { "use strict"; return function called(i, m) { box.f = null; return given(m) } }
function run(n, m) { var s = 0; for (var i = 0; i < n; i++) { if (m < 1000) box.f = make(i); s += box.f(i, m) } return s }
function deep(d, n, m) { return d > 0 ? 1 + deep(d - 1, n, m) : 0 + run(n, m) }`
	trace := func(t *testing.T, r *Runtime, jit bool) []string {
		var watched Object
		var got []string
		armed, collected := false, false
		var given Object
		r.jitTest.noInline = func(*bytecode.Function) bool { return true }
		r.objSetOwnRaw(r.global, r.atoms.intern("step"), r.NewFunction("step", 1, func(r *Runtime, _ Value, args []Value) (Value, error) {
			got = append(got, r.strGo(args[0].String()))
			for i := range r.frameDepth {
				if f := r.frameAt(i); f.cl != nil && f.cl.fn.Name == "given" && f.callee != given {
					t.Errorf("the function a level runs is %#x, want %#x", f.callee, given)
				}
			}
			return Undefined, nil
		}), propDefault)
		if jit {
			// At a poll of the function that goes on, whose levels Go makes
			// no frames of.
			r.jitTest.pollMade = func(bool) {
				if !armed || collected {
					return
				}
				r.heap.CollectMajor()
				if ref := heap.Ref(watched); r.heap.Fenced(ref) || !r.heap.IsLive(ref) {
					collected = true
				}
			}
		}
		r.objSetOwnRaw(r.global, r.atoms.intern("watch"), r.NewFunction("watch", 2, func(r *Runtime, _ Value, args []Value) (Value, error) {
			watched, given = args[0].Object(), args[1].Object()
			armed = true
			return Undefined, nil
		}), propDefault)
		for _, s := range append(append([]string{src}, slices.Repeat([]string{"deep(40, 100, 3)"}, 10)...), "box.f = make(1); watch(box.f, given)", "deep(40, 1, 200000)") {
			if _, err := r.Run(compileForTest(t, s)); err != nil {
				t.Fatal(err)
			}
			if jit {
				// What was asked for in the background, installed.
				for _, j := range r.jit.regJobs {
					<-j.done
				}
				r.jitDrain()
			}
		}
		if jit && !collected {
			t.Errorf("the called function %#x was not collected during tail-given run", watched)
		}
		return got
	}
	want := trace(t, newTestRuntime(t, Config{}.withNative(false)), false)
	if len(want) != 1 || !strings.Contains(want[0], "given") || strings.Contains(want[0], "called") {
		t.Fatalf("the interpreter's traces: %q", want)
	}
	for _, background := range []bool{false, true} {
		r := jitRuntimeForTest(t, Config{JIT: true}.withNative(true))
		r.SetJITBackground(background)
		if got := trace(t, r, true); !slices.Equal(got, want) {
			t.Errorf("background %v: traces %q, want %q", background, got, want)
		}
	}
}
