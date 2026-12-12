//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"unsafe"

	"github.com/go-quickjs/go-quickjs/internal/jit/abi"
)

// jitMeterValues calls visit with each value native code holds outside the
// VM's frames while it is suspended -- in a call of Go, a native call, a
// poll -- which the memory meter's walk counts as it counts the frames'
// registers: the script's, wherever the code keeps them. Native code reads
// a reference's pointer word where it came from (ssa's origin.go): a
// frame's slot, which the walk counts already, or, for a call's result and
// for what it copied out of a cell another call or a store may change, a
// keep cell of its context (abi.Context's Keep, ssa's keep.go); and its
// context holds the receiver, a construction's instance and a result on
// its way to its caller.
//
// The meter skips the JIT's state, which is the engine's; uncounted, these
// were missed with it: a tree a recursion built natively, each level's left
// subtree in its first call's keep cell while its second call ran, was
// counted at none of its millions of nodes under a 16 MB limit, which the
// recursion never met.
func (r *Runtime) jitMeterValues(visit func(Value)) {
	s := r.jit
	if s == nil {
		return
	}
	keeps := min(s.ssaKeeps, abi.MaxKeeps)
	for _, c := range s.ssaCtxs {
		// Go clears what a run's contexts hold as the run ends
		// (jitRegStretch): one no run uses holds nothing.
		for k := range keeps {
			visit(*(*Value)(unsafe.Pointer(c.KeepAt(k))))
		}
		visit(*(*Value)(unsafe.Pointer(&c.This)))
		visit(*(*Value)(unsafe.Pointer(&c.Instance)))
		visit(*(*Value)(unsafe.Pointer(&c.RetValue)))
	}
}
