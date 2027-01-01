//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import "testing"

// TestJITInOperator makes inOperatorSetup's cases, each a few times, in a
// runtime that compiles at the first call: native code's in, which Go
// answers (ssa.GoHas, jitHas, hasQuick) but where the object is an array
// and the key an index, or the key a string the VM's cache of the answers
// has (hasCache), which native code answers itself (mir's keyedHas) --
// true for a dense element, false for none where the array's prototypes
// are as they were; the cache's answer where the entry is the string's,
// the object's layout's and its prototype's, and its chain's cell is valid
// -- answers as the interpreter does and as Node does, while the
// prototypes gain and lose indices (changing) and names (named,
// ctorProtos). Warm, holes' loop, which asks of an array's elements, a
// hole and indices past them, and twoNames', which asks two names of an
// object, run natively and call no Go.
func TestJITInOperator(t *testing.T) {
	// Serial: holds the collector off (jitCountGoCalls).
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	var rounds []string
	for range 4 {
		for _, c := range inOperatorCases {
			rounds = append(rounds, c.src)
		}
	}
	r := jitAgreesForTest(t, inOperatorSetup, rounds...)
	for _, name := range []string{"table", "holes", "changing", "mixed", "atoms", "fresh", "far", "sparseLoop", "named", "many", "ctorProtos", "twoNames"} {
		jitNativeForTest(t, r, name)
	}
	for _, c := range inOperatorCases {
		v, err := r.Run(compileForTest(t, "''+("+c.src+")"))
		if err != nil {
			t.Fatalf("%s: %v", c.src, err)
		}
		if got := r.strGo(v.String()); got != c.want {
			t.Fatalf("%s:\n got %q\nwant %q", c.src, got, c.want)
		}
	}
	// In a runtime whose prototypes have never had an index -- an index
	// once in a table is remembered there (noIndexKeys), and no native
	// code answers an absent index with them -- warm.
	r = jitRuntimeForTest(t, Config{JIT: true})
	if _, err := r.Run(compileForTest(t, inOperatorSetup+"; holes(200); holes(200); sparseLoop(200); sparseLoop(200)")); err != nil {
		t.Fatal(err)
	}
	jitNativeForTest(t, r, "holes")
	// Two names of one object, from the cache, which keeps both in their
	// set however their addresses fall: no call of Go, but the poll's.
	if _, err := r.Run(compileForTest(t, "twoNames(200); twoNames(200)")); err != nil {
		t.Fatal(err)
	}
	jitNativeForTest(t, r, "twoNames")
	if v, calls := jitCountWarmGoCalls(t, r, `''+twoNames(1000)`); r.strGo(v.String()) != "1000" {
		t.Errorf("twoNames(1000) = %s with %d calls of Go, want 1000 with the poll's at most", r.strGo(v.String()), calls)
	} else if calls > 1 {
		countErrorf(t, "twoNames(1000) = %s with %d calls of Go, want 1000 with the poll's at most", r.strGo(v.String()), calls)
	}
	// A sparse array, whose table has indices: Go answers them.
	jitNativeForTest(t, r, "sparseLoop")
	if v, err := r.Run(compileForTest(t, `''+sparseLoop(10)`)); err != nil || r.strGo(v.String()) != "110" {
		t.Errorf("sparseLoop(10) = %v (%v), want 110", v, err)
	}
	// Its 3,000 in operators call no Go: the calls it makes are the
	// delete that makes the array's hole (ssa.GoDelete) and, at most one,
	// the loop's poll at its back edge (ssa.GoPoll).
	v, calls := jitCountGoCalls(t, r, `''+holes(1000)`)
	if r.strGo(v.String()) != "875" {
		t.Errorf("holes(1000) = %s with %d calls of Go, want 875 with the delete's and the poll's at most", r.strGo(v.String()), calls)
	} else if calls > 2 {
		countErrorf(t, "holes(1000) = %s with %d calls of Go, want 875 with the delete's and the poll's at most", r.strGo(v.String()), calls)
	}
	// Object.prototype with indices past what an atom of an index carries,
	// which its table has as names (noIndexKeys does not tell of them),
	// before far is compiled: Go answers them.
	r2 := jitRuntimeForTest(t, Config{JIT: true})
	if _, err := r2.Run(compileForTest(t, inOperatorSetup+"; Object.prototype[3000000000] = 1; Object.prototype[2147483648] = 1; far(200); far(200)")); err != nil {
		t.Fatal(err)
	}
	jitNativeForTest(t, r2, "far")
	if v, err := r2.Run(compileForTest(t, `''+far(10)`)); err != nil || r2.strGo(v.String()) != "10110" {
		t.Errorf("far(10) with Object.prototype's 3000000000 and 2147483648 = %v (%v), want 10110", v, err)
	}
	// Array.prototype given an index, which is in its elements: the store
	// breaks the realm's no-elements protector, which holes' code, which
	// answers an absent index without asking the prototypes, depends on --
	// invalidated, as V8's code is when its NoElementsProtector is -- and
	// the interpreter and the code compiled after it answer.
	breaks := r.jit.depBreaks
	v, err := r.Run(compileForTest(t, `Array.prototype[3] = 1; Array.prototype[12] = 1; ''+holes(1000)`))
	if err != nil || r.strGo(v.String()) != "101000" {
		t.Errorf("holes(1000) with Array.prototype's 3 and 12 = %v (%v), want 101000", v, err)
	}
	if r.objFlags(r.proto.array)&objElemsWatched != 0 {
		t.Errorf("Array.prototype given an index is watched still (%d codes' dependencies broken)", r.jit.depBreaks-breaks)
	} else if r.jit.depBreaks == breaks {
		countErrorf(t, "Array.prototype given an index broke no code's dependency (%d), or is watched still", r.jit.depBreaks-breaks)
	}
}
