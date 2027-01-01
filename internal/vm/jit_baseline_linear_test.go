//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"runtime"
	"strings"
	"testing"
	"time"
)

// blLinearShapes are TestJITCompileLinear's shapes, and a function of long
// straight code.
func blLinearShapes() []struct {
	name string
	src  func(string, int) string
} {
	straight := func(name string, n int) string {
		var b strings.Builder
		fmt.Fprintf(&b, "function %s(a, rounds) {\nvar s = 0, o = {p: 1};\n", name)
		for i := range n {
			fmt.Fprintf(&b, "s = s + a * %d; o.p = s; s = s - o.p + %d;\n", i, i)
		}
		b.WriteString("return s;\n}\n")
		return b.String()
	}
	return []struct {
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
}

// blLinearCompile makes the baseline input of src's function name, run
// once, and compiles it: the compile's result, its register code's length
// and the compile's time.
func blLinearCompile(t *testing.T, src, name string) (blBuilt, int, time.Duration) {
	t.Helper()
	r := newTestRuntime(t, Config{JIT: true}.withNative(true))
	defer r.Close()
	if _, err := r.Run(compileForTest(t, src)); err != nil {
		t.Fatal(err)
	}
	fn, _ := r.GetProp(Obj(r.Global()), r.Intern(name))
	r.RegNativeCall(fn, []Value{Int32(3), Int32(2)}, false)
	cl := r.objFn(fn.Object()).closure
	in, ok := r.jitBLInput(cl.closureCode, cl.reg)
	if !ok {
		t.Fatalf("%s: no input", name)
	}
	out := blOutGet(len(cl.reg.rc.Code))
	start := time.Now()
	b, err := blCompile(&in, &out.b, &out.z)
	took := time.Since(start)
	if err != nil {
		t.Fatalf("%s: not compiled: %v", name, err)
	}
	b.code = append([]byte(nil), b.code...)
	blOutPut(out)
	return b, len(cl.reg.rc.Code), took
}

// TestBaselineCompileLinear compiles the baseline code of functions of
// each of blLinearShapes at two sizes eight times apart, and judges the
// compile by its work, which the machine's load does not change: as many
// passes over the function at either size (Stats' Passes), code of no
// more than three times the bytes an instruction, and no more than twice
// the steps an instruction of the loops whose length is not the item's
// own (Stats' Steps). Its logs are each
// compile's passes, bytes and time an instruction; the time is not
// judged, since a loaded runner's clock had a compile at the larger size
// take 3.3 times the time an instruction of one that took 2.4 alone --
// arm64's second pass then, the larger's code past a branch's reach
// (TestBaselineCompilePastReach).
func TestBaselineCompileLinear(t *testing.T) {
	t.Parallel()
	if testing.Short() {
		t.Skip("compiles large functions")
	}
	baselineTierForTest(t)
	const small, big = 250, 2000
	for _, sh := range blLinearShapes() {
		t.Run(sh.name, func(t *testing.T) {
			t.Parallel()
			var passes [2]int
			var bytes, steps [2]float64
			for k, n := range []int{small, big} {
				name := fmt.Sprintf("%s%d", sh.name, n)
				b, code, took := blLinearCompile(t, sh.src(name, n), name)
				passes[k] = b.st.Passes
				bytes[k] = float64(len(b.code)) / float64(code)
				steps[k] = float64(b.st.Steps) / float64(code)
				t.Logf("%s: %d instructions, %d passes, %.1f bytes and %.2f steps an instruction, %.3f µs an instruction", name, code, passes[k], bytes[k], steps[k], float64(took.Nanoseconds())/1000/float64(code))
			}
			if passes[1] > passes[0] {
				t.Errorf("eight times the size took %d passes, against %d", passes[1], passes[0])
			}
			if bytes[1] > 3*bytes[0] {
				t.Errorf("eight times the size made %.1f times the bytes an instruction", bytes[1]/bytes[0])
			}
			// The steps of the loops not as long as the function (Stats'
			// Steps): no more than twice as many an instruction, and a
			// step an instruction of slack for a function that has few.
			if steps[1] > 2*steps[0]+1 {
				t.Errorf("eight times the size took %.2f steps an instruction, against %.2f", steps[1], steps[0])
			}
		})
	}
}

// TestBaselineCompilePastReach compiles a function whose code the
// compile's estimate puts past a conditional branch's reach, a megabyte
// (archPastReach), and one within it: each in one pass. Compiled first
// without pools, the larger's code had a branch past the reach on arm64
// and was compiled again with them, twice the work.
func TestBaselineCompilePastReach(t *testing.T) {
	t.Parallel()
	if testing.Short() {
		t.Skip("compiles large functions")
	}
	baselineTierForTest(t)
	for _, n := range []int{250, 2000} {
		name := fmt.Sprintf("loops%d", n)
		b, code, _ := blLinearCompile(t, linearLoopsSource(name, n), name)
		t.Logf("%s: %d instructions, %d bytes, %d passes", name, code, len(b.code), b.st.Passes)
		if b.st.Passes != 1 {
			t.Errorf("%s: %d passes", name, b.st.Passes)
		}
		if n == 2000 && runtime.GOARCH == "arm64" && len(b.code) <= 1<<20 {
			t.Errorf("%s: %d bytes, within the reach the test is of", name, len(b.code))
		}
	}
}
