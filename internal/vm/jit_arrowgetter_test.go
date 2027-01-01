//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"testing"
)

// TestJITArrowGetterCalledNatively reads, from a loop native code runs,
// properties objects have as their own getters, each an arrow that reads
// no this -- an export's getter, as a bundler defines it on a module's
// exports object: Object.defineProperty(exports, name, {get: () => (name)})
// -- one small enough to inline, one too large to, and an arrow setter.
// Native code calls each itself (accessorOf, accessorCall, accessorInline):
// past the first window, the property operations Go makes are none. Every
// one of the 3,000 reads and writes a window was Go's while the three
// refused every arrow.
func TestJITArrowGetterCalledNatively(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	srcs := map[string]string{
		"inlined": `
			var a = {}, b = {}, total = 0;
			(function () {
				"use strict";
				let A = 3, B = 4;
				Object.defineProperty(a, "A", {enumerable: true, get: () => (A)});
				Object.defineProperty(b, "B", {enumerable: true, get: () => (B)});
			})();
			function step(j) { return a.A * j + b.B }
			function drive(n) { var s = 0; for (var j = 0; j < n; j++) s += step(j); total += s; return total }`,
		"called": `
			var a = {}, total = 0;
			(function () {
				"use strict";
				let A = 3;
				Object.defineProperty(a, "A", {enumerable: true, get: () => {
					` + jitTooLargeToInline("A < 0") + `
					return A;
				}});
			})();
			function step(j) { return a.A * j }
			function drive(n) { var s = 0; for (var j = 0; j < n; j++) s += step(j); total += s; return total }`,
		"setter": `
			var a = {}, total = 0, kept = 0;
			Object.defineProperty(a, "S", {enumerable: true, get: () => kept, set: v => { kept = v }});
			function step(j) { a.S = j; return kept }
			function drive(n) { var s = 0; for (var j = 0; j < n; j++) s += step(j); total += s; return total }`,
	}
	for _, name := range []string{"inlined", "called", "setter"} {
		for _, marking := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/marking=%v", name, marking), func(t *testing.T) {
				t.Parallel()
				if marking {
					jitMarkingForTest(t)
				}
				counts := jitOwnAccessorWindows(t, srcs[name], 6)
				for i, n := range counts[1:] {
					if n != 0 {
						t.Fatalf("window %d: %d property calls of Go, want 0 (every window: %v)", i+1, n, counts)
					}
				}
			})
		}
	}
}

