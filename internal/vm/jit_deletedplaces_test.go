//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"strings"
	"testing"
)

// readTwice is one read of a, made twice.
const readTwice = `function f(o, z) {
	var s = "";
	for (var i = 0; i < 2; i++) {
		s += o.a;
		if (!i) s += " ";
		if (z && !i) look(z);
	}
	return s;
}`

// deletedPlaces are functions f(o, z) with two uses of a place in a table of
// properties, z called between them from native code; last calls f so that z
// deletes most of the properties of table there, name among them, and gives it
// others. want is what it answers.
var deletedPlaces = map[string]struct{ name, src, want string }{
	"polymorphic read": {"a", `
		var table = full(), objects = [table, full(), full()];
		objects[1].x = 1; objects[2].y = 1;
		` + readTwice + `
		for (var k = 0; k < 2000; k++) f(objects[k % 3], k % 7 ? null : nothing);
		function last() { return f(table, change) }`, "1 undefined"},
	"prototype": {"a", `
		var table = full(), kid = Object.create(table);
		` + readTwice + `
		for (var k = 0; k < 2000; k++) f(kid, k % 7 ? null : nothing);
		function last() { return f(kid, change) }`, "1 undefined"},
	"polymorphic prototype": {"a", `
		var table = full(), kids = [Object.create(table), Object.create(table), Object.create(table)];
		kids[1].x = 1; kids[2].y = 1;
		` + readTwice + `
		for (var k = 0; k < 2000; k++) f(kids[k % 3], k % 7 ? null : nothing);
		function last() { return f(kids[1], change) }`, "1 undefined"},
	// The second addition's place is the one past the first's, which z deletes.
	"addition": {"b", `
		var table = null;
		function f(o, z) { o.c = 1; if (z) look(z); o.b = 2; return o.c + " " + o.b }
		for (var k = 0; k < 2000; k++) f(rest(), k % 7 ? null : nothing);
		function last() { table = rest(); return f(table, change) }`, "undefined 2"},
}

// TestDeletedPropertiesMovePlacesUnderNativeCode checks that a place native code has
// for a name is used no more once a call it makes has the table made anew: another
// name is at the place then, which a read would find and a write would write over.
func TestDeletedPropertiesMovePlacesUnderNativeCode(t *testing.T) {
	t.Parallel()
	const names = 50
	var full, change, kept strings.Builder
	for i := range names {
		fmt.Fprintf(&full, "k%d: %d, ", i, i)
		fmt.Fprintf(&change, "delete table.k%d; ", i)
		if i == 0 {
			// It has the table count its names for itself (shape's borrowed).
			change.WriteString("table.n = 0; ")
		}
	}
	change.WriteString("delete table.a; delete table.c; ")
	for i := range names + 20 {
		fmt.Fprintf(&change, "table.n%d = %d; ", i, 1000+i)
		fmt.Fprintf(&kept, "table.n%d === %d && ", i, 1000+i)
	}
	lib := fmt.Sprintf(`
		function full() { return {%s a: 1} }
		function rest() { return {%s} }
		function change() { %s }
		function kept() { return %s true }
		function nothing() { return 1 }`, full.String(), full.String(), change.String(), kept.String())
	for what, c := range deletedPlaces {
		t.Run(what, func(t *testing.T) {
			t.Parallel()
			r := newTestRuntime(t, Config{JIT: true, test: &testConfig{}}.withNative(true))
			r.jitStress = jitStressConfig{}
			r.SetJITWarmUp(30, 30)
			at, asked := int32(names), false
			r.objSetOwnRaw(r.global, r.atoms.intern("look"), Obj(r.newNativeFunc("look", 1, func(r *Runtime, _ Value, args []Value) (Value, error) {
				made := r.test.compacted
				if _, err := r.Call(args[0], Undefined, nil); err != nil || r.test.compacted == made {
					return Undefined, err
				}
				asked = true
				if r.jit.ctxTop == 0 {
					t.Error("the call is not one of native code's")
				}
				o := globalObject(r, "table")
				if c.name == "b" {
					at = names + 1
				}
				if k := r.objShape(o).keys[at]; k.flags&propDeleted != 0 || !strings.HasPrefix(r.strGo(r.keyString(k.key)), "n") {
					t.Errorf("%s is where %s was", r.strGo(r.keyString(k.key)), c.name)
				}
				return Undefined, nil
			})), propDefault)
			stressRun(t, r, lib+c.src+`; 1`)
			before := r.JITStats().SSAEntries
			if got := stressRun(t, r, `last() + " " + kept()`); got != c.want+" true" {
				t.Errorf("got %s, want %s true", got, c.want)
			}
			if !asked {
				t.Error("no table was made anew")
			}
			if r.JITStats().SSAEntries == before {
				t.Error("f was not run as native code")
			}
		})
	}
}
