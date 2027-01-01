//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"slices"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
	"github.com/go-quickjs/go-quickjs/internal/heap"
)

// bakedNamesSrc reads and writes o.first at sites that meet more layouts than
// they keep, of objects that have o.second as well, and returns the objects.
const bakedNamesSrc = `(function () {
	function never(o) { return o.neverRead }
	function get(o) { return o.first }
	function put(o, v) { o.first = v }
	function call(o) { return o.first$() }
	class P { first$() { return 1 } second$() { return 1000 } }
	const os = [];
	for (let i = 0; i < 24; i++) {
		const o = new P;
		o["k" + i] = 0; o.second = 1000; o.first = i;
		os.push(o);
	}
	let n = 0;
	for (let k = 0; k < 40; k++)
		for (const o of os) { put(o, get(o) + 1); n += get(o) + call(o) }
	return n + JSON.stringify(os) })()`

// bakedNamesLoopSrc has get compiled for objects that outlive the program, whose
// layouts are all it has kept: it looks o.first up by the name's number.
const bakedNamesLoopSrc = `(function () {
	function never(o) { return o.neverRead }
	function get(o) { let v; for (let i = 0; i < 50; i++) v = o.first; return v }
	for (const o of [Math, JSON, Reflect, Atomics, Array, Object, String, Number, Map, Set, Promise, Symbol]) get(o);
	const got = [];
	for (let i = 0; i < 24; i++) {
		const o = {};
		o["k" + i] = 0; o.second = 1000; o.first = i;
		got.push(get(o));
	}
	return got.join() })()`

// TestNamesInCodeOutliveTemplates has a program's templates die between two runs, and
// the numbers its names had given to one another, or to names of others. Code
// is the function's, whatever template of it the runtime has, and what it
// holds of a name is the name's number: the next run, given code made of or
// for a template that died, is to read and write the property it names.
func TestNamesInCodeOutliveTemplates(t *testing.T) {
	t.Parallel()
	if !blArch() || nativeBaselineTable == 0 {
		t.Skip("no baseline code in this build")
	}
	const never = 1 << 30
	baseline := func(batch int) func(*jitTestConfig) {
		return func(c *jitTestConfig) { c.baselineTier, c.baselineOnly, c.blBatch = true, true, batch }
	}
	background := func(r *Runtime) { r.SetJITBackground(true) }
	// The first collection finds that the program has run since the one before it.
	settle := func(r *Runtime) { r.heap.CollectMajor() }
	open := func(t *testing.T, r *Runtime) {
		r.heap.SetSteps(heap.StepMode{On: true, Every: 1, Hold: 1 << 20})
		r.heap.CollectMinor()
		if !r.heap.MarkOpen() {
			t.Fatal("no mark is open")
		}
	}
	made := func(r *Runtime) int { return len(r.jit.blQueue) + r.jit.blCompiles }
	for _, m := range []struct {
		name string
		set  func(*jitTestConfig)
		up   func(*Runtime)
		// before is called while the templates are alive, with the last collection
		// to come, and after once they are dead and their names' numbers given out.
		before func(*testing.T, *Runtime)
		after  func(*Runtime)
		made   func(*Runtime) int
	}{
		{name: "code of a living template", set: baseline(-1), made: func(r *Runtime) int { return r.jit.blCompiles }},
		{name: "a queued template", set: baseline(never), after: (*Runtime).jitBLCompileBatch, made: made},
		{name: "a compile under way", set: baseline(never), up: background,
			before: func(_ *testing.T, r *Runtime) { r.jitBLCompileBatch() }, after: bakedNamesDone, made: made},
		{name: "a compile begun under a mark", set: baseline(never), up: background,
			before: func(t *testing.T, r *Runtime) { open(t, r); r.jitBLCompileBatch() }, after: bakedNamesDone, made: made},
		{name: "code installed under a mark", set: baseline(never), up: background,
			before: func(t *testing.T, r *Runtime) {
				r.jitBLCompileBatch()
				jobs := slices.Clone(r.jit.blJobs)
				open(t, r)
				for _, j := range jobs {
					<-j.done
				}
				r.jitBLDrain()
			}, made: made},
	} {
		t.Run(m.name, func(t *testing.T) {
			t.Parallel()
			jitTestSwitch(t, m.set)
			r := newTestRuntime(t, Config{JIT: true}.withNative(true))
			r.jitStress = jitStressConfig{}
			r.atoms.keepDead = false // the numbers' use again is what it tests
			if m.up != nil {
				m.up(r)
			}
			fn := compileForTest(t, bakedNamesSrc)
			want := bakedNamesWant(t, fn)
			run := func(when string) {
				t.Helper()
				if got := r.strGo(mustString(t, r, runProgramForTest(t, r, fn))); got != want {
					t.Fatalf("%s, the program returns %s, want %s", when, got, want)
				}
			}
			for turn := range 6 {
				for range 12 {
					run("before any template died")
				}
				if m.made(r) == 0 {
					t.Fatalf("turn %d: nothing compiled, or to be", turn)
				}
				first, _ := r.atoms.lookup("first")
				method, _ := r.atoms.lookup("first$")
				died := bakedNamesDie(t, r)
				settle(r)
				if m.before != nil {
					m.before(t, r)
				}
				r.heap.CollectMajor() // which ends a mark that is open
				r.heap.SetSteps(heap.StepMode{On: true})
				died()
				bakedNamesGive(r, map[Atom]string{first: "second", method: "second$"})
				if m.after != nil {
					m.after(r)
				}
				for range 12 {
					run("once its templates died and its names' numbers were given out again")
				}
			}
		})
	}
}

