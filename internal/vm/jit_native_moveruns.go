//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"bytes"
	"strconv"
	"sync"
	"unsafe"

	"github.com/go-quickjs/go-quickjs/internal/jit/abi"
)

// A run's context is its slot's (ssaCtxs), named by its index wherever Go
// keeps it across a run past it, never held as a pointer and read there:
// native code is to run every run in one context, an outer run's words in
// a copy of Go's while another runs, so that a pointer kept from the outer
// run's time names the inner run's words. The package's tests hold the
// rule (jitTestConfig's moveRuns): at each run Go begins past others,
// the contexts of those under way are moved aside, each slot given a copy
// of its context, and the context poisoned until the run ends, when it is
// checked unwritten and given its words back.

// jitMovedRun is a run's context moved aside (jitMoveRuns): its slot, the
// context, and the slot of the run whose beginning moved it.
type jitMovedRun struct {
	k, by int
	ctx   *abi.Context
}

// jitMovePoison is what the words without pointers of a context moved aside
// hold, for the longest run of them (jitContextLayout): written and compared
// as blocks, since each run Go begins past another, and that run's end, goes
// over all of them.
var jitMovePoison = sync.OnceValue(func() []byte {
	n := uintptr(0)
	for _, b := range jitContextLayout.bytes {
		n = max(n, b[1])
	}
	return bytes.Repeat([]byte{0xa5}, int(n))
})

// jitMoveRuns moves aside the contexts of the runs under way below slot
// idx, where Go begins a run (jitRegStretchBegin), for the tests' runtimes
// (moveRuns): each not yet moved, its slot given a copy.
func (r *Runtime) jitMoveRuns(idx int) {
	s := r.jit
	for k := 0; k < idx && k < len(s.regRuns) && k < len(s.ssaCtxs); k++ {
		c := s.ssaCtxs[k]
		if s.regRuns[k].f == nil || c.ViewOf != 0 || k < len(s.moveCopies) && s.moveCopies[k] == c || s.jitInHolds(c) {
			continue
		}
		if k >= len(s.moveCopies) {
			s.moveCopies = append(s.moveCopies, make([]*abi.Context, k+1-len(s.moveCopies))...)
		}
		cp := s.moveCopies[k]
		if cp == nil {
			cp = new(abi.Context)
			s.moveCopies[k] = cp
		}
		*cp = *c
		jitMovePoisonCtx(c)
		s.ssaCtxs[k] = cp
		s.movedRuns = append(s.movedRuns, jitMovedRun{k: k, by: idx, ctx: c})
	}
}

// jitInHolds reports whether c is the context of a level whose callee
// jitIn runs (jitState's jitInL and each one's InPrevL, which name their
// In words): the native context whose loop runs the callee names the
// level by its context (nativeCtx's jitL) until the callee returns
// (jitBack), so the contexts on the chain are not moved aside.
func (s *jitState) jitInHolds(c *abi.Context) bool {
	for at := s.jitInL; at != 0; {
		if at == c.In {
			return true
		}
		at = (*abi.InWords)(nativePtr(&at)).InPrevL
	}
	return false
}

// jitMoveBack gives the contexts the beginning of the run in slot idx
// moved aside (jitMoveRuns) their words and slots back, where the run
// ends: each checked unwritten while it was aside, a panic if not.
func (r *Runtime) jitMoveBack(idx int) {
	s := r.jit
	for n := len(s.movedRuns); n > 0 && s.movedRuns[n-1].by == idx; n-- {
		m := s.movedRuns[n-1]
		s.movedRuns = s.movedRuns[:n-1]
		if why := jitMoveWritten(m.ctx); why != "" {
			panic("vm: the context of the run in slot " + strconv.Itoa(m.k) + " was " + why + " while a run past it ran: held across it")
		}
		cp := s.ssaCtxs[m.k]
		*m.ctx = *cp
		s.ssaCtxs[m.k] = m.ctx
		// The copy, kept for the slot's next move, names nothing: a realm
		// dropped since is the collector's (TestJITDroppedRealmsAreCollected).
		*cp = abi.Context{}
	}
}

// jitMovePoisonCtx poisons c, a context moved aside: its words without
// pointers jitMovePoison's bytes, its pointers nil.
func jitMovePoisonCtx(c *abi.Context) {
	p, poison := unsafe.Pointer(c), jitMovePoison()
	for _, b := range jitContextLayout.bytes {
		copy(unsafe.Slice((*byte)(unsafe.Add(p, b[0])), b[1]), poison)
	}
	for _, off := range jitContextLayout.ptrs {
		*(*unsafe.Pointer)(unsafe.Add(p, off)) = nil
	}
}

// jitMoveWritten is how c, poisoned by jitMovePoisonCtx, was written
// since, or "" for not at all.
func jitMoveWritten(c *abi.Context) string {
	p, poison := unsafe.Pointer(c), jitMovePoison()
	for _, b := range jitContextLayout.bytes {
		w := unsafe.Slice((*byte)(unsafe.Add(p, b[0])), b[1])
		if bytes.Equal(w, poison[:len(w)]) {
			continue
		}
		for i, v := range w {
			if v != poison[i] {
				return "written at offset " + strconv.Itoa(int(b[0])+i)
			}
		}
	}
	for _, off := range jitContextLayout.ptrs {
		if *(*unsafe.Pointer)(unsafe.Add(p, off)) != nil {
			return "given a pointer at offset " + strconv.Itoa(int(off))
		}
	}
	return ""
}
