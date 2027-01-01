//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"slices"
	"testing"
)

// A snapshot whose questions' effects it cannot take back (jitSnapshot's
// bad; jitTestConfig's snapBad, as no question makes one now) has its
// compile built on the spot from feedback asked anew, not from the one it
// asked, whose answers it keeps (askedOf) without those effects: the code
// answers right, and keeps what the same compile on the spot keeps -- the
// closures it inlines, the objects, layouts and cells it reads, the links
// it calls through, its pools.
func TestJITBadSnapshotAsksAnew(t *testing.T) {
	// Serial: holds the collector off (holdCollector).
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	holdCollector(t)
	c := jitGatherStopCases[1]
	keepOf := func(t *testing.T, background bool) (string, int) {
		t.Helper()
		var r *Runtime
		// The feedbacks the bad snapshots asked, which no code is built
		// from.
		var asked []*jitFeedback
		if background {
			r = jitBackgroundRuntime(t)
			r.jitStress = jitStressConfig{threshold: true, background: true}
			r.jitTest.snapBad = func(s *jitSnapshot) bool {
				asked = append(asked, s.fb)
				return true
			}
		} else {
			r = jitRuntimeForTest(t, Config{JIT: true})
			r.SetJITBackground(false)
			r.jitStress = jitStressConfig{threshold: true}
		}
		plain := newTestRuntime(t, Config{})
		defer plain.Close()
		for _, x := range []*Runtime{r, plain} {
			if _, err := x.Run(compileForTest(t, c.src)); err != nil {
				t.Fatal(err)
			}
		}
		for _, call := range c.calls[:3] {
			v, err := plain.Run(compileForTest(t, call))
			if err != nil {
				t.Fatal(err)
			}
			jitCallForTest(t, r, call, v.Number())
		}
		if background && len(asked) == 0 {
			t.Fatal("no snapshot gathered")
		}
		e := jitRegOfForTest(r, jitGlobalClosureForTest(r, "work"))
		if e == nil || e.code == nil || e.keep == nil {
			t.Fatalf("work has no code (%s)", jitBackgroundStateForTest(r, jitGlobalClosureForTest(r, "work")))
		}
		if slices.Contains(asked, e.keep) {
			t.Error("work's code was built from the feedback a bad snapshot asked")
		}
		k := e.keep.keep()
		return fmt.Sprintf("inlined %d, shapes %d, cells %d, links %d, pools %d, made %d, linked %d",
			len(k.inlined), len(k.shapes), len(k.cells), len(jitLinksOnce(append([]*jitLink(nil), k.links...))), len(k.pools), len(k.made), len(k.linked)), len(k.holders)
	}
	// The holders are compared where no cycle came during the two: the
	// callbacks each call of work makes are among them, which the feedback
	// holds weakly and a cycle collects, so that a compile after one keeps
	// fewer, its code the same.
	e := gcEpoch.Load()
	want, wantHolders := keepOf(t, false)
	got, gotHolders := keepOf(t, true)
	if got != want {
		t.Errorf("the code built after a bad snapshot keeps %s; the compile on the spot, %s", got, want)
	}
	if gotHolders != wantHolders {
		if gcEpoch.Load() == e {
			countErrorf(t, "the code built after a bad snapshot keeps %d holders; the compile on the spot, %d", gotHolders, wantHolders)
		} else {
			t.Logf("holders not compared: a cycle came during the compiles (%d after a bad snapshot, %d on the spot)", gotHolders, wantHolders)
		}
	}
}
