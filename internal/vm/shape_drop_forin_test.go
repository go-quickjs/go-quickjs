package vm

import "testing"

// for-in's start moves an object off a layout a sweep dropped before the
// loop keeps the layout (startForIn, once toObject has the object): with
// the native handlers and without, and where a loop took the layout's
// keys before the sweep. The loop then sees the object's keys, and the
// object is of the layout the tree holds for them. Without the move the
// cursor keeps the dropped layout, which no cache may.
func TestForInStartMovesDroppedLayout(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name   string
		native bool
		before string
	}{
		{"go table", false, ``},
		{"native", true, ``},
		{"go table, keys taken before", false, `var seen = 0; for (var k0 in o) seen++;`},
		{"native, keys taken before", true, `var seen = 0; for (var k0 in o) seen++;`},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			r := newTestRuntime(t, Config{}.withNative(c.native))
			defer r.Close()
			if _, err := r.Run(compileForTest(t, `var warm = JSON.parse('{"warm":1}'); var o = JSON.parse('{"q1":1,"uniq":2}'); `+c.before)); err != nil {
				t.Fatal(err)
			}
			o := globalObject(r, "o")
			sweepShapes[struct{}](r.shapes)
			if r.objShape(o).marks&shapeDropped == 0 {
				t.Fatalf("the sweep kept o's layout")
			}
			v, err := r.Run(compileForTest(t, `var keys = []; for (var k in o) keys.push(k); keys.join()`))
			if err != nil {
				t.Fatal(err)
			}
			if got := r.strGo(v.String()); got != "q1,uniq" {
				t.Errorf("for-in's keys = %q, want %q", got, "q1,uniq")
			}
			if r.objShape(o).marks&shapeDropped != 0 {
				t.Errorf("o is still of the dropped layout after for-in's start")
			}
			if again := JSONParse(t, r, `{"q1":1,"uniq":2}`); r.objShape(o) != r.objShape(again) {
				t.Errorf("o of layout %p, the next object of its keys %p", r.objShape(o), r.objShape(again))
			}
		})
	}
}
