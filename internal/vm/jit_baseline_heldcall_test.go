//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"math"
	"testing"

	weak "github.com/go-quickjs/go-quickjs/internal/weakref"
)

// heldCallCase is a program of three functions made by body with a number
// of its own each, which warm brings into baseline code. start calls the
// first with what has it call the next, and the last look, from script Go
// runs for a call the three functions' code waits for. props and compares
// are how many such calls there are.
type heldCallCase struct {
	name, body, warm, start, want string
	props, compares               int
	// leaf says that the functions are ones a call makes without their
	// frames where it can: the calls of them are then the handlers', and
	// what called them, held nowhere, may be let go of.
	leaf bool
}

var heldCallCases = []heldCallCase{
	{"get", `function (o) { var r = o.p; return r + 10 + %d }`, `shapes[i % 40]`,
		`fs[at++]({ get p() { return next(this) } })`, "38", 3, 0, false},
	{"set", `function (o) { o.p = %d; return o.p === undefined ? 7 : 8 }`, `shapes[i % 40]`,
		`fs[at++]({ set p(v) { next(this) } })`, "7", 3, 0, false},
	{"proxy", `function (o) { var r = o.p; return r + 10 + %d }`, `shapes[i % 40]`,
		`fs[at++](new Proxy({}, { get(t, k, o) { return next(o) } }))`, "38", 3, 0, false},
	{"compare", `function (o) { var k = 10 + %d; for (var i = 0; i < 2; i++) k += i; if (o < 100) return k; return 20 }`, `(i & 1 ? "a" : i)`,
		`fs[at++]({ valueOf() { return next(this) } })`, "11", 0, 3, false},
	{"compare in a leaf", `function (o) { if (o < 100) return 10 + %d; return 20 }`, `(i & 1 ? "a" : i)`,
		`fs[at++]({ valueOf() { return next(this) } })`, "10", 0, 3, true},
}

// TestBaselineHeldAcrossGoCalls has the flush and the room made for other
// code look for baseline code to let go of while Go makes calls the code
// made with no exit and runs script for them -- a getter, a setter, a
// proxy's trap, a valueOf -- three such calls waiting at once, each in a
// native context of its own, in functions that baseline code called: the
// code of all of them is kept, is gone on with, and gives the answers it
// gives undisturbed. Once the calls have returned nothing holds it, and
// the flush lets it go.
func TestBaselineHeldAcrossGoCalls(t *testing.T) {
	t.Parallel()
	for _, c := range heldCallCases {
		for _, room := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/room=%v", c.name, room), func(t *testing.T) {
				t.Parallel()
				regBothMarking(t, func(t *testing.T) {
					heldCallRun(t, c, Config{}, func(r *Runtime, setEpoch func(uint64)) { heldDrop(r.jit, room, setEpoch) })
				})
			})
		}
	}
}

// TestBaselineHeldAcrossCompiles is TestBaselineHeldAcrossGoCalls with
// the room made as a program makes it: the script the calls wait for has
// more functions compiled than the baseline tier's bound holds, all older
// code long unused.
func TestBaselineHeldAcrossCompiles(t *testing.T) {
	t.Parallel()
	for _, c := range heldCallCases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			heldCallRun(t, c, Config{JITMemoryLimit: 128 << 10}, func(r *Runtime, setEpoch func(uint64)) {
				blClearUsed(r.jit)
				old := jitGlobalClosure(r, "old").closureCode
				if old.jitBL == nil {
					countFatalf(t, "old has no baseline code")
				}
				compiles := r.jit.blCompiles
				for i := range 16 {
					setEpoch(r.jit.epoch() + 10*jitCodeAge)
					if _, err := r.Run(compileForTest(t, fmt.Sprintf(`
						for (var j = 0; j < 40; j++) {
							var h = more(%d + j);
							for (var i = 0; i < 40; i++) h(20 + i);
						}`, 40*i))); err != nil {
						t.Fatal(err)
					}
				}
				if old.jitBL != nil || r.jit.blCompiles-compiles < 200 {
					countErrorf(t, "%d baseline compiles under the call, old code kept: %v; want room made for them", r.jit.blCompiles-compiles, old.jitBL != nil)
				}
			})
		})
	}
}

