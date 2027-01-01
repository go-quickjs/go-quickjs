package vm

import (
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"unsafe"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
	"github.com/go-quickjs/go-quickjs/internal/compiler"
	"github.com/go-quickjs/go-quickjs/internal/compiler/regcomp"
	"github.com/go-quickjs/go-quickjs/internal/heap"
	"github.com/go-quickjs/go-quickjs/internal/parser"
)

// codeMeasured is what the walk counts of fn's script, which was compiled for r
// alone: what it counts less where the script is taken for a program's.
func codeMeasured(r *Runtime, fn *bytecode.Function) int64 {
	n := r.meter.walk(r)
	fn.Script.Own = false
	defer func() { fn.Script.Own = true }()
	return n - r.meter.walk(r)
}

// TestMemoryCountsCode holds that code compiled for a runtime alone is
// measured for as long as something can run it, once however many closures there
// are of it, and with its text, but for one the host gave.
func TestMemoryCountsCode(t *testing.T) {
	t.Parallel()
	const src = `var made = (function () {
	function inner(o) { for (const k in o) { try { o[k] = o.a + o.b } catch (e) { return e } } return [o, "a text of the function's"] }
	function never(o) { return { a: o.x, b: o.y, c: [1.5, 2.5, 3.5] } }
	return () => [inner, never]
})(); made()[0]({ a: 1, b: 2 })`
	r := codeRuntime(t)
	prog, err := parser.Parse(src, parser.Options{})
	if err != nil {
		t.Fatal(err)
	}
	// Frozen at once, where Go's collector would have it done meanwhile.
	fn, err := compiler.Compile(prog, compiler.Options{Source: "test", Text: src, Own: true, Uncalled: regcomp.UncalledFreeze})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.Run(fn); err != nil {
		t.Fatal(err)
	}
	r.heap.CollectMajor()
	held := codeMeasured(r, fn)
	if held < int64(len(src)) {
		t.Errorf("code of a text of %d bytes measures %d", len(src), held)
	}
	fn.Script.HostText = true
	if n := codeMeasured(r, fn); held-n != int64(len(src)) {
		t.Errorf("a text of %d bytes the host gave measures %d less than a script's", len(src), held-n)
	}
	fn.Script.HostText = false
	stressRun(t, r, `var more = []; for (let i = 0; i < 100; i++) more.push(made())`)
	if n := codeMeasured(r, fn); n != held {
		t.Errorf("code measures %d bytes with 200 closures more, %d before", n, held)
	}
	stressRun(t, r, `made = more = null`)
	if n := codeMeasured(r, fn); n != 0 {
		t.Errorf("%d bytes are measured of code that nothing can run", n)
	}
}

// TestMemoryLimitCountsCode has a script that keeps the functions it makes of
// texts meet its limit by them, called or not, and one that drops them never.
//
// The memory is measured every so many functions here (look). By itself that comes with a
// check for an interrupt, which a collection asks for, some hundred functions apart, or
// the count of the calls does, two thousand apart: as many more may be kept, by what else
// the process is doing.
func TestMemoryLimitCountsCode(t *testing.T) {
	t.Parallel()
	const limit = 2 << 20
	for _, c := range []struct {
		name, src string
		look      int
		least     [2]float64 // bytes that a function takes, of 64 bits and of 32
	}{
		{"not called", `const f = new Function("a", "return a + " + i)`, 50, [2]float64{1200, 750}},
		{"called", `const f = new Function("o", "let s = 0; for (const k in o) s += o[k].length; return s + " + i); f({})`, 50, [2]float64{2000, 1200}},
		{"long", `const f = new Function("a", "a = a * 2 + 1; if (a > 1e6) a = a.x;".repeat(100) + i); f(1)`, 5, [2]float64{14000, 11000}},
	} {
		for _, jit := range []bool{false, true} {
			if jit && !jitBuilt {
				continue
			}
			r := newTestRuntime(t, Config{MemoryLimit: limit, JIT: jit, test: &testConfig{heapChecks: &heap.Checks{}}})
			r.SetEvaluator(captureEvaluator)
			r.defMethod(r.global, "look", 0, func(r *Runtime, _ Value, _ []Value) (Value, error) {
				return Undefined, r.measureMemory(0)
			})
			stressRun(t, r, `var n = 0; for (let i = 0; i < 4000; i++) { `+c.src+`; n++ }`)
			_, err := r.Run(compileForTest(t, `n = 0; var keep = []; for (let i = 0; i < 1e5; i++) { `+c.src+`; keep.push(f); n = i; if (i % `+fmt.Sprint(c.look)+` == 0) look() }`))
			if !errors.Is(err, ErrMemoryLimit) {
				t.Fatalf("%s, JIT %v: functions kept without end: %v, want %v", c.name, jit, err, ErrMemoryLimit)
			}
			n, _ := r.GetProp(Obj(r.Global()), r.Intern("n"))
			most := limit/c.least[8/unsafe.Sizeof(uintptr(0))-1] + float64(c.look)
			if got := n.Number(); got > most || got < most/4 {
				t.Errorf("%s, JIT %v: %v functions kept at %d bytes, want %.0f at the most and a quarter of that at the least", c.name, jit, got, limit, most)
			}
		}
	}
}

