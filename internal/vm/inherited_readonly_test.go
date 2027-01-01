package vm

import "testing"

// inheritedReadOnlySetup writes what an object inherits read-only from a
// String object, a frozen array and arrays it may write.
const inheritedReadOnlySetup = `function tried(f) { try { return f(); } catch (e) { return e.name; } }
// A write that reaches a property not to be written, up a chain or with
// another receiver, makes none.
function readOnly(n) {
	var out;
	for (var i = 0; i < n; i++) {
		out = [];
		for (var o of [new String("abc"), Object.freeze([1, 2]), [1, 2]]) for (var k of ["length", "0", "5"]) {
			var c = Object.create(o), t = {};
			var strict = tried(() => { "use strict"; Object.create(o)[k] = 9; return "ok"; });
			c[k] = 9;
			out.push(strict + +Object.hasOwn(c, k) + +Reflect.set(o, k, 9, t) + Object.keys(t).length + +Reflect.set({}, k, 9, o));
			if (Object.isExtensible(o)) o = Array.isArray(o) ? [1, 2] : new String("abc");
		}
	}
	return out.join();
}`

// inheritedReadOnlyCases is what the specification says of them
// (OrdinarySetWithOwnDescriptor), and Node.
var inheritedReadOnlyCases = []struct{ src, want string }{
	{"readOnly(20)", "TypeError0000,TypeError0000,ok1111,TypeError0000,TypeError0000,ok1110,ok1111,ok1111,ok1111"},
}

// TestInheritedReadOnly asks three times of the native handlers and of the
// Go table.
func TestInheritedReadOnly(t *testing.T) {
	t.Parallel()
	for _, native := range []bool{true, false} {
		scriptCases(t, newTestRuntime(t, Config{}.withNative(native)), inheritedReadOnlySetup, inheritedReadOnlyCases)
	}
}

// scriptCases runs setup in r, then each case three times, and closes r.
func scriptCases(t *testing.T, r *Runtime, setup string, cases []struct{ src, want string }) {
	t.Helper()
	defer func() { r.Close(); r.ReleaseClosed() }()
	if _, err := r.Run(compileForTest(t, setup)); err != nil {
		t.Fatal(err)
	}
	for _, c := range cases {
		for round := range 3 {
			v, err := r.Run(compileForTest(t, "''+("+c.src+")"))
			if err != nil {
				t.Fatalf("%s: %v", c.src, err)
			}
			if got := r.strGo(v.String()); got != c.want {
				t.Fatalf("%s, round %d:\n got %q\nwant %q", c.src, round, got, c.want)
			}
		}
	}
}
