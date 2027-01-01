//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"strings"
	"testing"
)

// catchRecordsSource is f, which holds n values across a try whose
// built-in's call throws at every other call, and g, a generator that
// holds n across its yields.
func catchRecordsSource(n int) string {
	var vars, sum strings.Builder
	for i := range n {
		fmt.Fprintf(&vars, "var a%d = x * %d + 0.5;\n", i, i)
		fmt.Fprintf(&sum, "c += a%d;\n", i)
	}
	return `var bad = {toString() { return 1n + 1 }};
		function f(x) {
			` + vars.String() + `
			var c = 0;
			for (var k = 0; k < 6; k++) {
				try { c += decodeURIComponent(k & 1 ? '%' : 'ab').length } catch (e) { c += e.name.length }
			}
			` + sum.String() + `
			return c;
		}
		function* g(x) {
			` + vars.String() + `
			for (var k = 0; k < 6; k++) yield k + x;
			var c = 0;
			` + sum.String() + `
			yield c;
		}
		function each(x) { var s = 0; for (var v of g(x)) s += v; return s }`
}

// A function is compiled whatever the values it holds where a call of Go
// throws into its handler, or at a generator's yield. The code goes on at
// the handler, or suspends the generator, natively, writing the frame from
// records the context has room for 384 of (abi.MaxRecords); a function of
// more was not compiled, its compile a crash of the backend's, and is now
// left there to an exit. Each answer is the interpreter's, the collector
// idle and marking.
func TestJITCatchAndYieldPastRecords(t *testing.T) {
	t.Parallel()
	const run = `var o = []; for (var k = 0; k < 40; k++) o.push(f(k), each(k)); String(o)`
	for _, marking := range []bool{false, true} {
		for _, n := range []int{100, 382, 384, 385, 386, 700} {
			t.Run(fmt.Sprintf("%d/marking=%v", n, marking), func(t *testing.T) {
				if marking {
					// Serial: the collector's gate, which marking holds.
					jitMarkingForTest(t)
				} else {
					t.Parallel()
				}
				setup, main := compileForTest(t, catchRecordsSource(n)), compileForTest(t, run)
				want := newTestRuntime(t, Config{})
				r := jitRuntimeForTest(t, Config{JIT: true})
				r.jitCallThreshold, r.jitICThreshold = jitInvocationsForFeedback, jitInvocationsForFeedback
				var out [2]string
				for i, rt := range []*Runtime{want, r} {
					if _, err := rt.Run(setup); err != nil {
						t.Fatal(err)
					}
					v, err := rt.Run(main)
					if err != nil {
						t.Fatal(err)
					}
					out[i] = rt.strGo(v.String())
				}
				if out[0] != out[1] {
					t.Fatalf("got %s, interpreter %s", out[1], out[0])
				}
				for _, name := range []string{"f", "g"} {
					e := jitRegOfForTest(r, jitGlobalClosureForTest(r, name))
					if e == nil || e.code == nil || e.life.ssaStats.entries == 0 {
						t.Errorf("%s never ran natively: %+v", name, e)
					}
				}
			})
		}
	}
}
