//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"strings"
	"testing"
)

// A conversion that a comparison's or an operator's native routine answers
// with no frame -- a leaf valueOf from its code, a Date's own two methods --
// counts as the frames it would have: at the frame limit the operation
// throws where the interpreter's does. The register interpreter calls each
// function at the limit itself, where no native call goes, its recursion
// down to each depth a function of its own, too cold to have code.
//
// The code's start asks once for all of its level's conversions, an inlined
// callee's deeper (ssa's roomAtStart), and Go where it enters the code at a
// loop's header (late's, whose operand is an object from its later turns
// on); a generator's and an async function's code, resumed past its start,
// asks at each operation (abi.GoCallState's Room). A start that refuses
// leaves to the interpreter, which goes on: skips, at the deepest, reaches
// no comparison and answers.
func TestJITCompareLeafAtFrameLimit(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	// The native routine's calls, which the native handlers alone make.
	nativeForTest(t, true)
	const src = `
		const o = { valueOf() { return 3 } }, d = new Date(3)
		function compare(x, y) { return x < y ? 1 : 2 }
		function inner(x, y) { return x < y ? 1 : 2 }
		function inlined(x, y) { let s = 0; for (let i = 0; i < 3; i++) s += inner(x, y); return s }
		function skips(x, y) { return y == 5 ? 7 : x < y }
		function late(x, y) { let s = 0; for (let i = 0; i < 9000; i++) s += (i < 8000 ? i : x) < y ? 1 : 0; return s }
		function sum(x, y) { return x + y }
		function minus(x, y) { return x - y }
		function* minuses(x, y) { let s = 0; for (let i = 0; i < 2000; i++) s += x - y; yield s }
		function generator(x, y) { return minuses(x, y).next().value }
		let done
		async function awaited(x, y) { let s = 0; for (let i = 0; i < 2000; i++) s += x - y; done = s }
		function async(x, y) { done = "RangeError"; awaited(x, y); return done }`
	const limit, first = 40, 32
	for _, c := range []struct{ name, f, args, warm, want string }{
		{"left", "compare", "o, 5", "for (let i = 0; i < 300; i++) compare(o, 5)", "1"},
		{"right", "compare", "1, o", "for (let i = 0; i < 300; i++) compare(1, o)", "1"},
		{"inlined", "inlined", "o, 5", "for (let i = 0; i < 300; i++) inlined(o, 5)", "3"},
		{"not reached", "skips", "o, 5", "for (let i = 0; i < 300; i++) skips(o, i & 1 ? 5 : 1)", "7"},
		{"loop entry", "late", "o, 5", "late(o, 5)", "1005"},
		{"operator", "sum", "o, 5", "for (let i = 0; i < 300; i++) sum(o, 5)", "8"},
		{"date", "minus", "d, 5", "for (let i = 0; i < 300; i++) minus(d, 5)", "-2"},
		{"generator", "generator", "d, 5", "generator(d, 5)", "-4000"},
		{"async", "async", "d, 5", "async(d, 5)", "-4000"},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			answers := func(jit bool) string {
				r := newTestRuntime(t, Config{JIT: jit, MaxCallDepth: limit})
				if jit {
					jitDefaultsForTest(r)
				}
				run := func(src string) string {
					v, err := r.Run(compileForTest(t, src))
					if err != nil {
						t.Fatal(err)
					}
					return r.strGo(v.String())
				}
				made := func() any {
					n, _, _ := r.JITCompareCounts()
					return n
				}
				run(src + "\n''")
				for range 20 {
					run(c.warm + "; ''")
				}
				var got strings.Builder
				native := false
				for k := first; k < limit+2; k++ {
					before := made()
					down := fmt.Sprintf("down%d", k)
					fmt.Fprintf(&got, "%d:%s ", k, run(fmt.Sprintf(`
						function %[1]s(k) { return k > 0 ? %[1]s(k - 1) : %[2]s(%[3]s) }
						(() => { try { return "" + %[1]s(%[4]d) } catch (e) { return e.name } })()`, down, c.f, c.args, k)))
					native = native || made() != before
				}
				if jit && !native && c.f != "skips" {
					countErrorf(t, "the native routine made no operation past the recursion")
				}
				return got.String()
			}
			want, got := answers(false), answers(true)
			if want != got {
				t.Errorf("with the JIT %s\nthe interpreter's %s", got, want)
			}
			if !strings.HasPrefix(want, fmt.Sprintf("%d:%s ", first, c.want)) || !strings.HasSuffix(want, ":RangeError ") {
				t.Errorf("the depths do not span the limit: %s", want)
			}
		})
	}
}
