//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"maps"
	"testing"
)

// TestJITRequestsLetGo is TestRequestsLetGo with the JIT, whose megamorphic
// cache is let go of with the realm's (jitMegaAway). Its optimized code of the
// library function holds five requests, of the layouts it was compiled for;
// busy holds its last alone, which has not returned.
func TestJITRequestsLetGo(t *testing.T) {
	// Serial: collections, forced, between its counts.
	//
	// A cycle of Go's collector has the engine's heap collected as the turn
	// ends, which empties the sites' caches of the layouts that died. Where
	// one comes before the library function is hot, its code is compiled of
	// what the sites learn after it and holds no request: how many are alive
	// is then the cycle's doing.
	holdCollector(t)
	want := map[string]int{"busy": 1, "short": 5, "idle": 5, "call": 5}
	got := requestsHeld(t, Config{JIT: true}, jitDefaultsForTest)
	for host, n := range got {
		if n > want[host] {
			t.Errorf("%s: %d requests alive, want %d", host, n, want[host])
		}
	}
	if !maps.Equal(got, want) {
		// Fewer under GC stress, whose collections come before the code of
		// the library's function is made.
		countErrorf(t, "requests alive %v, want %v", got, want)
	}
}

// TestJITMegaDeep: no context has the megamorphic cache between turns
// (megaShare), those of a recursion past the first ones neither, one of
// which had it as a copy of the run's (jitContextCopy), nor does the
// recursion's answer change.
func TestJITMegaDeep(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	// The contexts past the run's, the views'.
	regViewsForTest(t)
	r := newTestRuntime(t, Config{JIT: true})
	defer r.Close()
	run := func(src string) float64 {
		t.Helper()
		v, err := r.Run(compileForTest(t, src))
		if err != nil {
			t.Fatal(err)
		}
		return v.Number()
	}
	run(megaSource + "; for (let i = 0; i < 400; i++) deep(3)")
	for range 5 {
		if got := run("deep(200)"); got != megaAnswer {
			t.Fatalf("deep(200) = %v, want %v", got, megaAnswer)
		}
		for i, c := range r.jit.ssaCtxs {
			if c.Mega != &megaNone {
				t.Fatalf("context %d of %d has the megamorphic cache between turns", i, len(r.jit.ssaCtxs))
			}
		}
	}
	if n := len(r.jit.ssaCtxs); n <= jitContexts {
		t.Fatalf("%d contexts: the recursion went no deeper than the first %d", n, jitContexts)
	}
}