// heldNoStress has baseline code make each call itself: one the stress
// mode has miss is its handler's, and waits nowhere in the code.
func heldNoStress(t *testing.T) {
	setTestSwitch(t, func(c *testConfig) { c.jit.blStress = -1 })
}

func heldCallRun(t *testing.T, c heldCallCase, cfg Config, drop func(r *Runtime, setEpoch func(uint64))) {
	baselineTierForTest(t)
	setEpoch := jitFlushForTest(t)
	jitNoFlushForTest(t)
	setTestSwitch(t, func(c *testConfig) { c.jit.blCount = true })
	heldNoStress(t)
	cfg.JIT = true
	r := newTestRuntime(t, cfg.withNative(true))
	defer r.Close()
	r.SetEvaluator(captureEvaluator)
	codes := func() (all []*closureCode) {
		for i := range 3 {
			all = append(all, jitGlobalClosure(r, fmt.Sprint("f", i)).closureCode)
			if !c.leaf {
				all = append(all, jitGlobalClosure(r, fmt.Sprint("w", i)).closureCode)
			}
		}
		return all
	}
	looks := 0
	heldLook(r, func() error {
		looks++
		return heldLetGo(r, codes(), func() { drop(r, setEpoch) })
	})
	src := `var shapes = [], fs = [], at = 0;
		for (var i = 0; i < 40; i++) { var o = {}; o["a" + i] = 1; o.p = i; shapes.push(o) }
		function next(o) { if (at === 3) { look(); return 5 } return fs[at++](o) }
		function more(k) { return (0, eval)("(function (n) { var s = " + k + "; for (var i = 0; i < n; i++) { s = (s * 31 + i) | 0; if (s & 1) s ^= " + k + " } return s })") }
		function old(n) { var s = 0; for (var i = 0; i < n; i++) s = (s * 7 + i) | 0; return s }
		for (var i = 0; i < 200; i++) old(50);
		`
	for i := range 3 {
		src += fmt.Sprintf("var f%d = "+c.body+", w%d = function (o) { var r = f%d(o); return r }; fs.push(w%d);\n", i, i, i, i, i)
	}
	src += "for (var j = 0; j < 3; j++) for (var i = 0; i < 4000; i++) fs[j](" + c.warm + ");"
	if _, err := r.Run(compileForTest(t, src)); err != nil {
		t.Fatal(err)
	}
	props, compares := r.jit.blGoProps, r.jit.blGoCompares
	v, err := r.Run(compileForTest(t, "String("+c.start+")"))
	if err != nil {
		t.Fatal(err)
	}
	if got := r.strGo(v.String()); got != c.want {
		t.Errorf("got %s, want %s", got, c.want)
	}
	if looks != 1 {
		t.Fatalf("%d looks, want one", looks)
	}
	if p, q := int(r.jit.blGoProps-props), int(r.jit.blGoCompares-compares); p < c.props || q < c.compares {
		t.Errorf("baseline code had Go make %d reads and writes and %d comparisons, want %d and %d at least", p, q, c.props, c.compares)
	}
	heldNone(t, r, codes())
}

// heldLook gives r the global look, which script calls while the code
// under test waits, and which throws what it answers.
func heldLook(r *Runtime, look func() error) {
	r.objSetOwnRaw(r.global, r.atoms.intern("look"), Obj(r.newNativeFunc("look", 0, func(*Runtime, Value, []Value) (Value, error) {
		return Undefined, look()
	})), propDefault)
}

