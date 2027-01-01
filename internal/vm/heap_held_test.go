package vm

import (
	"fmt"
	"os"
	"regexp"
	"runtime"
	"strings"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/heap"
)

// TestGoCodeHoldsWhatItReads runs testdata/held.js's cases with a collection
// at every safepoint, those of the script a built-in calls too, and the dead
// overwritten: a value only Go's memory holds over a call is gone when the
// call returns. So too where no collection reads the goroutine's stack.
func TestGoCodeHoldsWhatItReads(t *testing.T) {
	t.Parallel()
	src, err := os.ReadFile("testdata/held.js")
	if err != nil {
		t.Fatal(err)
	}
	for i, m := range regexp.MustCompile(`(?m)^C\('([^']*)'`).FindAllSubmatch(src, -1) {
		t.Run(string(m[1]), func(t *testing.T) {
			t.Parallel()
			for _, noScan := range []bool{false, true} {
				for _, native := range []bool{false, true} {
					if native && runtime.GOARCH == "wasm" {
						continue // has none; the cases take minutes there as they are
					}
					r := newTestRuntime(t, Config{test: &testConfig{noStackScan: noScan, heapChecks: &heap.Checks{
						Stress: heap.StressMajor, Poison: true,
					}}}.withNative(native))
					r.SetEvaluator(captureEvaluator)
					if strings.HasPrefix(string(m[1]), "atoms reused") {
						r.atoms.keepDead = false // as of a heap that is not stressed
					}
					if _, err := hostRun(t, r, fmt.Sprintf("const CASE = %d;\n%s", i, src)); err != nil {
						t.Fatal(err)
					}
					got, err := hostRun(t, r, "result")
					if err != nil {
						t.Fatal(err)
					}
					if got != "pass" {
						t.Errorf("stack read %v, native handlers %v: %s", !noScan, native, got)
					}
				}
			}
		})
	}
}

// TestViewsUnderCollection runs testdata/views.js: built-ins that read text
// where it lies (strFlatView), text that a conversion has made and nothing
// holds but the view, with a collection at every safepoint of what a
// conversion or a callback runs meanwhile, and the dead overwritten. That no
// view goes to Go's memory rootcheck holds (TestViewsStayOnTheStack).
func TestViewsUnderCollection(t *testing.T) {
	t.Parallel()
	src, err := os.ReadFile("testdata/views.js")
	if err != nil {
		t.Fatal(err)
	}
	for _, stress := range []heap.Stress{heap.StressMinor, heap.StressMajor} {
		for _, noScan := range []bool{false, true} {
			for _, c := range []struct {
				name string
				cfg  Config
			}{{"Go", Config{}.withNative(false)}, {"native", Config{}.withNative(true)}, {"JIT", Config{JIT: jitBuilt}.withNative(true)}} {
				t.Run(fmt.Sprintf("stress=%d/noScan=%v/%s", stress, noScan, c.name), func(t *testing.T) {
					t.Parallel()
					cfg := c.cfg
					if cfg.test == nil {
						cfg.test = &testConfig{}
					}
					cfg.test.noStackScan = noScan
					cfg.test.heapChecks = &heap.Checks{Stress: stress, Every: 1, Poison: true}
					r := newTestRuntime(t, cfg)
					if _, err := hostRun(t, r, string(src)); err != nil {
						t.Fatal(err)
					}
					if got, err := hostRun(t, r, "result"); err != nil || got != "pass" {
						t.Errorf("%v, %v", got, err)
					}
				})
			}
		}
	}
}

// TestPromiseConstructorHoldsItsPromise has a collection run in executors
// that take no parameters, and so hold neither the functions they are handed
// nor the promise: the constructor alone does, whether the executor returns
// or throws.
func TestPromiseConstructorHoldsItsPromise(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{test: &testConfig{heapChecks: &heap.Checks{
		Stress: heap.StressMajor, Every: 1, Poison: true,
	}}})
	if _, err := r.Run(compileForTest(t, `
		var got = [];
		function churn() { var a; for (var i = 0; i < 5; i++) a = {i}; return a }
		for (let n = 0; n < 5; n++) {
			const p = new Promise(() => { churn() });
			const q = new Promise(() => { churn(); throw 'e' + n });
			churn();
			got.push(p instanceof Promise);
			q.catch(e => got.push(e));
		}`)); err != nil {
		t.Fatal(err)
	}
	if err := r.DrainJobs(); err != nil {
		t.Fatal(err)
	}
	v, err := r.Run(compileForTest(t, "got.join()"))
	if err != nil {
		t.Fatal(err)
	}
	if got, want := r.strGo(v.String()), "true,true,true,true,true,e0,e1,e2,e3,e4"; got != want {
		t.Errorf("the promises give %q, want %q", got, want)
	}
}

