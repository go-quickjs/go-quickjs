// Package regexproutines holds the regular expression glue routines, built
// into the binary ahead of time by internal/vm/internal/regexpgen from
// package vm's layout as position-independent machine code in a TEXT symbol
// per architecture. A package of its own, like baselineroutines, so that
// its code lies outside package vm's layout-locked text.
package regexproutines

// Routine indices in the offsets table returned by Code.
const (
	RoutineExec = iota
	RoutineTest
	RoutineReplace
	RoutineMatch
	RoutineSplit
	RoutineSearch
	RoutineReplaceAll
	NumRoutines
)

// Code returns the routines' code base address, byte length, and per-routine
// offsets, or 0 and nil in builds without generated routines.
func Code() (addr uintptr, n int, offsets []uint32) {
	if size == 0 {
		return 0, 0, nil
	}
	return codeAddr(), size, off[:]
}
