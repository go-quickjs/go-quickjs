//go:build amd64

package abi

import "golang.org/x/sys/cpu"

func cpuid(leaf uint32) (eax, ebx, ecx, edx uint32)

func detectCPU() CPU {
	return CPU{
		Round:  cpu.X86.HasSSE41,
		AVX:    cpu.X86.HasAVX,
		PadJCC: detectJCCErratum(),
	}
}

// detectJCCErratum reports whether the host CPU is an Intel Skylake-family
// processor affected by the Jump Conditional Code (JCC) erratum, where
// branches crossing or ending on a 32-byte boundary are evicted from the
// decoded stream buffer.
func detectJCCErratum() bool {
	maxLeaf, ebx, ecx, edx := cpuid(0)
	if maxLeaf < 1 {
		return false
	}
	// Vendor string "GenuineIntel".
	if ebx != 0x756e6547 || edx != 0x49656e69 || ecx != 0x6c65746e {
		return false
	}
	eax, _, _, _ := cpuid(1)
	family := (eax >> 8) & 0xf
	model := (eax >> 4) & 0xf
	if family == 0xf {
		family += (eax >> 20) & 0xff
	}
	if family == 6 || family == 0xf {
		model |= ((eax >> 16) & 0xf) << 4
	}
	if family != 6 {
		return false
	}
	switch model {
	case 0x4E, 0x5E, 0x55, 0x66, 0x8E, 0x9E, 0xA5, 0xA6:
		return true
	}
	return false
}
