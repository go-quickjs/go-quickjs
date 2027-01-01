package vm

import (
	_ "embed"
	"fmt"
	"runtime/debug"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
	"github.com/go-quickjs/go-quickjs/internal/compiler"
	"github.com/go-quickjs/go-quickjs/internal/heap"
	"github.com/go-quickjs/go-quickjs/internal/parser"
)

//go:embed testdata/oldstores.js
var oldStores string

// What a built-in writes into a storage the collector has been through is told to the
// collector, whatever the built-in: each of arrays, typed arrays, maps, sets, strings,
// JSON, Object, Reflect, iterators and promises, structuredClone, and the language's own
// ways to fill something. testdata/oldstores.js has a case for each, in which the storage is
// old and what comes into it young, or the reason there can be none; one of the realm's
// that it knows nothing of fails.
//
// Each case is asked of collections at a stroke, each of which begins with a look for a
// young object that an old one has with nobody told, and of a mark held open. Its answer is
// compared with that of a runtime in which the collections it asks for are not made.
//
// Where the process's own settings collect or mark, each is asked of those alone. Under
// QJS_GC_STRESS, which CI's jobs of marks held open and of what died left as it was set,
// a pass says nothing of stores that nobody told of, since a collection at every safepoint
// leaves hardly an element young by the time it is stored: it says that no reference to the
// dead is read. The jobs without it are those that find such a store.
//
// With -short a built-in's second case and those after it are left out, and the storages are
// half as long: each built-in is asked still, by its first.
func TestBuiltinsTellOfWhatTheyStore(t *testing.T) {
	t.Parallel()
	modes := map[string]testConfig{
		"collections at a stroke": {heapSteps: &heap.StepMode{}, heapChecks: &heap.Checks{Poison: true, VerifyHeap: true, Remembered: 1}},
		"a mark held open":        {heapSteps: &heap.StepMode{On: true, Small: true, Every: 1, Objects: 300, Hold: 3}, heapChecks: &heap.Checks{Poison: true}},
	}
	if !countsJudged() {
		modes = map[string]testConfig{"the process's settings": {}}
	}
	// What makes no collection but a runtime's ordinary ones gives the answer wanted.
	ordinary := testConfig{heapSteps: &heap.StepMode{}, heapChecks: &heap.Checks{}}
	plain, run := oldStoresIn(t, Config{test: &ordinary}, false)
	defer plain.Close()
	if left := plain.toGoString(t, run("unlisted()")); left != "" {
		t.Errorf("testdata/oldstores.js is not in step with the realm:\n%s", left)
	}
	for _, name := range strings.Split(plain.toGoString(t, run("names()")), "\n") {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			want := oldStoresCase(t, Config{test: &ordinary}, false, name)
			for mode, test := range modes {
				t.Run(mode, func(t *testing.T) {
					t.Parallel()
					if got := oldStoresCase(t, Config{test: &test}, true, name); got != want {
						t.Errorf("%s", oldStoresDiffer(got, want))
					}
				})
			}
		})
	}
}

// oldStoresProgram is testdata/oldstores.js compiled, which every case's runtimes run.
var oldStoresProgram = sync.OnceValue(func() *bytecode.Function {
	prog, err := parser.Parse(oldStores, parser.Options{})
	if err != nil {
		panic(err)
	}
	fn, err := compiler.Compile(prog, compiler.Options{Source: "oldstores.js", Text: oldStores})
	if err != nil {
		panic(err)
	}
	return fn
})

// oldStoresIn is a runtime that has testdata/oldstores.js, and what runs a script in it. Its
// minor() collects the young if collects says so, and the calls under way let it.
func oldStoresIn(t *testing.T, cfg Config, collects bool, ready ...func(*Runtime)) (*Runtime, func(src string) Value) {
	r := newTestRuntime(t, cfg)
	for _, f := range ready {
		f(r)
	}
	r.SetEvaluator(captureEvaluator)
	g := Obj(r.Global())
	for name, fn := range map[string]func(r *Runtime, _ Value, args []Value) (Value, error){
		"minor": func(r *Runtime, _ Value, _ []Value) (Value, error) {
			if collects {
				collectBelow(r, r.heap.CollectMinor)
			}
			return Undefined, nil
		},
		"structuredClone": func(r *Runtime, _ Value, args []Value) (Value, error) {
			s, err := r.Serialize(args[0], nil, nil)
			if err != nil {
				return Undefined, err
			}
			return r.Deserialize(s, nil)
		},
	} {
		if err := r.SetProp(g, r.Intern(name), r.NewFunction(name, 0, fn)); err != nil {
			t.Fatal(err)
		}
	}
	run := func(src string) Value {
		t.Helper()
		v, err := r.Run(compileForTest(t, src))
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
	if err := r.SetProp(g, r.Intern("short"), Bool(testing.Short())); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Run(oldStoresProgram()); err != nil {
		t.Fatal(err)
	}
	return r, run
}

// oldStoresCase is all there is to read of what the case has after it.
func oldStoresCase(t *testing.T, cfg Config, collects bool, name string, ready ...func(*Runtime)) string {
	debug.SetPanicOnFault(true)
	defer func() {
		// A heap's check that fails, or a read of what is no reference any more, ends
		// the case, and no other.
		if p := recover(); p != nil {
			t.Fatalf("%v", p)
		}
	}()
	r, run := oldStoresIn(t, cfg, collects, ready...)
	defer r.Close()
	run("start(" + strconv.Quote(name) + ")")
	if err := r.DrainJobs(); err != nil {
		t.Fatal(err)
	}
	return r.toGoString(t, run("finish()"))
}

func oldStoresDiffer(got, want string) string {
	i := 0
	for i < len(got) && i < len(want) && got[i] == want[i] {
		i++
	}
	part := func(s string) string { return s[max(i-40, 0):min(i+60, len(s))] }
	return fmt.Sprintf("after %d of %d bytes:\n  %s\nwant\n  %s", i, len(want), part(got), part(want))
}
