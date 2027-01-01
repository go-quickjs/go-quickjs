//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"strings"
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
	t.Parallel()
	baselineTierForTest(t)
	for _, strict := range []bool{false, true} {
		t.Run(fmt.Sprint("strict=", strict), func(t *testing.T) {
			t.Parallel()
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
	t.Parallel()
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
	t.Parallel()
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
// cache, and -- the objects' first layout leading to as many as it may, every
// object's layout its own -- at sites whose one entry is the dictionary
// objects', which the code reads and writes itself. Once the sites have
// filled, 60 rounds of 96 objects leave native code a few times, with the
// collector idle and marking.
func TestBaselineMissEntersMegaStep(t *testing.T) {
	// Serial: counts native exits (nativeCounting), which holds the
	// collector off.
	if blLayout.MegaEntry == [3]uint64{} {
		t.Skip("no handlers' megamorphic steps in this build")
	}
	baselineTierForTest(t)
	setTestSwitch(t, func(c *testConfig) { c.jit.blCount = true })
	want := nativeRunSrc(t, baselineMegaStepSrc+`
; String(t) + "/" + more(60)`, false)
	proto, rest, _ := strings.Cut(baselineMegaStepSrc, "\nvar mixed")
	for _, full := range []bool{false, true} {
		for _, marking := range []bool{false, true} {
			t.Run(fmt.Sprintf("full=%v/marking=%v", full, marking), func(t *testing.T) {
				nativeCounting(t)
				nativeMarking(t, marking)
				r := newTestRuntime(t, Config{JIT: true}.withNative(true))
				defer r.Close()
				if _, err := r.Run(compileForTest(t, proto+"\nObject.create(Proto); Object.create(Proto)")); err != nil {
					t.Fatal(err)
				}
				if full {
					crowdLayouts(r)
				}
				v, err := r.Run(compileForTest(t, "var mixed"+rest))
				if err != nil {
					t.Fatal(err)
				}
				keepValue(t, r, v)
				more, _ := r.GetProp(Obj(r.Global()), r.Intern("more"))
				before := nativeExitOps(t)
				m, err := r.Call(more, Undefined, []Value{Float(60)})
				if err != nil {
					t.Fatal(err)
				}
				after := nativeExitOps(t)
				if got := r.strGo(v.String()) + "/" + r.strGo(m.String()); got != want {
					t.Fatalf("baseline %s, the interpreter %s", got, want)
				}
				if full {
					if o := r.objElems(globalObject(r, "many"))[0].Object(); !r.dictObject(o) {
						t.Fatal("an object made anew is no dictionary object")
					}
				}
				if n, _, _, _, _ := r.jitBLStats(); n == 0 {
					t.Fatal("no baseline code made")
				}
				for i, op := range []bytecode.ROp{bytecode.RGetProp, bytecode.RGetMethodW, bytecode.RSetProp} {
					// The reads and writes of dictionary objects are the
					// code's own (TestBaselineDictEntryRead).
					if r.jit.blMegaMisses[i] == 0 && !full {
						t.Errorf("no miss of %s went to its megamorphic step", op)
					}
					if n := after[op] - before[op]; n > 16 {
						t.Errorf("%s left native code %d times in 60 rounds", op, n)
					}
				}
				if r.jit.blGoProps > 200 {
					countErrorf(t, "Go made %d reads and writes from baseline code", r.jit.blGoProps)
				}
			})
		}
	}
}

// baselineDictSrc reads and writes objects made once the shape tree is
// full, each of a layout of its own, at sites whose one entry is the
// dictionary objects' (vm's dictShape): own properties of tables scanned
// and of tables with an index, a method and a field of the prototype, and
// of the prototype's prototype. make makes them, and loop runs the sites.
const baselineDictSrc = `
var Base = { k: 3 };
var Proto = Object.create(Base);
Proto.m = function () { return this.x + 1 };
Proto.z = 2;
// fresh gives each a key of its own first, so that its layout is new:
// past the most a layout may lead to, its own.
function point(i, fresh) { var o = Object.create(Proto); if (fresh) o["n" + i] = i; o.x = i; o.y = -i; return o }
// Half of them with more properties than a table is scanned for.
function wide(i, fresh) { var o = point(i, fresh); for (var k = 0; k < 12; k++) o["f" + k] = k; return o }
function make(fresh) { var a = []; for (var i = 0; i < 64; i++) a.push(i & 1 ? wide(i, fresh) : point(i, fresh)); return a }
var objs = make(false);
function loop(n) {
	var s = 0;
	for (var k = 0; k < n; k++)
		for (var i = 0; i < objs.length; i++) {
			var o = objs[i];
			o.y = k - i;
			s += o.x + o.y + o.z + o.k + o.m();
		}
	return String(s);
}
`

// TestBaselineDictEntryRead checks that baseline code reads and writes a
// site's entry for dictionary objects itself: by the routines its sites
// call where the entry was the one for them at the compile (baseline's
// dictRoutine and dictWriteRoutine), and by the routines their misses
// try first where the code was compiled before the sites met any
// (dictMissRoutine, dictWriteMissRoutine) -- the handlers' read and write
// of such an entry, propread's. get_prop, get_method_w and set_prop miss
// nothing once their sites are filled, and leave native code never; the
// interpreter's answers, with the collector idle and marking.
func TestBaselineDictEntryRead(t *testing.T) {
	// Serial: counts native exits (nativeCounting), which holds the
	// collector off.
	if blLayout.Props.CtxDictShape == 0 {
		t.Skip("no reads of dictionary objects' entries in this build")
	}
	baselineTierForTest(t)
	// Its misses counted as the code makes them: not stressed, whatever
	// QJS_BLSTRESS says, whose misses are the stress's.
	setTestSwitch(t, func(c *testConfig) { c.jit.blCount, c.jit.blStress = true, -1 })
	want := nativeRunSrc(t, baselineDictSrc+"loop(4) + loop(50)", false)
	call := func(t *testing.T, r *Runtime, name string, args ...Value) Value {
		fn, _ := r.GetProp(Obj(r.Global()), r.Intern(name))
		v, err := r.Call(fn, Undefined, args)
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
	for _, early := range []bool{false, true} {
		for _, marking := range []bool{false, true} {
			t.Run(fmt.Sprintf("early=%v/marking=%v", early, marking), func(t *testing.T) {
				nativeCounting(t)
				nativeMarking(t, marking)
				r := newTestRuntime(t, Config{JIT: true}.withNative(true))
				defer r.Close()
				proto, rest, _ := strings.Cut(baselineDictSrc, "\nfunction loop")
				rest = "function loop" + rest
				if _, err := r.Run(compileForTest(t, proto)); err != nil {
					t.Fatal(err)
				}
				if !early {
					crowdLayouts(r)
					rest += "objs = make(true)"
				}
				if _, err := r.Run(compileForTest(t, rest)); err != nil {
					t.Fatal(err)
				}
				if early {
					// The code compiled on objects of shared layouts, then the
					// objects made anew with a key none of them has.
					call(t, r, "loop", Float(40))
					if n, _, _, _, _ := r.jitBLStats(); n == 0 {
						t.Fatal("no baseline code made on the first objects")
					}
					crowdLayouts(r)
					if _, err := r.Run(compileForTest(t, "objs = make(true)")); err != nil {
						t.Fatal(err)
					}
				}
				if o := r.objElems(globalObject(r, "objs"))[1].Object(); !r.dictObject(o) {
					t.Fatal("an object made anew is no dictionary object")
				}
				first := keepValue(t, r, call(t, r, "loop", Float(4)))
				misses, mega := r.jit.blMisses, r.jit.blMegaMisses
				before := nativeExitOps(t)
				v := call(t, r, "loop", Float(50))
				after := nativeExitOps(t)
				if got := r.strGo(first.String()) + r.strGo(v.String()); got != want {
					t.Fatalf("baseline %s, the interpreter %s", got, want)
				}
				if n, _, _, _, _ := r.jitBLStats(); n == 0 {
					t.Fatal("no baseline code made")
				}
				for i, op := range []bytecode.ROp{bytecode.RGetProp, bytecode.RGetMethodW, bytecode.RSetProp} {
					if n := r.jit.blMisses[op] - misses[op]; n != 0 {
						t.Errorf("%s missed %d times in 50 rounds (%d of them to its megamorphic step)", op, n, r.jit.blMegaMisses[i]-mega[i])
					}
					if n := after[op] - before[op]; n != 0 {
						t.Errorf("%s left native code %d times in 50 rounds", op, n)
					}
				}
			})
		}
	}
}

// TestBaselineMegaAddNoRoom adds a property, in baseline code, at a site
// that has given up its entries, to objects of literals of many layouts,
// whose tables have no room past their own properties: the realm's cache
// of additions finds the addition (megaWriteRoutine), and the set
// routine's addition (setAdd) finds no room, a miss -- which had gone to
// the read of a site's entry for dictionary objects with no entry in RCX,
// and faulted (Octane's Typescript). The interpreter's answers, the
// collector idle and marking.
func TestBaselineMegaAddNoRoom(t *testing.T) {
	t.Parallel()
	baselineTierForTest(t)
	var b strings.Builder
	b.WriteString("function kinds(i) {\n\tswitch (i % 24) {\n")
	for k := range 24 {
		fmt.Fprintf(&b, "\tcase %d: return {", k)
		for p := 0; p <= k%6; p++ {
			fmt.Fprintf(&b, "k%d_%d: %d, ", k, p, p)
		}
		b.WriteString("}\n")
	}
	b.WriteString(`	}
}
function run(n) {
	var s = 0;
	for (var i = 0; i < n; i++) { var o = kinds(i); o.q = i; o.r = -i; s += o.q + o.r + Object.keys(o).length }
	return s;
}
var t = 0;
for (var k = 0; k < 40; k++) t += run(96);
String(t)`)
	src := b.String()
	want := nativeRunSrc(t, src, false)
	for _, marking := range []bool{false, true} {
		t.Run(fmt.Sprint("marking=", marking), func(t *testing.T) {
			t.Parallel()
			nativeMarking(t, marking)
			got, r := baselineRunSrc(t, src)
			defer r.Close()
			if got != want {
				t.Errorf("baseline %s, the interpreter %s", got, want)
			}
			if n, _, _, _, _ := r.jitBLStats(); n == 0 {
				t.Error("no baseline code made")
			}
		})
	}
}
