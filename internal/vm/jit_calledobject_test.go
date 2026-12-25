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
)

// Every function with a body of its own is found from its closure, by the
// place the two have in one allocation (scriptFuncObject), whatever makes
// it: what a native call's callee is known by where the call's word is an
// address alone (closureObject). A maker that lays them out otherwise would
// have no level's function found, which this says; another address is never
// the object's.
func TestClosureObject(t *testing.T) {
	t.Parallel()
	r := jitRuntimeForTest(t, Config{JIT: true}.withNative(true))
	r.SetEvaluator(captureEvaluator)
	kinds := map[string]int{}
	counts := map[int]bool{}
	r.global.setOwnRaw(r.atoms.intern("check"), r.NewFunction("check", 2, func(r *Runtime, _ Value, args []Value) (Value, error) {
		o, say := args[0].Object(), args[1].String().Go()
		fd := o.fn()
		if fd == nil || fd.closure == nil {
			t.Fatalf("%s: no function of a closure", say)
		}
		at := uintptr(unsafe.Pointer(o))
		if got := closureObject(fd.closure, at); got != o {
			t.Errorf("%s, %d captured: its closure's object is %p, want %p", say, len(fd.closure.upvalues), got, o)
		}
		for _, w := range []uintptr{0, 8, at - 8, at + 8, uintptr(unsafe.Pointer(fd.closure))} {
			if got := closureObject(fd.closure, w); got != nil {
				t.Errorf("%s: %p is its closure's object, by address %#x", say, got, w)
			}
		}
		kinds[say]++
		counts[len(fd.closure.upvalues)] = true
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
	cl := v.Object().fn().closure
	if tc := cl.regTyped; tc == nil || tc.typedExt().twin == nil {
		t.Error("no twin of the asm.js function")
	} else if tw := tc.typedExt().twin; closureObject(tw, uintptr(unsafe.Pointer(v.Object()))) != nil || jitCalledObject(unsafe.Pointer(v.Object()), 0, tw) != v.Object() {
		t.Error("the twin's function is not the asm.js function, by its object alone")
	}

	// And no other place makes closures but those that make one with no
	// function object, which no native call runs.
	alone := map[string]int{"eval.go": 1, "jit_deps.go": 1, "jit_snapinline.go": 1, "jit_ssa.go": 1, "jit_typed.go": 1}
	of := regexp.MustCompile(`&closure\{|new\(closure\)`)
	files, err := os.ReadDir(".")
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range files {
		if !strings.HasSuffix(f.Name(), ".go") || strings.HasSuffix(f.Name(), "_test.go") {
			continue
		}
		src, err := os.ReadFile(f.Name())
		if err != nil {
			t.Fatal(err)
		}
		if n := len(of.FindAll(src, -1)); n != alone[f.Name()] {
			t.Errorf("%s makes %d closures alone, want %d: may a native call run one of them? (closureObject)", f.Name(), n, alone[f.Name()])
		}
	}
}

// calledReused is what the memory of a function object that is gone holds
// in TestJITCalledFunctionGone, an object of the program's of another type:
// numbers, which are those of another function object's words, so that any
// reading of the memory as the object it was shows. The pointer has it
// lie where objects with pointers do.
type calledReused struct {
	words [unsafe.Sizeof(scriptFuncObject{})/8 - 1]uintptr
	_     *calledReused
}

var calledReusedKept []*calledReused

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
		var addr uintptr
		var gone weak.Pointer[Object]
		var got []string
		armed, reused := false, false
		var given *Object
		r.jitTest.noInline = func(*bytecode.Function) bool { return true }
		r.global.setOwnRaw(r.atoms.intern("step"), r.NewFunction("step", 1, func(r *Runtime, _ Value, args []Value) (Value, error) {
			got = append(got, args[0].String().Go())
			for i := range r.frameDepth {
				if f := r.frameAt(i); f.cl != nil && f.cl.fn.Name == "given" && f.callee != given {
					t.Errorf("the function a level runs is %p, want %p", f.callee, given)
				}
			}
			return Undefined, nil
		}), propDefault)
		if jit {
			// At a poll of the function that goes on, whose levels Go makes
			// no frames of.
			r.jitTest.pollMade = func(bool) {
				if !armed || reused {
					return
				}
				for i := 0; i < 10 && gone.Value() != nil; i++ {
					runtime.GC()
				}
				for i := 0; i < 1<<17 && gone.Value() == nil && !reused; i++ {
					c := &calledReused{}
					copy(c.words[:], unsafe.Slice((*uintptr)(unsafe.Pointer(given)), len(c.words)))
					calledReusedKept = append(calledReusedKept, c)
					reused = uintptr(unsafe.Pointer(c)) == addr
				}
			}
		}
		r.global.setOwnRaw(r.atoms.intern("watch"), r.NewFunction("watch", 2, func(r *Runtime, _ Value, args []Value) (Value, error) {
			addr, gone, given = uintptr(unsafe.Pointer(args[0].Object())), weak.Make(args[0].Object()), args[1].Object()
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
		if jit && !reused {
			t.Errorf("the called function's memory is no other object's; it is gone: %v", gone.Value() == nil)
		}
		calledReusedKept = nil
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
