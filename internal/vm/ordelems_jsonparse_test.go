package vm

import (
	"fmt"
	"testing"
)

// JSON.parse makes an object whose index keys are all below 63 with its
// record's room in its own allocation, and fills the record there at its
// close: one allocation an object. An index given twice keeps its last
// value; keys come back indices first, ascending, then names; an index
// past 62 makes the record apart. With a reviver the object is built as
// before, by its table, and answers the same. The realm has a layout of
// an object literal first, which the parse walks from (parseJSON).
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
			if got := v.String().Go(); got != want+"\n"+want {
				t.Fatalf("got\n%s\nwant\n%s", got, want+"\n"+want)
			}
			objs := globalObject(r, "objs").elemsOf()
			for _, k := range []int{0, 1, 2, 4} {
				if o := objs[k].Object(); !recordInBlock(o) {
					t.Errorf("object %d: its record is not in its own allocation", k)
				}
			}
			inner, _ := objs[2].Object().recordGet(3)
			if !recordInBlock(inner.Object()) {
				t.Error("the nested object's record is not in its own allocation")
			}
			if o := objs[3].Object(); !o.hasRecord() || recordWord(o.recordSlot()) {
				t.Error("an object with an index past 62 has no record apart")
			}
		})
	}
}
