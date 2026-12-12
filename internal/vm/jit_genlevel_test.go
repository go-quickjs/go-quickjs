//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"os"
	"os/exec"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/jit/abi"
)

const genLevelChild = "QJS_TEST_GENLEVEL_CHILD"

// jitGenLevelPoison is the generator word the test leaves in every context
// no level uses: an address no memory is mapped at.
const jitGenLevelPoison = 0x10

// TestJITGenLevelReadsGeneratorLevelsAlone holds the handlers' check that
// no level below a call by the handlers is a generator's resumption
// (nativegen's jitLevelGens) to reading a level's generator word
// (abi.Context's GenObject) only where its closure is a generator
// function's, as Go's check (jitGenLevel) does: the word is a resumption's,
// which a context keeps after the generator's level ends, and a level of
// another function's that the context later runs finds it there, a
// generator the collector does not see and may have freed. Reading it
// first faulted the handlers once in a run of the package under load. The
// test runs the micro suite under stress with every context no level uses
// given a generator word of an address nothing is mapped at, at each call
// of Go from native code: read as a generator, it faults, which ends the
// process, so the test runs it in a child.
func TestJITGenLevelReadsGeneratorLevelsAlone(t *testing.T) {
	if os.Getenv(genLevelChild) == "" {
		t.Parallel()
		cmd := exec.Command(os.Args[0], "-test.run=^TestJITGenLevelReadsGeneratorLevelsAlone$", "-test.count=1", "-test.v")
		cmd.Env = append(os.Environ(), genLevelChild+"=1")
		out, err := cmd.CombinedOutput()
		if err != nil || !strings.Contains(string(out), "--- PASS: TestJITGenLevelReadsGeneratorLevelsAlone") {
			if len(out) > 4000 {
				out = out[:4000]
			}
			t.Fatalf("child: %v\n%s", err, out)
		}
		return
	}
	var poisoned atomic.Int64
	setTestSwitch(t, func(c *testConfig) {
		c.jit.baselineTier = true
		check := c.jit.topCheck
		c.jit.topCheck = func(r *Runtime, ctx *abi.Context) {
			if check != nil {
				check(r, ctx)
			}
			for i := int(ctx.Level) + 1; i < len(r.jit.ssaCtxs); i++ {
				if c := r.jit.ssaCtxs[i]; c.Live == 0 && c.Native == 0 {
					c.GenObject = jitGenLevelPoison
					poisoned.Add(1)
				}
			}
		}
	})
	baselineMicroSuiteWith(t, func(r *Runtime) {
		regStressForTest(r, jitStressConfig{budget: 3, deopt: 7})
	})
	if poisoned.Load() == 0 {
		t.Fatal("no context was given the generator word")
	}
}
