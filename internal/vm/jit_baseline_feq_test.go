//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64)) && !quickjs_nativelayout

package vm

import (
	"fmt"
	"testing"
)

// feqNaNSource is asm_edges' fcmp over pairs of doubles, NaN, the zeros
// and the infinities among them: its typed code's tfeq and tflt make
// values, not branches, each right after a tor whose result is not 0 or 1.
const feqNaNSource = `
function FEq(stdlib, foreign, heap) {
    "use asm";
    function fcmp(x, y) {
        x = +x;
        y = +y;
        var r = 0;
        if (x < y) r = 1;
        if (x <= y) r = r | 2;
        if (x == y) r = r | 4;
        if (x != y) r = r | 8;
        if (x > y) r = r | 16;
        if (x >= y) r = r | 32;
        r = r | ((x < y) << 6) | ((x == y) << 7);
        return r | 0;
    }
    return { fcmp: fcmp };
}
var m = FEq(globalThis, {}, new ArrayBuffer(0x10000));
var D = [0, -0, 1.5, -1e10, 1e10, NaN, Infinity, -Infinity];
var rounds = [];
for (var k = 0; k < 4; k++) {
    var out = [];
    for (var i = 0; i < D.length; i++)
        for (var j = 0; j < D.length; j++)
            out.push(m.fcmp(D[i], D[j]));
    rounds.push(out.join());
}
rounds.every(function (r) { return r == rounds[0] }) ? rounds[0] : rounds.join(" | ")
`

// The answers of feqNaNSource's fcmp for D x D, as Node gives them: 8 of
// every pair with a NaN (unequal, nothing else), the zeros equal.
const feqNaNWant = "166,166,75,56,75,8,75,56," +
	"166,166,75,56,75,8,75,56," +
	"56,56,166,56,75,8,75,56," +
	"75,75,75,166,75,8,75,56," +
	"56,56,56,56,166,8,75,56," +
	"8,8,8,8,8,8,8,8," +
	"56,56,56,56,56,8,166,56," +
	"75,75,75,75,75,8,75,166"

// TestBaselineTypedFloatEqNaN has typed code's tfeq made by baseline code
// with a NaN on either side: false, the value written. amd64's template
// had its parity jump past the write of false, storing what its scratch
// register held -- the tor before it, (x == y) << 7 then 1,024 where 0 --
// which TestAsmJIT showed with both tiers under the JIT's stress, typed
// code going on in baseline code after its optimized code's
// deoptimizations. Baseline code alone, both tiers under the stress and
// both tiers plain, idle and marking: the exact answers.
func TestBaselineTypedFloatEqNaN(t *testing.T) {
	t.Parallel()
	if nativeTypedBaselineTable == 0 || !blArch() {
		t.Skip("no typed baseline table in this build")
	}
	for _, mode := range []string{"baseline", "tiers-stress", "tiers"} {
		for _, marking := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/marking=%v", mode, marking), func(t *testing.T) {
				t.Parallel()
				setTestSwitch(t, func(c *testConfig) {
					c.jit.baselineTier, c.jit.baselineOnly, c.jit.baselineFirst = true, mode == "baseline", false
				})
				if marking {
					jitMarkingForTest(t)
				}
				r := newTestRuntime(t, Config{JIT: true}.withNative(true))
				defer r.Close()
				if mode == "tiers-stress" {
					r.jitStress = jitStressConfig{threshold: true, budget: 3, deopt: 7}
				}
				v, err := r.Run(compileForTest(t, feqNaNSource))
				if err != nil {
					t.Fatal(err)
				}
				if got := r.strGo(v.String()); got != feqNaNWant {
					t.Errorf("got %s\nwant %s", got, feqNaNWant)
				}
				if r.jit.blTyped == 0 {
					t.Error("no typed baseline code made")
				}
			})
		}
	}
}