// TestUseKeepsVariables: whatever collects between BeginUse and EndUse -- a script
// run there, a job, a call -- finds what the caller holds in variables, and
// afterwards a collection with nothing running reads no stack.
func TestUseKeepsVariables(t *testing.T) {
	t.Parallel()
	for _, kind := range []heap.Stress{heap.StressMinor, heap.StressMajor} {
		r := newTestRuntime(t, Config{test: &testConfig{heapChecks: &heap.Checks{Stress: kind, Every: 1, Poison: true}}})
		if !r.heap.ScansStack() {
			t.Skip("no collection is made there where the goroutine's stack is not read")
		}
		script := compileForTest(t, "Promise.resolve().then(() => 1); [1, 2].map(x => ({x})).length")
		func() {
			r.BeginUse()
			defer r.EndUse()
			for i := range 20 {
				text := fmt.Sprint("held in a use ", i)
				s := Str(r.newString(text))
				before := r.heap.MemoryStats()
				if _, err := r.Run(script); err != nil {
					t.Fatal(err)
				}
				if err := r.DrainJobs(); err != nil {
					t.Fatal(err)
				}
				if after := r.heap.MemoryStats(); after.MinorGCs+after.MajorGCs == before.MinorGCs+before.MajorGCs {
					t.Fatal("no collection was made: the test tests nothing")
				}
				if got := r.StrCopyGo(s.String()); got != text {
					t.Fatalf("the string held in a variable is %q, want %q", got, text)
				}
			}
		}()
		if r.uses != 0 || r.heap.InFrame() {
			t.Errorf("%d uses under way after the last, and a stack to read: %v", r.uses, r.heap.InFrame())
		}
	}
}

// TestCallFromGoKeepsVariables: a call of a built-in that Go makes with no frame
// running may collect, and what the caller holds in variables, as the standard
// library does while it asks for a property's getter, is found on the
// goroutine's stack then as it is while a frame runs.
func TestCallFromGoKeepsVariables(t *testing.T) {
	t.Parallel()
	for _, kind := range []heap.Stress{heap.StressMinor, heap.StressMajor} {
		r := newTestRuntime(t, Config{test: &testConfig{heapChecks: &heap.Checks{Stress: kind, Every: 1, Poison: true}}})
		if !r.heap.ScansStack() {
			t.Skip("no collection is made at such a call where the goroutine's stack is not read")
		}
		call, err := r.Run(compileForTest(t, "Object.keys"))
		if err != nil {
			t.Fatal(err)
		}
		root := r.NewHostRoot(call)
		for i := range 50 {
			text := fmt.Sprint("held in a variable ", i)
			s, o := Str(r.newString(text)), r.NewObject()
			before := r.heap.MemoryStats()
			if _, err := r.Call(call, Undefined, []Value{Obj(o)}); err != nil {
				t.Fatal(err)
			}
			if after := r.heap.MemoryStats(); after.MinorGCs+after.MajorGCs == before.MinorGCs+before.MajorGCs {
				t.Fatal("no collection was made at the call: the test tests nothing")
			}
			if got := r.StrCopyGo(s.String()); got != text {
				t.Fatalf("the string held over the call is %q, want %q", got, text)
			}
			if r.objClass(o) != ClassObject {
				t.Fatalf("the object held over the call is of class %v", r.objClass(o))
			}
		}
		runtime.KeepAlive(root)
	}
}

