//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"strings"
	"testing"
)

// TestJITInlineRefusalsReported checks that a call the inliner refuses is
// counted by why while the runtime reports (RegNativeStats'
// InlineRefused), and by the function compiled: a callee with exception
// handlers, which an inlined frame registers none of, is refused by its
// code. Without the report the builds record nothing.
func TestJITInlineRefusalsReported(t *testing.T) {
	t.Parallel()
	src := `
		function guarded(x) { try { return x + 1; } catch (e) { return 0; } }
		function caller(n) {
			let s = 0;
			for (let i = 0; i < n; i++) s += guarded(i);
			return s;
		}
		let total = 0;
		for (let k = 0; k < 2000; k++) total += caller(50);
		total;
	`
	for _, report := range []bool{true, false} {
		r := jitRuntimeForTest(t, Config{JIT: true})
		r.SetJITReport(report)
		v, err := r.Run(compileForTest(t, src))
		if err != nil {
			t.Fatal(err)
		}
		if got, want := v.Number(), float64(2000*(50*51/2)); got != want {
			t.Fatalf("total = %v, want %v", got, want)
		}
		st := r.RegNativeStats()
		if !report {
			if len(st.InlineRefused) != 0 {
				t.Fatalf("refusals recorded without a report: %v", st.InlineRefused)
			}
			continue
		}
		if st.InlineRefused["has handlers"] == 0 {
			t.Fatalf("no refusal for handlers counted: %v", st.InlineRefused)
		}
		found := false
		for k := range st.InlineRefusedIn {
			if strings.HasPrefix(k, "has handlers\t") && strings.Contains(k, "caller") {
				found = true
			}
		}
		if !found {
			t.Fatalf("no refusal counted in caller: %v", st.InlineRefusedIn)
		}
	}
}