// arrowGetterSetup is a few modules' exports, each with getters that are
// arrows, as a bundler's eval form makes them -- one strict eval a module,
// the getters reading the module's own bindings -- and the getters that
// still leave their reads to Go: arrows that read their this, a super or
// a direct eval. Each round reads them from functions native code runs.
const arrowGetterSetup = `
var mods = [];
function define(o, d) { for (var k in d) Object.defineProperty(o, k, {enumerable: true, configurable: true, get: d[k]}) }
// A module whose bindings are read before they are set, as a circular
// import reads them: let, const and class.
var early = {};
var earlyInit = (function* () {
	"use strict";
	define(early, {L: () => (L), C: () => (C), K: () => (K)});
	yield;
	let L = 1;
	const C = 2;
	class K {}
	yield;
})();
earlyInit.next();
function readTDZ(n) {
	var out = "", thrown = 0, stacks = {};
	for (var i = 0; i < n; i++) {
		var l = 0, c = 0, k = "";
		try { l = early.L } catch (e) { thrown++; stacks[e.name + ": " + e.message + " | " + e.stack] = 1 }
		try { c = early.C } catch (e) { thrown++; stacks[e.name + ": " + e.message + " | " + e.stack] = 1 }
		try { k = typeof early.K } catch (e) { thrown++; stacks[e.name + ": " + e.message + " | " + e.stack] = 1 }
		out = String(l + c) + k;
	}
	return thrown + " of " + 3 * n + " threw | " + Object.keys(stacks).join(" || ") + " | " + out;
}
(0, eval)('"use strict"; var mod = {}; mods.push(mod); let count = 0; var name = "one"; define(mod, {count: () => (count), name: () => (name), bump: () => () => ++count}); globalThis.setName = v => { name = v };');
(0, eval)('"use strict"; var mod = {}; mods.push(mod); define(mod, {twice: () => (mods[0].count * 2), thrower: () => { if (mods[0].count % 97 === 96) throw new RangeError("at " + mods[0].count); return 1 }, deep: () => (mod.depth > 0 ? (mod.depth--, mod.deep + 1) : (mod.depth = 5, 0)), tail: () => helper(mods[0].count), alloc: () => ({v: mods[0].count, w: [mods[0].count, 1, 2]}), mixed: () => (mods[0].count > 2300 ? "s" + mods[0].count : mods[0].count)}); mod.depth = 5; function helper(x) { return x + 1 }');
var thisMod = {};
(function () {
	var self = this;
	define(thisMod, {t: () => this === self, nested: () => (() => this === self)(), ev: () => eval("this") === self});
}).call({tag: 1});
class Base { who() { return "base" } }
var superMod = {};
class Derived extends Base { install() { define(superMod, {s: () => super.who()}) } }
new Derived().install();
var ntMod = {}, argMod = {};
function NT() { define(ntMod, {nt: () => new.target === NT}) }
new NT();
function ARGS() { define(argMod, {first: () => arguments[0], n: () => arguments.length}) }
ARGS(41, 42);
// A getter on a prototype.
function P() {}
var protoBinding = 10;
Object.defineProperty(P.prototype, "pg", {get: () => protoBinding});
var pobj = new P();
// A sloppy arrow whose frame's receiver a stack trace reads: the this
// it captured, as the interpreter's call gives it, not the read's receiver.
var sloppyMod = {}, lexSelf = this;
function peekFrames() {
	var old = Error.prepareStackTrace;
	Error.prepareStackTrace = function (e, sites) { return sites };
	var sites = new Error().stack;
	Error.prepareStackTrace = old;
	var a = sites[1];
	return String(a.getThis() === lexSelf) + "," + String(a.getThis() === sloppyMod) + "," + a.getFunctionName();
}
define(sloppyMod, {peek: () => peekFrames()});
function thisSeen(n) {
	for (var i = 0, seen = ""; i < n; i++) {
		seen = sloppyMod.peek;
		if (seen.slice(0, 4) !== "true") break;
	}
	return seen + "," + i;
}
// Many modules' objects at one site, each its own getter.
var many = [];
for (var m = 0; m < 12; m++) { var o = {}; (function (v) { define(o, {v: () => v}) })(m); many.push(o) }
function readMany(n, k) { var s = 0; for (var i = 0; i < n; i++) s += many[i % k].v; return s }
function readMods(n) {
	var a = mods[0], b = mods[1], s = 0, bump = a.bump;
	for (var i = 0; i < n; i++) {
		bump();
		s += a.count + b.twice + b.deep + b.tail + b.alloc.w[0];
		try { s += b.thrower } catch (e) { s += e.message.length }
	}
	return s + a.name;
}
function readMixed(n) { var b = mods[1], out = ""; for (var i = 0; i < n; i++) out = String(b.mixed); return out }
function readThis(n) { var s = ""; for (var i = 0; i < n; i++) s = [thisMod.t, thisMod.nested, thisMod.ev, superMod.s, ntMod.nt, argMod.first, argMod.n].join(); return s }
function readProto(n) { var s = 0; for (var i = 0; i < n; i++) { s += pobj.pg; if (i === n >> 1) protoBinding++ } return s }
function redefine(k) { Object.defineProperty(mods[0], "count", {enumerable: true, configurable: true, get: () => k}) }
`