// codeRuntime is a runtime that measures and collects nothing by itself.
func codeRuntime(t *testing.T) *Runtime {
	return newTestRuntime(t, Config{MemoryLimit: 1 << 30, test: &testConfig{heapChecks: &heap.Checks{}, heapSteps: &heap.StepMode{}}})
}

// TestMemoryCountsAllOfCode has the walk count, of a function that something can
// call, it and each function in it, made or not, called or not, and compiled, not
// compiled or frozen, once: by a list of them made here.
func TestMemoryCountsAllOfCode(t *testing.T) {
	t.Parallel()
	src := `var f = function (x) {
	switch (x) { case 1: return 2; case 2: return 3; case 3: return 5; case 4: return 7; case 5: return 11; case 1000: return 13; case "a": return 17; case "b": return 19 }
	function within(y) { function deeper(z) { return [x, y, z, "a text"] } return deeper }
	return function never(o) { try { return within(o.p) } catch (e) { return () => e } finally { function odd(t) { return t` + "`x`" + ` } } }
}` // a tagged template's function is not frozen with the one it is in
	for _, uncalled := range []regcomp.Uncalled{regcomp.UncalledAge, regcomp.UncalledReparse, regcomp.UncalledFreeze} {
		for _, call := range []string{"", "; f(7)", "; f(7)({p: 1})", "; f(7)({p: 1})(1)"} {
			prog, err := parser.Parse(src+call, parser.Options{})
			if err != nil {
				t.Fatal(err)
			}
			fn, err := compiler.Compile(prog, compiler.Options{Source: "test", Text: src + call, Own: true, Uncalled: uncalled})
			if err != nil {
				t.Fatal(err)
			}
			r := codeRuntime(t)
			if _, err := r.Run(fn); err != nil {
				t.Fatal(err)
			}
			r.heap.CollectMajor() // the script itself, which has run
			f, _ := r.GetProp(Obj(r.Global()), r.Intern("f"))
			var got, want int64
			var frozen, compiled int
			// Go's collector may have what was not called frozen meanwhile.
			for changed := true; changed; changed = codeMeasured(r, fn) != got {
				got = codeMeasured(r, fn)
				list := []*bytecode.Function{r.objFn(f.Object()).closure.fn}
				blocks := map[*bytecode.Block]bool{}
				want, frozen, compiled = int64(fn.Script.Kept()), 0, 0
				for at := 0; at < len(list); at++ {
					in := list[at]
					if slices.Contains(list[:at], in) {
						continue
					}
					want += int64(in.Kept())
					if c := (*regCode)(atomic.LoadPointer(&in.VMCode)); c != nil {
						want += c.size()
						compiled++
					}
					if b := in.Block(); b != nil {
						frozen++
						if !blocks[b] {
							blocks[b] = true
							want += int64(b.Bytes)
							list = append(list, b.Kept...)
						}
					}
					in.EachKept(func(x *bytecode.Function) { list = append(list, x) })
				}
			}
			if got != want {
				t.Errorf("uncalled %d%s: code measures %d bytes, want %d", uncalled, call, got, want)
			}
			t.Logf("uncalled %d%s: %d bytes, %d functions compiled, %d frozen", uncalled, call, want, compiled, frozen)
		}
	}
}

