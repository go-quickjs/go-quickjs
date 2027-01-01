package vm

import (
	"fmt"
	"slices"
	"testing"
	"unsafe"

	"github.com/go-quickjs/go-quickjs/internal/heap"
)

// TestSharedFunctions runs testdata/shared_functions.js: the functions of a
// template, which share their data (sharedFunc), told apart by what each has of
// its own. TestJITSharedFunctions runs it in the JIT's tiers.
func TestSharedFunctions(t *testing.T) {
	t.Parallel()
	interpreterAnswers(t, "shared_functions", "sharedAnswers()")
}

// TestSiblingFunctions runs testdata/sibling_functions.js: at each kind of
// place that knows a function by one word -- its object, its payload, closure
// or template (docs/engine-heap-design.md, "What each compare means") -- two
// functions of one template with other captures meet.
func TestSiblingFunctions(t *testing.T) {
	t.Parallel()
	interpreterAnswers(t, "sibling_functions", "siblingFunctions(1000)")
}

// TestSharedFunctionsCollected is TestSharedFunctions in a heap that collects
// every few allocations, poisons what died and checks what is left, the data
// that is shared too (verifyShared).
func TestSharedFunctionsCollected(t *testing.T) {
	t.Parallel()
	for _, native := range nativeModes {
		name := "table"
		if native {
			name = "native"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			sharedFunctionsCollected(t, Config{}.withNative(native), heap.StressMajor)
		})
	}
}

func sharedFunctionsCollected(t *testing.T, cfg Config, stress heap.Stress) *Runtime {
	cfg.test = cfg.testing()
	cfg.test.heapChecks = &heap.Checks{Poison: true, VerifyHeap: true, VerifyMinor: true, Stress: stress, Every: 200}
	r := newTestRuntime(t, cfg)
	collect := r.NewFunction("gc", 0, func(rt *Runtime, _ Value, _ []Value) (Value, error) {
		rt.heap.RequestMajorGC()
		return Undefined, nil
	})
	if err := r.SetProp(Obj(r.Global()), r.Intern("gc"), collect); err != nil {
		t.Fatal(err)
	}
	scriptAnswers(t, r, "shared_functions", "sharedAnswers()", false)
	if n := r.sharedChecked; n == 0 {
		t.Error("no collection compared the data that functions share")
	}
	return r
}

// TestSharedFunctionsAlloc holds functions of a template to one payload, and
// one that is given what the others have not to its own.
func TestSharedFunctionsAlloc(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{})
	defer r.Close()
	if _, err := r.Run(compileForTest(t, `function make(k) { return function f() { return k } }
		var a = make(1), b = make(2), c = make(3)`)); err != nil {
		t.Fatal(err)
	}
	fn := func(name string) Object { return r.objGetOwn(r.global, r.atoms.intern(name)).value().Object() }
	a, b, c := fn("a"), fn("b"), fn("c")
	fd := r.objFn(a)
	if !fd.shared || r.objFn(b) != fd || r.objFn(c) != fd || !r.heap.SharesExtern(heap.Ref(a)) {
		t.Fatal("the functions of a template do not share their data")
	}
	if fd.closure.upvalues != nil {
		t.Error("the closure they share has captures")
	}
	n := r.heap.ExternCount()
	for _, src := range []string{`b.prototype`, `Object.defineProperty(b, 'name', { value: 'x' })`, `new b`} {
		if _, err := r.Run(compileForTest(t, src)); err != nil {
			t.Fatal(err)
		}
	}
	own := r.objFn(b)
	if own.shared || own == fd || r.heap.SharesExtern(heap.Ref(b)) || own.protoPending || !own.propsMaterialized || own.ctorRoot == nil {
		t.Errorf("b has not its own data: %+v", own)
	}
	if got := r.heap.ExternCount() - n; got != 1 {
		t.Errorf("%d payloads made for one function's own, want 1", got)
	}
	if r.objFn(a) != fd || r.objFn(c) != fd || !fd.protoPending || fd.propsMaterialized || fd.ctorRoot != nil || fd.name.s != "f" {
		t.Errorf("the data the others share has changed: %+v", fd)
	}
	if err := r.sharedFault(); err != "" {
		t.Error(err)
	}
	// The template dead, its payload goes with it.
	if _, err := r.Run(compileForTest(t, `make = a = b = c = undefined`)); err != nil {
		t.Fatal(err)
	}
	r.heap.CollectMajor()
	r.heap.CollectMajor()
	r.heap.EachExtern(func(_ heap.Ref, data any, _ uint64) {
		if d, ok := data.(*funcData); ok && d == fd {
			t.Error("the shared data outlives its functions and their template")
		}
	})
}

