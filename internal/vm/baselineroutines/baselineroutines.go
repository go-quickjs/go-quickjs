// Package baselineroutines is the baseline tier's routines
// (internal/jit/baseline's BuildRoutines), built into the binary as V8's
// builtins are: generated ahead, by internal/vm/internal/baselinegen, from
// package vm's layout, as machine code in a TEXT symbol of each
// architecture, which baseline code reaches by its routines' addresses.
// No routine is laid at run time. A package of its own, so that the code
// lies outside package vm's, whose layout the layout lock holds.
package baselineroutines

// Code is the routines' code -- its address and its length in bytes --
// and each routine's offset in it, by its number (baseline's
// NumRoutines), or 0 and nil where the build has none: an architecture
// the baseline tier has no compiler for, or a build without the JIT.
func Code() (addr uintptr, n int, offsets []uint32) {
	if size == 0 {
		return 0, 0, nil
	}
	return codeAddr(), size, off[:]
}