// TestRegCodeSize holds regCode.size to what the code takes by its fields.
func TestRegCodeSize(t *testing.T) {
	t.Parallel()
	r := codeRuntime(t)
	fn := compileForTest(t, `var f = function (x, o) {
	switch (x) { case 1: return 2; case 2: return 3; case 3: return 5; case 4: return 7; case 5: return 11; case 1000: return 13 }
	switch (o) { case "a": return 17; case "bc": return 19; case "de": return 20; case "a longer one": return 21 }
	switch (o) { case 1.5: return 1; case "x": return 2; case null: return 3; case -0.5: return 4; case 7: return 5 }
}, g = function (a) { return a * 2 + 1 }, h = function (a, b) { this.a = a; this.b = b }, k = function () { return h.apply(this, arguments) },
	l = function (re, s) { let m, n = 0; while ((m = re.exec(s)) !== null) n += m[0].length; return n }
f(1); f(9, "z"); g(1); new h(1, 2); new k(1, 2); l(/a/g, "aba")`)
	if _, err := r.Run(fn); err != nil {
		t.Fatal(err)
	}
	most := int64(0)
	fn.EachKept(func(in *bytecode.Function) {
		c := (*regCode)(atomic.LoadPointer(&in.VMCode))
		if c == nil {
			t.Fatalf("%s has not run", in.Name)
		}
		seen := map[unsafe.Pointer]bool{}
		var parts func(v reflect.Value) int64
		parts = func(v reflect.Value) (n int64) {
			switch v.Kind() {
			case reflect.Struct:
				for i := range v.NumField() {
					n += parts(v.Field(i))
				}
			case reflect.Array:
				for i := range v.Len() {
					n += parts(v.Index(i))
				}
			case reflect.Slice:
				// siteName and what else is of the register code itself is that's.
				if v.Cap() == 0 || seen[v.UnsafePointer()] || v.UnsafePointer() == unsafe.Pointer(unsafe.SliceData(c.rc.SiteName)) {
					return 0
				}
				seen[v.UnsafePointer()] = true
				n = int64(v.Cap()) * int64(v.Type().Elem().Size())
				for i := range v.Len() {
					n += parts(v.Index(i))
				}
			case reflect.Pointer:
				if v.IsNil() || seen[v.UnsafePointer()] || v.Type() == reflect.TypeFor[*bytecode.RegCode]() || v.Type() == reflect.TypeFor[*bytecode.Function]() {
					return 0
				}
				seen[v.UnsafePointer()] = true
				n = int64(v.Type().Elem().Size()) + parts(v.Elem())
			case reflect.Map: // of a switch's numbers
				n = int64(v.Len()) * 32
			}
			return n
		}
		if got, want := c.size(), parts(reflect.ValueOf(c)); got != want {
			t.Errorf("%s: %d bytes, want %d", in.Name, got, want)
		} else {
			most = max(most, got)
		}
	})
	t.Logf("%d bytes at the most", most)
}

