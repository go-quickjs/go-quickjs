//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"math"
	"reflect"
	"slices"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/heap"
	"github.com/go-quickjs/go-quickjs/internal/jit/abi"
)

// learnedLeftModes are the ways a host's runtime compiles: on the spot, and in
// the background, as one with a CPU to spare does.
var learnedLeftModes = []struct {
	name       string
	background bool
}{{"on the spot", false}, {"in the background", true}}

// learnedLeftRuntime is a runtime that compiles so, at a host's thresholds
// and with no stress.
func learnedLeftRuntime(t *testing.T, background bool) *Runtime {
	r := newTestRuntime(t, Config{JIT: true})
	t.Cleanup(r.Close)
	jitDefaultsForTest(r)
	r.SetJITBackground(background)
	return r
}

// learnedLeftWait has the compiles under way of r end, and their code
// installed or let go of.
func learnedLeftWait(r *Runtime) {
	for r.jit != nil && r.jit.inFlight() { // nil where nothing was hot yet
		for _, j := range r.jit.regJobs {
			<-j.done
		}
		r.jitDrain()
	}
}

// What the JIT learned of a function is kept by the function, held weakly,
// and does not hold it: the functions of a program that has ended go once
// nothing else holds them. A literal's site among what was learned named the
// function it is of, which so was never collected.
func TestJITLearnedKeepsNoFunction(t *testing.T) {
	// Serial: collections, forced, before its count.
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	for _, m := range learnedLeftModes {
		for _, c := range []struct{ name, made string }{
			{"object", `{a: i, b: k}`},
			{"array", `[i, k]`},
			{"constants", `[1, 2, 3]`},
			{"regexp", `/a+/g`},
			{"closure", `() => i`},
		} {
			t.Run(m.name+"/"+c.name, func(t *testing.T) {
				// Serial: collections, forced, before its count.
				r := learnedLeftRuntime(t, m.background)
				var fns []jitKey
				for k := range 4 {
					if _, err := r.Run(compileForTest(t, fmt.Sprintf(`(function () {
						const k = %d
						function made(i) { return %s }
						function sum(n) { let s = 0; for (let i = 0; i < n; i++) s += typeof made(i) == "x" ? 1 : 2; return s }
						let s = 0
						for (let i = 0; i < 300; i++) s += sum(100)
						return s
					})()`, k, c.made))); err != nil {
						t.Fatal(err)
					}
				}
				learnedLeftWait(r)
				for key, l := range r.jit.regLearned {
					if fn := key.Value(); fn != nil && fn.Name == "made" && len(l.literals) != 0 {
						fns = append(fns, key)
					}
				}
				if len(fns) != 4 {
					t.Fatalf("the literals of %d functions learned of, want 4", len(fns))
				}
				// The callers' code, which holds the callees' it inlines.
				for key, e := range r.jit.regCache {
					r.jit.dropReg(key, e)
				}
				for key, l := range r.jit.regLearned {
					if !slices.Contains(fns, key) {
						r.jit.regLetGoLife(key, l)
					}
				}
				for range 4 {
					// A turn's end lets go of the calls its sites cached.
					if _, err := r.Run(compileForTest(t, "0")); err != nil {
						t.Fatal(err)
					}
					collectCycle(r)
				}
				for _, key := range fns {
					if !key.gone() {
						t.Errorf("a function called made is alive after its program, held by what was learned of it: %+v", r.jit.regLearned[key].literals)
					}
				}
			})
		}
	}
}

