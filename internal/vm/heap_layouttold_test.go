package vm

import (
	"fmt"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/heap"
)

// layoutStore gives an old object another layout, with a value that is no
// reference: what a mark made in steps has to hear of, and a minor collection
// has no use for.
type layoutStore struct {
	name string
	// made makes the global o and what gives it a layout, warm runs the store
	// until its site has what it caches, and store makes it once more, of o
	// where old(), which it calls, has o old.
	made, warm, store string
	// byGo names the tiers whose store Go makes: native code's tells the
	// barrier through the function of its own.
	byGo []string
}

// Each o is made once its maker's objects have the room they come to need: one
// with none is given it by Go, which then makes the store. Each step has a
// loop: one with none Go would run itself, at a call whose site is new.
var layoutStores = []layoutStore{
	{name: "addition", made: `var o; function make() { return {p: 0} } function step(x) { for (let i = 0; i < 2; i++) if (i) x.q = 1 }`,
		warm: `step(make())`, store: `o = make(); old(); step(o)`},
	{name: "addition to a table apart", made: `var o; function make() { var x = {}; for (let i = 0; i < 6; i++) x["p" + i] = 0; return x } function step(x) { for (let i = 0; i < 2; i++) if (i) x.q = 1 }`,
		warm: `step(make())`, store: `o = make(); old(); step(o)`},
	{name: "addition to layouts of many kinds", made: `var o; function make(i) { var x = {p: 0}; x["a" + i % 10] = 0; return x } function step(x) { for (let i = 0; i < 2; i++) if (i) x.q = 1 }`,
		warm: `step(make(i))`, store: `o = make(3); old(); step(o)`},
	{name: "initializer", made: `var o; class A { constructor(x) { return x } } class C extends A { constructor(x) { super(x); this.q = 1; this.r = 2 } } function make() { return {p: 0} } function step(x) { for (let i = 0; i < 2; i++) if (i) new C(x) }`,
		warm: `step(make())`, store: `o = make(); old(); step(o)`},
	{name: "computed key", made: `var o, k = "q"; function step() { let made; for (let i = 0; i < 2; i++) if (i) made = {p: 0, [k + 1]: old(), [k]: 1}; return made }`,
		warm: `step()`, store: `o = step()`, byGo: []string{"native handlers", "baseline"}},
	{name: "spread", made: `var o, first = {o: 1}, from = {q: 1, r: 2}; function step() { let made; for (let i = 0; i < 2; i++) if (i) made = {...first, p: 0, ...(old(), from)}; return made }`,
		warm: `step()`, store: `o = step()`, byGo: []string{"native handlers", "baseline"}},
	{name: "literal's field", made: `var o, first = {o: 1}; function step() { let made; for (let i = 0; i < 2; i++) if (i) made = {...first, p: old(), q: 1, r: 2}; return made }`,
		warm: `step()`, store: `o = step()`, byGo: []string{"native handlers", "baseline"}},
	{name: "deletion", made: `var o = {p: 0, q: 1}; function step(x) { delete x.q }`,
		warm: `step({p: 0, q: 1})`, store: `old(); step(o)`, byGo: []string{"all"}},
	{name: "prototype", made: `var o = {p: 0}, up = {}; function step(x) { Object.setPrototypeOf(x, up) }`,
		warm: `step({p: 0})`, store: `old(); step(o)`, byGo: []string{"all"}},
}