// TestMemoryCountsWhatRunsCode holds that of a program, whose code is not the
// script's, what the runtime makes to run it is counted: a template of each
// function and the caches of its sites.
func TestMemoryCountsWhatRunsCode(t *testing.T) {
	t.Parallel()
	const n = 200
	list := func(f func(i int) string) string {
		var b strings.Builder
		for i := range n {
			b.WriteString(f(i))
		}
		return b.String()
	}
	for _, c := range []struct {
		name, src, then string
		each            uintptr // the bytes of one, at the least; two and a half times that at the most, for names
	}{
		{"properties", "function f(o) { return " + list(func(i int) string { return fmt.Sprintf("o.p%d +", i) }) + " 1 }", "f({})", unsafe.Sizeof(propCache{}) + 8},
		{"calls", "function f(g) { " + list(func(i int) string { return fmt.Sprintf("g(%d);", i) }) + " }", "f(() => 1)", unsafe.Sizeof(regCallCache{})},
		{"layouts at one site", "function f(o) { " + list(func(i int) string { return fmt.Sprintf("o.p + %d;", i) }) + " }", "f({p: 1}); f({a: 1, p: 1}); f({b: 1, p: 1})", unsafe.Sizeof(propCache{}) + 8 + unsafe.Sizeof(propPoly{}) - unsafe.Sizeof(propPoly{}.seen)},
	} {
		r := codeRuntime(t)
		stressRun(t, r, c.src)
		at := r.meter.walk(r)
		stressRun(t, r, c.then)
		r.heap.CollectMajor()
		got := r.meter.walk(r) - at
		t.Logf("%s: %d bytes", c.name, got)
		if least := int64(n * c.each); got < least || got > least*5/2 {
			t.Errorf("%s: %d bytes more once it has run, want %d to %d", c.name, got, least, least*5/2)
		}
	}
	// As many functions, of a template each and all of one.
	r := codeRuntime(t)
	stressRun(t, r, "function each() { return ["+list(func(int) string { return "a => a," })+"] } function one() { const l = []; for (let i = 0; i < 200; i++) l.push(a => a); return l }")
	at := r.meter.walk(r)
	stressRun(t, r, "var kept = one()")
	of := r.meter.walk(r) - at
	stressRun(t, r, "kept = null; kept = each()")
	// And of each the data that its function's objects share.
	each := templateBytes + int(unsafe.Sizeof(*closureCode{}.sharedFn)+unsafe.Sizeof(heap.ExternSlot{}))
	if got, want := r.meter.walk(r)-at-of, int64((n-1)*each); got < want*19/20 || got > want*21/20 {
		t.Errorf("200 templates measure %d bytes more than one, want %d", got, want)
	}
}

// TestMemoryCountsNoDroppedCode has functions made of texts and dropped measure
// next to nothing before anything has collected them, and the syntax trees of
// those that are kept go before a script is held to be over its limit.
func TestMemoryCountsNoDroppedCode(t *testing.T) {
	t.Parallel()
	const n = 300
	body := strings.Repeat("a = a * 2 + 1; ", 100) + "a = a.x || [].concat(a); "
	for _, call := range []string{"", "(1)"} {
		r := codeRuntime(t)
		r.SetEvaluator(captureEvaluator)
		stressRun(t, r, `var body = "`+body+`"; new Function("a", body + "return 0")`+call)
		// A cycle of Go's, which another test may bring about, has the heap
		// collected as a script begins: a turn that it is not in says more.
		for turn, collected := 0, true; collected && turn < 10; turn++ {
			at, majors := r.meter.walk(r), r.heap.MemoryStats().MajorGCs
			stressRun(t, r, fmt.Sprintf(`for (let i = 0; i < %d; i++) new Function("a", body + "return " + i)%s`, n, call))
			if got := r.meter.walk(r) - at; got > n*200 {
				t.Errorf("call %q: %d bytes measured of %d functions that were dropped", call, got, n)
			}
			collected = r.heap.MemoryStats().MajorGCs != majors
		}
	}
	// Go's collector may let go of the trees meanwhile, and a cycle of its have
	// the heap collected, which does too.
	for range 10 {
		r := codeRuntime(t)
		r.SetEvaluator(captureEvaluator)
		stressRun(t, r, fmt.Sprintf(`var body = "%s", kept = []; for (let i = 0; i < %d; i++) kept.push(new Function("a", body + "return () => { const b = () => a + " + i + "; return b }"))`, body, n))
		trees := func() (sum int64) {
			for _, rec := range r.evalTrees {
				sum += int64(rec.cl.fn.Reg.EvalAST())
			}
			return sum
		}
		was := trees()
		with := r.meter.walk(r)
		if was < n*1000 || trees() != was {
			continue
		}
		var fns []*bytecode.Function
		var add func(fn *bytecode.Function)
		add = func(fn *bytecode.Function) { fns = append(fns, fn); fn.EachKept(add) }
		for _, rec := range r.evalTrees {
			add(rec.cl.fn)
		}
		if !r.cachesLetGo() {
			t.Error("nothing to let go of where functions were not called")
		}
		// A cycle of Go's lets go of the same trees by their age, on a goroutine of
		// Go's: the function it is at then is passed by, and is waited for here.
		for _, fn := range fns {
			fn.Reg.HoldWaiting(fn.Reg.Body(), func() {})
		}
		if without := r.meter.walk(r); with-without != was {
			t.Errorf("the trees of functions not called measure %d bytes, want %d, of %d in all", with-without, was, with)
		}
		return
	}
	t.Log("the trees went before they were measured, each time")
}
