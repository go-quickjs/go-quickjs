package vm

import (
	"fmt"
	"strings"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/heap"
)

// JSON.parse makes an object whose index keys are all below 63 with a record
// of one word, of room for those keys, and fills it at its close. An index
// given twice keeps its last value; keys come back indices first, ascending,
// then names; an index past 62 makes the record a dense one. With a reviver
// the object is built as before, by its table, and answers the same. The
// realm has a layout of an object literal first, which the parse walks from
// (parseJSON).
func TestJSONParseRecordInBlock(t *testing.T) {
	t.Parallel()
	const want = `{"0":"b","1":"c","2":"a"}|0,1,2;{"5":2,"x":3}|5,x;{"3":{"0":3,"1":2},"x":1}|3,x;{"1":2,"70":1}|1,70;{"0":0,"1":1,"x":2}|0,1,x`
	for _, native := range []bool{false, true} {
		t.Run(fmt.Sprintf("native=%v", native), func(t *testing.T) {
			t.Parallel()
			r := newTestRuntime(t, nativeConfig(native))
			defer r.Close()
			v, err := r.Run(compileForTest(t, `
				var warm = {x: 1};
				var text = '[{"2":"a","0":"b","1":"c"},{"5":1,"5":2,"x":3},{"x":1,"3":{"1":2,"0":3}},{"70":1,"1":2},{"1":1,"x":2,"0":0}]';
				function show(objs) { return objs.map(function (o) { return JSON.stringify(o) + "|" + Object.keys(o).join(","); }).join(";"); }
				var objs = JSON.parse(text);
				show(objs) + "\n" + show(JSON.parse(text, function (k, v) { return v; }))`))
			if err != nil {
				t.Fatal(err)
			}
			if got := r.strGo(v.String()); got != want+"\n"+want {
				t.Fatalf("got\n%s\nwant\n%s", got, want+"\n"+want)
			}
			objs := r.objElems(globalObject(r, "objs"))
			for _, k := range []int{0, 1, 2, 4} {
				if o := objs[k].Object(); !recordInBlock(r, o) {
					t.Errorf("object %d: its record is not a word record", k)
				}
			}
			inner, _ := r.recordGet(objs[2].Object(), 3)
			if !recordInBlock(r, inner.Object()) {
				t.Error("the nested object's record is not a word record")
			}
			if o := objs[3].Object(); !r.objHasRecord(o) || recordInBlock(r, o) {
				t.Error("an object with an index past 62 has no record apart")
			}
		})
	}
}

// jsonFilledSrc holds what JSON.parse makes of objects of every size it fills
// at once -- in the object, apart, and apart with cards -- and of index keys in
// any order, beside what the same text makes as an object literal.
const jsonFilledSrc = `
	function text(names, indices) {
		var kv = [];
		for (var i = 0; i < names; i++) kv.push('"k' + i + '":' + (i % 3 ? '{"v":"' + i + 'x"}' : i));
		indices.forEach((i, at) => kv.push('"' + i + '":["i' + i + 'at' + at + '"]'));
		return "{" + kv.join() + "}";
	}
	function say(o) { return Reflect.ownKeys(o).map(k => { var d = Object.getOwnPropertyDescriptor(o, k); return k + "=" + JSON.stringify(d) }).join() }
	var bad = [], kept = [];
	for (var names of [0, 2, 17, 78, 79, 513])
		for (var indices of [[], [0, 1, 2], [2, 0, 1], [5, 5], [1, 5, 1], [0, 62, 63], [1, 100000, 7], Array.from({ length: 63 }, (_, i) => 62 - i)]) {
			var s = text(names, indices), o = JSON.parse(s);
			collect();
			var l = (0, eval)("(" + s + ")"), revived = JSON.parse(s, function (k, v) { if (k === "k1") collect(); return v });
			collect();
			kept.push(o); if (kept.length > 20) kept.shift();
			if (say(o) !== say(l)) bad.push("parsed " + s.slice(0, 80));
			if (say(revived) !== say(l)) bad.push("revived " + s.slice(0, 80));
			o.late = {}; o[9] = {}; l.late = {}; l[9] = {};
			collect();
			if (say(o) !== say(l)) bad.push("grown " + s.slice(0, 80));
		}
	var p = JSON.parse('{"a":1,"__proto__":{"x":[1]},"3":"three","a":{"b":2},"1":"one","3":["3"]}');
	collect();
	bad.push(say(p), Object.getPrototypeOf(p) === Object.prototype);
	bad.join("\n")`

const jsonFilledWant = `1={"value":"one","writable":true,"enumerable":true,"configurable":true},` +
	`3={"value":["3"],"writable":true,"enumerable":true,"configurable":true},` +
	`a={"value":{"b":2},"writable":true,"enumerable":true,"configurable":true},` +
	`__proto__={"value":{"x":[1]},"writable":true,"enumerable":true,"configurable":true}` + "\ntrue"

func TestJSONParseFillsObjects(t *testing.T) {
	t.Parallel()
	for _, steps := range []bool{false, true} {
		t.Run(fmt.Sprintf("steps=%v", steps), func(t *testing.T) {
			t.Parallel()
			c := &testConfig{heapChecks: &heap.Checks{Remembered: 1, Poison: true}}
			if steps {
				c.heapSteps = &heap.StepMode{On: true, Small: true, Every: 1, Objects: 300, Hold: 3}
			}
			r := newTestRuntime(t, Config{test: c})
			collectToldForTest(t, r)
			r.SetEvaluator(captureEvaluator)
			if got := stressRun(t, r, jsonFilledSrc); got != jsonFilledWant {
				t.Errorf("got\n%.2000s\nwant\n%s", got, jsonFilledWant)
			}
		})
	}
}

// Filled at once, an object that is old already tells of what it is given: by
// itself, where its values are in it or apart, or by the cards that have them.
func TestJSONFillTellsAnOldObject(t *testing.T) {
	t.Parallel()
	for _, n := range []int{2, maxBlockRoom + 1, 1100} {
		t.Run(fmt.Sprint(n), func(t *testing.T) {
			t.Parallel()
			r := newTestRuntime(t, Config{test: &testConfig{heapChecks: &heap.Checks{Remembered: 1, Poison: true}}})
			defer r.heap.CloseHandleScope(r.heap.OpenHandleScope())
			var keys strings.Builder
			for i := range n {
				fmt.Fprintf(&keys, "o.k%d = 0; ", i)
			}
			stressRun(t, r, "var o = {}; "+keys.String()+`""`)
			o := r.newShapedLiteral(r.objShape(globalObject(r, "o")), ClassObject, n)
			r.heap.PinRef(heap.Ref(o))
			r.heap.CollectMinor()
			vals := make([]Value, n)
			for i := range vals {
				vals[i] = Int(i)
			}
			last := r.newObj(0, ClassObject)
			vals[n-1] = Obj(last)
			r.initJSONProps(o, vals)
			if l := r.heap.Unremembered(); len(l) != 0 {
				t.Errorf("not told of: %q", l)
			}
			r.heap.CollectMinor()
			if got := r.objGetOwn(o, r.atoms.intern(fmt.Sprintf("k%d", n-1))).value(); got != Obj(last) || r.heap.IsYoung(heap.Ref(last)) {
				t.Errorf("the last property is %v after a collection, want the object given", got)
			}
		})
	}
}
