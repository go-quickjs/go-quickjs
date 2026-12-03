//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"strings"
	"testing"
	"time"
)

// TestBaselineCompileLinear compiles the baseline code of functions of
// each of TestJITCompileLinear's shapes, and of a function of long
// straight code, at two sizes eight times apart: the compile's time an
// instruction no more than three times the smaller's. Its logs are the
// compile's microseconds an instruction at each size.
func TestBaselineCompileLinear(t *testing.T) {
	if testing.Short() {
		t.Skip("compiles large functions")
	}
	baselineTierForTest(t)
	straight := func(name string, n int) string {
		var b strings.Builder
		fmt.Fprintf(&b, "function %s(a, rounds) {\nvar s = 0, o = {p: 1};\n", name)
		for i := range n {
			fmt.Fprintf(&b, "s = s + a * %d; o.p = s; s = s - o.p + %d;\n", i, i)
		}
		b.WriteString("return s;\n}\n")
		return b.String()
	}
	shapes := []struct {
		name string
		src  func(string, int) string
	}{
		{"blocks", linearBlocksSource},
		{"stores", linearStoresSource},
		{"rotate", linearRotateSource(false)},
		{"loops", linearLoopsSource},
		{"deep", linearDeepSource(false)},
		{"straight", straight},
	}
	const small, big = 250, 2000
	for _, sh := range shapes {
		t.Run(sh.name, func(t *testing.T) {
			var per [2]float64
			for k, n := range []int{small, big} {
				name := fmt.Sprintf("%s%d", sh.name, n)
				r := newTestRuntime(t, Config{JIT: true}.withNative(true))
				if _, err := r.Run(compileForTest(t, sh.src(name, n))); err != nil {
					t.Fatal(err)
				}
				fn, _ := r.GetProp(Obj(r.Global()), r.Intern(name))
				r.RegNativeCall(fn, []Value{Int32(3), Int32(2)}, false)
				cl := fn.Object().fn().closure
				cc, c := cl.closureCode, cl.reg
				in, ok := r.jitBLInput(cc, c)
				if !ok {
					t.Fatalf("%s: no input", name)
				}
				// The least of three rounds, each of as many compiles as
				// take 50 ms, which a clock of half a millisecond's
				// steps times.
				best := time.Duration(1 << 62)
				for range 3 {
					start, runs := time.Now(), 0
					for time.Since(start) < 50*time.Millisecond {
						if _, ok := blCompile(&in); !ok {
							t.Fatalf("%s: not compiled", name)
						}
						runs++
					}
					best = min(best, time.Since(start)/time.Duration(runs))
				}
				per[k] = float64(best.Nanoseconds()) / 1000 / float64(len(c.rc.Code))
				t.Logf("%s: %d instructions, %v, %.3f µs an instruction", name, len(c.rc.Code), best, per[k])
				r.Close()
			}
			if per[1] > 3*per[0] && per[1] > 0.5 {
				t.Errorf("eight times the size took %.1f times the time an instruction", per[1]/per[0])
			}
		})
	}
}
