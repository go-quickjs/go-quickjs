package vm

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/heap"
)

// plantedStore is a store of a new object into something old, whose barrier a
// test takes away.
type plantedStore struct {
	name string
	// made makes what is stored into, warm runs the store until its site has
	// what it caches, and store makes it once more.
	made, warm, store string
	// owner is the global that is stored into, and in what the check says of
	// the place: in's alone where it is no object with a name.
	owner, in string
	// by is a function of Go's that the store's barrier is told through, of
	// native code or of the tier: "" for Go's own store, which none is of.
	by string
}

// plantedByNative are the functions native code tells a barrier through.
var plantedByNative = []string{"vm.nativeRememberObjGo", "vm.nativeElemBarrierGo", "vm.jitRememberObjGo", "vm.jitElemBarrierGo"}

// run has r make the store with its barrier lost, or told of another object,
// and fails t where the heap's check (heap's Unremembered) does not name it --
// although the object may still be on the goroutine's stack, or in a register's
// slot, for a collection to find.
func (p *plantedStore) run(t *testing.T, r *Runtime, another bool) {
	t.Helper()
	stressRun(t, r, `var other = {}; `+p.made)
	stressRun(t, r, `(function () { for (let i = 0; i < 2000; i++) { `+p.warm+` } })()`)
	r.heap.CollectMinor()
	if l := r.heap.Unremembered(); len(l) != 0 {
		t.Fatalf("before the fault: %q", l)
	}
	global := func(name string) heap.Ref {
		return heap.Ref(r.objGetOwn(r.global, r.atoms.intern(name)).value().Object())
	}
	other := global("other")
	var by, all []string
	told := func(heap.Ref) heap.Ref {
		pcs := make([]uintptr, 8)
		frames := runtime.CallersFrames(pcs[:runtime.Callers(2, pcs)])
		for {
			f, more := frames.Next()
			all = append(all, f.Function)
			for _, name := range plantedByNative {
				if strings.HasSuffix(f.Function, name) && !slices.Contains(by, name) {
					by = append(by, name)
				}
			}
			if !more {
				break
			}
		}
		if another {
			return other
		}
		return heap.RefNull
	}
	r.heap.MisTell(told)
	stressRun(t, r, p.store)
	found := r.heap.Unremembered()
	// What the collection would free is alive.
	r.heap.EndCollections()
	want := p.in
	if p.owner != "" {
		want = fmt.Sprintf("the old object %#x ", global(p.owner))
	}
	if !slices.ContainsFunc(found, func(s string) bool { return strings.Contains(s, want) && strings.Contains(s, p.in) }) {
		t.Errorf("found %q, want one with %q and %q", found, want, p.in)
	}
	if p.by != "" && !slices.Contains(by, p.by) || p.by == "" && len(by) != 0 {
		t.Errorf("barriers were told through %q, want %q; by %q", by, p.by, all)
	}
}

// plantedStores are the stores that both the interpreter's native handlers
// and each tier of the JIT make themselves, in a function with a loop: one with
// none Go would run itself, at a call whose site is new.
func plantedStores(object, elem string) []plantedStore {
	return []plantedStore{
		{name: "property", made: `var o = {p: 0}; function step(v) { for (let i = 0; i < 2; i++) o.p = v }`,
			warm: `step(i % 3 ? i : other)`, store: `step({})`, owner: "o", in: "in it,", by: object},
		{name: "property of a table", made: `var o = {}; for (let i = 0; i < 40; i++) o["p" + i] = 0; function step(v) { for (let i = 0; i < 2; i++) o.p30 = v }`,
			warm: `step(i % 3 ? i : other)`, store: `step({})`, owner: "o", in: "in property slot 30 of its table", by: object},
		{name: "element", made: `var o = [0, 0, 0, 0]; function step(v) { for (let i = 0; i < 2; i++) o[2] = v }`,
			warm: `step(i % 3 ? i : other)`, store: `step({})`, in: "in slot 2,", by: object},
		{name: "element of many", made: `var o = Array(1000).fill(0); function step(v) { for (let i = 0; i < 2; i++) o[700] = v }`,
			warm: `step(i % 3 ? i : other)`, store: `step({})`, in: "in slot 700,", by: elem},
		{name: "captured variable", made: `var step = (function () { let c; return function (v) { for (let i = 0; i < 2; i++) c = v } })()`,
			warm: `step(i % 3 ? i : other)`, store: `step({})`, in: fmt.Sprintf("(kind %d,", heap.KindCell), by: object},
	}
}

