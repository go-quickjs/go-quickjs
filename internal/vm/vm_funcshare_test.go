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

// TestClosureLeavesNoPointer: a closure that is a function's own has what the function
// captures, by the same numbers whatever is written to the bindings and whoever makes the
// function, and no pointer into the function's object. What it has for itself is counted.
func TestClosureLeavesNoPointer(t *testing.T) {
	t.Parallel()
	for _, jit := range []bool{false, true} {
		if jit && !jitBuilt {
			continue
		}
		t.Run(fmt.Sprintf("jit=%v", jit), func(t *testing.T) {
			t.Parallel()
			r := newTestRuntime(t, Config{JIT: jit})
			closuresLeaveNoPointer(t, r)
		})
	}
}

func closuresLeaveNoPointer(t *testing.T, r *Runtime) {
	if _, err := r.Run(compileForTest(t, `
const M = function (std, ffi, buf) { "use asm"; var h = new std.Int32Array(buf), g = 0;
	function get(i) { i = i | 0; g = g + 1 | 0; return h[i >> 2] | 0 } function count() { return g | 0 } function none() { }
	return { get: get, count: count, none: none } };
const all = [];
for (let i = 0; i < 3000; i++) M(globalThis, null, new ArrayBuffer(65536));
for (let i = 0; i < 10; i++) { const m = M(globalThis, null, new ArrayBuffer(65536)); for (let n = 0; n < i; n++) m.get(4); m.none(); if (m.count() !== i) throw i; all.push(m) }
globalThis.all = all`)); err != nil {
		t.Fatal(err)
	}
	r.heap.CollectMajor()
	seen, most := 0, 0
	r.heap.EachExtern(func(ref heap.Ref, data any, size uint64) {
		fd, ok := data.(*funcData)
		if !ok || fd.closure == nil || fd.closure.upvalues == nil {
			return
		}
		seen++
		own, caps := fd.closure.upvalues, r.captures(Object(ref))
		most = max(most, len(own))
		if len(own) > len(caps) || !slices.Equal(own, caps[:len(own)]) {
			t.Errorf("a closure has %v of a function that captures %v", own, caps)
		}
		in, has := unsafe.SliceData(own) == unsafe.SliceData(caps), fd.closure.captureBytes()
		if in || has < uint64(4*len(own)) || size != funcPayloadSize+has {
			t.Errorf("a closure's %d captures lie in its function: %v, it has %d bytes for them, and %d are counted with them", len(own), in, has, size)
		}
	})
	if seen < 30 || most < 2 {
		t.Errorf("%d functions have a closure of their own, with %d captures at most: the test shows nothing", seen, most)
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