// What was learned of functions that no longer run and have no code is let go
// of at the flush, as that of functions whose code the flush lets go of: a host
// that evaluates one program after another keeps nothing of those that have
// ended. Some of these functions never had code -- a caller's inlined them, or
// asked what they had learned -- and each of a pair that call each other holds
// the other's.
func TestJITLearnedLeftWithoutCode(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	for _, m := range learnedLeftModes {
		t.Run(m.name, func(t *testing.T) {
			t.Parallel()
			r := learnedLeftRuntime(t, m.background)
			flushAge := jitStepFlushForTest(r)
			most := 0
			for k := range 12 {
				if _, err := r.Run(compileForTest(t, fmt.Sprintf(`(function () {
					function row(i) { return {id: i, v: i + %d} }
					function even(n) { return n == 0 ? 1 : odd(n - 1) }
					function odd(n) { return n == 0 ? 0 : even(n - 1) }
					function sum(n) { let s = 0; for (let i = 0; i < n; i++) s = (s + row(i).v + even(i & 3)) | 0; return s }
					let s = 0
					for (let i = 0; i < 300; i++) s = (s + sum(100)) | 0
					return s
				})()`, k))); err != nil {
					t.Fatal(err)
				}
				learnedLeftWait(r)
				left := func() (names []string) {
					for key, l := range r.jit.regLearned {
						if e := r.jit.regCache[key]; (e == nil || e.code == nil) && l.holds() {
							name := "a function gone"
							if fn := key.Value(); fn != nil {
								name = fn.Name
							}
							names = append(names, name)
						}
					}
					slices.Sort(names)
					return names
				}
				most = max(most, len(left()))
				// Its code goes at the second look after its last run, and what
				// had none of its own at the look after, once no code inlines it.
				for range 4 {
					flushAge()
					r.endTurn()
				}
				if names := left(); len(names) != 0 {
					t.Fatalf("after program %d, ended for four flush ages, functions with no code hold what they learned: %q", k, names)
				}
			}
			if most == 0 {
				t.Error("no function without code learned anything: the test does not reach it")
			}
		})
	}
}

// What was learned of a function that is only inlined stays while the code that
// inlines it is used, called again and again or running its loop all the while:
// forgotten at a flush, it would have the next compile of that code be made
// without it, and leave where the last had learned not to. Once that code no
// longer runs, it goes with it.
func TestJITLearnedStaysWhileInlined(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	const src = `
		var os = [{a: 1, b: 2}, {b: 2, a: 1}, {c: 3, a: 1}, {d: 4, e: 5, a: 1}, {f: 0, a: 1}, {g: 0, h: 0, a: 1}]
		function get(o) { return o.a }
		function sum(n, m) { let s = 0; for (let i = 0; i < n; i++) s = (s + get(os[i % m])) | 0; return s }
		function long(rounds, m) {
			let s = 0
			for (let k = 0; k < rounds; k++) {
				for (let i = 0; i < 2000; i++) s = (s + get(os[i % m])) | 0
				look()
			}
			return s
		}
		// The first shape alone, then all, which the code learns at its exits.
		function warm(m) { for (let i = 0; i < 400; i++) { sum(200, m); if (i % 20 == 0) long(2, m) } }`
	for _, m := range learnedLeftModes {
		for _, c := range []struct {
			name, turn string
			// A flush age goes by where the turn calls look, or after it, its
			// code parked.
			after bool
			turns int
		}{
			{"called", `for (let i = 0; i < 20; i++) sum(200, 6); look()`, false, 12},
			{"parked", `for (let i = 0; i < 20; i++) sum(200, 6)`, true, 12},
			{"one run", `long(12, 6)`, false, 1},
		} {
			t.Run(m.name+"/"+c.name, func(t *testing.T) {
				t.Parallel()
				var r *Runtime
				var life *jitEntry
				var flushAge func()
				look := func() {}
				run := func(src string) {
					t.Helper()
					if _, err := r.Run(compileForTest(t, src)); err != nil {
						t.Fatal(err)
					}
					learnedLeftWait(r)
				}
				// Which of sum and get is compiled first goes, in the background, by when
				// a compile is over: get now and then has code of its own, or its callers'
				// code was compiled past all it could learn. Another runtime then.
				for try := 1; ; try++ {
					r = learnedLeftRuntime(t, m.background)
					flushAge = jitStepFlushForTest(r)
					r.objSetOwnRaw(r.global, r.atoms.intern("look"), Obj(r.newNativeFunc("look", 0, func(*Runtime, Value, []Value) (Value, error) {
						look()
						return Undefined, nil
					})), propDefault)
					run(src)
					for m := 1; m <= 6; m++ {
						// Each m's code installed before the next's shape is met, which it
						// then learns at an exit.
						run(fmt.Sprintf("warm(%d)", m))
					}
					for range 20 {
						run(c.turn)
					}
					key := r.jitRegKeyOf(jitGlobalClosure(r, "get"))
					life = r.jit.regLearned[key]
					e := r.jit.regCache[key]
					if life != nil && life.holds() && (e == nil || e.code == nil) {
						break
					}
					if try == 10 {
						t.Fatalf("in each of %d runtimes get has code of its own, or none and learned nothing: %+v", try, life)
					}
				}
				learned := life.jitLearned
				compiled, deopts, looks := r.jit.compiled, r.jit.guards+r.jit.hosts, 0
				stays := func() {
					looks++
					if life.jitLearned != learned {
						t.Fatalf("look %d let go of what get learned, the code that inlines it in use", looks)
					}
				}
				look = func() { flushAge(); stays() }
				for range c.turns {
					run(c.turn)
					if c.after {
						look()
					}
				}
				if looks != 12 {
					t.Fatalf("%d flush ages went by, want 12", looks)
				}
				look = func() {}
				if n := r.jit.compiled - compiled; n != 0 {
					t.Errorf("%d compiles in %d flush ages of a program that goes on alike, want none", n, looks)
				}
				if n := r.jit.guards + r.jit.hosts - deopts; n != 0 {
					t.Errorf("its code left %d times in %d flush ages, want none", n, looks)
				}
				for range 4 {
					flushAge()
					r.endTurn()
				}
				if life.holds() {
					t.Error("get holds what it learned four flush ages after the program's last run")
				}
			})
		}
	}
}

