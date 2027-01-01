//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
)

// protoElementsMuts are the ways an element comes onto Array.prototype's
// chain, each applied to o, which is one of the dummies of protoElementsSrc
// but at the run's one turn, where it is the prototype the way is for:
//   - store: an element stored into Object.prototype, an ordinary object,
//     past a run of holes;
//   - store0, arraystore0: an element stored at the length, 0, of
//     Object.prototype and of Array.prototype, an append, which a native
//     path that appends to an object of its own kind must not make;
//   - arraysite: an element stored into Array.prototype from a site that
//     met only arrays (its dummies), whose code stores by Go's
//     jitStoreElem, which must not store into a watched prototype under
//     the code that called it: the code that answered an array's hole
//     without its prototypes had gone on past the store;
//   - getter: an accessor defined on an index of Object.prototype;
//   - arraygetter: an accessor defined on an index of Array.prototype;
//   - proto: a new prototype given to Array.prototype, which has an
//     element.
var protoElementsMuts = []struct{ name, real, mut, dummies string }{
	{"store", "Object.prototype", "o[3] = 'x';", ""},
	{"store0", "Object.prototype", "o[0] = 'x';", ""},
	{"arraystore0", "Array.prototype", "o[0] = 'x';", ""},
	{"arraysite", "Array.prototype", "o[3] = 'x';", "[], [], [], [], []"},
	{"getter", "Object.prototype", "Object.defineProperty(o, 3, acc);", ""},
	{"arraygetter", "Array.prototype", "Object.defineProperty(o, 3, acc);", ""},
	{"proto", "Array.prototype", "Object.setPrototypeOf(o, P);", ""},
}

// protoElementsBodies are what each turn of the loop does after the
// mutation, which an element on the chain changes the answer of:
//   - read: reads holes, at 3 and at 0, and past an array's end, each of
//     which reads the prototypes;
//   - push: pushes past the end, whose store calls a setter on the chain;
//   - store: stores past the end, likewise;
//   - has: the in operator of a hole, which native code answers itself
//     where the prototypes have no element (mir's keyedHas).
var protoElementsBodies = []struct{ name, body string }{
	{"read", "var a = [0, 1, 2, , 4], b = [0, 1, 2], c = [, 1]; s += seen(a[3]) + 7 * seen(b[3]) + 49 * seen(c[0]);"},
	{"push", "var a = [0, 1, 2]; a.push(i); s += (a.hasOwnProperty(3) ? 1 : 10) + a.length;"},
	{"store", "var a = [0, 1, 2]; a[3] = i; s += (a.hasOwnProperty(3) ? 1 : 10) + a.length;"},
	{"has", "var a = [0, 1, 2, , 4], c = [, 1]; s += (3 in a ? 1 : 10) + (0 in c ? 100 : 1000);"},
}

// protoElementsSrc is the script of one mutation, one body and one way:
// work's loop applies the mutation at each turn to tg[sel[i]] -- a dummy
// but at the turn whose sel is 5, where it is the prototype -- itself
// ("own") or in brk, a callee the code calls ("callee") or inlines
// ("inlined"), and then runs the body. So the code that breaks the chain's
// emptiness is the code that ran the loop until then, the breaking frame
// itself, and the turns after it run there or past its exit.
func protoElementsSrc(real, mut, dummies, body, way string) string {
	step := mut
	if dummies == "" {
		dummies = "{}, { a: 1 }, { b: 1, c: 2 }, { d: 1 }, { e: 1 }"
	}
	if way != "own" {
		step = "brk(o);"
	}
	return fmt.Sprintf(`
var calls = 0;
var acc = { get: function () { calls++; return 'g'; }, set: function (v) { calls += 100; }, configurable: true };
var P = { 3: 'y' };
var tg = [%s, %s];
function seen(v) { return v === undefined ? 1 : v === 'x' ? 10 : v === 'g' ? 100 : v === 'y' ? 1000 : 1e6; }
function brk(o) { %s }
function work(n, sel) {
	var s = 0;
	for (var i = 0; i < n; i++) {
		var o = tg[sel[i]];
		%s
		%s
	}
	return s;
}
function sels(n, at) { var r = []; for (var i = 0; i < n; i++) r.push(i === at ? 5 : i %% 5); return r; }
var none = sels(200, -1), at150 = sels(200, 150);
`, dummies, real, mut, step, body)
}

