//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/jit"
)

// TestJITFunctionsOfOneTemplateApart holds the JIT to ask of the function it
// inlines, not of another its template made, what its captured bindings hold:
// the functions of a template share a closure, and what one captures is no
// other's. Two or three of each are inlined into one caller, so that an answer
// of the wrong one is wrong at a call of every turn: the constructor of an
// instanceof, the receiver of a read and the typed array of an element that
// had not run when the caller was compiled. And where the code is one for all
// of them, big's, an instanceof is compiled for the constructors its site has
// met, not for the one captured by the function that ran as it was. No exit
// and no compile again is any program's: with the captures of whichever
// function the template's record named, these had 355 to 1,675 exits, one,
// and 2,900, and compiled again.
func TestJITFunctionsOfOneTemplateApart(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	jitTestSwitch(t, func(jc *jitTestConfig) { jc.bgDone = true })
	const constructors = `
		function P(x) { this.x = x }
		function Q(x) { this.x = x }
		function R(x) { this.x = x }
		const p = new P(1), q = new Q(2), r = new R(3)
	`
	for _, c := range []struct {
		name, src string
		inlined   int
		want      float64
	}{
		{"instanceof", constructors + `
			function is(K) { return function (o) { return o instanceof K } }
			const isP = is(P), isQ = is(Q), isR = is(R)
			function f(n, on) {
				let s = 0
				for (let i = 0; i < n; i++) {
					const o = i % 3 === 0 ? p : i % 3 === 1 ? q : r
					s += (isP(o) ? 1 : 0) + (isQ(o) ? 10 : 0) + (isR(o) ? 100 : 0)
				}
				return s
			}`, 3, 100 * 111},
		{"instanceof not yet run", constructors + `
			function is(K) { return function (o, on) { if (on) return o instanceof K; return false } }
			const isP = is(P), isQ = is(Q)
			function f(n, on) {
				let s = 0
				for (let i = 0; i < n; i++) {
					const o = i % 3 === 0 ? p : i % 3 === 1 ? q : r
					s += (isP(o, on) ? 1 : 0) + (isQ(o, on) ? 10 : 0)
				}
				return s
			}`, 2, 100 * 11},
		{"instanceof in code of its own", constructors + `
			function big(K) { return function (o, n) { let c = 0; for (let i = 0; i < n; i++) if (o instanceof K) c++; return c } }
			const bigP = big(P), bigQ = big(Q)
			function f(n, on) {
				let s = 0
				for (let i = 0; i < n; i += 10) s += bigP(p, 10) + bigQ(p, 10) * 100 + bigP(q, 10) * 10000 + bigQ(q, 10) * 10
				return s
			}`, 0, 300 * 11},
		{"a read not yet run", `
			function get(o) { return function (a, on) { if (on) return o.x + a; return 0 } }
			const getA = get({x: 1}), getB = get({y: 5, x: 2})
			function f(n, on) {
				let s = 0
				for (let i = 0; i < n; i++) s += getA(i, on) + getB(i, on) * 10
				return s
			}`, 2, 300*21 + 44850*11},
		{"typed arrays not yet run", `
			function read(t) { return function (i, on) { if (on) return t[i]; return 0 } }
			const readA = read(new Int32Array(300).fill(3)), readB = read(new Float64Array(300).fill(0.5))
			function f(n, on) {
				let s = 0
				for (let i = 0; i < n; i++) s += readA(i, on) + readB(i, on) * 10
				return s
			}`, 2, 300 * 8},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			for _, background := range []bool{false, true} {
				// Compiled before the branches are taken, run after.
				r, ran := jitModeForTest(t, background, c.src+`
					for (let i = 0; i < 200; i++) f(300, false)`, `f(300, true)`, c.want)
				if n := jitBuildsSameForTest(t, r, "f"); n < c.inlined {
					t.Errorf("background %v: %d callees inlined, want %d", background, n, c.inlined)
				}
				if ran.exits != 0 || ran.guards != 0 || ran.again != 0 {
					t.Errorf("background %v: %d exits, %d failed guards, %d compiles again; want none", background, ran.exits, ran.guards, ran.again)
				}
			}
		})
	}
}

// TestJITFunctionsAlikeShareASnapshot holds a compile's snapshot to one for
// the functions of a template whose captured bindings answer what is asked of
// them alike, and to one for each that they answer otherwise: two functions of
// one template inlined in f, a and b, and how many snapshots its gathers make
// of them. Alike is the value each binding asked of gives -- the same
// constructor, receiver or function, not one of its layout -- and the kind of
// typed array it holds, or none; what no gather asked of may differ.
func TestJITFunctionsAlikeShareASnapshot(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	const f = `
		function f(n) { let s = 0; for (let i = 0; i < n; i++) s += a(o, i, false) + b(o, i, false); return s }`
	for _, c := range []struct {
		name, src string
		want      int
	}{
		{"what they capture not asked", `
			function make(k) { return function (o, i) { return k + i } }
			const o = {}, a = make(1), b = make(2.5)`, 1},
		{"one constructor", `
			class P {}
			function make(K, k) { return function (o) { return o instanceof K ? k : 0 } }
			const o = new P(), a = make(P, 1), b = make(P, 2)`, 1},
		{"two constructors", `
			class P {}
			class Q {}
			function make(K) { return function (o) { return o instanceof K ? 1 : 0 } }
			const o = new P(), a = make(P), b = make(Q)`, 2},
		{"arrays of one type", `
			function make(t) { return function (o, i, on) { return on ? t[i] : i } }
			const o = {}, a = make(new Int8Array(4)), b = make(new Int8Array(8))`, 1},
		{"arrays of two types", `
			function make(t) { return function (o, i, on) { return on ? t[i] : i } }
			const o = {}, a = make(new Int8Array(4)), b = make(new Float64Array(4))`, 2},
		{"a receiver of two layouts", `
			function make(g) { return function (o, i, on) { return on ? g.x : i } }
			const o = {}, a = make({x: 1}), b = make({y: 1, x: 2})`, 2},
		{"two receivers of one layout", `
			function make(g) { return function (o, i, on) { return on ? g.x : i } }
			const o = {}, a = make({x: 1}), b = make({x: 2})`, 2},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			r := newTestRuntime(t, Config{JIT: true})
			jitDefaultsForTest(r)
			jitRunForTest(t, r, c.src+f+`
				for (let i = 0; i < 20; i++) f(300)`)
			if n := jitBuildsSameForTest(t, r, "f"); n != 2 {
				t.Errorf("%d callees inlined, want 2", n)
			}
			j := jitRegJobForTest(t, r, jitGlobalClosureForTest(r, "f"))
			defer jit.PutWorkspace(j.w)
			a, err := r.Run(compileForTest(t, "a"))
			if err != nil {
				t.Fatal(err)
			}
			nodes, functions := 0, 0
			for _, n := range j.snap.s.walk.order {
				if n.cl != r.objFn(a.Object()).closure {
					continue
				}
				n.callees(func(x *jitWalkCallee) {
					functions++
					if x.s != nil && !x.shares {
						nodes++
					}
				})
			}
			if functions != 2 || nodes != c.want {
				t.Errorf("%d snapshots of %d functions, want %d of 2", nodes, functions, c.want)
			}
		})
	}
}
