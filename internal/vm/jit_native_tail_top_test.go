//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"testing"
)

// TestNativeTailCallStackTopTiers is TestNativeTailCallStackTop with the
// JIT on, the baseline tier on and off, idle and marking: the handlers'
// tail call the same whichever tier the functions are in meanwhile.
func TestNativeTailCallStackTopTiers(t *testing.T) {
	t.Parallel()
	want := "1,2,3,4,5,6,7,8,1000;0|50,51,52,53,54,55,56,57,1049;490"
	for _, tier := range []bool{false, true} {
		for _, marking := range []bool{false, true} {
			t.Run(fmt.Sprintf("baselineTier=%v/marking=%v", tier, marking), func(t *testing.T) {
				t.Parallel()
				setTestSwitch(t, func(c *testConfig) { c.jit.baselineTier = tier })
				nativeMarking(t, marking)
				r := newTestRuntime(t, Config{JIT: true}.withNative(true))
				defer r.Close()
				v, err := r.Run(compileForTest(t, nativeTailTopSrc))
				if err != nil {
					t.Fatal(err)
				}
				if got := r.strGo(v.String()); got != want {
					t.Errorf("got %s, want %s", got, want)
				}
			})
		}
	}
}
