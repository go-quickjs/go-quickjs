//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import "testing"

// Native code reads and writes an ordinary object's index keys, which it
// keeps in a record of its own (ordelems.go), by keyed reads and stores Go
// answers (jitKeyedRead, indexData, jitKeyedWrite): a table of character
// codes, a map of numbers filled and emptied, its record made a dictionary
// past a gap and dense again, a prototype's record read through an object
// without one, and an index given attributes, in the table; and for...in
// loops over such objects, whose steps native code takes while the record
// has each index (recordForIn), an index deleted ahead of the walk, a name
// deleted, and one object walked again and again. Each answer is the
// interpreter's.
func TestJITOrdinaryIndexKeys(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	setup := `var table = {}; for (var c = 48; c < 58; c++) table[c] = c - 48
		function digits(s) { var n = 0; for (var i = 0; i < s.length; i++) { var d = table[s.charCodeAt(i)]; if (d !== undefined) n = n * 10 + d } return n }
		function fill(n, gap) { var m = {}; for (var i = 0; i < n; i++) m[i * gap] = i; var s = 0; for (var k in m) s += m[k]; for (var i = 0; i < n; i += 2) delete m[i * gap]; return s + ":" + Object.keys(m).length }
		var proto = {}; proto[3] = "p"; proto[1000] = "q"
		function inherited(n) { var o = Object.create(proto), s = ""; o[1] = "o"; for (var i = 0; i < n; i++) s = o[3] + o[1] + o[1000] + o[7]; return s }
		function attrs(n) { var o = {}; o[0] = 1; Object.defineProperty(o, 1, {value: 2, writable: false, enumerable: true, configurable: true}); var s = 0; for (var i = 0; i < n; i++) { o[i & 1] = i; s += o[0] + o[1] } return s }
		function walk(n) { var s = ""; for (var i = 0; i < n; i++) { var o = {b: 1, 3: 2, 1: 3, a: 4, 20: 5}; for (var k in o) { s += k; if (k === "3") delete o[20]; if (k === "b" && i % 3 == 0) delete o.a } } return s.length + s.slice(0, 24) }
		var kept = {b: 1, 3: 2, 1: 3, a: 4, 20: 5, 7: 6}
		function walkKept(n) { var c = 0, s = ""; for (var i = 0; i < n; i++) for (var k in kept) { c += k.length; s = k } return c + s }`
	want := newTestRuntime(t, Config{})
	r := jitRuntimeForTest(t, Config{JIT: true})
	for _, rt := range []*Runtime{want, r} {
		if _, err := rt.Run(compileForTest(t, setup)); err != nil {
			t.Fatal(err)
		}
	}
	for i := range 6 {
		src := `[digits("x12y34z56"), fill(300, 1), fill(300, 3000), inherited(200), attrs(300), walk(300), walkKept(300)].join()`
		wv, err := want.Run(compileForTest(t, src))
		if err != nil {
			t.Fatal(err)
		}
		gv, err := r.Run(compileForTest(t, src))
		if err != nil {
			t.Fatal(err)
		}
		if got, want := r.strGo(gv.String()), want.strGo(wv.String()); got != want {
			t.Fatalf("round %d: got %s, interpreter %s", i, got, want)
		}
	}
	// A walk of one object, compiled, steps natively: its indices while the
	// record has them, its names while it keeps its layout.
	steps := func() uint64 { return r.RegNativeStats().GoCallOps["whole iter_next"] }
	r.jit.reporting = true
	before := steps()
	if _, err := r.Run(compileForTest(t, `walkKept(300); walk(300)`)); err != nil {
		t.Fatal(err)
	}
	if steps() == before {
		t.Errorf("walk, which deletes ahead of its steps, never stepped in Go: the count is not counted")
	}
	before = steps()
	if _, err := r.Run(compileForTest(t, `walkKept(300)`)); err != nil {
		t.Fatal(err)
	}
	if n := steps() - before; n != 0 {
		t.Errorf("walkKept's steps called Go %d times: want every step native", n)
	}
	for _, name := range []string{"digits", "fill", "inherited", "attrs", "walk", "walkKept"} {
		cl := r.objFn(r.objGetOwn(r.global, r.atoms.intern(name)).value().Object()).closure
		if jitPortLife(r, cl) == nil {
			t.Errorf("%s never compiled", name)
		}
	}
}

