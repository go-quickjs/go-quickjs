//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"os"
	"strings"
	"testing"

	weak "github.com/go-quickjs/go-quickjs/internal/weakref"
)

// Under a stress (QJS_JIT_STRESS) a test that .github/vm-stress-times.txt
// calls "own" fails where a runtime it made ends the test with a setting of
// that stress: CI leaves these tests out of the stress's lanes on some
// systems and out of the background's on all, for they do there what the
// execution lane has them do, each runtime's stress and warm-up their own.
// The stress's lanes on Linux run them all, and so this check. The runtime is
// given numbers no test sets in the stress's place, so that a test that sets
// the same as the stress is told from one that sets nothing, or a part. One of
// them is the background's number of checks, which says nothing to a stress
// without it: a test that would leave a runtime compiling in the background is
// found under any stress. A runtime the collector has by then is not seen, nor
// one that made its JIT's state before the test set its stress.
func init() {
	if jitStressDefault == (jitStressConfig{}) {
		return
	}
	own := map[string]bool{}
	b, _ := os.ReadFile("../../.github/vm-stress-times.txt")
	for _, line := range strings.Split(string(b), "\n") {
		if f := strings.Fields(line); len(f) > 2 && f[len(f)-1] == "own" {
			own[f[0]] = true
		}
	}
	const budget, deopt, calls, updates, checks = 0xfff1, 0xfff3, 0xfff5, 0xfff7, 0xfff9
	testRuntimeMade = append(testRuntimeMade, func(tb testing.TB, r *Runtime) {
		name, _, _ := strings.Cut(tb.Name(), "/")
		if !own[name] || !r.jitEnabled {
			return
		}
		r.jitStress.budget, r.jitStress.deopt, r.jitStress.checks = budget, deopt, checks
		r.jitCallThreshold, r.jitICThreshold = calls, updates
		w := weak.Make(r)
		tb.Cleanup(func() {
			r := w.Value()
			if r == nil {
				return
			}
			if s := r.jitStress; s.budget == budget || s.deopt == deopt || s.checks == checks || r.jitCallThreshold == calls || r.jitICThreshold == updates {
				tb.Errorf("a runtime ran under a part of QJS_JIT_STRESS (stress %+v, warm-up %d and %d), and .github/vm-stress-times.txt calls %s \"own\": take the word from its line",
					s, r.jitCallThreshold, r.jitICThreshold, name)
			}
		})
	})
}