// A run in the code a function has for a loop, which a frame begun in the
// interpreter goes on in, uses the function's code and what the callees inlined
// there learned, as a run in the function's own code does: neither goes at a flush
// while it lasts. All the heap holds is checked at each look, what died poisoned, a
// major collection made before and after the flush.
func TestJITLearnedStaysWhileALoopsCodeRuns(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	for _, c := range []struct {
		name       string
		background bool
		// At the third look long's code goes, as where a collection finds an
		// object of its dead: what runs is among the retired from then on.
		letGo bool
	}{{"on the spot", false, false}, {"in the background", true, false}, {"let go of", false, true}} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			r := newTestRuntime(t, Config{JIT: true, test: &testConfig{heapChecks: &heap.Checks{Poison: true, VerifyHeap: true}}})
			t.Cleanup(r.Close)
			jitDefaultsForTest(r)
			r.SetJITBackground(c.background)
			flushAge := jitStepFlushForTest(r)
			warm := false
			var code *jitRegEntry // long's, from the first look that finds its loop's code run
			var learned *jitLearned
			own := func() bool { // whether long has code that its calls enter
				e := r.jit.regCache[regKeyNamedForTest(t, r, "long")]
				return e != nil && e.code != nil && !e.invalid && !e.frameOnly
			}
			looks, rounds := 0, 0
			for name, f := range map[string]func(){
				"installed": func() { learnedLeftWait(r) },
				"warmed": func() {
					if warm = own(); !warm {
						if rounds++; rounds == 50 {
							t.Fatal("long has no code of its own after 50 rounds more of calls")
						}
					}
				},
				"look": func() {
					if !warm {
						return
					}
					learnedLeftWait(r)
					key := regKeyNamedForTest(t, r, "long")
					e, l := r.jit.regCache[key], r.jit.regLearned[regKeyNamedForTest(t, r, "get")]
					if code == nil {
						if e == nil || e.runs != 0 || !slices.ContainsFunc(e.loopCodes(), func(o *jitRegEntry) bool { return o.runs != 0 }) {
							return
						}
						if !l.holds() {
							t.Fatal("get learned nothing")
						}
						code, learned = e, l.jitLearned
					}
					looks++
					collectBelow(r, r.heap.CollectMajor)
					flushAge()
					collectBelow(r, r.heap.CollectMajor)
					if c.letGo {
						if looks == 3 {
							r.jit.dropReg(key, code)
						}
						if looks >= 3 && !slices.ContainsFunc(r.jit.regRetired, func(e *jitRegEntry) bool { return e.key == key && e.runs != 0 }) {
							t.Fatalf("look %d: no code of long's let go of runs", looks)
						}
					} else {
						// Nor is it the cache's to park or to make room of.
						r.jit.jitRegPark()
						if slices.ContainsFunc(r.jit.regVictims(nil, math.MaxUint64), func(v jitVictim) bool { return v.re == code }) {
							t.Errorf("look %d: long's code is listed to make room, its loop's code running", looks)
						}
						if r.jit.regCache[key] != code {
							t.Errorf("look %d let go of long's code, its loop's code running", looks)
						}
					}
					if l.jitLearned != learned {
						t.Errorf("look %d let go of what get learned, the code that inlines it running", looks)
					}
				},
			} {
				r.objSetOwnRaw(r.global, r.atoms.intern(name), Obj(r.newNativeFunc(name, 0, func(*Runtime, Value, []Value) (Value, error) {
					f()
					return Bool(warm), nil
				})), propDefault)
			}
			// The outer call of long begins in the interpreter, and the calls of it
			// made in its first round give the function its code, which has no entry at
			// a loop. Where compiles are slow, what the last calls had compiled may be
			// code for a frame's loop alone: the outer call would go on in that, which
			// is the function's code and no code beside it. A call has the function's
			// own compiled in its place, so that they go on until it is there.
			v, err := r.Run(compileForTest(t, `(function () {
				const os = [{a: 1, b: 2}, {b: 2, a: 1}, {c: 3, a: 1}, {d: 4, e: 5, a: 1}, {f: 0, a: 1}, {g: 0, h: 0, a: 1}]
				function get(o) { return o.a }
				let first = () => {
					first = () => {}
					for (let m = 1; m <= 6; m++) { for (let i = 0; i < 400; i++) long(2, m); installed() }
					while (!warmed()) { for (let i = 0; i < 400; i++) long(2, 6); installed() }
				}
				function long(rounds, m) {
					let s = 0, kept = []
					for (let k = 0; k < rounds; k++) {
						first()
						for (let i = 0; i < 2000; i++) { const o = os[i % m]; s = (s + get(o)) | 0; if (i % 50 == 0) kept[i / 50] = {k, o, f: () => i} }
						look()
					}
					for (let i = 0; i < 40; i++) s = (s + kept[i].k + kept[i].o.a + kept[i].f()) | 0
					return s
				}
				return long(32, 6)
			})()`))
			if err != nil {
				t.Fatal(err)
			}
			if want := float64(32*2000 + 40*31 + 40 + 50*(39*40/2)); v.Number() != want {
				t.Errorf("the program returns %v, want %v", v.Number(), want)
			}
			if looks < 12 {
				t.Errorf("%d looks found code for a loop of long run beside its own, want 12 or more", looks)
			}
		})
	}
}

