//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
)

// TestBaselineMegaMiss runs reads and writes at sites that have given up
// their own entries (megamorphic) in baseline code, of every kind of
// answer the probes find nothing for and Go makes (nativeBLProp): an own
// field of a shape not met before, a prototype's field, an addition (a
// transition), a getter and a setter, a proxy's traps, a primitive
// receiver, a frozen object's write in sloppy and in strict code, and a
// getter and a setter that throw, caught in the same function, and a
// getter writing bindings its function's block holds in registers across
// the read; the interpreter's answers, with the collector idle and
// marking.
func TestBaselineMegaMiss(t *testing.T) {
	baselineTierForTest(t)
	for _, strict := range []bool{false, true} {
		t.Run(fmt.Sprint("strict=", strict), func(t *testing.T) {
			prefix := ""
			if strict {
				prefix = `"use strict";`
			}
			src := prefix + `
			var log = [];
			function shapes(i) { var o = {}; o["k" + (i % 40)] = i; o.p = i; return o; }
			var proto = { get p() { log.push("get"); return 7 }, set p(v) { log.push("set" + v) } };
			var bad = { get p() { throw new Error("getter") }, set p(v) { throw new Error("setter") } };
			var px = new Proxy({}, { get(t, k) { return "trap:" + String(k) }, set(t, k, v) { log.push("pset" + v); return true } });
			var frozen = Object.freeze({ p: 1 });
			function rd(o) { try { return o.p } catch (e) { return "threw:" + e.message } }
			function wr(o, v) { try { o.p = v; return "ok" } catch (e) { return "threw:" + e.message } }
			function fresh(j) { return Object.create({ p: j }) }
			var out = [];
			for (var i = 0; i < 400; i++) {
				var kinds = [shapes(i), fresh(i), Object.create(proto), bad, px, frozen, "str", 5, true];
				for (var k = 0; k < kinds.length; k++) {
					var o = kinds[k];
					out.push(String(rd(o)));
					out.push(wr(o, i));
					if (typeof o === "object" && o !== px && o !== bad && o !== frozen) out.push(String(rd(o)));
				}
				var add = {}; add["q" + (i % 50)] = 1; out.push(wr(add, i), String(add.p));
			}
			function held(n) {
				var k = 1, s = 0, d = 0.5, os = [];
				for (var i = 0; i < 40; i++) { var o = {}; o["h" + i] = i; o.p = i; os.push(o) }
				os.push({ get p() { k = k + 10; d = d * 2; return 2 } });
				for (var i = 0; i < n; i++) { var o = os[i % os.length]; s = s + k * 2 + d; s = s + o.p; s = s + k + d }
				return s + ":" + k + ":" + d;
			}
			out.push(held(4100));
			out.join(",") + "|" + log.length + ":" + log.slice(-6).join(",")`
			baselineSameMarking(t, src)
			setTestSwitch(t, func(c *testConfig) { c.jit.blCount = true })
			_, r := baselineRunSrc(t, src)
			defer r.Close()
			if r.jit.blGoProps == 0 {
				t.Error("no megamorphic read or write made by Go from baseline code")
			}
			if n := r.jit.blRuns[bytecode.RGetProp] + r.jit.blRuns[bytecode.RSetProp]; n != 0 {
				t.Errorf("get_prop and set_prop ran by their handlers %d times", n)
			}
		})
	}
}

// TestBaselinePolyProtoMega reads a prototype's property, in baseline
// code, at a site that meets an object made on a fresh prototype each turn:
// the site has given up (TestPolyProtoMissesGiveUp), and its misses are Go's
// called from the code (nativeBLProp), not its handler's and an exit's.
func TestBaselinePolyProtoMega(t *testing.T) {
	baselineTierForTest(t)
	// Its reads counted as the code makes them: not stressed, whatever
	// QJS_BLSTRESS says, whose misses are the stress's.
	setTestSwitch(t, func(c *testConfig) { c.jit.blCount, c.jit.blStress = true, -1 })
	src := `function f(n) { var j, s = 0, o; for (j = 0; j < n; j++) { o = Object.create({ x: j }); o.y = 1; s += o.x + o.y; } return s }
	for (var k = 0; k < 20; k++) f(1000); String(f(1000))`
	want := nativeRunSrc(t, src, false)
	got, r := baselineRunSrc(t, src)
	defer r.Close()
	if got != want {
		t.Fatalf("baseline %s, the interpreter %s", got, want)
	}
	// Two sites a turn, o.x's and o.y's, and o.y = 1's addition.
	if n := r.jit.blGoProps; n < 2*10000 {
		t.Errorf("Go made %d reads and writes from baseline code, want at least %d", n, 2*10000)
	}
}

