package quickjs_test

import (
	"testing"

	quickjs "github.com/go-quickjs/go-quickjs"
)

// TestComputedKeyNamesClassFirst pins when an anonymous class takes the name
// of the computed key it is assigned to: as the class is made, before any of
// its elements is defined (ClassDefinitionEvaluation's SetFunctionName), so
// that its static fields and blocks read it, and a static member called
// name or length leaves or replaces it as in any other class.
func TestComputedKeyNamesClassFirst(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ name, src, want string }{
		{"static field", `({[k]: class { static x = this.name }}).z.x`, "z"},
		{"static length method", `({[k]: class { static length() {} }}).z.name`, "z"},
		{"static name method", `typeof ({[k]: class { static name() {} }}).z.name`, "function"},
		{"static name field", `({[k]: class { static name = this.name + "!" }}).z.name`, "z!"},
		{"static name getter", `({[k]: class { static get name() { return "own" } }}).z.name`, "own"},
		{"static block", `var r; ({[k]: class { static { r = this.name } }}); r`, "z"},
		{"static block then deleted", `({[k]: class { static { delete this.name } static x = this.name }}).z.x === Function.prototype.name`, "true"},
		{"static computed member", `({[k]: class { static ["length"] = 3; static x = this.name }}).z.x`, "z"},
		{"derived", `({[k]: class extends Array { static x = this.name }}).z.x`, "z"},
		{"class static field", `(class { static [k] = class { static x = this.name } }).z.x`, "z"},
		{"class field", `new (class { [k] = class { static x = this.name } })().z.x`, "z"},
		{"class field symbol", `var s = Symbol("sy"); new (class { [s] = class { static x = this.name } })()[s].x`, "[sy]"},
		{"object symbol", `var s = Symbol("sy"); ({[s]: class { static x = this.name }})[s].x`, "[sy]"},
		{"object undescribed symbol", `var s = Symbol(); ({[s]: class { static x = "<" + this.name + ">" }})[s].x`, "<>"},
		{"key order", `Reflect.ownKeys(({[k]: class { static name() {} static b() {} }}).z).join()`, "length,name,prototype,b"},
		{"named class keeps its own", `({[k]: class C { static x = this.name }}).z.x`, "C"},
		{"function", `({[k]: function () {}}).z.name + ({[k]: () => {}}).z.name`, "zz"},
		// With computed keys of its own, which are evaluated between the
		// class's name and its static elements.
		{"own key and static", `({[k]: class { ["a"]() {} static ["b"] = this.name }}).z.b`, "z"},
		{"own key's class", `({[k]: class { [class { static x = this.name + "q" }.x]() {} static y = this.name }}).z.y`, "z"},
		{"own key's object", `({[k]: class { [({["in"]: class { static x = this.name }}).in.x]() {} static y = this.name }}).z.y`, "z"},
		{"own key changes the outer key", `({[k]: class { [(k = "y", "a")]() {} static x = this.name }}).z.x + k`, "zy"},
		{"own field key", `var c = ({[k]: class { ["a"] = 1; ["b"] = this.constructor.name; static ["d"] = this.name }}).z; new c().b + c.d`, "zz"},
		{"own key, derived", `({[k]: class extends Array { ["a"]() {} static x = this.name }}).z.x`, "z"},
		{"own key, yielded", `function* g() { return ({[yield]: class { [yield]() {} static [yield] = this.name }}) }
			var i = g(); i.next(); i.next("z"); i.next("a"); i.next("b").value.z.b`, "z"},
		{"nested by key", `var c = ({[k]: class { static ["m"] = class { static x = this.name; static ["n"] = class { static x = this.name } }; static y = this.name }}).z;
			c.y + c.m.x + c.m.n.x`, "zmn"},
		// Defined over the name the class has already; V8 leaves these the
		// key's for a method or an accessor.
		{"static computed name method", `typeof ({[k]: class { static ["name"]() {} }}).z.name`, "function"},
		{"static computed name getter", `({[k]: class { static get ["name"]() { return "own" } }}).z.name`, "own"},
		{"static computed name field", `({[k]: class { static ["name"] = this.name + "!" }}).z.name`, "z!"},
		{"numeric key", `({1: class { static x = this.name }})[1].x`, "1"},
	} {
		rt := quickjs.New()
		v, err := rt.Eval(`var k = "z"; ` + tc.src)
		if err != nil {
			t.Errorf("%s: %v", tc.name, err)
		} else if got := v.String(); got != tc.want {
			t.Errorf("%s: got %q, want %q", tc.name, got, tc.want)
		}
		rt.Close()
	}
}
