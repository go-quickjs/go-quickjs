//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"slices"
	"testing"
)

// noTablesForTest is a program whose caller calls a closure it makes, step,
// that reads properties, calls another function and makes a closure of its
// own, all of which it finds in its tables.
const noTablesForTest = `
	var o = {k: 3, odd: "x"}
	function other(x) { return x + o.k }
	function caller(n, at) {
		let s = 0
		const step = (x) => {
			const add = (y) => y + (x === at ? o.odd : o.k)
			return other(add(x)) + n
		}
		for (let i = 0; i < n; i++) s += step(i)
		return s
	}`

// noTablesRuntimeForTest is a runtime with noTablesForTest loaded that
// compiles a function at its first call, in the background where checks is
// not 0, each compile installed at the checks'th check after it was handed
// over.
func noTablesRuntimeForTest(t *testing.T, checks uint16) *Runtime {
	t.Helper()
	r := jitRuntimeForTest(t, Config{JIT: true})
	r.jitStress = jitStressConfig{threshold: true, background: checks > 0, checks: checks}
	if checks > 0 {
		r.SetJITBackground(true)
	}
	if _, err := r.Run(compileForTest(t, noTablesForTest)); err != nil {
		t.Fatal(err)
	}
	return r
}

// noTablesStepForTest is the template of the closure caller makes.
func noTablesStepForTest(t *testing.T, r *Runtime) *closure {
	t.Helper()
	cl := jitGlobalClosureForTest(r, "caller")
	i := slices.IndexFunc(cl.consts, func(v Value) bool { return r.templateOf(v) != nil })
	if i < 0 {
		t.Fatal("caller has not made step's template")
	}
	return r.templateOf(cl.consts[i])
}

// noTablesAnswersForTest checks caller's answers, each asked again and again,
// natively and through exits inside step: what step's code learns -- its
// reads, the functions it calls -- it learns in the tables its first run
// made.
func noTablesAnswersForTest(t *testing.T, r *Runtime) {
	t.Helper()
	plain := newTestRuntime(t, Config{})
	defer plain.Close()
	answer := func(r *Runtime, src string) string {
		t.Helper()
		v, err := r.Run(compileForTest(t, src))
		if err != nil {
			t.Fatalf("%s: %v", src, err)
		}
		s, err := r.ToString(v)
		if err != nil {
			t.Fatal(err)
		}
		return r.strGo(s)
	}
	answer(plain, noTablesForTest)
	for _, src := range []string{`caller(5, -1)`, `caller(40, 17)`, `caller(40, -1)`, `caller(40, 0)`,
		`o.k = 0.5, caller(40, -1)`, `caller(40, 39)`, `caller(400, -1)`} {
		want := answer(plain, src)
		for range 3 {
			if got := answer(r, src); got != want {
				t.Fatalf("%s = %s, want %s", src, got, want)
			}
		}
	}
}

// A compile inlines a closure its function makes that no call has run, whose
// register code the compile has made: its template has no tables, which the
// compile neither needs nor makes. Its first run, begun in native code and
// finished by Go at an exit inside it, makes them.
func TestJITInlinesACalleeWithNoTables(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	for _, m := range []struct {
		name   string
		checks uint16
	}{{"on the spot", 0}, {"in the background", 2}} {
		t.Run(m.name, func(t *testing.T) {
			t.Parallel()
			r := noTablesRuntimeForTest(t, m.checks)
			cl := jitGlobalClosureForTest(r, "caller")
			for range 40 {
				// No turn of its loop: step is made and never called.
				jitCallForTest(t, r, `caller(0, 0)`, 0)
				if jitHasCodeOfForTest(r, cl) {
					break
				}
			}
			step := noTablesStepForTest(t, r)
			e := jitRegOfForTest(r, cl)
			if e == nil || e.code == nil {
				t.Fatalf("caller has no code (%s)", jitBackgroundStateForTest(r, cl))
			}
			if e.keep == nil || !slices.Contains(e.keep.inlined, step) {
				t.Fatal("caller's code does not inline step: the test's premise changed")
			}
			if got := tablesOf(step); got != "" {
				t.Fatalf("step has tables %q before any call of it, want none", got)
			}
			jitCallForTest(t, r, `caller(3, -1)`, 30)
			if got := tablesOf(step); got != "nkcr" {
				t.Errorf("step has tables %q once it ran, want its names, constants, caches and code", got)
			}
			noTablesAnswersForTest(t, r)
		})
	}
}

