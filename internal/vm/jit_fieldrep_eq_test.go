//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"strings"
	"testing"
)

// fieldEqSrc compares the values of two fields, f and g, of objects made by
// one constructor that sets both to null first -- the fields an object, null
// or undefined: a field of the shape's Nullable representation -- with ==
// and === and their negations, and each with null and undefined, for every
// pair of an object, null, undefined and a second object; a turn of 200
// rounds, so that cmp is compiled, its fields read by the code compiled.
const fieldEqSrc = `
function Holder() { this.f = null; this.g = null; }
function cmp(h) {
	var a = h.f, b = h.g;
	return [a == b, a === b, a != b, a !== b, a == null, a === null, a == undefined, a === undefined].join();
}
var o1 = {x: 1}, o2 = {x: 2};
var vals = [o1, null, undefined, o2];
var out;
for (var k = 0; k < 200; k++) {
	out = [];
	for (var i = 0; i < 4; i++) for (var j = 0; j < 4; j++) {
		var h = new Holder(); h.f = vals[i]; h.g = vals[j];
		out.push(cmp(h));
	}
}
out.join(";")
`

// fieldEqWant is the specification's answers for fieldEqSrc's pairs: ==
// equates null and undefined and nothing else of them, === nothing of
// different kinds, and an object equals itself alone.
func fieldEqWant() string {
	kinds := []string{"o1", "null", "undefined", "o2"}
	nullish := func(k string) bool { return k == "null" || k == "undefined" }
	b := func(v bool) string {
		if v {
			return "true"
		}
		return "false"
	}
	var out []string
	for _, a := range kinds {
		for _, c := range kinds {
			loose := a == c || nullish(a) && nullish(c)
			strict := a == c
			out = append(out, strings.Join([]string{
				b(loose), b(strict), b(!loose), b(!strict),
				b(nullish(a)), b(a == "null"), b(nullish(a)), b(a == "undefined"),
			}, ","))
		}
	}
	return strings.Join(out, ";")
}

// TestFieldNullableEquality compares the fields of a Nullable
// representation -- an object, null or undefined -- with == and ===, each
// pair of an object, null, undefined and a second object, in the
// interpreter, in baseline code made at each function's first run, and in
// optimized code compiled at each function's first call: every answer the
// specification's. Code that tells an object in such a field by its pointer
// word alone must still tell null from undefined where === asks, and equate
// them where == does.
func TestFieldNullableEquality(t *testing.T) {
	t.Parallel()
	want := fieldEqWant()
	modes := []struct {
		name string
		cfg  func(*testConfig)
		jit  bool
		thr  bool
	}{
		{"interpreter", nil, false, false},
		{"baseline", func(c *testConfig) { c.jit.baselineFirst, c.jit.baselineOnly, c.jit.baselineTier = true, true, false }, true, false},
		{"optimized", func(c *testConfig) { c.jit.noBaseline = true }, true, true},
	}
	for _, m := range modes {
		t.Run(m.name, func(t *testing.T) {
			t.Parallel()
			if m.cfg != nil {
				setTestSwitch(t, m.cfg)
			}
			r := newTestRuntime(t, Config{JIT: m.jit}.withNative(true))
			defer r.Close()
			if m.jit {
				jitDefaultsForTest(r)
				r.jitStress.threshold = m.thr
			}
			v, err := r.Run(compileForTest(t, fieldEqSrc))
			if err != nil {
				t.Fatal(err)
			}
			if got := regNativeShow(r, v, nil); got != want {
				t.Fatalf("got  %s\nwant %s", got, want)
			}
			if m.thr {
				fn, _ := r.GetProp(Obj(r.Global()), r.Intern("cmp"))
				if !r.jitRegHas(r.objFn(fn.Object()).closure) {
					t.Fatal("cmp has no optimized code")
				}
			}
			if m.name == "baseline" {
				fn, _ := r.GetProp(Obj(r.Global()), r.Intern("cmp"))
				if r.objFn(fn.Object()).closure.closureCode.jitBL == nil {
					t.Fatal("cmp has no baseline code")
				}
			}
		})
	}
}
