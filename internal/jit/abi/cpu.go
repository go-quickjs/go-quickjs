package abi

// CPU describes the host processor's optional instruction-set features
// and microarchitectural errata relevant to JIT code generation.
type CPU struct {
	// Round says the CPU rounds a double to an integer in one
	// instruction, as Math.floor, Math.ceil, Math.trunc and Math.round
	// do: always on arm64, with SSE4.1's ROUNDSD on amd64. Without it,
	// amd64's code rounds with SSE2's instructions alone (ssa's
	// OpFloorF64..., mir's roundSD), and a Uint8ClampedArray's store of a
	// double is Go's.
	Round bool
	// AVX enables three-operand scalar AVX arithmetic on amd64.
	AVX bool
	// BMI2 says amd64 has RORX, which moves a word's upper half into
	// another register's lower one in one instruction.
	BMI2 bool
	// PadJCC pads amd64 jumps and conditional jumps off 32-byte
	// boundaries on Intel Skylake-family CPUs affected by the JCC
	// erratum.
	PadJCC bool
	// JSCVT says an arm64 host supports FEAT_JSCVT (FJCVTZS) for
	// JavaScript's ToInt32.
	JSCVT bool
}

var hostCPU = detectCPU()

// HostCPU returns the detected features and errata of the host processor.
func HostCPU() CPU { return hostCPU }
