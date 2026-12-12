//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"unsafe"

	"github.com/go-quickjs/go-quickjs/internal/jit/abi"
)

// jitLevel is a native level's frame as Go reads and writes it: where
// its locals and its operands start, its window in the VM's stack, its
// place among the levels, how it is live and the code that runs in it.
// The level's context holds these words now, and this file alone reads
// or writes them there (TestLevelWordsThroughLevelView), so that what
// holds them can change here without the rest of the package. Each
// method is one load or one store, small enough to inline.
type jitLevel struct{ c *abi.Context }

// jitLevelOf is the level whose words c holds.
func jitLevelOf(c *abi.Context) jitLevel { return jitLevel{c} }

// Locals is the level's first local: the start of its frame's registers,
// each a VM value, or nil where no frame is there.
func (l jitLevel) Locals() unsafe.Pointer { return l.c.Locals }

// SetLocals makes p the level's first local.
func (l jitLevel) SetLocals(p unsafe.Pointer) { l.c.Locals = p }

// Stack is the level's first operand, past its locals and the scratch
// registers its code keeps: where its operands, its keep cells and its
// header are laid from, or nil where no frame is there.
func (l jitLevel) Stack() unsafe.Pointer { return l.c.Stack }

// SetStack makes p the level's first operand.
func (l jitLevel) SetStack(p unsafe.Pointer) { l.c.Stack = p }

// Base is the index in the VM's stack of the level's window, the first
// of its frame's values.
func (l jitLevel) Base() uint64 { return l.c.Base }

// SetBase makes the level's window start at index b of the VM's stack.
func (l jitLevel) SetBase(b uint64) { l.c.Base = b }

// Index is the level's place among the runtime's levels, its run's and
// its callees' (jitState's ssaCtxs).
func (l jitLevel) Index() uint64 { return l.c.Level }

// SetIndex makes i the level's place among the levels.
func (l jitLevel) SetIndex(i uint64) { l.c.Level = i }

// Live is how the level is live: 0 where no native call's callee runs in
// it (a run's own level, or one free), abi.LiveCall where one does,
// abi.LiveInline where an exit described an inlined callee's frame in it,
// abi.LiveSkip where it is the level of an inlined callee whose frame
// made the native call running past it.
func (l jitLevel) Live() uint64 { return l.c.Live }

// SetLive marks the level live as v says.
func (l jitLevel) SetLive(v uint64) { l.c.Live = v }

// Code names the code a native call runs in the level, read only while
// it is live by a call: the code's id, abi.CodeKept added while the
// level's header is kept apart from its frame, or 0 where Go is to run
// the callee.
func (l jitLevel) Code() uint64 { return l.c.Code }

// SetCode makes w the word that names the level's code.
func (l jitLevel) SetCode(w uint64) { l.c.Code = w }