// TestNamesOfAProgramRunTwice runs a program, has the heap collected and runs it
// again, in runtimes with the tiers a host's have. A program that is not run
// between two collections keeps no template, its code stays with its
// functions, and the next run gives its names what numbers are free. Once its
// code has been let go of, no name is held.
func TestNamesOfAProgramRunTwice(t *testing.T) {
	t.Parallel()
	if !blArch() || nativeBaselineTable == 0 {
		t.Skip("no baseline code in this build")
	}
	optimizing := func(c *jitTestConfig) { c.noBaseline = true }
	baseline := func(c *jitTestConfig) { c.baselineTier, c.baselineOnly = true, true }
	both := func(c *jitTestConfig) { c.baselineTier = true }
	for _, m := range []struct {
		name       string
		src        string
		set        func(*jitTestConfig)
		background bool
	}{
		{"optimizing alone, a loop", bakedNamesLoopSrc, optimizing, false},
		{"baseline alone, a loop", bakedNamesLoopSrc, baseline, false},
		{"baseline alone, calls", bakedNamesSrc, baseline, false},
		{"both, a loop", bakedNamesLoopSrc, both, false},
		{"both, calls", bakedNamesSrc, both, false},
		{"both in the background, a loop", bakedNamesLoopSrc, both, true},
		{"both in the background, calls", bakedNamesSrc, both, true},
	} {
		t.Run(m.name, func(t *testing.T) {
			t.Parallel()
			jitTestSwitch(t, m.set)
			compiled, held := 0, 0
			// The budgets' lengths, which are random, choose what is compiled when.
			for n := range 30 {
				r := newTestRuntime(t, Config{JIT: true}.withNative(true))
				r.atoms.keepDead = false // the numbers' use again is what it tests
				r.SetJITWarmUp(20, 20)
				r.SetJITBackground(m.background)
				fn := compileForTest(t, m.src)
				want := bakedNamesWant(t, fn)
				for i := range 2 {
					if got := r.strGo(mustString(t, r, runProgramForTest(t, r, fn))); got != want {
						t.Fatalf("runtime %d, run %d: the program returns %s, want %s", n, i, got, want)
					}
					if i == 0 {
						if m.background {
							bakedNamesDone(r)
						}
						died := bakedNamesDie(t, r)
						r.heap.CollectMajor()
						r.heap.CollectMajor()
						died()
					}
				}
				compiled += int(r.jit.compiled) + r.jit.blCompiles
				held += bakedNamesHeld(r)
				s := r.jit
				r.releaseJIT()
				r.Close()
				if n := bakedNamesHeldIn(s); n != 0 {
					t.Fatalf("%d names held by code that has been let go of", n)
				}
			}
			if compiled == 0 || held == 0 {
				t.Errorf("%d compiles, %d names held: a test of nothing", compiled, held)
			}
		})
	}
}

// bakedNamesDone has what waits to be compiled compiled, and waits until it is.
func bakedNamesDone(r *Runtime) {
	s := r.jit
	r.jitBLCompileBatch()
	for _, j := range slices.Clone(s.regJobs) {
		<-j.done
	}
	for _, j := range slices.Clone(s.blJobs) {
		<-j.done
	}
	r.jitDrain()
	r.jitBLDrain()
}