// TestClosureLeavesNoPointer: a closure that is a function's own, which one with typed code
// has, has nothing of what the function captures until that code is linked, at the first call
// of one of its template's, and from then on the same numbers, whoever made the function and
// whoever calls it, and no pointer into its object. What it has for itself is counted.
func TestClosureLeavesNoPointer(t *testing.T) {
	t.Parallel()
	for _, jit := range []bool{false, true} {
		if jit && !jitBuilt {
			continue
		}
		for _, marks := range []bool{false, true} {
			t.Run(fmt.Sprintf("jit=%v,in a mark=%v", jit, marks), func(t *testing.T) {
				t.Parallel()
				steps := heap.StepMode{}
				if marks {
					steps = heap.StepMode{On: true, Small: true, Every: 1, Objects: 20, Hold: 1 << 10}
				}
				// A cycle of Go's, which any test may force, ends the mark: again then.
				for n, open := 0, false; open != marks || n == 0; n++ {
					if n == 20 {
						t.Fatal("no mark stays open while the functions are linked")
					}
					r := newTestRuntime(t, Config{JIT: jit, test: &testConfig{heapSteps: &steps,
						heapChecks: &heap.Checks{Poison: true, VerifyMinor: true, VerifyHeap: true}}})
					open = closuresLeaveNoPointer(t, r, marks)
				}
			})
		}
	}
}

// typedModules makes typed functions: those of 3,000 modules, by which native code comes to
// make them where there is any, and of ten that are kept. Nobody calls one.
const typedModules = `
const M = function (std, ffi, buf) { "use asm"; var h = new std.Int32Array(buf), g = 0;
	function get(i) { i = i | 0; g = g + 1 | 0; return h[i >> 2] | 0 } function count() { return g | 0 } function none() { }
	return { get: get, count: count, none: none } };
globalThis.all = [];
for (let i = 0; i < 3000; i++) M(globalThis, null, new ArrayBuffer(65536));
for (let i = 0; i < 10; i++) all.push(M(globalThis, null, new ArrayBuffer(65536)));`

// closuresLeaveNoPointer reports whether a mark was open as the functions were linked, which
// marks has it see to.
func closuresLeaveNoPointer(t *testing.T, r *Runtime, marks bool) (open bool) {
	run := func(src string) {
		t.Helper()
		if _, err := r.Run(compileForTest(t, src)); err != nil {
			t.Fatal(err)
		}
	}
	run(typedModules)
	if linked, others := ownClosures(t, r); linked != 0 || others < 20 {
		t.Errorf("%d functions that nobody has called have what they capture for themselves, %d have not; want none, and 20 at the least", linked, others)
	}
	if marks {
		for n := 0; !r.heap.MarkOpen(); n++ {
			if n == 10 {
				t.Fatal("no mark is open")
			}
			r.heap.CollectMinor()
		}
	}
	const calls = `all.forEach((m, i) => { for (let n = 0; n < i; n++) m.get(4); m.none(); if (m.count() !== i * calls) throw [i, m.count()].join() })`
	run(`globalThis.calls = 1; ` + calls)
	open = r.heap.MarkOpen()
	// Of each template that captures something the first one called.
	if linked, _ := ownClosures(t, r); linked != 2 {
		t.Errorf("%d functions have what they capture for themselves, want 2", linked)
	}
	r.heap.CollectMajor()
	run(`calls = 2; ` + calls)
	r.heap.CollectMajor()
	if linked, others := ownClosures(t, r); linked != 2 || others < 18 {
		t.Errorf("%d functions have what they capture for themselves, %d have not; want 2, and 18 at the least", linked, others)
	}
	return open
}

