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
	setTestSwitch(t, func(c *testConfig) { c.jit.blCount = true })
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