// The heap's check of what is remembered (heap.Checks' Remembered) finds a
// store of each kind that told no barrier, or told of another object: a native
// handler's, one Go makes, into a payload, into a record, and of many values
// at once. (What a slice or a concat makes is new, and has no barrier to tell.)
func TestPlantedStoresAreFound(t *testing.T) {
	t.Parallel()
	stores := []plantedStore{
		{name: "property Go writes", made: `var o = {p: 0}`, warm: `Reflect.set(o, "p", i)`, store: `Reflect.set(o, "p", {})`, owner: "o", in: "in it,"},
		{name: "payload", made: `var done, o = new Promise(function (f) { done = f })`, store: `done({})`, owner: "o", in: "in its *vm.promiseData's field"},
		{name: "map", made: `var o = new Map(); for (let i = 0; i < 40; i++) o.set(i, 0)`, store: `o.set(3, {})`, in: "in slot "},
		{name: "record", made: `var o = {aKeyOfNoOther: 1, andASecond: 2}`, store: `(function () { for (var k in o); })()`, in: "of table 0 (*vm.shapeRecord), which is not touched"},
		{name: "growth", made: `var o = [1, 2]`, store: `for (let i = 0; i < 100; i++) o.push({})`, owner: "o", in: "in it,"},
		{name: "splice", made: `var o = Array(50).fill(0)`, store: `o.splice(10, 3, {}, {}, {})`, in: "in slot 10,"},
		{name: "fill", made: `var o = Array(2000).fill(0)`, store: `o.fill({}, 1200, 1300)`, in: "in slot 1200,"},
	}
	if newTestRuntime(t, Config{}).runNative {
		for _, p := range plantedStores("vm.nativeRememberObjGo", "vm.nativeElemBarrierGo") {
			p.name = "native handler's " + p.name
			stores = append(stores, p)
		}
	}
	for _, p := range stores {
		for _, another := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, another told of %v", p.name, another), func(t *testing.T) {
				t.Parallel()
				r := newTestRuntime(t, Config{test: &testConfig{heapChecks: &heap.Checks{Remembered: 1}}})
				p.run(t, r, another)
			})
		}
	}
}

// A function's captures lie in it, and nothing writes one into a function that
// is made: a store to what it captured is one into the cell (plantedStores'
// captured variable). The look sees one there all the same, and an arrow's
// this or what a function of Go's captured, given to an old function with no
// barrier told.
func TestCapturesAreLookedAt(t *testing.T) {
	t.Parallel()
	for _, told := range []bool{false, true} {
		for name, give := range map[string]func(r *Runtime, f, from Object){
			"cell": func(r *Runtime, f, from Object) {
				if told {
					r.heap.ObjectBarrier(heap.Ref(f))
				}
				r.captures(f)[0] = r.captures(from)[0]
			},
			"arrow's this": func(r *Runtime, f, from Object) {
				if this := *r.heap.FuncArrowThis(heap.Ref(from)); told {
					r.heap.SetFuncArrowThis(heap.Ref(f), this)
				} else {
					*r.heap.FuncArrowThis(heap.Ref(f)) = this
				}
			},
			"value of Go's": func(r *Runtime, f, from Object) {
				if told {
					r.heap.ObjectBarrier(heap.Ref(f))
				}
				r.heap.FuncValues(heap.Ref(f))[1] = heap.ObjectValue(heap.Ref(from))
			},
		} {
			t.Run(fmt.Sprintf("%s, told %v", name, told), func(t *testing.T) {
				t.Parallel()
				r := newTestRuntime(t, Config{test: &testConfig{heapChecks: &heap.Checks{Remembered: 1}}})
				if strings.HasPrefix(name, "value") {
					r.objSetOwnRaw(r.global, r.atoms.intern("f"), Obj(r.newNativeFuncWith("", 0, nil, Null, Null)), propDefault)
				}
				stressRun(t, r, `function make(v) { return () => { v++; return this } } var f = f || make.call({}, 1)`)
				r.heap.CollectMinor()
				stressRun(t, r, `var g = make.call({}, 2)`)
				f, g := globalObject(r, "f"), globalObject(r, "g")
				give(r, f, g)
				found := r.heap.Unremembered()
				r.heap.EndCollections()
				if want := fmt.Sprintf("the old object %#x ", f); told && len(found) != 0 ||
					!told && (len(found) != 1 || !strings.Contains(found[0], want)) {
					t.Errorf("found %q, want f, %s, where it is not told", found, want)
				}
			})
		}
	}
}