// heldLetGo has drop let go of the baseline code r's cache may, and
// answers with an error, before any is let go of, where the code of one of
// the functions of ccs, all of which wait for a call, is not known held:
// let go of, it would be gone on with. Under stress one may wait in the
// interpreter instead.
func heldLetGo(r *Runtime, ccs []*closureCode, drop func()) error {
	var held []*jitBaseline
	for i, cc := range ccs {
		if cc.jitBL == nil {
			return fmt.Errorf("function %d has no baseline code", i)
		}
		if !r.jit.blOnStack(cc.jitBL) {
			if !countsJudged() {
				// A collection the stress had at the function's call had the
				// interpreter make it, so that it waits there, and its code may
				// go: what it goes on to answer says whether that is so.
				held = append(held, nil)
				continue
			}
			return fmt.Errorf("function %d's baseline code, which waits for a call, is not known held", i)
		}
		held = append(held, cc.jitBL)
	}
	drop()
	for i, cc := range ccs {
		if held[i] != nil && cc.jitBL != held[i] {
			// It is gone on with next.
			panic(fmt.Sprintf("function %d's baseline code was let go of while it waits for a call", i))
		}
	}
	return nil
}

// heldDrop lets go of all of s's baseline code nothing holds: by the
// flush, or to make room for as much as the tier may hold.
func heldDrop(s *jitState, room bool, setEpoch func(uint64)) {
	blClearUsed(s)
	if room {
		setEpoch(s.epoch() + 10*jitCodeAge)
		s.blMakeRoom(s.blBudget())
		return
	}
	s.blFlush(math.MaxUint64)
}

// heldNone checks that no context of r holds an address in the baseline
// code of ccs' functions, whose calls have returned, and that the flush
// lets it go.
func heldNone(t *testing.T, r *Runtime, ccs []*closureCode) {
	t.Helper()
	for i, cc := range ccs {
		b := cc.jitBL
		if b == nil {
			countErrorf(t, "function %d's baseline code is gone", i)
			continue
		}
		lo := b.code.Base()
		for _, c := range r.nativeCtxs {
			if c.after >= lo && c.after < lo+uintptr(b.bytes) {
				t.Errorf("a native context holds an address in function %d's baseline code after its call returned", i)
			}
		}
	}
	// What the frames that ended left in the stack.
	clear(r.stack[r.stackTop:])
	heldDrop(r.jit, false, nil)
	for i, cc := range ccs {
		if cc.jitBL != nil {
			t.Errorf("the flush kept function %d's baseline code, which nothing waits in", i)
		}
	}
}

// TestBaselineHeldAcrossGoThrow has the calls throw, a comparison's and
// then a read's, each caught by the function that made it: its code goes
// on at its exit, and holds no address in it afterwards either.
func TestBaselineHeldAcrossGoThrow(t *testing.T) {
	t.Parallel()
	regBothMarking(t, func(t *testing.T) {
		baselineTierForTest(t)
		heldNoStress(t)
		setEpoch := jitFlushForTest(t)
		jitNoFlushForTest(t)
		r := newTestRuntime(t, Config{JIT: true}.withNative(true))
		defer r.Close()
		codes := func() []*closureCode {
			return []*closureCode{jitGlobalClosure(r, "get").closureCode, jitGlobalClosure(r, "lt").closureCode}
		}
		heldLook(r, func() error {
			return heldLetGo(r, codes(), func() { heldDrop(r.jit, false, setEpoch) })
		})
		if _, err := r.Run(compileForTest(t, `
			function get(o) { try { return o.p } catch (e) { return e + 1 } }
			function lt(o) { try { if (o < 100) return 1; return 2 } catch (e) { return e + 2 } }
			var shapes = [];
			for (var i = 0; i < 40; i++) { var o = {}; o["a" + i] = 1; o.p = i; shapes.push(o) }
			for (var i = 0; i < 4000; i++) { get(shapes[i % 40]); lt(i & 1 ? "a" : i) }`)); err != nil {
			t.Fatal(err)
		}
		v, err := r.Run(compileForTest(t, `String(get({ get p() { throw lt({ valueOf() { look(); throw 40 } }) } }))`))
		if err != nil {
			t.Fatal(err)
		}
		if got := r.strGo(v.String()); got != "43" {
			t.Errorf("got %s, want 43", got)
		}
		heldNone(t, r, codes())
	})
}

