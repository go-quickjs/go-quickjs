//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"sync"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
	"github.com/go-quickjs/go-quickjs/internal/jit/ssa"
)

// inductionSetup's loops count int32s: up and down by a bound any int32
// can be, upBy3 and nearMax by a constant that leaves room for the step;
// neq tested by inequality, which bounds nothing; and up1e10, upInf, upLim,
// down1e10 and downInf by doubles past the int32s -- constants, and a
// global's -- which bound nothing an int32 has: their counters, stepped
// apart from their tests so that the steps' sites meet int32s alone and
// the counters are int32 phis, cross 2**31 or -2**31 and go on in
// doubles.
const inductionSetup = `
	function up(n) { var s = 0; for (var i = 0; i < n; i++) s = (s + i) | 0; return s }
	function down(n) { var s = 0; for (var i = n - 1; i >= 0; i -= 1) s = (s ^ i) | 0; return s }
	function upBy3(n) { var s = 0; for (var i = 0; i <= 1000; i += 3) s = (s + i + n) | 0; return s }
	function nearMax(n) { var s = 0; for (var i = 2147483640; i < 2147483647; i++) s = (s + (i & n)) | 0; return s }
	function neq(n) { var s = 0; for (var i = 0; i !== n; i++) s = (s + i) | 0; return s }
	var LIM = 1e10
	function up1e10(n) { var s = 0, i = n; for (;;) { if (!(i < 1e10)) break; s += 0.5; if (s > 10) break; i++ } return i + ":" + s }
	function upInf(n) { var s = 0, i = n; for (;;) { if (!(i < Infinity)) break; s += 0.5; if (s > 10) break; i++ } return i + ":" + s }
	function upLim(n) { var s = 0, i = n; for (;;) { if (!(i < LIM)) break; s += 0.5; if (s > 10) break; i++ } return i + ":" + s }
	function down1e10(n) { var s = 0, i = n; for (;;) { if (!(i > -1e10)) break; s += 0.5; if (s > 10) break; i-- } return i + ":" + s }
	function downInf(n) { var s = 0, i = n; for (;;) { if (!(i > -Infinity)) break; s += 0.5; if (s > 10) break; i-- } return i + ":" + s }
	function each(f, k, n) { var r; for (var j = 0; j < k; j++) r = f(n); return r }
`

// A loop counter's step its loop's conditions keep within the int32s
// exits nowhere (ssa's inductionSteps): up's i < n, down's i >= 0,
// upBy3's i <= 1000 and nearMax's i < 2147483647 leave room for the
// step, and their compiles have no int32 step that exits, the first
// turn's copy ahead of the loop included; neq's i !== n leaves none, and
// its step still exits where it overflows.
func TestJITInductionSteps(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	// Each function's compiles: whether a loop counter's step -- of a
	// phi of its loop's header and a constant -- exits where it overflows
	// in one, and whether it is a plain int32 step in one. A compile for
	// on-stack replacement, whose counter comes in from the interpreter
	// unbounded, keeps the check.
	var mu sync.Mutex
	kept, plain := map[string]bool{}, map[string]bool{}
	jitTestSwitch(t, func(jc *jitTestConfig) {
		jc.ssaOptimized = func(fn *bytecode.Function, f *ssa.Func) {
			mu.Lock()
			defer mu.Unlock()
			for _, b := range f.Blocks {
				for _, v := range b.Values {
					if len(v.Args) != 2 || v.Args[0].Op != ssa.OpPhi || !v.Args[0].Block.LoopHeader || v.Args[1].Op != ssa.OpConstI32 {
						continue
					}
					switch v.Op {
					case ssa.OpAddI32Ov, ssa.OpSubI32Ov:
						kept[fn.Name] = true
					case ssa.OpAddI32, ssa.OpSubI32:
						plain[fn.Name] = true
					}
				}
			}
		}
	})
	var rounds []string
	for _, n := range []string{"10", "1000", "0", "7"} {
		for _, f := range []string{"up", "down", "upBy3", "nearMax"} {
			rounds = append(rounds, "each("+f+", 300, "+n+")")
		}
		rounds = append(rounds, "each(neq, 300, "+n+")")
	}
	past := []string{"up1e10", "upInf", "upLim", "down1e10", "downInf"}
	for _, f := range past {
		start, cross := "5", "2147483640"
		if f[0] == 'd' {
			start, cross = "-5", "-2147483640"
		}
		rounds = append(rounds, "each("+f+", 300, "+start+")", f+"("+cross+")", "each("+f+", 300, "+start+")")
	}
	// The counters are int32 phis where native handlers fed their steps'
	// sites (withNative), as TestJITInt32CounterStepReadsPhi's are; the
	// interpreter's answers are the reference.
	ref := newTestRuntime(t, Config{}.withNative(false))
	defer ref.Close()
	r := newTestRuntime(t, Config{JIT: true}.withNative(true))
	defer r.Close()
	jitDefaultsForTest(r)
	run := func(rt *Runtime, src string) string {
		t.Helper()
		v, err := rt.Run(compileForTest(t, "String("+src+")"))
		if err != nil {
			t.Fatalf("%s: %v", src, err)
		}
		return rt.strGo(v.String())
	}
	for _, rt := range []*Runtime{ref, r} {
		if _, err := rt.Run(compileForTest(t, inductionSetup)); err != nil {
			t.Fatal(err)
		}
	}
	for _, src := range rounds {
		if got, want := run(r, src), run(ref, src); got != want {
			t.Fatalf("%s: JIT %s, interpreter %s", src, got, want)
		}
	}
	for f, want := range map[string]string{
		"up(1000)": "499500", "down(1000)": "0", "upBy3(5)": "168503", "nearMax(-1)": "2147483613",
		"neq(1000)": "499500", "neq(0)": "0",
		"up1e10(2147483640)": "2147483660:10.5", "upInf(2147483640)": "2147483660:10.5", "upLim(2147483640)": "2147483660:10.5",
		"down1e10(-2147483640)": "-2147483660:10.5", "downInf(-2147483640)": "-2147483660:10.5",
	} {
		if got := run(r, f); got != want {
			t.Errorf("%s = %s, want %s", f, got, want)
		}
	}
	mu.Lock()
	defer mu.Unlock()
	for _, f := range []string{"up", "down", "upBy3", "nearMax"} {
		if !plain[f] {
			countErrorf(t, "%s: no compile's counter step is a plain int32 step (kept checks: %v)", f, kept[f])
		}
	}
	for _, f := range past {
		if !kept[f] || plain[f] {
			countErrorf(t, "%s: a counter bounded by a double past the int32s: step checked %v, plain %v; want checked only", f, kept[f], plain[f])
		}
	}
	if !kept["neq"] || plain["neq"] {
		countErrorf(t, "neq: counter step checked %v, plain %v; want checked only", kept["neq"], plain["neq"])
	}
}
