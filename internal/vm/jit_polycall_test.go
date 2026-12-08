//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"slices"
	"testing"
)

// polySetup's call fns[i & 1](x) meets two functions before it is decided.
const polySetup = `
	function inc(x) { return x + 1 }
	function dbl(x) { return x * 2 }
	var fns = [inc, dbl]
	function poly(n) { let s = 0; for (let i = 0; i < n; i++) s = (s + fns[i & 1](i)) | 0; return s }
`

// A call that met more than one function while it settled is polymorphic,
// as V8's feedback has it: each function inlined behind a check of it
// (ssa's inlinePoly), not the one it met last alone, which would leave
// native code at every call of the other. What the code's last compile
// inlined is what it is asked (jitBuiltForTest): a runtime that compiles
// at the first call, as this one does, compiles poly before the call has
// met dbl, inlining inc alone for that compile, and again once it has.
func TestJITPolymorphicCallInlined(t *testing.T) {
	t.Parallel()
	built := jitBuiltIfRegForTest(t)
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	rounds := []string{}
	for range 30 {
		rounds = append(rounds, `poly(100)`)
	}
	r := jitAgreesForTest(t, polySetup, rounds...)
	e := jitCodeEntryNamedForTest(r, "poly")
	var facts jitBuiltFacts
	ok := false
	if re := jitRegEntryNamedForTest(r, "poly"); re != nil {
		facts, ok = built.of(re.fnForTest())
	}
	if e == nil || !ok {
		t.Fatalf("poly is not compiled: %+v", e)
	}
	if facts.inlinedAt != 1 || facts.inlined != 2 {
		t.Errorf("poly's code inlines %d calls, %d callees; want its polymorphic call, both its functions", facts.inlinedAt, facts.inlined)
	}
	targets := 0
	for _, x := range e.nativeCalls {
		if cl := x.closure(); cl != nil && slices.Contains([]string{"inc", "dbl"}, cl.fn.Name) {
			targets++
		}
	}
	if targets != 2 {
		t.Errorf("poly learned %d of inc and dbl as its call's targets: %+v", targets, e.nativeCalls)
	}
	before := r.JITStats()
	if _, err := r.Run(compileForTest(t, `poly(100)`)); err != nil {
		t.Fatal(err)
	}
	if after := r.JITStats(); after.Hosts != before.Hosts {
		t.Errorf("poly still leaves native code: %d exits", after.Hosts-before.Hosts)
	}
	for _, c := range []jitStressConfig{{threshold: true, budget: 3}, {threshold: true, budget: 3, deopt: 7}} {
		jitAgreesForTestWith(t, c, polySetup, rounds...)
	}
}