// TestBaselineBigIntCallHoldsNothing: a BigInt operator Go makes for
// baseline code leaves no address in the code held once it has returned.
func TestBaselineBigIntCallHoldsNothing(t *testing.T) {
	t.Parallel()
	baselineTierForTest(t)
	heldNoStress(t)
	jitFlushForTest(t)
	jitNoFlushForTest(t)
	r := newTestRuntime(t, Config{JIT: true}.withNative(true))
	defer r.Close()
	v, err := r.Run(compileForTest(t, `
		function mul(a, b) { return a * b }
		var a = 2n ** 80n + 1n;
		for (var i = 0; i < 4000; i++) mul(3n, 5n);
		String(mul(a, a))`))
	if err != nil {
		t.Fatal(err)
	}
	if got, want := r.strGo(v.String()), "1461501637330902918203687250567922248914281955329"; got != want {
		t.Errorf("got %s, want %s", got, want)
	}
	heldNone(t, r, []*closureCode{jitGlobalClosure(r, "mul").closureCode})
}

// TestBaselineDeadCodeHeld has the flush and the room's look meet the
// ordinary and the typed baseline code of a collected module while a
// context holds an address in it: they leave it as they leave a live
// module's, and give it back once nothing holds it.
func TestBaselineDeadCodeHeld(t *testing.T) {
	t.Parallel()
	check := func(t *testing.T, r *Runtime, b *jitBaseline, has func() bool) {
		s, ctx := r.jit, r.nativeCtxs[0]
		ctx.after = b.code.Base() + 16
		s.blFlush(0)
		if !has() {
			t.Fatal("the flush gave back code a context holds an address in")
		}
		s.blVictims(nil, 0)
		if !has() {
			t.Fatal("the room's look gave back code a context holds an address in")
		}
		ctx.after = 0
		clear(r.stack[r.stackTop:])
		s.blFlush(0)
		if has() {
			t.Fatal("the flush kept code of a collected module, which nothing holds")
		}
	}
	// Each entry's register code named as its collection leaves it.
	t.Run("ordinary", func(t *testing.T) {
		t.Parallel()
		baselineTierForTest(t)
		_, r := baselineRunSrc(t, `function f(x) { var s = 0; for (var i = 0; i < x; i++) s += i; return s }
			var t = 0; for (var j = 0; j < 200; j++) t += f(50); String(t)`)
		defer r.Close()
		s, cc := r.jit, jitGlobalClosure(r, "f").closureCode
		u := s.blCodes[weak.Make(cc.reg)]
		if u == nil || u.b == nil {
			t.Fatal("f has no baseline code")
		}
		delete(s.blCodes, weak.Make(cc.reg))
		s.blCodes[weak.Pointer[regCode]{}] = u
		cc.jitBL, cc.jitBLMap, cc.jitBLEntry = nil, 0, 0
		check(t, r, u.b, func() bool { return u.b != nil })
	})
	t.Run("typed", func(t *testing.T) {
		t.Parallel()
		if !blArch() || nativeBaselineTable == 0 || nativeTypedBaselineTable == 0 {
			t.Skip("no typed baseline code in this build")
		}
		r, _, _ := blTypedSetup(t, true, -1, nil)
		u := r.jit.blTypedCodes[0]
		u.rc = weak.Pointer[regCode]{}
		check(t, r, u.b, func() bool { return u.b != nil })
	})
}