// What one object's payload leads to through another's is told of by the
// other's barrier: a promise that an async generator waits for, given a further
// request, and an iterator of a Map that grows.
func TestPayloadsOfOthersAreTheirs(t *testing.T) {
	t.Parallel()
	for name, c := range map[string][2]string{
		"generator": {`var release, it = (async function* () { await new Promise(r => release = r) })(); it.next()`, `it.next()`},
		"map":       {`var m = new Map([[1, 1]]), it = m.entries(); it.next()`, `for (let i = 0; i < 100; i++) m.set({}, {})`},
		"set":       {`var m = new Set([1]), it = m.values(); it.next()`, `for (let i = 0; i < 100; i++) m.add({})`},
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

// A layout of no tree -- that of a match's groups, which the matches of one
// regular expression share -- tells of the names it is given as one of a tree
// does.
func TestLooseLayoutTellsOfItsNames(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{test: &testConfig{heapChecks: &heap.Checks{Remembered: 1}}})
	stressRun(t, r, `var re = /(?<aNameOfNoOther>.)(?<andASecond>.)/, m = re.exec("ab"); m = re.exec("cd")`)
	s := r.objShape(r.objGetOwn(globalObject(r, "m"), r.atoms.intern("groups")).value().Object())
	if s == nil || !s.loose || s.unique || s.recordID == 0 {
		t.Fatalf("the groups' layout is not a shared one of no tree: %+v", s)
	}
	r.heap.CollectMinor()
	stressRun(t, r, `var names = Object.keys(m.groups).join()`)
	if s.side == nil || s.side.forIn == nil {
		t.Fatal("the layout has not kept its names")
	}
	if l := r.heap.Unremembered(); len(l) != 0 {
		t.Errorf("not told of: %q", l)
	}
}

// An old layout that changes in place tells no barrier of a new symbol it has as
// a key: a minor collection visits those of all atoms.
func TestLayoutKeysNeedNoBarrier(t *testing.T) {
	t.Parallel()
	for name, made := range map[string]string{
		"prototype":   `class C { m() {} } var o = C.prototype; new C().m()`,
		"typed array": `var o = new Uint8Array(1); o.p = 1`,
		"groups":      `var o = /(?<aNameOfNoOther>.)/.exec("a").groups; delete o.aNameOfNoOther; o.p = 1`,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newTestRuntime(t, Config{test: &testConfig{heapChecks: &heap.Checks{Remembered: 1, Poison: true}}})
			stressRun(t, r, made)
			r.heap.CollectMinor()
			stressRun(t, r, `(function () { o[Symbol("a key")] = 1 })()`)
			if l := r.heap.Unremembered(); len(l) != 0 {
				t.Errorf("not told of: %q", l)
			}
			r.heap.CollectMinor()
			stressRun(t, r, `for (let i = 0; i < 100; i++) Symbol(i)`)
			r.heap.CollectMinor()
			if got := stressRun(t, r, `Object.getOwnPropertySymbols(o).map(String).join() + o[Object.getOwnPropertySymbols(o)[0]]`); got != "Symbol(a key)1" {
				t.Errorf("the key is %q", got)
			}
		})
	}
}

// The state of a built-in's await is one object's at a time: one that awaits
// again has another object hold it, which alone is told of what it is given.
func TestAwaitStateHasOneHolder(t *testing.T) {
	t.Parallel()
	for name, src := range map[string]string{
		"disposal": `var out, s = new AsyncDisposableStack();
			for (let i = 0; i < 4; i++) s.defer(async () => { collect(); throw {i} });
			s.disposeAsync().catch(e => { for (out = ""; e.suppressed; e = e.suppressed) out += e.error.i; out += e.i })`,
		"fromAsync": `var out;
			Array.fromAsync([0, 1, 2, 3], async i => { collect(); return {i} }).then(a => { out = a.map(o => o.i).reverse().join("") })`,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newTestRuntime(t, Config{test: &testConfig{heapChecks: &heap.Checks{Remembered: 1}}})
			collectToldForTest(t, r)
			stressRun(t, r, src)
			if err := r.runMicrotasks(); err != nil {
				t.Fatal(err)
			}
			if l := r.heap.Unremembered(); len(l) != 0 {
				t.Errorf("not told of: %q", l)
			}
			if got := stressRun(t, r, "out"); got != map[string]string{"disposal": "0123", "fromAsync": "3210"}[name] {
				t.Errorf("got %q", got)
			}
		})
	}
}

// collectToldForTest gives r's scripts collect(), a minor collection before
// which every old object that has been given a young one must have been told of,
// whether or not something else keeps that alive. r's heap has the check
// (heap.Checks.Remembered).
func collectToldForTest(t *testing.T, r *Runtime) {
	r.objSetOwnRaw(r.global, r.atoms.intern("collect"), Obj(r.newNativeFunc("collect", 0, func(r *Runtime, _ Value, _ []Value) (Value, error) {
		if l := r.heap.Unremembered(); len(l) != 0 {
			t.Errorf("not told of: %q", l)
		}
		collectBelow(r, r.heap.CollectMinor)
		return Undefined, nil
	})), propDefault)
}

