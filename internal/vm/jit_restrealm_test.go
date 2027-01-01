//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import "testing"

// TestJITRestOfAnotherRealm has a realm's code call another's functions that
// take an object apart, `{[k]: _, ...x} = o`, and asks whose Object.prototype
// the rests have: the one of the function's realm, whoever calls it. Native
// code compares the prototype of a rest kept by layout with the realm's its
// code was compiled for (ssa.CallSite's ObjectRest), and here the caller's
// realm has kept one of the same source and key: a function compiled in its
// caller's realm would make the caller's. The key is computed, so that both
// realms' functions leave out one string, by which a rest is found. A
// function made anew at each call is compiled for its caller, which asks for
// it, and never by a run of its own.
func TestJITRestOfAnotherRealm(t *testing.T) {
	t.Parallel()
	r := jitRuntimeForTest(t, Config{JIT: true})
	other := keepRealm(t, r)
	if _, err := r.RunIn(other, compileForTest(t, `
		var OP = Object.prototype
		function make() { return function (o, k) { const { [k]: _, ...x } = o; return x } }
		var kept = make()`)); err != nil {
		t.Fatal(err)
	}
	r.SetProp(Obj(r.Global()), r.Intern("Other"), Obj(other.Global()))
	if _, err := r.Run(compileForTest(t, `
		const F = Other, K = "a", of = Object.getPrototypeOf
		function own(o, k) { const { [k]: _, ...x } = o; return x }
		function round() {
			let ours = 0, kept = 0, made = 0, values = 0
			for (let i = 0; i < 2000; i++) {
				const o = { a: i, b: 2, c: 3 }, f = F.make()
				const x = own(o, K), y = F.kept(o, K), z = f(o, K)
				if (of(x) !== Object.prototype) ours++
				if (of(y) !== F.OP) kept++
				if (of(z) !== F.OP) made++
				if (JSON.stringify([x, y, z]) !== '[{"b":2,"c":3},{"b":2,"c":3},{"b":2,"c":3}]') values++
			}
			return [ours, kept, made, values].join()
		}`)); err != nil {
		t.Fatal(err)
	}
	for i := range 5 {
		v, err := r.Run(compileForTest(t, "round()"))
		if err != nil {
			t.Fatal(err)
		}
		if got := r.strGo(v.String()); got != "0,0,0,0" {
			t.Errorf("round %d: rests of the wrong realm by the caller's own function, the other realm's kept one and its new ones, and rests of wrong values: %s, want 0,0,0,0", i, got)
		}
	}
}
