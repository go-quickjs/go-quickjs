package quickjs_test

import (
	"fmt"
	"testing"

	"github.com/go-quickjs/go-quickjs"
)

// A proxy of an array is an array to a host, as it is to Array.isArray, whatever its
// traps and revoked too, and has no elements of its own to be decoded. Once its runtime is
// closed it is an object and no more, as every array and function.
func TestProxyOfArrayIsArray(t *testing.T) {
	t.Parallel()
	for _, c := range []struct{ name, src, kind string }{
		{"an array", `new Proxy([1, 2, 3], {})`, "array"},
		{"with a trap", `new Proxy([1, 2], { get(t, k) { throw new RangeError("asked") }, getPrototypeOf() { return null } })`, "array"},
		{"a proxy of a proxy", `new Proxy(new Proxy([7], {}), {})`, "array"},
		{"revoked", `(() => { const p = Proxy.revocable([1], {}); p.revoke(); return p.proxy })()`, "array"},
		{"an object", `new Proxy({ length: 1, 0: 2 }, {})`, "object"},
		{"what inherits from an array", `new Proxy(Object.create([1]), {})`, "object"},
		{"a function", `new Proxy(() => {}, {})`, "function"},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			rt := quickjs.New()
			defer rt.Close()
			v := mustEval(t, rt, "("+c.src+")")
			asked := func(when, kind string) {
				if got := v.Kind().String(); got != kind || v.IsArray() != (kind == "array") {
					t.Errorf("%s Kind gives %s and IsArray %v, want %s", when, got, v.IsArray(), kind)
				}
			}
			asked("while it runs,", c.kind)
			var x any
			var l []any
			err := v.Decode(&l)
			if c.kind == "array" {
				if v.Decode(&x) != nil || fmt.Sprintf("%T %v", x, x) != "[]interface {} []" || err != nil || l == nil || len(l) != 0 {
					t.Errorf("Decode gives %T %v, and %v, %v into a slice, want no elements", x, x, l, err)
				}
			} else if want := "cannot decode " + c.kind + " into []interface {}"; fmt.Sprint(err) != want {
				t.Errorf("Decode into a slice gives %v, want %s", err, want)
			}
			rt.Close()
			asked("closed,", "object")
		})
	}
}
