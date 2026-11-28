//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"github.com/go-quickjs/go-quickjs/internal/bytecode"
	jitcompile "github.com/go-quickjs/go-quickjs/internal/jit/compile"
	"github.com/go-quickjs/go-quickjs/internal/jit/ir"
	"github.com/go-quickjs/go-quickjs/internal/jit/ssa"
)

// jitRegInlineabilityOf is what cl's register code rc alone decides of its
// inlining (jitcompile.InlineabilityOf, within ssa's bounds), e the state
// of cl's function, nil for none: kept on e for rc, so that each function
// is decided once a runtime, and anew where its register code is another
// -- the code a debugger's runtime makes of it, a realm's own -- which
// a site decides by. Every inlining of a callee is bounded by its
// program's size, which is its register code's, whichever lowering is
// made of it (TestJITLowerRegAnInstructionAPC), and so are its other
// refusals of the code: an answer naming it gives them to the build
// (ssa.InlineSite's Inlineability), which refuses it before its feedback
// is made, and a snapshot's gather of a callee it refuses (jit_snapwalk.go)
// asks nothing of it, nor of what it calls.
func jitRegInlineabilityOf(cl *closure, rc *bytecode.RegCode, e *jitEntry) ir.Inlineability {
	if rc == nil {
		return ir.Inlineable
	}
	if e != nil && e.inlineRC == rc {
		return e.inlineability
	}
	a := jitcompile.InlineabilityOf(rc, cl.fn, ssa.MaxInline, ssa.MaxInlineLoop)
	if e != nil {
		e.inlineRC, e.inlineability = rc, a
	}
	return a
}

// jitRegInlineabilityNow is jitRegInlineabilityOf of the register code cl
// runs, where it has any, or else of its function's, made already (its
// code is not made here: RegCompiled); kept on the state of cl's function
// where r has one.
func (r *Runtime) jitRegInlineabilityNow(cl *closure) ir.Inlineability {
	rc := cl.fn.RegCompiled()
	if cl.reg != nil && cl.reg.rc != nil {
		rc = cl.reg.rc
	}
	return jitRegInlineabilityOf(cl, rc, r.jitState().regLearned[r.jitRegKeyOf(cl)])
}

// jitRegMakesClosures reports whether register code rc makes a closure
// (closure_w): the builder of a compile of such code may inline the calls
// of what its callees are given (ssa.InlineCallsGiven), whose loops a
// callee's code does not refuse (ir.LoopTooLarge).
func jitRegMakesClosures(rc *bytecode.RegCode) bool {
	for _, w := range rc.Code {
		if w.Op() == bytecode.RClosureW {
			return true
		}
	}
	return false
}
