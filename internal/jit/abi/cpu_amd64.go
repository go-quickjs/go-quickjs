//go:build amd64

package abi

import "golang.org/x/sys/cpu"

func cpuid(leaf uint32) (eax, ebx, ecx, edx uint32)

func detectCPU() CPU {
	return CPU{
		Round:  cpu.X86.HasSSE41,
		AVX:    cpu.X86.HasAVX,
		BMI2:   cpu.X86.HasBMI2,
		PadJCC: detectJCCErratum(),
	}
}

// detectJCCErratum reports whether the host CPU is one Intel lists as
// affected by the Jump Conditional Code erratum (SKX102), whose microcode
// update keeps a jump, or a macro-fused pair ending in one, that crosses
// or ends on a 32-byte boundary out of the decoded instructions' cache:
// the Skylake-derived cores, by family 6 model and stepping as the
// "Affected Processors" table of Intel's white paper "Mitigations for
// Jump Conditional Code Erratum" (November 2019) gives them -- Skylake,
// Kaby Lake, Amber Lake, Coffee Lake, Whiskey Lake, Comet Lake, Skylake
// and Cascade Lake servers -- and two the table leaves out, the same core:
// Comet Lake S/H (06_A5H), and Coffee Lake S 8+2 at its first stepping,
// 06_9EH stepping C (P0: the Core i9-9900K), whose microcode from 0xC6 on
// carries the erratum's mitigation (the microcode release of November
// 2019 lists the JCC erratum for it, as for stepping D, R0). Cannon Lake,
// Ice Lake and every later core are not affected; no other vendor's
// processor is.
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
	return jccErratum(eax)
}

// jccErratum reports whether CPUID leaf 1's EAX, an Intel processor's
// signature, names a core detectJCCErratum lists.
func jccErratum(eax uint32) bool {
	family := (eax >> 8) & 0xf
	model := (eax >> 4) & 0xf
	stepping := eax & 0xf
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
	case 0x4E, 0x5E: // Skylake U, Y, H, S
		return stepping == 3
	case 0x55: // Skylake server, W, X, D; Cascade Lake
		return stepping == 4 || stepping == 7
	case 0x8E: // Kaby Lake U, Y; Amber Lake; Coffee Lake U; Whiskey Lake; Comet Lake U42
		return stepping >= 9 && stepping <= 0xC
	case 0x9E: // Kaby Lake H, S, G, X; Coffee Lake H, S
		return stepping >= 9 && stepping <= 0xD
	case 0xA5: // Comet Lake S, H
		return true
	case 0xA6: // Comet Lake U62
		return stepping == 0
	case 0xAE: // Kaby Lake Refresh U
		return stepping == 0xA
	}
	return false
}
