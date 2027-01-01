//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
)

// TestBaselineApplyTargetTiers forwards f.apply(this, arguments) to a
// leaf in the baseline tier alone: the target's budget, spent by the
// calls apply makes, is the tier's check (regApplyArgs), and apply_args
// enters it natively from then on. Before, the check was never made for a
// call apply answers without a frame: the target's calls stayed Go's
// (jitEnters) and every apply_args left the code, forward_call0 1.9 times
// the interpreter's time.
func TestBaselineApplyTargetTiers(t *testing.T) {
	// Serial: counts native exits (nativeCounting), which holds the
	// collector off.
	baselineTierForTest(t)
	src := `function target(a, b) { return this === undefined ? 0 : 1; }
	function fwd() { return target.apply(this, arguments); }
	var s = 0;
	for (var i = 0; i < 20000; i++) s += fwd(i, 1);
	String(s)`
	want := nativeRunSrc(t, src, false)
	nativeCounting(t)
	before := nativeExitOps(t)
	got, r := baselineRunSrc(t, src)
	defer r.Close()
	after := nativeExitOps(t)
	if got != want {
		t.Fatalf("baseline %s, want %s", got, want)
	}
	if n := after[bytecode.RApplyArgs] - before[bytecode.RApplyArgs]; n > 200 {
		countErrorf(t, "apply_args left the code %d times of 20000", n)
	}
}