// The interpreter runs such a closure for the first time, and makes its
// tables, while a compile that inlines it is under way in the background: the
// compile works from what its snapshot took of the template before, which had
// none, and reads none of the template's own (CI's race job runs this).
func TestJITBackgroundCalleeGivenItsTables(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	r := noTablesRuntimeForTest(t, 200)
	cl := jitGlobalClosureForTest(r, "caller")
	key := r.jitRegKeyOf(cl)
	for range 40 {
		jitCallForTest(t, r, `caller(0, 0)`, 0)
		if r.jitState().regPendingJobs[key] != nil {
			break
		}
	}
	step := noTablesStepForTest(t, r)
	if r.jitState().regPendingJobs[key] == nil || tablesOf(step) != "" {
		t.Fatalf("compile pending %v, step's tables %q: want one pending and none", r.jitState().regPendingJobs[key] != nil, tablesOf(step))
	}
	jitCallForTest(t, r, `caller(3, -1)`, 30)
	if tablesOf(step) == "" {
		t.Fatal("step ran and has no tables")
	}
	if r.jitState().regPendingJobs[key] == nil {
		t.Fatal("the compile was installed before step's first run was over: the test's premise changed")
	}
	for range 400 {
		if jitHasCodeOfForTest(r, cl) {
			break
		}
		jitCallForTest(t, r, `caller(0, 0)`, 0)
	}
	if e := jitRegOfForTest(r, cl); e == nil || e.code == nil {
		t.Fatalf("caller has no code (%s)", jitBackgroundStateForTest(r, cl))
	}
	noTablesAnswersForTest(t, r)
}

// A compile reads the names of a callee it inlines from its snapshot: one
// never run is given its tables by its first call, made here while a worker
// compiles its maker, the two ordered by nothing (CI's race job runs this;
// TestJITSnapshotTablesAreGathered compares what is answered).
func TestJITBackgroundReadsNamesItTook(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	r := jitBackgroundForTest(t, 200)
	r.jitBackground = jitOnSpot
	if _, err := r.Run(compileForTest(t, `
		function caller(n, at) {
			const step = (v) => ({ [n & 1 ? "a" : "b"]: v, sum: v + 1, rest: 2 });
			let s = 0;
			for (let i = 0; i < n; i++) s += i < at ? i : step(i).sum;
			return s;
		}
		for (let i = 0; i < 40; i++) caller(20, 20)`)); err != nil {
		t.Fatal(err)
	}
	r.jitBackground = jitInWorkers
	step := noTablesStepForTest(t, r)
	if got := tablesOf(step); got != "" {
		t.Fatalf("step has tables %q before any call of it, want none", got)
	}
	// Its code made before, and its tables made alone: what else its first call
	// does takes locks the worker takes too, which would order the two.
	c := firstReg(step.fn)
	j := jitRegJobForTest(t, r, jitGlobalClosureForTest(r, "caller"))
	r.jitRegSubmit(j)
	r.codeTables(step, c.rc)
	<-j.done
	if got := tablesOf(step); got != "nkc" {
		t.Errorf("step has tables %q, want its names, constants and caches", got)
	}
	if !slices.Contains(j.rf.fb.keep().inlined, step) {
		t.Error("the compile does not inline step: the test's premise changed")
	}
	// Node: caller(4, 2), caller(4, 9)
	jitCallForTest(t, r, `caller(4, 2)`, 8)
	jitCallForTest(t, r, `caller(4, 9)`, 6)
}

// A compile reads the keys of the slots a keyed store stores to from its
// snapshot: a delete, made here while a worker compiles the store, writes the
// array of keys that the layout the store met has with the object's next one
// (CI's race job runs this).
func TestJITBackgroundReadsKeysItTook(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	r := jitBackgroundForTest(t, 200)
	r.jitBackground = jitOnSpot
	v, err := r.Run(compileForTest(t, `
		class Kept { static gone = 0; static a = 0; static b = 0 }
		delete Kept.gone;
		function store(n, k) { for (let i = 0; i < n; i++) Kept[k] = i }
		for (let i = 0; i < 40; i++) store(20, i & 1 ? "a" : "b");
		Kept`))
	if err != nil {
		t.Fatal(err)
	}
	r.jitBackground = jitInWorkers
	kept, a := v.Object(), r.atoms.intern("a")
	met := r.objShape(kept)
	i := met.find(int(met.n), a)
	if !met.unique || i < 0 {
		t.Fatalf("the class's layout is its own: %v, with its property at %d", met.unique, i)
	}
	j := jitRegJobForTest(t, r, jitGlobalClosureForTest(r, "store"))
	r.jitRegSubmit(j)
	r.objDeleteOwn(kept, a)
	<-j.done
	if met.keys[i].key == a || r.objShape(kept) == met {
		t.Error("the delete did not write the keys of the layout the store met: the test's premise changed")
	}
	// Node: store(3, "a"), store(4, "b"), then Kept.a * 10 + Kept.b
	jitCallForTest(t, r, `store(3, "a"); store(4, "b"); Kept.a * 10 + Kept.b`, 23)
}
