//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"testing"
)

// TestJITTypedLength asks typedLengthSetup's cases of the JIT's tiers, with
// the baseline's code first and with the optimizing tier's alone, with the
// native handlers and with the Go table, four rounds each: native code
// reads a view's length itself where its copy of the view says it may. In
// the optimizing tier the loops that read it, broken's among them, run
// natively.
func TestJITTypedLength(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	for _, baseline := range []bool{false, true} {
		for _, native := range []bool{true, false} {
			t.Run(fmt.Sprintf("baseline=%v/native=%v", baseline, native), func(t *testing.T) {
				t.Parallel()
				r := typedLengthRuntime(t, Config{JIT: true}.withNative(native))
				t.Cleanup(func() { r.Close(); r.ReleaseClosed() })
				r.SetJITBaselineFirst(baseline)
				if _, err := r.Run(compileForTest(t, typedLengthSetup)); err != nil {
					t.Fatal(err)
				}
				for round := range 4 {
					for _, c := range typedLengthCases {
						v, err := r.Run(compileForTest(t, "''+("+c.src+")"))
						if err != nil {
							t.Fatalf("%s: %v", c.src, err)
						}
						if got := r.strGo(v.String()); got != c.want {
							t.Errorf("%s, round %d:\n got %q\nwant %q", c.src, round, got, c.want)
						}
					}
				}
				if !baseline {
					jitNativeForTest(t, r, "sumLen")
					jitNativeForTest(t, r, "broken")
				}
			})
		}
	}
}

// TestJITTypedLengthCallsNoGo holds that native code reads a view's length,
// %TypedArray%.prototype's getter as the realm made it, with no call of Go
// but the poll's.
func TestJITTypedLengthCallsNoGo(t *testing.T) {
	// Serial: holds the collector off (jitCountGoCalls).
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	r := jitRuntimeForTest(t, Config{JIT: true})
	warm := "sumLen(view, 200); sumLen(view, 200); sumLen(view, 200);"
	if _, err := r.Run(compileForTest(t, `var view = new Uint8Array(5);
		function sumLen(o, n) { var s = 0; for (var i = 0; i < n; i++) s += o.length; return s; }`+warm)); err != nil {
		t.Fatal(err)
	}
	jitNativeForTest(t, r, "sumLen")
	if v, calls := jitCountGoCalls(t, r, "sumLen(view, 1000)"); v.Number() != 5000 || calls > 1 {
		t.Errorf("sumLen(view, 1000) = %v with %d calls of Go, want 5000 with the poll's at most", v.Number(), calls)
	}
}