// run makes the store in r and fails t unless the look before a minor collection
// (heap's Unremembered) finds o's new layout where the barrier is lost, and
// nothing where it is not. by is the function of Go's that the tier's native
// code tells a barrier through.
func (p *layoutStore) run(t *testing.T, r *Runtime, tier, by string, lost bool) {
	t.Helper()
	due := false
	var through []string
	told := func(owner heap.Ref) heap.Ref {
		pcs := make([]uintptr, 8)
		frames := runtime.CallersFrames(pcs[:runtime.Callers(2, pcs)])
		for {
			f, more := frames.Next()
			for _, name := range plantedByNative {
				if strings.HasSuffix(f.Function, name) && !slices.Contains(through, name) {
					through = append(through, name)
				}
			}
			if !more {
				break
			}
		}
		if lost {
			return heap.RefNull
		}
		return owner
	}
	r.objSetOwnRaw(r.global, r.atoms.intern("old"), Obj(r.newNativeFunc("old", 0, func(r *Runtime, _ Value, _ []Value) (Value, error) {
		if due {
			due = false
			collectBelow(r, r.heap.CollectMinor)
			if l := r.heap.Unremembered(); len(l) != 0 {
				t.Errorf("before the store: %q", l)
			}
			r.heap.MisTell(told)
		}
		return Int(0), nil
	})), propDefault)
	goes := lost || by == "" || slices.Contains(p.byGo, "all") || slices.Contains(p.byGo, tier)
	stressRun(t, r, p.made)
	// Code that leaves at what it meets first here is made again of it.
	for round := 0; round == 0 || round < 4 && !t.Failed() && !goes && !slices.Contains(through, by); round++ {
		p.once(t, r, &due, lost)
	}
	if !goes && !slices.Contains(through, by) {
		t.Errorf("the barrier was told through %q, want %q: the store is not the native code's", through, by)
	}
}

// once makes the store, its site warm, and looks.
func (p *layoutStore) once(t *testing.T, r *Runtime, due *bool, lost bool) {
	t.Helper()
	stressRun(t, r, `(function () { for (let i = 0; i < 3000; i++) { `+p.warm+` } })()`)
	*due = true
	stressRun(t, r, p.store)
	if *due {
		t.Fatal("old() was not called")
	}
	o := heap.Ref(globalObject(r, "o"))
	if h := r.heap.Header(o); h.Color() == heap.ColorYoung {
		t.Fatal("o is young: the store shows nothing")
	}
	found := r.heap.Unremembered()
	if r.heap.MisTell(nil); lost {
		r.heap.EndCollections()
	}
	want := fmt.Sprintf("the old object %#x ", o)
	named := slices.ContainsFunc(found, func(s string) bool {
		return strings.Contains(s, want) && strings.Contains(s, "of table 0 since the last collection")
	})
	if named != lost || !lost && len(found) != 0 {
		t.Errorf("found %q, want o's layout to be found: %v", found, lost)
	}
}

// TestLayoutsAreTold: whatever gives an old object another layout tells the
// barrier of the object, though the value it stores be a number: Go's handlers
// and the native ones.
func TestLayoutsAreTold(t *testing.T) {
	t.Parallel()
	for _, native := range []bool{false, true} {
		tier, by := "Go's handlers", ""
		if native {
			if !newTestRuntime(t, Config{}.withNative(true)).runNative {
				continue
			}
			tier, by = "native handlers", "vm.nativeRememberObjGo"
		}
		for _, p := range layoutStores {
			for _, lost := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s, %s, lost %v", tier, p.name, lost), func(t *testing.T) {
					t.Parallel()
					cfg := Config{test: &testConfig{heapChecks: &heap.Checks{Remembered: 1}}}.withNative(native)
					p.run(t, newTestRuntime(t, cfg), tier, by, lost)
				})
			}
		}
	}
}