// bakedNamesHeld is how many names the code of r's JIT holds.
func bakedNamesHeld(r *Runtime) int { return bakedNamesHeldIn(r.jit) }

func bakedNamesHeldIn(s *jitState) (n int) {
	for _, of := range s.namesHeld {
		if of != 0 {
			n++
		}
	}
	return n
}

// bakedNamesDie is called while a program's templates are alive, and what it returns
// after they are to have died: that fails where no major collection came
// between, or a name that the program alone has, in a function that no code is
// made of, has its number still, so that the numbers of the others' were not to
// be given out either.
func bakedNamesDie(t *testing.T, r *Runtime) func() {
	t.Helper()
	never, ok := r.atoms.lookup("neverRead")
	majors := r.heap.MemoryStats().MajorGCs
	return func() {
		t.Helper()
		if n := r.heap.MemoryStats().MajorGCs - majors; n == 0 {
			t.Fatal("no major collection between the runs")
		}
		if !ok {
			return // dead before
		}
		if a, still := r.atoms.lookup("neverRead"); still {
			t.Fatalf("the program's templates have not died: a name of theirs has the number %d still, %d before", a, never)
		}
	}
}

// bakedNamesWant is what the program fn returns with no code compiled.
func bakedNamesWant(t *testing.T, fn *bytecode.Function) string {
	r := newTestRuntime(t, Config{})
	return r.strGo(mustString(t, r, runProgramForTest(t, r, fn)))
}

// bakedNamesGive gives out the numbers that are free, those in to for the names it
// has for them.
func bakedNamesGive(r *Runtime, to map[Atom]string) {
	a := r.atoms
	for i := 0; len(a.free) != 0; i++ {
		next := a.baseLen() + Atom(a.free[len(a.free)-1])
		if name, ok := to[next]; ok {
			delete(to, next) // once: name may have a number, and next is free then still
			a.intern(name)
		} else {
			a.intern("other" + string(rune('a'+i%26)) + string(rune('a'+i/26%26)) + string(rune('a'+i/676)))
		}
	}
}

// bakedNamesMakeSrc gives a function that reads o.first and an object that has no
// such property, but another.
const bakedNamesMakeSrc = `({ get(o) { return o.first }, o: { late: 1000 } })`

// bakedNamesUseSrc calls what next gives it in a loop, whose code inlines the
// callee by its code: next runs the program that makes it anew.
const bakedNamesUseSrc = `(function use(next) {
	let n = 0, made, get, o;
	for (let i = 0; i < 400; i++) {
		made = next(i); get = made.get; o = made.o;
		for (let k = 0; k < 4; k++) n += get(o) === undefined ? 1 : 1000;
		made = get = o = undefined;
	}
	return n })`

// TestNamesOfAnInlinedCalleeUnderItsCode has the templates of a function die, and
// the numbers that are free given out, while code that has inlined it runs: what
// its loop calls has the collections made, with a mark open before them or
// not. Running code keeps its callees' templates, and with them the numbers: by
// its list of them, by what its function has learned of its calls and by the
// functions it knows, so that no one of these taken away has the test fail.
func TestNamesOfAnInlinedCalleeUnderItsCode(t *testing.T) {
	t.Parallel()
	if !blArch() || nativeBaselineTable == 0 {
		t.Skip("no native code in this build")
	}
	for _, steps := range []bool{false, true} {
		t.Run(fmt.Sprintf("in steps %v", steps), func(t *testing.T) {
			t.Parallel()
			jitTestSwitch(t, func(c *jitTestConfig) { c.noBaseline = true })
			r := newTestRuntime(t, Config{JIT: true}.withNative(true))
			r.jitStress = jitStressConfig{}
			r.atoms.keepDead = false // the numbers' use again is what it tests
			r.SetJITWarmUp(20, 20)
			r.SetJITBackground(false)
			program := compileForTest(t, bakedNamesMakeSrc)
			use := runProgramForTest(t, r, compileForTest(t, bakedNamesUseSrc))
			defer r.ReleaseHostRoot(r.NewHostRoot(use))
			died, inlined := 0, 0
			next := r.newNativeFunc("next", 1, func(r *Runtime, _ Value, args []Value) (Value, error) {
				if i := int(args[0].Number()); i > 200 && i%20 == 10 {
					templates := func() (n int) {
						for _, cl := range r.templateTable {
							if cl != nil && cl.fn == program {
								n++
							}
						}
						return n
					}
					had := templates()
					first, _ := r.atoms.lookup("first")
					if steps {
						r.heap.SetSteps(heap.StepMode{On: true, Every: 1, Hold: 1 << 20})
						collectBelow(r, r.heap.CollectMinor)
						if !r.heap.MarkOpen() {
							t.Error("no mark is open")
						}
					}
					collectBelow(r, r.heap.CollectMajor)
					r.heap.SetSteps(heap.StepMode{On: true})
					collectBelow(r, r.heap.CollectMajor)
					died += had - templates()
					bakedNamesGive(r, map[Atom]string{first: "late"})
					for _, e := range r.jit.regCache {
						if e.code != nil && e.keep != nil {
							for _, cl := range e.keep.inlined {
								if inlined++; cl.recordDead {
									t.Errorf("call %d: a callee's template is dead under code that has inlined it", i)
								}
							}
						}
					}
				}
				return RunProgram[struct{}](r, program)
			})
			defer r.ReleaseHostRoot(r.NewHostRoot(Obj(next)))
			got, err := r.Call(use, Undefined, []Value{Obj(next)})
			if err != nil {
				t.Fatal(err)
			}
			if got.Number() != 400*4 {
				t.Errorf("the loop comes to %v, want %d", got.Number(), 400*4)
			}
			if died == 0 || inlined == 0 {
				t.Errorf("%d templates died, %d callees inlined: a test of nothing", died, inlined)
			}
		})
	}
}