// protoElementsTiers are the tiers a script runs in: the Go handler
// table, the native handlers, the baseline tier alone and the optimizing
// tier (with the baseline beside it).
var protoElementsTiers = []string{"interp", "native", "baseline", "optimized"}

// TestJITProtoElementsMidLoop puts an element on Array.prototype's chain
// -- stored into Object.prototype, an accessor on an index of either
// prototype, a new prototype of Array.prototype that has one -- from a
// loop that reads holes and past arrays' ends, pushes or stores past their
// ends, at one turn of 200, from the loop's own frame, from a callee it
// calls and from one it inlines, in each tier, idle and while the
// collector marks. Every tier's answer is the Go table's: the turns after
// the element came read it, and a push or a store past the end calls the
// setter on the chain instead of adding an element. Code that took the
// prototypes for empty must not run past the turn that filled one.
func TestJITProtoElementsMidLoop(t *testing.T) {
	t.Parallel()
	for _, m := range protoElementsMuts {
		for _, b := range protoElementsBodies {
			for _, way := range []string{"own", "callee", "inlined"} {
				src := protoElementsSrc(m.real, m.mut, m.dummies, b.body, way)
				t.Run(m.name+"/"+b.name+"/"+way, func(t *testing.T) {
					t.Parallel()
					regBothMarkingNative(t, func(t *testing.T) {
						want, plain := "", ""
						for _, tier := range protoElementsTiers {
							got, noBreak := protoElementsRun(t, src, tier, way, !strings.Contains(m.name, "store") && m.name != "arraysite")
							if tier == "interp" {
								want, plain = got, noBreak
								// The element is seen: a read reads it, a push
								// or a store calls the setter.
								// A data element on the chain leaves a push and a
								// store as they were: they add their own.
								visible := b.name == "read" || b.name == "has" || m.name == "getter" || m.name == "arraygetter"
								if visible == (want == plain) {
									t.Fatalf("the Go table's answer %s, without the element %s: the element seen is %v", want, plain, !visible)
								}
								continue
							}
							if got != want {
								t.Errorf("%s: %s, want the Go table's %s", tier, got, want)
							}
						}
					})
				})
			}
		}
	}
}

