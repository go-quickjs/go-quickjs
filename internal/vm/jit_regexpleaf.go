//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

// Native code's call of RegExp.prototype's exec or test (regexpleaf.go)
// is to be compiled a leaf's call of Go of its own (ssa.GoLeaf), made
// through the VM's routine for leaves without a frame, where its site's
// cache holds the built-in at the compile (jitRegFeedback's Leaf). The
// register JIT does not yet make every such call one (TestJITRegExpLeaves,
// skipped, and docs/performance-plan.md). A literal's call is one
// too, its RegExp taken from the literal's pool, to which the leaf gives it
// back (jitRegExpLeafGive).
//
// The functions are generic, instantiated with struct{} alone: Go lays a
// generic function's instantiations out after every function and closure of
// the package, so that every function and closure stays at its address (go
// tool nm).

// jitRegExpNativeCheck is the check native code's leaf's call of exec or
// test, op, asks (regexpNativeChecks), which passes on a global or a sticky
// RegExp too: one leafChecks refuses -- a site of exec that met both kinds
// was a leaf's call, refused at every global RegExp's, each an exit to Go,
// the rest of the invocation the interpreter's (Octane RegExp's Exec, 28K
// times a run). nil for any other op.
func jitRegExpNativeCheck[_ any](op uint8) func(r *Runtime, this Value, args []Value) bool {
	switch op {
	case elemRegExpExec:
		return jitRegExpExecCheck[struct{}]
	case elemRegExpTest:
		return jitRegExpTestCheck[struct{}]
	}
	return nil
}

// jitRegExpExecCheck and jitRegExpTestCheck are exec's and test's checks
// (regexpNativeChecks), which first give the realm of the call the native
// routines' state where it has none (jitRegExpEnsure): a site's form, made
// in one realm, is asked in the calls of every realm the code runs in, and
// a realm without the state sends each call of the routines to Go until it
// has it.
func jitRegExpExecCheck[_ any](r *Runtime, this Value, args []Value) bool {
	if r.Realm.rx == nil {
		r.jitRegExpEnsure()
	}
	return regexpNativeChecks[0](r, this, args)
}

// jitRegExpTestCheck is test's (jitRegExpExecCheck).
func jitRegExpTestCheck[_ any](r *Runtime, this Value, args []Value) bool {
	if r.Realm.rx == nil {
		r.jitRegExpEnsure()
	}
	return regexpNativeChecks[1](r, this, args)
}