// regKeyNamedForTest is the key of the one function called name that r's JIT
// learned of.
func regKeyNamedForTest(t *testing.T, r *Runtime, name string) (key jitKey) {
	t.Helper()
	n := 0
	for k := range r.jit.regLearned {
		if fn := k.Value(); fn != nil && fn.Name == name {
			key, n = k, n+1
		}
	}
	if n != 1 {
		t.Fatalf("the JIT learned of %d functions called %s, want 1", n, name)
	}
	return key
}

// jitLearned.holds says of each thing learned that regForgotten lets go of
// and that names an object, a layout or a function that it is held: one
// forgotten there and not known here is kept for good.
func TestJITLearnedHoldsAll(t *testing.T) {
	t.Parallel()
	// What names none of them, or is the learned state's own bookkeeping.
	none := []string{"lists", "polyTaken", "callbackSeen", "parked", "young", "letGo", "byCodes", "hintSteps",
		"pruned", "sweptAt", "clean"}
	typ := reflect.TypeFor[jitLearned]()
	held := 0
	for i := range typ.NumField() {
		f := typ.Field(i)
		if slices.Contains(none, f.Name) || f.Type.Kind() == reflect.Slice && f.Type.Elem().Kind() <= reflect.Uint64 {
			continue
		}
		o := &jitLearned{}
		switch f.Name {
		case "reg", "regLink", "siteDeopts", "regHints", "poly":
			continue // kept, or poly, below
		case "literals":
			o.literals = make([]jitLiteral, 1)
		case "regLitReads":
			o.regLitReads = map[int32]*propCache{1: {}}
		case "cellsPool":
			o.cellsPool = &abi.ObjectPool{}
		case "madePools":
			o.madePools = make([]jitMadePool, 1)
		case "genSteps":
			o.genSteps = make([]jitGenStep, 1)
		case "stepResults":
			o.stepResults = make([]jitStepResult, 1)
		case "genResults":
			o.genResults = make([]jitGenResult, 1)
		case "genMakes":
			o.genMakes = make([]jitGenMake, 1)
		case "creates":
			o.creates = make([]jitCreate, 1)
		case "nativeCalls":
			o.nativeCalls = make([]jitInline, 1)
		case "viaLeaves":
			o.viaLeaves = make([]jitViaLeaf, 1)
		case "inlines":
			o.inlines = make([]jitInline, 1)
		case "settling":
			o.settling = make([]jitInline, 1)
		default:
			t.Errorf("jitLearned.%s: say whether it holds an object, a layout or a function (holds), and here", f.Name)
			continue
		}
		held++
		if !o.holds() {
			t.Errorf("a learned %s is not held", f.Name)
		}
	}
	if held == 0 {
		t.Fatal("no field looked at")
	}
	for _, p := range []jitPolySite{
		{cases: make([]propCache, 1)}, {reads: make([]jitDeepRead, 1)}, {adds: make([]jitDeepAdd, 1)},
		{accessors: make([]jitAccessorCase, 1)}, {accessorFns: make([]jitAccessorFn, 1)}, {missed: make([]jitMissed, 1)},
	} {
		if o := (&jitLearned{poly: []jitPolySite{p}}); !o.holds() {
			t.Errorf("a site's %+v is not held", p)
		}
	}
	if (&jitLearned{poly: []jitPolySite{{mega: true}}}).holds() {
		t.Error("a site at the top of its ladder is held, which holds nothing")
	}
}

