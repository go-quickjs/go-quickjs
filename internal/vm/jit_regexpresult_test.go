//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"runtime"
	"strings"
	"testing"
)

// A match's array and its strings are made together (regexpresult.go)
// for native code's leaves' calls of exec too: run's Exec, compiled, calls
// exec through the VM's routine for leaves, with the collector idle and
// while it marks, and each answer is the interpreter's and Node's
// (matchResultTestWant).
func TestJITRegExpMatchResults(t *testing.T) {
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	setup := matchResultTestSrc[:strings.LastIndex(matchResultTestSrc, "table() +")]
	want := strings.Fields(matchResultTestWant)
	for _, marking := range []bool{false, true} {
		runtime.GC()
		release := holdCollectorNow(t)
		if marking {
			jitMarkingForTest(t)
		}
		r := jitAgreesForTest(t, setup, "run(1000)", "table()", "run(3000)", "run(3000)", "table()")
		jitNativeForTest(t, r, "Exec")
		fast, rx := r.jit.leafFast, r.jit.rxNative
		for _, c := range []struct{ src, want string }{
			{"run(1000)", want[2]}, {"run(3000)", want[3]}, {"table()", want[0] + " " + want[1]},
		} {
			v, err := r.Run(compileForTest(t, "''+"+c.src))
			if err != nil {
				t.Fatal(err)
			}
			if got := r.strGo(v.String()); got != c.want {
				t.Errorf("marking %v: %s = %s, want Node's %s", marking, c.src, got, c.want)
			}
		}
		if got := (r.jit.leafFast - fast) + (r.jit.rxNative - rx); got < 4000 {
			t.Errorf("marking %v: %d leaves' calls through the routine, want at least 4,000", marking, got)
		}
		release()
	}
}
