package vm

import (
	"strconv"
	"strings"
	"testing"
)

// JSON.stringify makes a layout's jsonLayout -- its keys and their text --
// as it writes the second object of the layout, and none for a layout only
// one object has. The walk asks about each object twice, as it looks for its
// toJSON and as it writes it: taken for two objects, the two questions had
// a jsonLayout made for every layout, each object's own keys' included,
// which nothing read again.
func TestJSONLayoutMadeOnSecondObject(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{})
	defer r.Close()
	v, err := r.Run(compileForTest(t, `
		var once = [], twice = []
		for (var i = 0; i < 50; i++) {
			var o = {a: 1}
			o["k" + i] = i
			once.push(o)
		}
		for (var i = 0; i < 3; i++) twice.push({b: i, c: true})
		JSON.stringify(once) + "|" + JSON.stringify(twice)`))
	if err != nil {
		t.Fatal(err)
	}
	var want strings.Builder
	want.WriteByte('[')
	for i := range 50 {
		if i > 0 {
			want.WriteByte(',')
		}
		want.WriteString(`{"a":1,"k` + strconv.Itoa(i) + `":` + strconv.Itoa(i) + `}`)
	}
	want.WriteString(`]|[{"b":0,"c":true},{"b":1,"c":true},{"b":2,"c":true}]`)
	if got := r.strGo(v.String()); got != want.String() {
		t.Fatalf("got %s\nwant %s", got, want.String())
	}
	made := 0
	for _, e := range r.objElems(globalObject(r, "once")) {
		s := r.objShape(e.Object())
		if s.unique || s.loose {
			t.Fatalf("an object of its own keys has a layout of its own; want a shared one, as the test is about those")
		}
		if s.side != nil && s.side.json != nil {
			made++
		}
	}
	if made != 0 {
		t.Errorf("%d jsonLayouts made for 50 layouts each met once; want 0", made)
	}
	tw := r.objElems(globalObject(r, "twice"))
	s := r.objShape(tw[0].Object())
	if s.side == nil || s.side.json == nil {
		t.Fatalf("no jsonLayout for a layout met three times")
	}
	for _, e := range tw[1:] {
		if r.objShape(e.Object()) != s {
			t.Fatalf("the objects of one literal have different layouts")
		}
	}
}

// A layout's jsonLayout made at its second object says what the first
// object, written the long way, said of toJSON: a toJSON on the prototype is
// called for every object of the layout, the first and those after.
func TestJSONLayoutSecondObjectToJSON(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{})
	defer r.Close()
	v, err := r.Run(compileForTest(t, `
		function P(x) { this.x = x }
		P.prototype.toJSON = function () { return "p" + this.x }
		var list = [new P(1), new P(2), new P(3), {x: 4}, {x: 5}]
		var out = JSON.stringify(list)
		P.prototype.toJSON = undefined
		out + "|" + JSON.stringify(list)`))
	if err != nil {
		t.Fatal(err)
	}
	const want = `["p1","p2","p3",{"x":4},{"x":5}]|[{"x":1},{"x":2},{"x":3},{"x":4},{"x":5}]`
	if got := r.strGo(v.String()); got != want {
		t.Fatalf("got %s, want %s", got, want)
	}
}
