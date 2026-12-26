//go:build quickjs_verify

package vm

import "sync"

// verifyScriptFree holds, in the verifier's build, what each runtime runs
// that native code's build takes to run no script (ssa's runsScript): a Go
// operation other than a call or an instruction of the frame's (jitHostCallOf).
// Script entered under one (regRunFD), or a callback of the host's made --
// its clock (now), its random source (refillRandom) -- panics: the code
// would not read again what the script may have written. A native function
// a host makes through the public API (NewFunction) it does not tell from a
// built-in, and need not: of those operations only a leaf's call (GoLeaf)
// calls a function, and jitLeafOf refuses one with no leaf op (elemOp),
// which newNativeFunc never sets (TestJITHostFunctionNoLeaf).
var verifyScriptFree struct {
	sync.Mutex
	held map[*Runtime]uint8
}

// verifyScriptFreeHeld reports whether r runs such an operation.
func verifyScriptFreeHeld(r *Runtime) bool {
	verifyScriptFree.Lock()
	defer verifyScriptFree.Unlock()
	_, ok := verifyScriptFree.held[r]
	return ok
}

// verifyScriptFreeHold says r runs Go operation op (ssa.GoOp), taken to
// run no script, until verifyScriptFreeRelease. It allocates nothing once
// r has held one, for the map takes again the slot r's release left, and
// the panic's text is made only where the check fails.
func verifyScriptFreeHold(r *Runtime, op uint8) {
	verifyScriptFree.Lock()
	defer verifyScriptFree.Unlock()
	if verifyScriptFree.held == nil {
		verifyScriptFree.held = map[*Runtime]uint8{}
	}
	verifyScriptFree.held[r] = op
}

// verifyScriptFreeRelease ends verifyScriptFreeHold's.
func verifyScriptFreeRelease(r *Runtime) {
	verifyScriptFree.Lock()
	defer verifyScriptFree.Unlock()
	delete(verifyScriptFree.held, r)
}

// verifyScriptEntered panics where r enters what, script or a callback of
// the host's, under an operation taken to run none.
func verifyScriptEntered(r *Runtime, what string) {
	verifyScriptFree.Lock()
	op, ok := verifyScriptFree.held[r]
	verifyScriptFree.Unlock()
	if ok {
		panic("vm: " + what + " entered under Go operation " + string([]byte{'0' + op/100%10, '0' + op/10%10, '0' + op%10}) + ", which native code takes to run no script")
	}
}
