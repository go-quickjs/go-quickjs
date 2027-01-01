//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"strings"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/heap"
)

// TestCompiledCodeTellsOfWhatItStores asks the cases of TestBuiltinsTellOfWhatTheyStore of
// functions compiled at their first call, left often and entered again in the middle: what
// compiled code writes by itself into a storage that is old by then is told to the
// collector too.
func TestCompiledCodeTellsOfWhatItStores(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	ordinary := testConfig{heapSteps: &heap.StepMode{}, heapChecks: &heap.Checks{}}
	checked := testConfig{heapSteps: &heap.StepMode{}, heapChecks: &heap.Checks{Poison: true, VerifyHeap: true, Remembered: 1}}
	if !countsJudged() {
		checked = testConfig{}
	}
	plain, run := oldStoresIn(t, Config{test: &ordinary}, false)
	defer plain.Close()
	for _, name := range strings.Split(plain.toGoString(t, run("names()")), "\n") {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			want := oldStoresCase(t, Config{test: &ordinary}, false, name)
			if got := oldStoresCase(t, Config{JIT: true, test: &checked}, true, name, func(r *Runtime) {
				r.jitStress = jitStressConfig{threshold: true, budget: 3, deopt: 7}
			}); got != want {
				t.Errorf("%s", oldStoresDiffer(got, want))
			}
		})
	}
}