// bakedCallNames are functions that have the number of the name first in their code for
// a call or for the test of a key, and the function of whose code there is to be some
// with it: an accessor's that native code calls itself, at its miss, which the code of a
// caller that inlines the function has; that of the definition of a literal's field,
// which the function's own code alone has; and those of a keyed store and of a keyed
// read of a getter, which no table of the function's has: the layout that has the
// property has it (byLayout), and dies with its prototype.
var bakedCallNames = []struct {
	name, src, in string
	byLayout      bool
}{
	{"an accessor's miss", `({ get(o) { return o.first }, o: { get first() { return 1 } } })`, "use", false},
	{"a field's definition", `({ get(o) { return { ...o, first: 1 }.second }, o: { second: 1 } })`, "get", false},
	{"a keyed store", bakedKeySrc(`o[key] = 0`, `o[key] = 1; return 1`), "get", true},
	{"a keyed store of a new property", bakedKeySrc(`o.second = 0`, `o[key] = 1; return 1`), "get", true},
	{"a keyed read of a getter", bakedKeySrc(`Object.defineProperty(o, key, { get() { return 1 } })`, `return o[key]`), "get", true},
}

// bakedKeySrc has get do what it does by the key first, a string that no text has
// as a name, to an object made with a prototype of its own.
func bakedKeySrc(made, get string) string {
	return `(function () {
	const key = ["first"][0], o = new (class {});
	` + made + `;
	return { get(o) { ` + get + ` }, o } })()`
}

// bakedCallUseSrc is bakedNamesUseSrc for these.
const bakedCallUseSrc = `(function use(next) {
	let n = 0, made, get, o;
	for (let i = 0; i < 400; i++) {
		made = next(i); get = made.get; o = made.o;
		for (let k = 0; k < 4; k++) n += get(o) === 1 ? 1 : 1000;
		made = get = o = undefined;
	}
	return n })`

