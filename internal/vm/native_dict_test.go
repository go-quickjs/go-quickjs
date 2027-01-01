//go:build amd64 || arm64

package vm

import (
	"fmt"
	"strings"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
)

// nativeDictSrc reads and writes objects whose layouts are their own, where the
// layout they start from leads to as many as it may (maxShapeFanout). A site meeting
// such objects remembers them all by one entry (dictShape), which the
// native handlers answer as vm's dictRead does: an own property found in
// the object's table, a method the entry found on its prototype, a write
// of an own property in place. A key found nowhere is Go's, whose entry
// remembers no such read (fillDictCache).
const nativeDictSrc = `
var PointProto = { sum: function () { return this.x + this.y } };
function point(x, y) { var o = Object.create(PointProto); o.x = x; o.y = y; return o }
// Half of them with more properties than a table is scanned for, whose
// layouts have an index.
function wide(x, y) { var o = point(x, y); for (var k = 0; k < 12; k++) o["f" + k] = k; return o }
var objs = [];
for (var i = 0; i < 64; i++) objs.push(i & 1 ? wide(i, 2 * i) : point(i, 2 * i));
function readOwn(o) { return o.x }
function readProto(o) { return o.sum() }
function readAbsent(o) { return o.missing === undefined ? 1 : 0 }
function write(o, v) { o.y = v }
function absent() { var s = 0; for (var i = 0; i < objs.length; i++) s += readAbsent(objs[i]); return s }
function loop(n) {
	var s = 0;
	for (var k = 0; k < n; k++)
		for (var i = 0; i < objs.length; i++) {
			var o = objs[i];
			write(o, i + k);
			s += readOwn(o) + readProto(o);
		}
	return s;
}
`

// TestNativeDictObjectsPastTheFanout checks that objects past the most layouts
// one may lead to are read and written natively: their
// layouts are their own, and the sites meeting them, which keep an entry
// for all of them, had left every read and write to Go -- Web Tooling's
// esprima after four other tools in one runtime, 2.5 times as slow. Each
// operation leaves at most a few times, as its site fills, and the answers
// are a runtime's of room's, native and with the Go table, the collector
// idle and marking.
func TestNativeDictObjectsPastTheFanout(t *testing.T) {
	// Serial: counts native exits (nativeCounting), which holds the
	// collector off.
	if !regNativeBuilt {
		t.Skip("no native handlers")
	}
	run := func(t *testing.T, full bool) (string, [256]int64) {
		r := newTestRuntime(t, Config{}.withNative(true))
		defer r.Close()
		proto, rest, _ := strings.Cut(nativeDictSrc, "\nfunction point")
		if _, err := r.Run(compileForTest(t, proto+"Object.create(PointProto); Object.create(PointProto)")); err != nil {
			t.Fatal(err)
		}
		if full {
			crowdLayouts(r)
		}
		if _, err := r.Run(compileForTest(t, "function point"+rest)); err != nil {
			t.Fatal(err)
		}
		if full {
			if o := r.objElems(globalObject(r, "objs"))[0].Object(); !r.dictObject(o) {
				t.Fatal("a point past the fanout is no dictionary object")
			}
		}
		fn, _ := r.GetProp(Obj(r.Global()), r.Intern("loop"))
		if _, err := r.Call(fn, Undefined, []Value{Float(4)}); err != nil {
			t.Fatal(err)
		}
		before := nativeExitOps(t)
		v, err := r.Call(fn, Undefined, []Value{Float(50)})
		if err != nil {
			t.Fatal(err)
		}
		after := nativeExitOps(t)
		var d [256]int64
		for i := range d {
			d[i] = after[i] - before[i]
		}
		a, _ := r.GetProp(Obj(r.Global()), r.Intern("absent"))
		av, err := r.Call(a, Undefined, nil)
		if err != nil {
			t.Fatal(err)
		}
		return fmt.Sprint(v.Number(), av.Number()), d
	}
	for _, marking := range []bool{false, true} {
		t.Run(map[bool]string{false: "idle", true: "marking"}[marking], func(t *testing.T) {
			nativeCounting(t)
			nativeMarking(t, marking)
			want, _ := run(t, false)
			got, exits := run(t, true)
			if got != want {
				t.Fatalf("past the cap: %s, with room %s", got, want)
			}
			for _, op := range []bytecode.ROp{bytecode.RGetProp, bytecode.RGetMethodW, bytecode.RSetProp} {
				if n := exits[op]; n > 4 {
					t.Errorf("%s left native code %d times in 50 rounds of 64 dictionary objects, want none", op, n)
				}
			}
		})
	}
	t.Run("nonative", func(t *testing.T) {
		if got, want := nativeRunSrc(t, nativeDictSrc+"String(loop(20))", false), nativeRunSrc(t, nativeDictSrc+"String(loop(20))", true); got != want {
			t.Fatalf("Go table %s, native %s", got, want)
		}
	})
}

// TestNativeDictObjectOnceStaysNative checks that a site of one layout
// meeting a dictionary object once -- one a key was deleted from -- goes
// on reading the objects of its layout natively, and reads the dictionary
// object right.
func TestNativeDictObjectOnceStaysNative(t *testing.T) {
	// Serial: counts native exits (nativeCounting), which holds the
	// collector off.
	if !regNativeBuilt {
		t.Skip("no native handlers")
	}
	nativeCounting(t)
	r := newTestRuntime(t, Config{}.withNative(true))
	defer r.Close()
	if _, err := r.Run(compileForTest(t, `
		function P(a) { this.a = a; this.b = 2 * a }
		var shared = [];
		for (var i = 0; i < 32; i++) shared.push(new P(i));
		var d = new P(5); delete d.a; d.c = 1; d.a = 7;
		function rd(o) { return o.b }
		function sum(n) { var s = 0; for (var k = 0; k < n; k++) for (var i = 0; i < shared.length; i++) s += rd(shared[i]); return s }
		sum(4)`)); err != nil {
		t.Fatal(err)
	}
	if !r.dictObject(globalObject(r, "d")) {
		t.Fatal("d is no dictionary object")
	}
	rd, _ := r.GetProp(Obj(r.Global()), r.Intern("rd"))
	if v, err := r.Call(rd, Undefined, []Value{Obj(globalObject(r, "d"))}); err != nil || v.Number() != 10 {
		t.Fatalf("rd(d) = %v, %v; want 10", v, err)
	}
	sum, _ := r.GetProp(Obj(r.Global()), r.Intern("sum"))
	before := nativeExitOps(t)
	v, err := r.Call(sum, Undefined, []Value{Float(50)})
	if err != nil || v.Number() != 49600 {
		t.Fatalf("sum(50) = %v, %v; want 49600", v, err)
	}
	if n := nativeExitOps(t)[bytecode.RGetProp] - before[bytecode.RGetProp]; n != 0 {
		t.Errorf("the site's reads of its own layout left native code %d times after it met a dictionary object", n)
	}
}
