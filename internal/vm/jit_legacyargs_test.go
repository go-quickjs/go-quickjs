//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"strings"
	"testing"
)

func TestJITLegacyArgumentsParameterState(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	for _, marking := range []bool{false, true} {
		for _, inline := range []bool{false, true} {
			name := map[bool]string{false: "idle", true: "marking"}[marking] + "/" + map[bool]string{false: "native", true: "inline"}[inline]
			t.Run(name, func(t *testing.T) {
				t.Parallel()
				if marking {
					jitMarkingForTest(t)
				}
				if !inline {
					jitNoInlineForTest(t, "method")
				}
				r := jitRuntimeForTest(t, Config{JIT: true, NodeQuirks: true})
				if _, err := r.Run(compileForTest(t, `
      function method(x){return method.arguments.length+":"+method.arguments[0]}
      var o={custom:method};
      function legacy(n){let result;for(let i=0;i<20;i++)result=o.custom(n+0);return ''+result}`)); err != nil {
					t.Fatal(err)
				}
				p := compileForTest(t, `legacy(42)`)
				for range 12 {
					v, err := r.Run(p)
					if err != nil || r.strGo(v.String()) != "1:42" {
						t.Fatalf("got %q, %v; want 1:42", r.strGo(v.String()), err)
					}
				}
				e := jitNativeForTest(t, r, "legacy")
				if inline {
					found := false
					for _, call := range e.inlines {
						found = found || call.closure() != nil && call.closure().fn.Name == "method"
					}
					if !found {
						t.Fatal("legacy did not inline method")
					}
				} else {
					jitNativeForTest(t, r, "method")
				}
			})
		}
	}
}

// TestJITLegacyArgumentsOfConversions is TestLegacyArgumentsOfConversions
// for compiled operators and comparisons, which convert an operand by
// valueOf and toString natively still.
func TestJITLegacyArgumentsOfConversions(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	for _, s := range []struct {
		name string
		c    jitStressConfig
	}{{"default", jitStressConfig{}}, {"threshold", jitStressConfig{threshold: true}}, {"budget", jitStressConfig{threshold: true, budget: 3, deopt: 7}}} {
		t.Run(s.name, func(t *testing.T) {
			t.Parallel()
			for _, c := range legacyHintForms {
				r := jitRuntimeForTest(t, Config{JIT: true, NodeQuirks: true})
				r.jitStress = s.c
				if got := legacyHintForTest(t, r, c.src, 3000); got != c.want {
					t.Errorf("%s: %s: %s, want %s", c.name, c.src, got, c.want)
				}
				// A form of valueOf or toString alone is the routine's.
				if _, calls, _ := r.JITCompareCounts(); c.want == "0:undefined" && !strings.Contains(c.src, "hinted") && s.name == "default" && r.jitInOn() && calls == 0 {
					countErrorf(t, "%s: %s: the native routine called no method", c.name, c.src)
				}
			}
		})
	}
}