// A write at a site that has given up its own entries, to an object with
// no shape -- Object.create(null) before its first property, as jshint's
// tables are -- goes to the handler: the megamorphic write's routine read
// the layout's fields through a nil shape and faulted. Natively, the
// collector idle and marking.
func TestBaselineMegaWriteShapeless(t *testing.T) {
	baselineTierForTest(t)
	src := `function set(o, v) { o.x = v; return o; }
	var objs = [];
	for (var i = 0; i < 24; i++) { var o = {}; o["p" + i] = i; objs.push(o); }
	var s = 0;
	for (var k = 0; k < 300; k++) {
		for (var j = 0; j < objs.length; j++) s += set(objs[j], k).x;
		var bare = set(Object.create(null), k);
		s += bare.x + Object.keys(bare).length;
	}
	String(s)`
	baselineSameMarking(t, src)
}

// baselineMegaStepSrc reads, calls a method of and writes objects at
// sites compiled while they met two shapes, then meeting 24, which the
// handlers' step gives up past its fills (TestBaselineMissEntersMegaStep):
// sites of round's own, which baseline code runs, where a leaf function's
// would be the native handlers' leaf calls'; and at sites meeting
// primitives and an object. more runs the rounds of 24 shapes on.
const baselineMegaStepSrc = `
var Proto = { m: function () { return this.x * 2 } };
var mixed = [1, "s", true, { a: 1 }];
function make(i, n) { var o = Object.create(Proto); o.x = i; o.y = -i; o["k" + (i % n)] = i; return o }
function list(n) { var a = []; for (var i = 0; i < 96; i++) a.push(make(i, n)); return a }
function round(objs) {
	var s = 0;
	for (var i = 0; i < objs.length; i++) { var o = objs[i]; o.y = i; s += o.x + o.m() + o.y }
	return s;
}
// Primitives' misses and an object's, which the step's way tells apart.
function prims(n) {
	var s = 0;
	for (var i = 0; i < n; i++) { var q = mixed[i & 3]; q.z = i; s += (q.valueOf() === q ? 1 : 0) + (q.length === undefined ? 1 : 2) }
	return s;
}
var t = 0, two = list(2);
for (var k = 0; k < 40; k++) t += round(two);
var many = list(24);
for (var k = 0; k < 10; k++) t += round(many);
for (var k = 0; k < 20; k++) t += prims(400);
function more(n) { var s = 0; for (var k = 0; k < n; k++) s += round(many); return String(s) }
String(t)`

// TestBaselineMissEntersMegaStep checks that baseline code's misses of
// get_prop's, get_method_w's and set_prop's entries enter the handler's
// megamorphic step (baseline.Layout's MegaEntry, by the miss's way,
// megaTails) and answer as the interpreter does: at sites that give up
// after their compile, by the step's fills and then the realm's shared
// cache, and -- the shape tree full, as other programs leave it, every
// object's layout its own -- at sites whose one entry is the dictionary
// objects', read and written natively by the step. Once the sites have
// filled, 60 rounds of 96 objects leave native code a few times, with the
// collector idle and marking.
func TestBaselineMissEntersMegaStep(t *testing.T) {
	if blLayout.MegaEntry == [3]uint64{} {
		t.Skip("no handlers' megamorphic steps in this build")
	}
	baselineTierForTest(t)
	setTestSwitch(t, func(c *testConfig) { c.jit.blCount = true })
	want := nativeRunSrc(t, baselineMegaStepSrc+`
; String(t) + "/" + more(60)`, false)
	for _, full := range []bool{false, true} {
		for _, marking := range []bool{false, true} {
			t.Run(fmt.Sprintf("full=%v/marking=%v", full, marking), func(t *testing.T) {
				nativeCounting(t)
				nativeMarking(t, marking)
				fn := compileForTest(t, baselineMegaStepSrc)
				r := newTestRuntime(t, Config{JIT: true}.withNative(true))
				defer r.Close()
				if full {
					fillTreeForTest(t, r)
				}
				v, err := r.Run(fn)
				if err != nil {
					t.Fatal(err)
				}
				more, _ := r.GetProp(Obj(r.Global()), r.Intern("more"))
				before := nativeExitOps(t)
				m, err := r.Call(more, Undefined, []Value{Float(60)})
				if err != nil {
					t.Fatal(err)
				}
				after := nativeExitOps(t)
				if got := v.String().Go() + "/" + m.String().Go(); got != want {
					t.Fatalf("baseline %s, the interpreter %s", got, want)
				}
				if full {
					if o := globalObject(r, "many").elemsOf()[0].Object(); !r.dictObject(o) {
						t.Fatal("an object past the cap is no dictionary object")
					}
				}
				if n, _, _, _, _ := r.jitBLStats(); n == 0 {
					t.Fatal("no baseline code made")
				}
				for i, op := range []bytecode.ROp{bytecode.RGetProp, bytecode.RGetMethodW, bytecode.RSetProp} {
					if r.jit.blMegaMisses[i] == 0 {
						t.Errorf("no miss of %s went to its megamorphic step", op)
					}
					if n := after[op] - before[op]; n > 16 {
						t.Errorf("%s left native code %d times in 60 rounds", op, n)
					}
				}
				if r.jit.blGoProps > 200 {
					t.Errorf("Go made %d reads and writes from baseline code", r.jit.blGoProps)
				}
			})
		}
	}
}