// Native code walks and copies a record of one word (ordelems_word.go) as
// it does an ordElems, with the collector idle and marking: a for...in loop
// steps by the word's bits, an index deleted ahead of the walk and the
// record made an ordElems in the middle of one going to Go, and an object
// spread copies the word and its values into values of the target's own.
// Each answer is the interpreter's.
func TestJITRecordOfOneWord(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	setup := `
		var kept = {b: 1, 3: 2, 1: 3, a: 4, 20: 5, 7: 6, 62: 7}
		function walkKept(n) { var c = 0, s = ""; for (var i = 0; i < n; i++) for (var k in kept) { c += k.length + kept[k]; s = k } return c + s }
		function walkGrow(n) { var s = ""; for (var i = 0; i < n; i++) { var o = {x: 1, 2: 2, 5: 3, 9: 4}; for (var k in o) { s += k; if (k === "2") o[63 + i % 3] = 1; if (k === "5") delete o[9] } } return s.length + s.slice(0, 30) }
		var src = {a: 1, 0: "z", 4: "f", 61: "e"}
		var made // a collection forgets a spread whose layout no object has
		function spread(n) { var o, s = 0; for (var i = 0; i < n; i++) { o = {...src}; o[i % 7] = i; s += Object.keys(o).length } made = o; return s + JSON.stringify(o) }`
	regBothMarkingParallel(t, func(t *testing.T) {
		want := newTestRuntime(t, Config{})
		r := jitRuntimeForTest(t, Config{JIT: true})
		r.SetJITWarmUp(1, 1)
		for _, rt := range []*Runtime{want, r} {
			if _, err := rt.Run(compileForTest(t, setup)); err != nil {
				t.Fatal(err)
			}
		}
		for i := range 4 {
			src := `[walkKept(300), walkGrow(300), spread(300)].join()`
			wv, err := want.Run(compileForTest(t, src))
			if err != nil {
				t.Fatal(err)
			}
			gv, err := r.Run(compileForTest(t, src))
			if err != nil {
				t.Fatal(err)
			}
			if got, want := r.strGo(gv.String()), want.strGo(wv.String()); got != want {
				t.Fatalf("round %d: got %s, interpreter %s", i, got, want)
			}
		}
		if b, _, ok := r.objRecWord(globalObject(r, "kept")); !ok || b == 0 {
			t.Fatalf("kept's record is not one word")
		}
		steps := func() uint64 { return r.RegNativeStats().GoCallOps["whole iter_next"] }
		r.jit.reporting = true
		before := steps()
		if _, err := r.Run(compileForTest(t, `walkKept(300)`)); err != nil {
			t.Fatal(err)
		}
		if n := steps() - before; n != 0 {
			t.Errorf("walkKept's steps called Go %d times: want every step native", n)
		}
		learned := false
		if c := r.jit.copies; c != nil {
			for i := range c {
				learned = learned || c[i].to != nil && c[i].pool != nil && c[i].rec > 0
			}
		}
		if !learned {
			t.Errorf("no spread of a record was learned for native code")
		}
		for _, name := range []string{"walkKept", "walkGrow", "spread"} {
			cl := r.objFn(r.objGetOwn(r.global, r.atoms.intern(name)).value().Object()).closure
			if jitPortLife(r, cl) == nil {
				t.Errorf("%s never compiled", name)
			}
		}
	})
}

// TestTableIndexKeysAsked's cases with the stores compiled at their first
// calls, with the collector idle and marking: native code's keyed stores
// ask the layout as Go's do (jitStoreProp).
func TestJITTableIndexKeysAsked(t *testing.T) {
	t.Parallel()
	regBothMarkingParallel(t, func(t *testing.T) {
		r := jitRuntimeForTest(t, Config{JIT: true})
		r.SetJITWarmUp(1, 1)
		tableIndexCases(t, r)
		if st := r.JITStats(); st.Compiled == 0 || st.Entries == 0 {
			t.Fatalf("nothing ran natively: %+v", st)
		}
	})
}

// TestJITIndexReadsUpTheChain is TestIndexReadsUpTheChain with the reads compiled at
// their first calls.
func TestJITIndexReadsUpTheChain(t *testing.T) {
	t.Parallel()
	regBothMarkingParallel(t, func(t *testing.T) {
		r := jitRuntimeForTest(t, Config{JIT: true})
		r.SetJITWarmUp(1, 1)
		indexChains(t, r)
		if st := r.JITStats(); st.Compiled == 0 || st.Entries == 0 {
			t.Fatalf("nothing ran natively: %+v", st)
		}
	})
}

// TestJITIndexReadsUpALongChain is TestIndexReadsUpALongChain with the reads compiled at
// their first calls.
func TestJITIndexReadsUpALongChain(t *testing.T) {
	t.Parallel()
	inSmallStack(t, func(t *testing.T) {
		r := jitRuntimeForTest(t, Config{JIT: true})
		r.SetJITWarmUp(1, 1)
		indexLongChains(t, r)
		if st := r.JITStats(); st.Compiled == 0 || st.Entries == 0 {
			t.Fatalf("nothing ran natively: %+v", st)
		}
	})
}
