//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	jitcompile "github.com/go-quickjs/go-quickjs/internal/jit/compile"
	"github.com/go-quickjs/go-quickjs/internal/jit/ssa"
)

// jitSnapMayInline reports whether cl's function may be inlined as far
// as its register code's size says (ssa.MayInlineSize): one with none
// yet, made at its first call or as a call of it is asked, may. Every
// inlining of a callee is bounded by its program's size, which is its
// register code's, whichever lowering is made of it
// (TestJITLowerRegAnInstructionAPC): a callee a snapshot's gather takes
// that is larger (jit_snapwalk.go) is asked nothing, its program lowered
// alone. Its code is not made here (RegCompiled).
func jitSnapMayInline(cl *closure) bool {
	if cl.reg != nil && cl.reg.rc != nil {
		return ssa.MayInlineSize(jitcompile.InlineSize(cl.reg.rc))
	}
	if rc := cl.fn.RegCompiled(); rc != nil {
		return ssa.MayInlineSize(jitcompile.InlineSize(rc))
	}
	return true
}
