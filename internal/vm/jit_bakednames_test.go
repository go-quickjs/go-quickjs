//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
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
// functions, and the next run gives its names what numbers are free. Once its code has been let go of, no name
// is held.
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
			a.intern(name)
		} else {
			a.intern("other" + string(rune('a'+i%26)) + string(rune('a'+i/26%26)) + string(rune('a'+i/676)))
		}
	}
}
