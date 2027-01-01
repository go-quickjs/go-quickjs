package vm

import (
	"strings"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/heap"
)

// JSON.stringify reads the strings it writes where they lie in the engine's
// heap: it had made a Go copy of each, two allocations a string, and walked a
// rope again at every call.
func TestJSONStringifyCopiesNoString(t *testing.T) {
	// Serial: counts allocations.
	r := newTestRuntime(t, Config{})
	defer r.Close()
	if _, err := r.Run(compileForTest(t, `
		var words = [], rope = "";
		for (var i = 0; i < 1000; i++) words.push("word " + i + (i % 3 ? " plain" : " \u00e9\u4e2d"));
		for (var i = 0; i < 1000; i++) rope += "piece " + i;
		function strings() { return JSON.stringify(words).length }
		function long() { return JSON.stringify(rope).length }`)); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		call string
		want int
	}{{"strings()", 15889}, {"long()", 8892}} {
		prog := compileForTest(t, c.call)
		run := func() {
			if v, err := r.Run(prog); err != nil || !r.SameValue(v, Int(c.want)) {
				t.Fatalf("%s: %v, %v, want %d", c.call, v, err, c.want)
			}
		}
		run()
		holdCollector(t)
		if n := allocsPerRun(t, r, 20, uint64(c.want)+few/2, run); n > 20 && allocsOrdinary() {
			countErrorf(t, "%s allocates %v times a call, want the call's own few", c.call, n)
		}
	}
	skipUnlessAllocsOrdinary(t)
}

// A long string that is much of the JSON it was read from is a slice of it,
// as a substring is, and a short one, one with an escape and one from wider
// text a string of its own.
func TestJSONParseLongStringIsSlice(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{})
	defer r.Close()
	long := strings.Repeat("abcdefgh", 100)
	for _, c := range []struct {
		name, text string
		slice      bool
	}{
		{"long", `"` + long + `"`, true},
		{"in an array", ` [ "` + long + `" ]`, true},
		{"escape", `"` + long + `\n"`, false},
		{"escape first", `"\u0041` + long + `"`, false},
		{"short", `["abc","` + long + `"]`, false},
		{"small part", `["` + long[:80] + `","` + long + `"]`, false},
		{"wide", `["` + long + `","é"]`, false},
	} {
		s := r.newString(c.text)
		v, _, err := parseJSONOf[struct{}](r, s, false)
		if err != nil {
			t.Fatal(c.name, err)
		}
		if v.IsObject() {
			if v, err = r.getValueProp(v, r.atoms.intern("0")); err != nil {
				t.Fatal(c.name, err)
			}
		}
		if got := r.heap.Header(heap.Ref(v.String())).Kind == heap.KindSliceString; got != c.slice {
			t.Errorf("%s: a slice %v, want %v", c.name, got, c.slice)
		}
		want := long
		switch c.name {
		case "escape":
			want += "\n"
		case "escape first":
			want = "A" + long
		case "short":
			want = "abc"
		case "small part":
			want = long[:80]
		}
		if got := r.strGo(v.String()); got != want {
			t.Errorf("%s: %q, want %q", c.name, got, want)
		}
	}
}
