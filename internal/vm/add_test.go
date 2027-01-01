package vm

import "testing"

func TestAddCoercedPrimitives(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{})
	defer r.Close()
	v, err := r.Run(compileForTest(t, `
		let order = "";
		function sum(x, y) {
			const left = {valueOf() { order += "L"; return x; }};
			const right = {valueOf() { order += "R"; return y; }};
			try { return left + right; }
			catch (e) { return e.name + ": " + e.message; }
		}
		[sum(2147483647, 1), Object.is(sum(-0, -0), -0),
		 Number.isNaN(sum(Infinity, -Infinity)), sum(true, null),
		 sum(3n, 4n), sum("x", 7n), sum(1n, 2), sum(1n, Symbol()), order].join("|")
	`))
	if err != nil {
		t.Fatal(err)
	}
	const want = "2147483648|true|true|1|7|x7|TypeError: cannot mix BigInt and other types|TypeError: cannot convert a symbol to a number|LRLRLRLRLRLRLRLR"
	if got := r.strGo(v.String()); got != want {
		t.Fatalf("addition after coercion: %s", got)
	}
}