// TestBaselineHeldAcrossGoPanic has a host's function panic under such a
// call, which leaves the context's address where it is: the runtime counts
// as running for good, so that nothing of it is released before it is
// collected, whatever code the address names.
func TestBaselineHeldAcrossGoPanic(t *testing.T) {
	t.Parallel()
	baselineTierForTest(t)
	heldNoStress(t)
	r := newTestRuntime(t, Config{JIT: true}.withNative(true))
	heldLook(r, func() error { panic("the host's") })
	if _, err := r.Run(compileForTest(t, `
		function get(o) { return o.p }
		var shapes = [];
		for (var i = 0; i < 40; i++) { var o = {}; o["a" + i] = 1; o.p = i; shapes.push(o) }
		for (var i = 0; i < 4000; i++) get(shapes[i % 40])`)); err != nil {
		t.Fatal(err)
	}
	func() {
		defer func() {
			if p := recover(); p != "the host's" {
				t.Errorf("recovered %v, want the host's panic", p)
			}
		}()
		_, _ = r.Run(compileForTest(t, `get({ get p() { look() } })`))
	}()
	if !r.Running() {
		t.Error("a runtime a panic left counts as running nothing: it may be released with an address in its code held")
	}
}

// TestBaselineHeldUnderTailCalls has a function's baseline code wait for a
// call whose callee gives its frame up to a call in tail position, deep in
// the stack: to a function of script, to a bound one and to a built-in,
// whose rest Go runs, the caller's record popped, before it has the caller
// go on or catch what the call throws. The code is found held all the
// while by the record's word, which none of the frames run in the callee's
// place writes over.
func TestBaselineHeldUnderTailCalls(t *testing.T) {
	t.Parallel()
	for _, room := range []bool{false, true} {
		for _, callee := range []string{"script", "bound", "look"} {
			for _, throws := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/throws=%v/room=%v", callee, throws, room), func(t *testing.T) {
					t.Parallel()
					regBothMarking(t, func(t *testing.T) { heldTailRun(t, callee, throws, room) })
				})
			}
		}
	}
}

func heldTailRun(t *testing.T, callee string, throws, room bool) {
	baselineTierForTest(t)
	heldNoStress(t)
	setEpoch := jitFlushForTest(t)
	jitNoFlushForTest(t)
	r := newTestRuntime(t, Config{JIT: true}.withNative(true))
	defer r.Close()
	codes := func() []*closureCode { return []*closureCode{jitGlobalClosure(r, "caller").closureCode} }
	looks, armed := 0, false
	heldLook(r, func() error {
		if !armed {
			return nil
		}
		looks++
		if err := heldLetGo(r, codes(), func() { heldDrop(r.jit, room, setEpoch) }); err != nil {
			t.Error(err)
			return err
		}
		if throws && callee == "look" {
			return r.throwTypeError("look's")
		}
		return nil
	})
	src := fmt.Sprintf(`
		var throws = false;
		function script(a, b, c) { "use strict"; var x = a, y = b, z = c; look(); if (throws) throw 1; return (x + y + z) * 0 + 5 }
		var bound = script.bind(null, 1);
		function callee(n) { "use strict"; return %s(n, n, n) }
		function caller(n) { var a = n + 1, b = n * 2, r; try { r = callee(n) } catch (e) { r = 9 } return (r === undefined ? 5 : r) + ":" + a + ":" + b }
		function deep(d, n) { with ({}) { if (d === 0) return caller(n) } var v = deep(d - 1, n); return v }
		for (var i = 0; i < 4000; i++) caller(i);
		for (var i = 0; i < 20; i++) deep(40, i)`, callee)
	if _, err := r.Run(compileForTest(t, src)); err != nil {
		t.Fatal(err)
	}
	armed = true
	want := "5:4:6"
	if throws {
		want = "9:4:6"
	}
	v, err := r.Run(compileForTest(t, fmt.Sprintf("throws = %v; deep(40, 3)", throws)))
	if err != nil {
		t.Fatal(err)
	}
	if got := r.strGo(v.String()); got != want {
		t.Errorf("got %s, want %s", got, want)
	}
	if looks != 1 {
		t.Fatalf("%d looks, want one", looks)
	}
	heldNone(t, r, codes())
}
