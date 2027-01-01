//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"slices"
	"unsafe"

	"github.com/go-quickjs/go-quickjs/internal/jit/abi"
)

// jitMeterValues gives m each value native code holds outside the VM's
// frames while it is suspended -- in a call of Go, a native call, a poll --
// which the memory meter's walk counts as it counts the frames' registers:
// the script's, wherever the code keeps them. An exit copies a value from
// where it came from (ssa's origin.go): a frame's slot, or, for a call's
// result and for what the code read from a cell another call or a store may
// change, a keep cell of its frame (abi.ExitFrame's KeepBase, ssa's keep.go),
// both of which the walk counts already where the code's map names them
// (walkActiveStack). A captured binding is in neither, but in the cell the
// level's header names; and a context holds the receiver, a construction's
// instance and a result on its way to its caller.
//
// The meter skips the JIT's state, which is the engine's; uncounted, these
// were missed with it: a tree a recursion built natively, each level's left
// subtree in its first call's keep cell while its second call ran, was
// counted at none of its millions of nodes under a 16 MB limit, which the
// recursion never met. Held in a captured binding, each was counted at the
// outermost level alone once a map named the keep cells still read.
func (r *Runtime) jitMeterValues(m *memoryMeter) {
	s := r.jit
	if s == nil {
		return
	}
	cells := func(us []upvalue) {
		for _, u := range us {
			m.cell(u)
		}
	}
	for _, c := range s.ssaCtxs {
		if r.jitContextIdle(c) {
			continue
		}
		m.value(Value(c.This.Num))
		m.value(Value(c.Instance.Num))
		m.value(Value(c.RetValue.Num))
		if c.In != 0 && c.Ins().Kept.Valid != 0 {
			k := &c.Ins().Kept
			cells(jitCellsAt(k.Refs[abi.LevelCells], r.jitCodeOf(c), (*closure)(k.Refs[abi.LevelClosure])))
		}
	}
	var buf [32]uintptr
	expanded := s.jitExpandedWindows(buf[:0])
	level := func(l jitScanLevel) bool {
		if l.e == nil || l.e.code == nil || slices.Contains(expanded, l.window) {
			return true
		}
		if si, ok := r.jitStackIndex(l.region); ok {
			if p := jitStackHeaderAt(r, si, l.e.code.Frame(), abi.LevelCells); p != nil {
				cells(jitCellsAt(*(*unsafe.Pointer)(unsafe.Pointer(p)), l.e, nil))
			}
		}
		return true
	}
	r.jitScanLevels(level)
	r.jitWaiting(func(l jitScanLevel, _ *abi.CallState) { level(l) })
}