// TestNestedRuntimesKeepVariables: a runtime that is called by a function of
// another's, on one goroutine, finds in the stack what its own Go code holds in
// variables below the other's frames, whether a frame of its own runs there or
// only a use.
func TestNestedRuntimesKeepVariables(t *testing.T) {
	t.Parallel()
	for _, kind := range []heap.Stress{heap.StressMinor, heap.StressMajor} {
		made := func() *Runtime {
			return newTestRuntime(t, Config{test: &testConfig{heapChecks: &heap.Checks{Stress: kind, Every: 1, Poison: true}}})
		}
		a, b := made(), made()
		if !b.heap.ScansStack() {
			t.Skip("no collection is made there where the goroutine's stack is not read")
		}
		keys, err := b.Run(compileForTest(t, "Object.keys"))
		if err != nil {
			t.Fatal(err)
		}
		root := b.NewHostRoot(keys)
		define := func(r *Runtime, name string, f func() error) {
			fn := r.NewFunction(name, 0, func(*Runtime, Value, []Value) (Value, error) { return Undefined, f() })
			if err := r.SetProp(Obj(r.Global()), r.Intern(name), fn); err != nil {
				t.Fatal(err)
			}
		}
		define(a, "inner", func() error {
			_, err := b.Call(keys, Undefined, []Value{Obj(b.NewObject())})
			return err
		})
		script := compileForTest(t, "[1, 2, 3].forEach(() => { inner() })")
		n := 0
		held := func() error {
			n++
			text := fmt.Sprint("held below another runtime ", n)
			s := Str(b.newString(text))
			before := b.heap.MemoryStats()
			if _, err := a.Run(script); err != nil {
				return err
			}
			if after := b.heap.MemoryStats(); after.MinorGCs+after.MajorGCs == before.MinorGCs+before.MajorGCs {
				t.Fatal("no collection was made: the test tests nothing")
			}
			if got := b.StrCopyGo(s.String()); got != text {
				t.Fatalf("the string held in a variable is %q, want %q", got, text)
			}
			return nil
		}
		func() { // with no frame of b's
			b.BeginUse()
			defer b.EndUse()
			for range 5 {
				if err := held(); err != nil {
					t.Fatal(err)
				}
			}
		}()
		define(b, "outer", held)
		if _, err := b.Run(compileForTest(t, "[1, 2, 3, 4, 5].map(outer)")); err != nil {
			t.Fatal(err)
		}
		if n != 10 {
			t.Errorf("%d strings held, want 10", n)
		}
		runtime.KeepAlive(root)
	}
}

// TestConstructionArgumentsHeldForPrototype reads the prototype of a new.target
// by a getter and by a proxy's trap, each of which collects, while the
// arguments of the construction are in a list of Go's alone (prototypeFor).
func TestConstructionArgumentsHeldForPrototype(t *testing.T) {
	t.Parallel()
	for _, stress := range []heap.Stress{heap.StressMinor, heap.StressMajor} {
		r := newTestRuntime(t, Config{test: &testConfig{heapChecks: &heap.Checks{Stress: stress, Every: 1, Poison: true}}})
		r.defMethod(r.global, "construct", 2, func(rt *Runtime, _ Value, args []Value) (Value, error) {
			// Made on a goroutine of its own, whose stack no collection reads.
			made := make(chan []Value)
			go func() {
				made <- []Value{Str(rt.newString("argument")), Obj(rt.newArrayFrom([]Value{Str(rt.newString("element"))}))}
			}()
			return rt.constructWithTarget(args[0], <-made, args[1])
		})
		v, err := r.Run(compileForTest(t, `
			let reads = 0;
			function churn() { let a; for (let i = 0; i < 5; i++) a = ['x' + i, { i }]; reads++; return a }
			function F(a, b) { churn(); this.got = a + ':' + b[0] }
			const bound = function () {}.bind();
			Object.defineProperty(bound, 'prototype', { get() { churn(); return { from: 'getter' } } });
			const trapped = new Proxy(function () {}, { get(t, k) { churn(); return { from: 'trap' } } });
			const none = new Proxy(function () {}, { get() { churn() } });
			let all = '';
			for (let i = 0; i < 3; i++) for (const t of [bound, trapped, none]) { const o = construct(F, t); all += o.got + ',' + o.from + ';' }
			all + reads`))
		if err != nil {
			t.Fatal(err)
		}
		want := strings.Repeat("argument:element,getter;argument:element,trap;argument:element,undefined;", 3) + "18"
		if got := r.strGo(v.String()); got != want {
			t.Errorf("stress %v: %s, want %s", stress, got, want)
		}
	}
}