// arrowGetterRounds read arrowGetterSetup's getters warm, cold and
// redefined, each round's answer compared with the interpreter's.
var arrowGetterRounds = []string{
	`readTDZ(50)`, `readTDZ(50)`,
	`readMods(200)`, `readMods(2000)`,
	`readMixed(500)`, `(readMods(150), readMixed(3000))`,
	`readThis(300)`, `readThis(300)`,
	`readProto(400)`, `readProto(400)`,
	`readMany(300, 1)`, `readMany(300, 2)`, `readMany(300, 4)`, `readMany(300, 5)`, `readMany(600, 12)`,
	`(setName("two"), readMods(300))`,
	`(redefine(7), readMods(300))`, `(redefine("x"), readMods(300))`,
	`thisSeen(1)`, `thisSeen(500)`, `(readMods(500), thisSeen(500))`,
	// The bindings set at last: the same sites, now reading values.
	`(earlyInit.next(), readTDZ(10))`,
}

// TestJITArrowGetterAgrees runs arrowGetterSetup's rounds against the
// interpreter: in both tiers and the optimizing tier alone, compiled at
// once and in the background, under the stress's budgets and
// deoptimizations, idle and with the collector marking. An arrow getter's
// binding read before it is set throws the interpreter's ReferenceError,
// stack and all, inlined or called; one other code changes reads its
// value; one redefined is read again; an arrow that reads its this, a
// super, new.target, its maker's arguments or a direct eval answers as the
// interpreter's; and a sloppy one's frame shows a stack trace the this it
// captured, not the receiver the read gave it.
func TestJITArrowGetterAgrees(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	stresses := []jitStressConfig{{}, {background: true}, {threshold: true, budget: 3}, {threshold: true, budget: 3, deopt: 7}, {threshold: true, budget: 1, deopt: 2}}
	for _, tiers := range []string{"optimizing", "both"} {
		for _, marking := range []bool{false, true} {
			for _, c := range stresses {
				t.Run(fmt.Sprintf("%s/marking=%v/%+v", tiers, marking, c), func(t *testing.T) {
					t.Parallel()
					setTestSwitch(t, func(tc *testConfig) {
						if tiers == "both" {
							tc.jit.baselineTier, tc.jit.baselineFirst = true, true
						} else {
							tc.jit.noBaseline = true
						}
					})
					if marking {
						jitMarkingForTest(t)
					}
					arrowGetterAgrees(t, c)
				})
			}
		}
	}
}

// arrowGetterAgrees is jitAgreesForTestWith's, for arrowGetterSetup's
// rounds, both runtimes compiling eval's code as the public package does
// (captureEvaluator): a module's strict eval, an arrow's direct one.
func arrowGetterAgrees(t *testing.T, c jitStressConfig) {
	t.Helper()
	want := newTestRuntime(t, Config{})
	t.Cleanup(func() { want.Close(); want.ReleaseClosed() })
	r := jitRuntimeForTest(t, Config{JIT: true})
	r.jitStress = c
	for _, rt := range []*Runtime{want, r} {
		rt.SetEvaluator(captureEvaluator)
		if _, err := rt.Run(compileForTest(t, arrowGetterSetup)); err != nil {
			t.Fatal(err)
		}
	}
	for i, src := range arrowGetterRounds {
		src = "''+(" + src + ")"
		wv, werr := want.Run(compileForTest(t, src))
		if werr != nil {
			t.Fatalf("round %d (%s): interpreter's error %v", i, src, werr)
		}
		gv, gerr := r.Run(compileForTest(t, src))
		if gerr != nil {
			t.Fatalf("round %d (%s): error %v, interpreter's answer %s", i, src, gerr, want.strGo(wv.String()))
		}
		if got, want := r.strGo(gv.String()), want.strGo(wv.String()); got != want {
			t.Fatalf("round %d (%s): got %s, interpreter %s", i, src, got, want)
		}
		t.Logf("round %d: %s", i, r.strGo(gv.String()))
	}
}
