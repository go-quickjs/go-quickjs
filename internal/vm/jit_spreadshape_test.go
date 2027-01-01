//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"runtime"
	"testing"
)

// Object spread by layout (spreadshape.go) under the JIT: the spreads
// native code leaves to Go, and those it makes from what Go's taught it
// (jitCopyLearn), make what the interpreter makes -- Node's answer -- with
// the collector idle and while it marks.
func TestJITSpreadByLayout(t *testing.T) {
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	for _, marking := range []bool{false, true} {
		runtime.GC()
		release := holdCollectorNow(t)
		if marking {
			jitMarkingForTest(t)
		}
		r := jitAgreesForTest(t, spreadShapeSrc, "run(1)", "run(30)", "run(30)", "run(30)", "run(30)")
		v, err := r.Run(compileForTest(t, "run(30)"))
		if err != nil {
			t.Fatal(err)
		}
		if got := r.strGo(v.String()); got != spreadShapeWant {
			t.Errorf("marking %v:\ngot  %s\nwant %s", marking, got, spreadShapeWant)
		}
		release()
	}
}

// A hidden property between two enumerable ones breaks the run of slots.
// The spread must still copy the last property's reference, not the hidden
// one's, including when the target already has a property.
func TestJITSpreadConsecutiveSlots(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	regBothMarkingParallel(t, func(t *testing.T) {
		for _, hidden := range []bool{false, true} {
			r := jitRuntimeForTest(t, Config{JIT: true})
			r.SetJITWarmUp(1, 1)
			setup := `var src = {a: 3, b: "middle", c: {}};
				function spread(n) {
					var out;
					for (var i = 0; i < n; i++) out = {x: i, ...src};
					return [Object.keys(out), out.x, out.a, out.b, out.c === src.c].join("|");
				}`
			want, block := "x,a,b,c|499|3|middle|true", int32(3)
			if hidden {
				setup += `Object.defineProperty(src, "b", {enumerable: false});`
				want, block = "x,a,c|499|3||true", 0
			}
			if _, err := r.Run(compileForTest(t, setup)); err != nil {
				t.Fatal(err)
			}
			p := compileForTest(t, "spread(500)")
			for range 4 {
				v, err := r.Run(p)
				if err != nil {
					t.Fatal(err)
				}
				if got := r.strGo(v.String()); got != want {
					t.Fatalf("got %q, want %q", got, want)
				}
			}
			learned := false
			if c := r.jit.copies; c != nil {
				for i := range c {
					if e := &c[i]; e.src != nil && e.src.n == 3 && e.from.n == 1 {
						learned = true
						if e.block != block {
							t.Fatalf("slots %v: block %d, want %d", e.slots, e.block, block)
						}
					}
				}
			}
			if !learned {
				t.Fatalf("hidden %v: no spread learned", hidden)
			}
		}
	})
}