// An old scope of await using tells of the errors its disposal comes to have:
// what its block threw, what a disposer throws, and what the promise of one is
// rejected with. Until the disposal's end nothing else need hold them.
func TestUsingDisposalTellsOfErrors(t *testing.T) {
	t.Parallel()
	const src = `
		async function one(kind) {
			await using last = { async [Symbol.asyncDispose]() { await 0; collect() } };
			await using bad = kind === "throws" ? { [Symbol.asyncDispose]() { throw new Error("t") } } :
				kind === "rejects" ? { async [Symbol.asyncDispose]() { await 0; throw new Error("r") } } : null;
			await using first = { async [Symbol.asyncDispose]() { await 0; collect() } };
			collect();
			if (kind === "body") throw new Error("b");
		}
		var out = "";
		async function many(kind, n) {
			for (let i = 0; i < n; i++) try { await one(kind) } catch (e) { if (!out.endsWith(e.message)) out += e.message }
		}`
	for kind, want := range map[string]string{"body": "b", "throws": "t", "rejects": "r"} {
		for _, jit := range []bool{false, true} {
			if jit && !jitBuilt {
				continue
			}
			t.Run(fmt.Sprintf("%s/jit=%v", kind, jit), func(t *testing.T) {
				t.Parallel()
				r := newTestRuntime(t, Config{JIT: jit, test: &testConfig{heapChecks: &heap.Checks{Remembered: 1, Poison: true}}})
				collectToldForTest(t, r)
				stressRun(t, r, src+fmt.Sprintf("; many(%q, 50); 0", kind)+`+""`)
				if err := r.runMicrotasks(); err != nil {
					t.Fatal(err)
				}
				if got := stressRun(t, r, "out"); got != want {
					t.Errorf("caught %q, want %q", got, want)
				}
			})
		}
	}
}

// A store that is lost ends the test program with a line and a code of its own
// even where the test it is found in recovers the panic, and passes
// (lanetest.Report): a lane goes by these.
func TestLostStoreCannotBeHidden(t *testing.T) {
	t.Parallel()
	if os.Getenv("QUICKJS_TEST_LOST_STORE") != "" {
		r := newTestRuntime(t, Config{test: &testConfig{heapChecks: &heap.Checks{Remembered: 1}}})
		stressRun(t, r, `var o = {p: 0}`)
		r.heap.CollectMinor()
		r.heap.MisTell(func(heap.Ref) heap.Ref { return heap.RefNull })
		stressRun(t, r, `o.p = {}`)
		func() {
			defer func() { recover() }()
			r.heap.CollectMinor()
		}()
		r.heap.EndCollections()
		return
	}
	verdicts := filepath.Join(t.TempDir(), "verdicts")
	cmd := exec.Command(os.Args[0], "-test.run=^TestLostStoreCannotBeHidden$", "-test.v")
	cmd.Env = append(os.Environ(), "QUICKJS_TEST_LOST_STORE=1", "QJS_TEST_VERDICTS="+verdicts, "QJS_GC_STRESS=")
	out, _ := cmd.CombinedOutput()
	if !strings.Contains(string(out), "--- PASS: TestLostStoreCannotBeHidden") {
		t.Fatalf("the test with the fault did not pass, so that nothing is shown:\n%s", out)
	}
	if code := cmd.ProcessState.ExitCode(); code != 66 {
		t.Errorf("the program ended with %d, want 66:\n%s", code, out)
	}
	line, _ := os.ReadFile(verdicts)
	if !strings.Contains(string(line), "stores lost: the old object") {
		t.Errorf("its verdict is %q", line)
	}
}

// What a realm keeps of a Program its layout's record holds: the template of
// one that has run twice, and has run again since a major collection. Where that
// begins the record is touched, and the look finds it where it is not
// (heap's MisTell).
func TestKeptProgramsAreTold(t *testing.T) {
	t.Parallel()
	for _, s := range rerunScripts {
		for _, told := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s, told %v", s.name, told), func(t *testing.T) {
				t.Parallel()
				r := newTestRuntime(t, Config{test: &testConfig{heapChecks: &heap.Checks{Remembered: 1}}})
				noGoCycles(t, r)
				fn := compileForTest(t, s.src)
				run := func(what string) []string {
					t.Helper()
					runProgramForTest(t, r, fn)
					l := r.heap.Unremembered()
					if told && len(l) != 0 {
						t.Errorf("%s: not told of: %q", what, l)
					}
					return l
				}
				run("the first run")
				r.heap.CollectMinor()
				if told {
					run("the second run")
					// It has not run since the first of the two.
					r.heap.CollectMajor()
					r.heap.CollectMajor()
					run("a run after major collections")
					r.heap.CollectMinor()
					run("the last run")
					return
				}
				r.heap.MisTell(func(owner heap.Ref) heap.Ref { return owner })
				l := run("the second run")
				r.heap.EndCollections()
				if !slices.ContainsFunc(l, func(s string) bool { return strings.Contains(s, "of table 0 (*vm.shapeRecord)") }) {
					t.Errorf("the planted fault is not found: %q", l)
				}
			})
		}
	}
}