// protoElementsRun runs src in a runtime of tier's -- warmed by work's
// runs over the dummies, then run once with the prototype at turn 150 --
// and returns that run's answer, with its calls of the accessors, and
// that of a run over the dummies alone in the same tier before. In the
// optimizing tier, work's code depends on the no-elements protector and
// the break invalidates it; builtin says the mutation is a built-in's
// (defineProperty, setPrototypeOf), from whose call a native callee
// returns to the code's lazy exit.
func protoElementsRun(t *testing.T, src, tier, way string, builtin bool) (got, noBreak string) {
	t.Helper()
	cfg := Config{}
	switch tier {
	case "interp":
		cfg = cfg.withNative(false)
	case "native":
		cfg = cfg.withNative(true)
	case "baseline":
		setTestSwitch(t, func(c *testConfig) { c.jit.baselineTier, c.jit.baselineOnly = true, true })
		cfg = Config{JIT: true}.withNative(true)
	case "optimized":
		setTestSwitch(t, func(c *testConfig) { c.jit.baselineTier, c.jit.baselineOnly = false, false })
		jitTestSwitch(t, func(jc *jitTestConfig) {
			jc.noInline = func(fn *bytecode.Function) bool { return way == "callee" && fn.Name == "brk" }
		})
		cfg = Config{JIT: true}.withNative(true)
	}
	r := newTestRuntime(t, cfg)
	defer r.Close()
	if cfg.JIT {
		jitDefaultsForTest(r)
	}
	if _, err := r.Run(compileForTest(t, src)); err != nil {
		t.Fatal(err)
	}
	run := func(code string) string {
		t.Helper()
		v, err := r.Run(compileForTest(t, code))
		if err != nil {
			t.Fatalf("%s: %s: %v", tier, code, err)
		}
		return r.strGo(v.String())
	}
	noBreak = run("work(200, none) + ',' + calls")
	// Runs enough for the tier's code to be made, which is checked below; the
	// handlers want no more than their caches filled.
	warm := 500
	if !cfg.JIT {
		warm = 10
	}
	for range 2 {
		run(fmt.Sprintf("var t = 0; for (var j = 0; j < %d; j++) t += work(20, none); '' + t", warm))
	}
	switch tier {
	case "baseline":
		if len(r.jit.blCodes) == 0 {
			t.Fatal("baseline: no baseline code made")
		}
	case "optimized":
		fn, _ := r.GetProp(Obj(r.Global()), r.Intern("work"))
		e := r.objFn(fn.Object()).closure.closureCode.jitReg
		if e == nil || e.code == nil || e.invalid {
			t.Fatal("optimized: work has no valid code")
		}
		inl := jitInlinedNamesForTest(r, "work")
		if way == "inlined" && !slices.Contains(inl, "brk") {
			t.Fatalf("optimized: work's code inlined %v, not brk", inl)
		}
		// Every body's code leaves the prototypes unchecked for what it
		// does to an array -- a push, a store past the end, a has-check, or
		// a read of a hole of an array escape analysis leaves unmade (read's
		// a[3] and c[0], undefined) -- so work's code depends on the
		// no-elements protector for every body.
		if !e.code.NoElements() {
			t.Fatalf("optimized: work's code depends on the no-elements protector: false, want true")
		}
		if way == "callee" && slices.Contains(inl, "brk") {
			t.Fatalf("optimized: work's code inlined brk")
		}
	}
	var breaks, lazy uint64
	if r.jit != nil {
		breaks, lazy = r.jit.depBreaks, r.jit.lazyExits
	}
	got = run("work(200, at150) + ',' + calls")
	if tier == "optimized" {
		// The break invalidated work's code; where a callee the code called
		// natively broke it in a built-in it called natively, the callee
		// returned to the code's lazy exit. A store the callee makes
		// itself is refused there (jitStoreElem, jitKeyedWrite) and made
		// by the interpreter, past the callee's exit, which finishes the
		// caller's call from its state as the callee's frame unwinds.
		if r.jit.depBreaks == breaks {
			t.Error("optimized: the break invalidated no code")
		}
		if way == "callee" && builtin && r.jit.lazyExits == lazy {
			t.Error("optimized: no native call returned to the lazy exit")
		}
	}
	return got, noBreak
}

// noElementsSrc's work pushes onto and stores past the end of an array of
// the realm's, which its code does natively, its prototypes unchecked
// while the realm's no-elements protector holds.
const noElementsSrc = `
function work(n) {
	var s = 0;
	for (var i = 0; i < n; i++) {
		var a = [0, 1, 2];
		a.push(i);
		a[4] = i;
		s += a.length + (a.hasOwnProperty(3) ? 1 : 10) + (a[3] === i ? 100 : 1000);
	}
	return s;
}
`

