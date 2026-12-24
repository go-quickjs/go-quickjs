//go:build !quickjs_verify

package vm

// The verifier's build's check that nothing native code takes to run no
// script runs any (scriptfree_verify_on.go): here, nothing.

func verifyScriptFreeHeld(*Runtime) bool { return false }

func verifyScriptFreeHold(*Runtime, string) {}

func verifyScriptFreeRelease(*Runtime) {}

func verifyScriptEntered(*Runtime, string) {}
