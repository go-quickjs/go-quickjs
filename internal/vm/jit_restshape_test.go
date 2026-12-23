//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import "testing"

// Rests by layout (restshape.go) under the JIT: those native code leaves
// to Go, and those it makes, are Node's, with the collector idle and while
// it marks.
func TestJITRestByLayout(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	regBothMarkingParallel(t, func(t *testing.T) {
		r := jitAgreesForTest(t, restShapeSrc, "run(1)", "run(30)", "run(30)", "run(30)", "keys(40)", "keys(40)", "keys(40)")
		for _, c := range []struct{ src, want string }{{"run(30)", restShapeWant}, {"keys(40)", restKeysWant}} {
			v, err := r.Run(compileForTest(t, c.src))
			if err != nil {
				t.Fatal(err)
			}
			if got := v.String().Go(); got != c.want {
				t.Errorf("%s:\ngot  %s\nwant %s", c.src, got, c.want)
			}
		}
	})
}
