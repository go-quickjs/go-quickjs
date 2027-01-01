//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import "github.com/go-quickjs/go-quickjs/internal/bytecode"

// jitRegTailExitSeen teaches cl's JIT entry e after a deep tail-call host exit
// at rpc ran through regWhole (errTailCall or errRegRestart), recording via-leaf
// targets, Function.prototype.call targets, JS callees, generic marks, and
// built-in leaf targets so the next compile handles them natively.
//
//go:noinline
func (r *Runtime) jitRegTailExitSeen(cl *closure, c *regCode, e *jitRegEntry, rpc int, callee, recv Value, called Object) {
	if e == nil || e.invalid || rpc < 0 || rpc >= len(c.rc.Code) {
		return
	}
	w := regAt(c.code, rpc)
	if !regWholeTail(w) {
		return
	}
	tf := frame{cl: cl}
	l := r.jitRegLearnedFor(&tf, e)
	// A call Go made for the stack's depth: what it learns asks a
	// callee's compile only while it has no code (jitRegTailAsks).
	r.jit.tailSeen = true
	defer func() { r.jit.tailSeen = false }()
	if w.Op() == bytecode.RCallMWT && w.X() >= 1 && callee.IsObject() && callee.Object() == r.callFn && recv.IsObject() {
		if r.jitViaLeafCallable(recv.Object(), r.Realm) {
			for _, x := range l.viaLeaves {
				if int(x.pc) == rpc {
					return
				}
			}
			l.took()
			l.viaLeaves = append(l.viaLeaves[:len(l.viaLeaves):len(l.viaLeaves)], jitViaLeaf{pc: int32(rpc), obj: recv.Object()})
			r.jitRegReopt(cl, e)
			return
		}
		if r.jitRegViaSeen(&tf, e, rpc, callee, recv, int(w.X())) {
			return
		}
	}
	wasMade := jitRegCallMadeIn(l.regCallsMade, rpc)
	if !r.jitRegCallSeen(&tf, c, e, rpc, callee) && !e.invalid {
		if called != 0 && r.jitRegGenericSeen(l, rpc, called) {
			r.jitRegReopt(cl, e)
		} else if !wasMade && callee.IsObject() {
			if calls := cl.regCalls; uint(w.C()) < uint(len(calls)) && calls[w.C()].kind == regCallNative {
				r.jitRegReopt(cl, e)
			}
		}
	}
}
