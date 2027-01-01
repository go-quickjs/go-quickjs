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
		checkReadsLive(p, fn)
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

// checkReadsLive panics where a register that a register instruction reads, by
// its handlers of any kind (bytecode.RegCode.Regs), is dead at an
// instruction made from it: an exit there runs the register instruction
// again from its start, and its state has the live registers alone. The
// register an operator gives back the BigInt of is left out: an exit that has
// none for it writes undefined there (jitRegOwnedDead).
func checkReadsLive(p *ir.Program, fn *bytecode.Function) {
	rc := fn.RegCode()
	if rc == nil || p.Live == nil {
		return
	}
	for i, at := range p.Origin {
		if p.Maps[i].Depth < 0 || int(at) >= len(rc.Code) {
			continue
		}
		w := rc.Code[at]
		if !rc.Regs(int(at), func(reg int) {
			if reg < 2 || reg >= p.Regs || p.LiveAt(i, reg) {
				return
			}
			if own, ok := regOwnedDest(w); ok && own == reg && int(w.B()) != reg && int(w.C()) != reg {
				return
			}
			panic(fmt.Sprintf("vm: %s at %d of %q reads register %d, dead at what the JIT makes of it", rc.Format(int(at)), at, fn.Name, reg))
		}, func(int) {}) {
			panic(fmt.Sprintf("vm: what %s reads is not known", w.Op()))
		}
	}
}