// ownClosures looks at each closure that is the own of a function with typed code that
// captures something, and counts those that are linked, and the others.
func ownClosures(t *testing.T, r *Runtime) (linked, others int) {
	t.Helper()
	r.heap.EachExtern(func(ref heap.Ref, data any, size uint64) {
		fd, ok := data.(*funcData)
		if !ok || fd.shared || fd.closure == nil || len(fd.closure.fn.Upvalues) == 0 || !fd.closure.fn.HasRegTyped() {
			return
		}
		own, caps, has := fd.closure.upvalues, r.captures(Object(ref)), fd.closure.captureBytes()
		if size != funcPayloadSize+has || has < uint64(4*len(own)) {
			t.Errorf("a closure has %d bytes for %d captures, and %d are counted with them", has, len(own), size)
		}
		typed := fd.closure.regTyped
		if typed == nil || typed.typedExt().asmCl != fd.closure {
			if others++; own != nil {
				t.Errorf("a closure that is not linked has %v", own)
			}
			return
		}
		linked++
		if len(own) != len(fd.closure.fn.Upvalues) || !slices.Equal(own, caps[:len(own)]) || slices.Contains(own, 0) {
			t.Errorf("a closure has %v of a function that captures %v", own, caps)
		}
		if unsafe.SliceData(own) == unsafe.SliceData(caps) {
			t.Error("a closure's captures lie in its function")
		}
		if tw := typed.typedExt().twin; tw != nil && !slices.Equal(tw.upvalues, own) {
			t.Errorf("its twin has %v, want %v", tw.upvalues, own)
		}
	})
	return linked, others
}

// TestClosureNotLinked: where a binding is not what the typed code takes it for, the
// function has no such code, nor has another of its template, and no closure has anything
// for itself.
func TestClosureNotLinked(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{JIT: jitBuilt})
	v, err := r.Run(compileForTest(t, `
const N = function (std, ffi, buf) { "use asm"; var h = new std.Int32Array(buf), imul = std.Math.imul;
	function f(a) { a = a | 0; h[0] = a; return imul(h[0] | 0, 3) | 0 }
	return { f: f } };
globalThis.other = N({ Int32Array, Math: { imul: (a, b) => a * b + 1 } }, null, new ArrayBuffer(65536));
globalThis.late = N(globalThis, null, new ArrayBuffer(65536));
[other.f(2), late.f(2), other.f(4)].join()`))
	if err != nil {
		t.Fatal(err)
	}
	if got := r.strGo(v.String()); got != "7,6,13" {
		t.Errorf("the functions give %s, want 7,6,13", got)
	}
	// The two, and those that native code of N has in its pool, made ahead, where it was
	// compiled for its first call and is there for its second.
	if linked, others := ownClosures(t, r); linked != 0 || others < 2 {
		t.Errorf("%d are linked and %d are not, want none, and 2 at the least", linked, others)
	}
}

// TestSharedFaultFinds holds the check of shared data to what it is to find.
func TestSharedFaultFinds(t *testing.T) {
	t.Parallel()
	for name, spoil := range map[string]func(fd *funcData){
		"name":    func(fd *funcData) { fd.name = nameOf("g") },
		"proto":   func(fd *funcData) { fd.protoPending = false },
		"class":   func(fd *funcData) { fd.cls = &funcClass{} },
		"root":    func(fd *funcData) { fd.ctorRoot = &shape{} },
		"extra":   func(fd *funcData) { fd.extra = &funcExtra{} },
		"closure": func(fd *funcData) { fd.closure.upvalues = []upvalue{0} },
	} {
		r := newTestRuntime(t, Config{})
		if _, err := r.Run(compileForTest(t, `function f() {}`)); err != nil {
			t.Fatal(err)
		}
		if err := r.sharedFault(); err != "" {
			t.Errorf("%s: before: %s", name, err)
		}
		spoil(r.objFn(r.objGetOwn(r.global, r.atoms.intern("f")).value().Object()))
		if r.sharedFault() == "" {
			t.Errorf("%s: not found", name)
		}
		r.Close()
		r.ReleaseClosed() // before the look at the test's end finds it too
	}
}
