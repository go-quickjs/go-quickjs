//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
	jitcompile "github.com/go-quickjs/go-quickjs/internal/jit/compile"
	"github.com/go-quickjs/go-quickjs/internal/jit/ir"
)

// Every program the package's tests lower is checked to read its function,
// register 0, only where the compiler says it does (bytecode.Function's
// FrameCallee). A native call of a function that does not leaves its
// callee's register 0 as the stack had it (ssa.CallSite's ReadsFunction):
// were the register live, the code would keep that word, a reference to
// what may be freed, and write it into the frames Go makes at its exits.
func init() {
	jitcompile.LiveCheck = func(p *ir.Program, fn *bytecode.Function) {
		if p.FrameCallee || len(p.Captured) != 0 && p.Captured[0] {
			return
		}
		for pc := range p.Code {
			if p.Maps[pc].Depth >= 0 && p.LiveAt(pc, 0) {
				panic(fmt.Sprintf("vm: the code of %q reads its function at register pc %d, which its compile does not say (FrameCallee)", fn.Name, p.Origin[pc]))
			}
		}
	}
}
