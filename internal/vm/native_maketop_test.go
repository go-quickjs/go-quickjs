//go:build amd64 || arm64

package vm

import (
	"testing"
	"unsafe"
)

// TestNativeMakeTopClearsFrame pins that nativeMakeTop, which makes the top
// frame's Go frame alone where the frames below it are not made, leaves no
// this binding, with scopes nor eval scope on it, whatever an earlier frame
// left in the slot: nativegen's tailTo reads none of the three of a frame
// past ctx.framed, which such a frame is (checkTailToInvariants has the
// other two of what makes that safe).
func TestNativeMakeTopClearsFrame(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{})
	defer r.Close()
	const wb = 8
	callee := r.newObj(r.proto.function, ClassFunction)
	r.stack[wb] = Obj(callee)
	r.stackWritten(wb + 1)
	f := onHeap(frame{
		regKind:    regFrameCall,
		thisRef:    &thisBinding{},
		evalVars:   callee,
		withScopes: []Object{callee},
		native:     "left",
		base:       -1,
	})
	cl := onHeap(closure{})
	ctx := &nativeCtx{depth: 1, framed: 0}
	ctx.nf = uintptr(unsafe.Pointer(f))
	ctx.cl = uintptr(unsafe.Pointer(cl))
	ctx.regs = uintptr(unsafe.Pointer(&r.stack[wb]))
	r.nativeMakeTop(ctx)
	if f.thisRef != nil || f.evalVars != 0 || len(f.withScopes) != 0 || f.native != "" {
		t.Errorf("nativeMakeTop left thisRef %v, evalVars %v, with scopes %d, native %q", f.thisRef, f.evalVars, len(f.withScopes), f.native)
	}
	if f.base != wb || f.cl != cl || f.callee != callee || ctx.framed != 1 {
		t.Errorf("nativeMakeTop made base %d, closure %v, callee %v, framed %d", f.base, f.cl == cl, f.callee == callee, ctx.framed)
	}
}
