package quickjs_test

import (
	"math"
	"runtime"
	"testing"

	"github.com/go-quickjs/go-quickjs"
)

// TestHeapClosePrimitiveEquality: once their runtimes are closed a string and a large BigInt
// are equal to themselves alone, not to another made of the same text, in their own runtime or
// in another, and have no text. Numbers are as they were, an object and a symbol are what they
// were to every Value of them, and never another runtime's.
func TestHeapClosePrimitiveEquality(t *testing.T) {
	t.Parallel()

	rt1 := quickjs.New()
	rt2 := quickjs.New()

	s1a, err := rt1.Eval(`s1a = "hel" + "lo" + "_" + "world_1234567890"`)
	if err != nil {
		t.Fatal(err)
	}
	s1aSame, err := rt1.Eval(`s1a`)
	if err != nil {
		t.Fatal(err)
	}
	s1b, err := rt1.Eval(`"hello_world_" + Number("1234567890")`)
	if err != nil {
		t.Fatal(err)
	}
	s2, err := rt2.Eval(`"hello_world_1234567890"`)
	if err != nil {
		t.Fatal(err)
	}

	b1a, err := rt1.Eval(`b1a = (1n << 120n) + 123456789n`)
	if err != nil {
		t.Fatal(err)
	}
	b1aSame, err := rt1.Eval(`b1a`)
	if err != nil {
		t.Fatal(err)
	}
	b1b, err := rt1.Eval(`((1n << 119n) * 2n) + 123456789n`)
	if err != nil {
		t.Fatal(err)
	}
	b2, err := rt2.Eval(`(1n << 120n) + 123456789n`)
	if err != nil {
		t.Fatal(err)
	}

	negZero, _ := rt1.Eval(`-0`)
	posZero, _ := rt2.Eval(`+0`)
	nanVal, _ := rt1.Eval(`NaN`)

	obj1, _ := rt1.Eval(`({ a: 1 })`)
	obj1Copy := obj1
	obj2, _ := rt2.Eval(`({ a: 1 })`)

	sym1, _ := rt1.Eval(`Symbol.for("shared.key")`)
	sym1Same, _ := rt1.Eval(`Symbol.for("shared.key")`)
	sym2, _ := rt2.Eval(`Symbol.for("shared.key")`)

	rt1.Close()
	rt2.Close()

	for _, c := range []struct {
		kind         quickjs.Kind
		a, same      quickjs.Value // two Values of one
		apart, other quickjs.Value // of the same text, in its runtime and in another
	}{{quickjs.KindString, s1a, s1aSame, s1b, s2}, {quickjs.KindBigInt, b1a, b1aSame, b1b, b2}} {
		if copied := c.a; !copied.StrictEqual(c.a) || !c.a.StrictEqual(c.same) || c.a.StrictEqual(c.apart) || c.apart.StrictEqual(c.a) || c.a.StrictEqual(c.other) || c.other.StrictEqual(c.a) {
			t.Errorf("a closed runtime's %v is === its copy %t, a Value of the same one %t, one made apart %t, and another runtime's %t; want true, true, false, false",
				c.kind, copied.StrictEqual(c.a), c.a.StrictEqual(c.same), c.a.StrictEqual(c.apart), c.a.StrictEqual(c.other))
		}
		if c.a.Kind() != c.kind || c.a.Bool() || c.a.String() != "<closed>" || !math.IsNaN(c.a.Float()) {
			t.Errorf("a closed runtime's %v: Kind %v, Bool %t, String %q, Float %v, want its kind, false, \"<closed>\" and NaN", c.kind, c.a.Kind(), c.a.Bool(), c.a.String(), c.a.Float())
		}
	}

	// Numbers: -0 === +0, NaN !== NaN after Close.
	if !negZero.StrictEqual(posZero) {
		t.Error("closed -0 !== +0")
	}
	if nanVal.StrictEqual(nanVal) || !math.IsNaN(nanVal.Float()) {
		t.Error("closed NaN failed identity or Float check")
	}

	// Object and symbol identities stay consistent within a runtime and distinct across runtimes.
	if !obj1.StrictEqual(obj1Copy) || obj1.StrictEqual(obj2) {
		t.Error("closed object identity check failed")
	}
	if !sym1.StrictEqual(sym1Same) || sym1.StrictEqual(sym2) {
		t.Error("closed Symbol.for identity check failed")
	}

	// Release is idempotent on open, closed, primitive, and zero values.
	var zero quickjs.Value
	zero.Release()
	s1a.Release()
	s1a.Release()
	obj1.Release()
	obj1Copy.Release()
}

