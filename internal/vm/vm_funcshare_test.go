package vm

import (
	"testing"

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
	for _, native := range []bool{true, false} {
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
