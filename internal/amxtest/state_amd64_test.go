package amxtest

import (
	"testing"

	"golang.org/x/sys/cpu"
)

// The CPU and the system say of themselves what golang.org/x/sys/cpu reads too, and AMX is
// enabled where the CPU has it and the system saves both of its state's components.
func TestState(t *testing.T) {
	t.Parallel()
	features, xcr0 := state()
	t.Logf("features %#x, XCR0 %#x", features, xcr0)
	if has := features&(1<<24) != 0; features != 0 && has != cpu.X86.HasAMXTile {
		t.Errorf("AMX by CPUID's %#x, and golang.org/x/sys/cpu has %v", features, cpu.X86.HasAMXTile)
	}
	if cpu.X86.HasAVX && xcr0&6 != 6 {
		t.Errorf("XCR0 %#x, without what the system saves for AVX, which it has enabled", xcr0)
	}
	for _, c := range []struct {
		features uint32
		xcr0     uint64
		want     bool
	}{
		{1 << 24, 0x602e7, true},
		{1 << 24, 0xe7, false},
		{1 << 24, 0x202e7, false},
		{0, 0x602e7, false},
	} {
		if got := enabled(c.features, c.xcr0); got != c.want {
			t.Errorf("features %#x, XCR0 %#x: %v, want %v", c.features, c.xcr0, got, c.want)
		}
	}
}