// TestJITNoElementsBreaks changes the realm's prototypes between runs of
// code that depends on the no-elements protector, each way an element, an
// index or a prototype comes onto Array.prototype's chain, and the ways
// that leave it as it was: the code is invalid after a break and valid
// after the rest, its answers the Go table's either way, and the code
// compiled after a break no longer depends on the protector, which is
// broken for good, as V8's is. A break in another realm leaves this
// realm's protector and code alone.
func TestJITNoElementsBreaks(t *testing.T) {
	t.Parallel()
	acc := "{ get: function () { return 'g' }, set: function (v) {}, configurable: true }"
	cases := []struct {
		name, change string
		breaks       bool
	}{
		{"array-element", "Array.prototype[0] = 'x'", true},
		{"object-element", "Object.prototype[0] = 'x'", true},
		{"array-accessor", "Object.defineProperty(Array.prototype, 3, " + acc + ")", true},
		{"object-accessor", "Object.defineProperty(Object.prototype, 3, " + acc + ")", true},
		{"array-length", "Array.prototype.length = 3", true},
		{"array-far", "Array.prototype[100000] = 'x'", true},
		{"object-far", "Object.prototype[100000] = 'x'", true},
		{"array-readonly", "Object.defineProperty(Array.prototype, 3, { value: 'r', writable: false, configurable: true })", true},
		{"array-proto", "Object.setPrototypeOf(Array.prototype, {})", true},
		{"named", "Array.prototype.foo = 1; Object.prototype.bar = 2; delete Array.prototype.foo", false},
		{"other-realm", "", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			regBothMarkingNative(t, func(t *testing.T) {
				change := func(r *Runtime) {
					t.Helper()
					if tc.change == "" {
						re := keepRealm(t, r)
						if _, err := r.RunIn(re, compileForTest(t, "Array.prototype[0] = 'x'; Object.prototype[1] = 'y'")); err != nil {
							t.Fatal(err)
						}
						return
					}
					if _, err := r.Run(compileForTest(t, tc.change)); err != nil {
						t.Fatal(err)
					}
				}
				// An answer, or the error thrown: a read-only element on the
				// chain makes a push throw.
				show := func(r *Runtime, code string) string {
					t.Helper()
					v, err := r.Run(compileForTest(t, code))
					if err != nil {
						return "threw " + err.Error()
					}
					return r.strGo(v.String())
				}
				ref := newTestRuntime(t, Config{}.withNative(false))
				defer ref.Close()
				show(ref, noElementsSrc+"''")
				change(ref)
				want := show(ref, "'' + work(20)")

				r := newTestRuntime(t, Config{JIT: true}.withNative(true))
				defer r.Close()
				jitDefaultsForTest(r)
				show(r, noElementsSrc+"''")
				warm := "var t = 0; for (var j = 0; j < 500; j++) t += work(20); '' + t"
				for range 2 {
					show(r, warm)
				}
				fn, _ := r.GetProp(Obj(r.Global()), r.Intern("work"))
				cl := r.objFn(fn.Object()).closure
				e := cl.closureCode.jitReg
				if e == nil || e.code == nil || e.invalid || !e.code.NoElements() {
					t.Fatal("work has no valid code that depends on the no-elements protector")
				}
				breaks := r.jit.depBreaks
				change(r)
				// A break invalidates the code. A change that leaves the
				// protector as it was may still change a prototype's layout,
				// which the code's method reads take as compiled (a chain's
				// validity cell): named does, other-realm does not.
				if tc.breaks && (!e.invalid || r.jit.depBreaks == breaks) || tc.name == "other-realm" && (e.invalid || r.jit.depBreaks != breaks) {
					t.Fatalf("after the change, work's code invalid %v, %d codes invalidated; want broken %v", e.invalid, r.jit.depBreaks-breaks, tc.breaks)
				}
				watched := r.objFlags(r.proto.array)&r.objFlags(r.proto.object)&objElemsWatched != 0
				if watched == tc.breaks {
					t.Fatalf("the prototypes watched %v after the change", watched)
				}
				if got := show(r, "'' + work(20)"); got != want {
					t.Fatalf("after the change: %s, want the Go table's %s", got, want)
				}
				// Compiled again: after a break, without the prototypes.
				for range 2 {
					show(r, warm)
				}
				if got := show(r, "'' + work(20)"); got != want {
					t.Fatalf("compiled again: %s, want the Go table's %s", got, want)
				}
				// Valid code, which does not depend on a broken protector: code
				// compiled with the prototypes after the break would be refused
				// at each install, and compiled again without end. (Where a
				// push throws at work's first turn, no run of it gets far
				// enough to be compiled.)
				if strings.HasPrefix(want, "threw") {
					return
				}
				if e := cl.closureCode.jitReg; e == nil || e.code == nil || e.invalid || e.code.NoElements() == tc.breaks {
					t.Fatalf("compiled again, work has no valid code, or its code depends on the protector: %+v", e)
				}
			})
		})
	}
}