// A dictionary (whose deleted key leaves an atom that is never freed, of which
// nothing is told), and a function given its length back, are given a key in place,
// a module its importers, a program's literals their layouts: each tells of the
// record.
func TestNamesAreTold(t *testing.T) {
	t.Parallel()
	for name, c := range map[string][2]string{
		"dictionary": {`var o = {}; for (let i = 0; i < 2000; i++) o["k" + i] = i; delete o.k3`, `o.aNameOfNoOther = 1`},
		"prototype":  {`class C { m() {} } var o = C.prototype; new C().m()`, `o.aNameOfNoOther = 1`},
		"function":   {`var o = function (a) {}; o.p = 1`, `o.length; Object.defineProperty(o, "length", {value: 3}); o.aNameOfNoOther = 1`},
		"groups":     {`var re = /(?<aNameOfNoOther>.)/`, `var m = re.exec("a").groups.aNameOfNoOther`},
		"literal":    {`var o = 1`, `(function () { return [{aNameOfNoOther: 1}, {}, {andASecond: 2}] })()`},
		"deleted":    {`var o = {}; for (let i = 0; i < 2000; i++) o["k" + i] = i`, `delete o.k7`},
		"class":      {`class C { constructor() { this.p = 1 } } var F = function () { this.p = 1 }`, `new C(); new F()`},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newTestRuntime(t, Config{test: &testConfig{heapChecks: &heap.Checks{Remembered: 1}}})
			stressRun(t, r, c[0])
			r.heap.CollectMinor()
			stressRun(t, r, c[1])
			if l := r.heap.Unremembered(); len(l) != 0 {
				t.Errorf("not told of: %q", l)
			}
		})
	}
}

// The realm keeps the template a program ran from, for its next run: told of
// where it is kept, and where the next run makes it the table's to hold.
func TestProgramsTemplatesAreTold(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{test: &testConfig{heapChecks: &heap.Checks{Remembered: 1}}})
	fn := compileForTest(t, `[{a: 1}, {}].length`)
	for i := range 4 {
		if _, err := RunProgram[struct{}](r, fn); err != nil {
			t.Fatal(err)
		}
		if l := r.heap.Unremembered(); len(l) != 0 {
			t.Fatalf("after run %d, not told of: %q", i, l)
		}
		r.heap.CollectMinor()
	}
}

// A layout may be given its number after what holds it was given it, with
// nothing written to the holder, which is old by then: the root of a literal
// that a program's first runs do not come to, as a later one does; and a
// constructor's, where a collection comes before the first object made of it,
// had it no number from the start.
func TestLateNumbersAreTold(t *testing.T) {
	t.Parallel()
	look := func(t *testing.T, r *Runtime, when string) {
		t.Helper()
		if l := r.heap.Unremembered(); len(l) != 0 {
			t.Fatalf("%s, not told of: %q", when, l)
		}
	}
	t.Run("literal", func(t *testing.T) {
		t.Parallel()
		r := newTestRuntime(t, Config{test: &testConfig{heapChecks: &heap.Checks{Remembered: 1}}})
		if _, err := r.Run(compileForTest(t, `var n = 0`)); err != nil {
			t.Fatal(err)
		}
		fn := compileForTest(t, `
			var o = 0; n++;
			if (n === 3) o = {late: 1, r: n};
			if (n === 5) o = {};
			typeof o`)
		for i := range 6 {
			r.heap.CollectMinor()
			if _, err := RunProgram[struct{}](r, fn); err != nil {
				t.Fatal(err)
			}
			look(t, r, fmt.Sprintf("after run %d", i+1))
		}
	})
	t.Run("constructor", func(t *testing.T) {
		t.Parallel()
		r := newTestRuntime(t, Config{test: &testConfig{heapChecks: &heap.Checks{Remembered: 1}}})
		v, err := r.Run(compileForTest(t, `function P(a) { this.a = a } var proto = P.prototype; P`))
		if err != nil {
			t.Fatal(err)
		}
		keepValue(t, r, v)
		r.heap.CollectMinor()
		p, _ := r.GetProp(v, r.Intern("prototype"))
		root := r.shapes.ctorRoot(v.Object(), r.objFn(v.Object()), p.Object())
		if root == nil {
			t.Fatal("the constructor has no root")
		}
		look(t, r, "given its root")
		r.heap.CollectMinor()
		r.layoutNumber(root)
		look(t, r, "the root numbered")
	})
}
