//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"strings"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/heap"
)

// TestPlantedStoresAreFound of the JIT's tiers: a store of baseline code's, and
// one of optimized code's, that told no barrier or told of another object; and
// one the optimizing tier was made to take for a store of no reference, with
// no barrier laid.
func TestJITPlantedStoresAreFound(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	for _, tier := range []struct {
		name string
		cfg  jitTestConfig
	}{
		{"baseline", jitTestConfig{baselineOnly: true, baselineTier: true}},
		{"optimized", jitTestConfig{noBaseline: true}},
		{"optimized, elided", jitTestConfig{noBaseline: true, plainStores: true}},
	} {
		object, elem := "vm.jitRememberObjGo", "vm.jitElemBarrierGo"
		if tier.cfg.baselineOnly {
			// Its context, and so its calls, are the native handlers'.
			object, elem = "vm.nativeRememberObjGo", "vm.nativeElemBarrierGo"
		}
		for _, p := range plantedStores(object, elem) {
			for _, another := range []bool{false, true} {
				if tier.cfg.plainStores {
					if another {
						continue
					}
					p.by = ""
				}
				t.Run(fmt.Sprintf("%s, %s, another told of %v", tier.name, p.name, another), func(t *testing.T) {
					t.Parallel()
					cfg := Config{JIT: true, test: &testConfig{
						heapChecks: &heap.Checks{Remembered: 1}, jit: tier.cfg,
					}}
					if tier.cfg.baselineOnly {
						// Baseline code is entered from the native handlers alone,
						// which a build of the verifier's does not run unasked.
						cfg = cfg.withNative(true)
					}
					r := jitRuntimeForTest(t, cfg)
					p.run(t, r, another)
					if tier.cfg.baselineOnly && r.JITBaselineStats().Compiles == 0 {
						t.Error("no baseline code was made")
					}
				})
			}
		}
	}
}

// TestLayoutsAreTold of the JIT's tiers.
func TestJITLayoutsAreTold(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	for _, tier := range []struct {
		name, by string
		cfg      jitTestConfig
	}{
		{"baseline", "vm.nativeRememberObjGo", jitTestConfig{baselineOnly: true, baselineTier: true}},
		{"optimized", "vm.jitRememberObjGo", jitTestConfig{noBaseline: true}},
	} {
		for _, p := range layoutStores {
			for _, lost := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s, %s, lost %v", tier.name, p.name, lost), func(t *testing.T) {
					t.Parallel()
					cfg := Config{JIT: true, test: &testConfig{heapChecks: &heap.Checks{Remembered: 1}, jit: tier.cfg}}
					if tier.cfg.baselineOnly {
						cfg = cfg.withNative(true)
					}
					r := jitRuntimeForTest(t, cfg)
					p.run(t, r, tier.name, tier.by, lost)
				})
			}
		}
	}
}

// Without a fault planted, optimized code's stores with no barrier are of what
// is no reference: the code of a heap under a check asks (mir's checkPlain),
// and traps.
func TestJITPlainStoresAreAsked(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	r := jitRuntimeForTest(t, Config{JIT: true, test: &testConfig{
		heapChecks: &heap.Checks{Remembered: 1}, jit: jitTestConfig{noBaseline: true},
	}})
	got := stressRun(t, r, `
		var o = {p: 0}, a = [0, 0, 0], add = [];
		function put(x) { o.p = x * 2; a[1] = x | 0; add.push(x + 0.5); return [x * 3, x - 1].length + {q: x * 2}.q }
		var s = 0;
		for (let i = 0; i < 5000; i++) s += put(i);
		[s, o.p, a[1], add.length].join()`)
	if want := strings.Join([]string{"25005000", "9998", "4999", "5000"}, ","); got != want {
		t.Errorf("got %s, want %s", got, want)
	}
}
