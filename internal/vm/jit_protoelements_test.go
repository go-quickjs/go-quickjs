//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"slices"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
)

// protoElementsMuts are the ways an element comes onto Array.prototype's
// chain, each applied to o, which is one of the dummies of protoElementsSrc
// but at the run's one turn, where it is the prototype the way is for:
//   - store: an element stored into Object.prototype, an ordinary object;
//   - getter: an accessor defined on an index of Object.prototype;
//   - arraygetter: an accessor defined on an index of Array.prototype;
//   - proto: a new prototype given to Array.prototype, which has an
//     element.
var protoElementsMuts = []struct{ name, real, mut string }{
	{"store", "Object.prototype", "o[3] = 'x';"},
	{"getter", "Object.prototype", "Object.defineProperty(o, 3, acc);"},
	{"arraygetter", "Array.prototype", "Object.defineProperty(o, 3, acc);"},
	{"proto", "Array.prototype", "Object.setPrototypeOf(o, P);"},
}

// protoElementsBodies are what each turn of the loop does after the
// mutation, which an element on the chain changes the answer of:
//   - read: reads a hole and a read past an array's end, each of which
//     reads the prototypes;
//   - push: pushes past the end, whose store calls a setter on the chain;
//   - store: stores past the end, likewise.
var protoElementsBodies = []struct{ name, body string }{
	{"read", "var a = [0, 1, 2, , 4], b = [0, 1, 2]; s += seen(a[3]) + 7 * seen(b[3]);"},
	{"push", "var a = [0, 1, 2]; a.push(i); s += (a.hasOwnProperty(3) ? 1 : 10) + a.length;"},
	{"store", "var a = [0, 1, 2]; a[3] = i; s += (a.hasOwnProperty(3) ? 1 : 10) + a.length;"},
}

// protoElementsSrc is the script of one mutation, one body and one way:
// work's loop applies the mutation at each turn to tg[sel[i]] -- a dummy
// but at the turn whose sel is 5, where it is the prototype -- itself
// ("own") or in brk, a callee the code calls ("callee") or inlines
// ("inlined"), and then runs the body. So the code that breaks the chain's
// emptiness is the code that ran the loop until then, the breaking frame
// itself, and the turns after it run there or past its exit.
func protoElementsSrc(real, mut, body, way string) string {
	step := mut
	if way != "own" {
		step = "brk(o);"
	}
	return fmt.Sprintf(`
var calls = 0;
var acc = { get: function () { calls++; return 'g'; }, set: function (v) { calls += 100; }, configurable: true };
var P = { 3: 'y' };
var tg = [{}, { a: 1 }, { b: 1, c: 2 }, { d: 1 }, { e: 1 }, %s];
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
`, real, mut, step, body)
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
	for _, m := range protoElementsMuts {
		for _, b := range protoElementsBodies {
			for _, way := range []string{"own", "callee", "inlined"} {
				src := protoElementsSrc(m.real, m.mut, b.body, way)
				t.Run(m.name+"/"+b.name+"/"+way, func(t *testing.T) {
					regBothMarkingNative(t, func(t *testing.T) {
						want, plain := "", ""
						for _, tier := range protoElementsTiers {
							got, noBreak := protoElementsRun(t, src, tier, way)
							if tier == "interp" {
								want, plain = got, noBreak
								// The element is seen: a read reads it, a push
								// or a store calls the setter.
								// A data element on the chain leaves a push and a
								// store as they were: they add their own.
								visible := b.name == "read" || m.name == "getter" || m.name == "arraygetter"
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
// that of a run over the dummies alone in the same tier before.
func protoElementsRun(t *testing.T, src, tier, way string) (got, noBreak string) {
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
		return v.String().Go()
	}
	noBreak = run("work(200, none) + ',' + calls")
	for range 2 {
		run("var t = 0; for (var j = 0; j < 500; j++) t += work(20, none); '' + t")
	}
	switch tier {
	case "baseline":
		if len(r.jit.blCodes) == 0 {
			t.Fatal("baseline: no baseline code made")
		}
	case "optimized":
		fn, _ := r.GetProp(Obj(r.Global()), r.Intern("work"))
		e := fn.Object().fn().closure.closureCode.jitReg
		if e == nil || e.code == nil || e.invalid {
			t.Fatal("optimized: work has no valid code")
		}
		inl := jitInlinedNamesForTest(r, "work")
		if way == "inlined" && !slices.Contains(inl, "brk") {
			t.Fatalf("optimized: work's code inlined %v, not brk", inl)
		}
		if way == "callee" && slices.Contains(inl, "brk") {
			t.Fatalf("optimized: work's code inlined brk")
		}
	}
	return run("work(200, at150) + ',' + calls"), noBreak
}