// TestNamesInCallsOutliveTemplates has a function's templates die, for each kind of
// call that has the number of a name of theirs in the code, and the numbers that are
// free given out, where that code is in the cache with its own function held or left,
// runs, is parked, or is being compiled in the background. A caller's code keeps the
// template of a callee it has inlined while its own function's lives, while it
// runs and until it is installed, and goes with it otherwise; a function's own
// code has its names whatever becomes of its templates; and what is parked keeps
// nothing, and is not run again once something it knew has died. The heap's checks
// look at every number there is in code after each collection.
func TestNamesInCallsOutliveTemplates(t *testing.T) {
	t.Parallel()
	if !blArch() || nativeBaselineTable == 0 {
		t.Skip("no native code in this build")
	}
	for _, c := range bakedCallNames {
		for _, way := range []string{"held", "left", "running", "parked", "compiling"} {
			t.Run(c.name+", "+way, func(t *testing.T) {
				t.Parallel()
				jitTestSwitch(t, func(c *jitTestConfig) {
					c.noBaseline = true
					c.noInline = func(fn *bytecode.Function) bool { return fn.Name == "get first" }
				})
				r := newTestRuntime(t, Config{JIT: true, test: &testConfig{heapChecks: &heap.Checks{Poison: true}}}.withNative(true))
				r.jitStress = jitStressConfig{}
				r.atoms.keepDead = false // the numbers' use again is what it tests
				r.SetJITWarmUp(20, 20)
				// On the spot use's code is made before get can be inlined.
				r.SetJITBackground(way == "compiling" || c.in == "use")
				var program *bytecode.Function
				lives := way == "held" || way == "running" // the caller's template
				// named is how much of c.in's code has the name's number and may run.
				named := func() (n int) {
					look := func(key jitKey, e *jitRegEntry) {
						if e == nil || e.code == nil || e.keep == nil || e.parked != nil && e.parked.heapDead {
							return
						}
						if fn := key.Value(); fn != nil && fn.Name == c.in &&
							slices.ContainsFunc(e.keep.baked, func(b codeName) bool { return b.was.name == "first" }) {
							n++
						}
					}
					for k, e := range r.jit.regCache {
						look(k, e)
					}
					for k, e := range r.jit.regParked {
						look(k, e)
					}
					for k, l := range r.jit.regLearned {
						for _, e := range l.osr {
							look(k, e)
						}
					}
					return n
				}
				// free collects what has died and gives out the numbers that are free.
				free := func() {
					first, _ := r.atoms.lookup("first")
					for range 3 {
						r.heap.CollectMajor()
					}
					bakedNamesGive(r, map[Atom]string{first: "late"})
				}
				found, left := 0, 0
				collect := func() {
					n := named()
					found += n
					free()
					r.heap.CollectMajor() // looks at what was given out
					if n != 0 {
						left += named()
					}
				}
				next := r.newNativeFunc("next", 1, func(r *Runtime, _ Value, args []Value) (Value, error) {
					if i := int(args[0].Number()); way == "running" && i > 200 && i%40 == 10 {
						collect()
					}
					return RunProgram[struct{}](r, program)
				})
				defer r.ReleaseHostRoot(r.NewHostRoot(Obj(next)))
				var caller *bytecode.Function
				var use Value
				keeps := lives || c.in == "get" && !c.byLayout && way != "parked" && way != "compiling"
				// A layout may have died before the code that was made with it is there.
				some := !c.byLayout || way != "compiling"
				// Compiles come when they come, and what use's code inlines hangs on what get
				// has learned by then: with functions made anew each turn, until there was
				// code to look at.
				turns := 0
				for ; turns < 8 || turns < 200 && (some && found == 0 || keeps && left == 0); turns++ {
					if turns%2 == 0 {
						program = compileForTest(t, c.src)
						caller = compileForTest(t, bakedCallUseSrc)
						use = runProgramForTest(t, r, caller)
						if lives {
							root := r.NewHostRoot(use)
							defer r.ReleaseHostRoot(root)
						}
					} else if !lives {
						use = runProgramForTest(t, r, caller)
					}
					got, err := r.Call(use, Undefined, []Value{Obj(next)})
					if err != nil {
						t.Fatal(err)
					}
					if got.Number() != 400*4 {
						t.Fatalf("turn %d: the loop comes to %v, want %d", turns, got.Number(), 400*4)
					}
					if way == "compiling" {
						for _, j := range slices.Clone(r.jit.regJobs) {
							<-j.done
						}
						free()
					}
					bakedNamesDone(r)
					switch way {
					case "parked":
						r.jit.jitRegPark()
						if len(r.jit.regParked) == 0 {
							t.Error("nothing is parked")
						}
						fallthrough
					case "held", "left", "compiling":
						collect()
					}
				}
				if some && found == 0 {
					t.Errorf("no code of %s has the name's number: a test of nothing", c.in)
				}
				// A caller's code goes with the callee it has inlined, and code that knows nothing
				// dead stays.
				if keeps && left == 0 {
					t.Error("no code is left after a collection")
				}
				if (c.in == "use" || c.byLayout) && !lives && left != 0 {
					t.Errorf("%d times code is left that nothing keeps the callee or the layout of", left)
				}
				t.Logf("%d with the number, %d after, %d turns", found, left, turns)
			})
		}
	}
}