// The cells the sites of a function's typed arrays learn their kinds in
// (jitState.lowered) go once the function has: a program evaluated and
// dropped left its functions' until the budget was full.
func TestJITTypedCellsLetGo(t *testing.T) {
	// Serial: collections, forced, before its count.
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	for _, m := range learnedLeftModes {
		t.Run(m.name, func(t *testing.T) {
			// Serial: collections, forced, before its count.
			r := learnedLeftRuntime(t, m.background)
			flushAge := jitStepFlushForTest(r)
			most := 0
			for k := range 12 {
				if _, err := r.Run(compileForTest(t, fmt.Sprintf(`(function () {
					const b = new Int32Array(64)
					function sum(n) { let s = %d; for (let i = 0; i < n; i++) { b[i & 63] = i; s = (s + b[i >> 1 & 63]) | 0 } return s }
					let s = 0
					for (let i = 0; i < 300; i++) s = (s + sum(100)) | 0
					return s
				})()`, k))); err != nil {
					t.Fatal(err)
				}
				learnedLeftWait(r)
				most = max(most, len(r.jit.lowered))
				for range 4 {
					flushAge()
					collectCycle(r)
				}
				flushAge()
			}
			if most == 0 {
				t.Fatal("no function's typed arrays' sites learned: the test does not reach it")
			}
			if n := len(r.jit.lowered); n > 1 {
				t.Errorf("the cells of %d functions left of 12 programs that ended", n)
			}
		})
	}
}