// An object or a symbol is itself alone: not what another runtime has at the
// same place of its heap, as two runtimes that ran the same scripts have, open
// or closed, nor what its own runtime made there once it was released.
func TestStrictEqualNamesOneThing(t *testing.T) {
	t.Parallel()
	const made = 50
	eval := func(rt *quickjs.Runtime, src string) quickjs.Value {
		t.Helper()
		v, err := rt.Eval(src)
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
	for _, src := range []string{`({a: 1})`, `[1]`, `(() => 1)`, `Symbol("s")`, `Symbol.for("s")`, `Symbol.iterator`} {
		var vals [2][made]quickjs.Value
		rts := [2]*quickjs.Runtime{quickjs.New(), quickjs.New()}
		for i, rt := range rts {
			for j := range made {
				vals[i][j] = eval(rt, src)
			}
		}
		for _, state := range []string{"open", "one closed", "both closed"} {
			for i := range made {
				if !vals[0][i].StrictEqual(vals[0][i]) {
					t.Errorf("%s, %s: not itself", src, state)
				}
				for j := range made {
					if vals[0][i].StrictEqual(vals[1][j]) || vals[1][j].StrictEqual(vals[0][i]) {
						t.Fatalf("%s, %s: value %d of one runtime is value %d of another", src, state, i, j)
					}
				}
			}
			if state == "open" {
				rts[0].Close()
			} else {
				rts[1].Close()
			}
		}
	}

	rt := quickjs.New()
	defer rt.Close()
	for _, src := range []string{`({a: 1})`, `Symbol("s")`, `"a string of the heap's, ".repeat(3)`, `1n << 100n`} {
		var gone [made]quickjs.Value
		for i := range gone {
			gone[i] = eval(rt, src)
		}
		for _, v := range gone {
			v.Release()
		}
		rt.GC()
		for range 2 * made {
			v := eval(rt, src)
			for i, g := range gone {
				if v.StrictEqual(g) || g.StrictEqual(v) {
					t.Fatalf("%s: a value made since is value %d, which was released", src, i)
				}
			}
		}
	}
}

// A generator that the host keeps past its runtime's end holds what a plain object
// does, suspended or finished, though its registers may have what a call made there
// before had left, which names the runtime's value stack (KI-116).
func TestClosedRuntimesGeneratorHoldsLittle(t *testing.T) {
	// Serial: forces collections.
	const runtimes = 8
	const fns = `
		function down(n, a) { return n ? down(n - 1, a) + 1 : a }
		function* values() { yield down(20, 1); yield down(20, 1); yield 3 }
		function stepped(n) { const g = values(); for (let i = 0; i < n; i++) g.next(); return g }
		stepped(2);` // the first call of a site leaves nothing
	kept := func(src string) uint64 {
		var values []quickjs.Value
		var open []*quickjs.Runtime
		for range runtimes {
			r := quickjs.New()
			v, err := r.Eval(fns + src)
			if err != nil {
				t.Fatal(err)
			}
			values, open = append(values, v), append(open, r)
		}
		for _, r := range open {
			r.Close()
		}
		clear(open)
		for range 5 {
			runtime.GC()
		}
		var m runtime.MemStats
		// Go's alone: a closed runtime has given its own heap back, and what a kept
		// generator could hold of it, its stack, was Go's memory.
		runtime.ReadMemStats(&m)
		runtime.KeepAlive(values)
		return m.HeapAlloc / runtimes
	}
	plain := kept("({})")
	for name, src := range map[string]string{"suspended": "stepped(2)", "finished": "stepped(4)"} {
		if n := kept(src); n > plain+1<<20 {
			t.Errorf("a %s generator holds %d KB of a closed runtime, a plain object %d", name, n>>10, plain>>10)
		}
	}
}
