//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"slices"
	"unsafe"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
	"github.com/go-quickjs/go-quickjs/internal/jit/abi"
)

// The levels of native calls by their frame records. A level a native
// call of optimized code entered has its record below its window, four
// slots (bytecode.RFrameRecRegs), which its call entry wrote (mir's
// frameRecord): the continuation, where its return goes in its caller's
// code, in the first; the handlers' caller's closure, which such an entry
// leaves as it was, in the second; its caller's operands' first, the call
// word (mir's callWord), in the third; and its caller's window in the
// fourth. The
// continuation lies in the caller's code, and the call marker the code
// laid just before it names the code and the call (jitRegWalk): the
// code, its frame and the call's state are the
// caller's level, as a return address and a frame pointer name a
// machine's caller frame. A continuation in no optimized code is the
// handlers', baseline code's or Go's: the level's caller is no level of
// a native call of optimized code.

// regCodeAdd notes e's code, just placed, among the codes placed
// (regCodes).
func (s *jitState) regCodeAdd(e *jitRegEntry) {
	at := e.code.Start()
	if at == 0 {
		return
	}
	i, _ := slices.BinarySearchFunc(s.regCodes, at, func(x *jitRegEntry, at uintptr) int {
		return jitCmpAddr(x.code.Start(), at)
	})
	s.regCodes = slices.Insert(s.regCodes, i, e)
}

// regCodeDrop takes e's code, about to close, from the codes placed.
func (s *jitState) regCodeDrop(e *jitRegEntry) {
	if e.code == nil {
		return
	}
	at := e.code.Start()
	i, ok := slices.BinarySearchFunc(s.regCodes, at, func(x *jitRegEntry, at uintptr) int {
		return jitCmpAddr(x.code.Start(), at)
	})
	if ok && s.regCodes[i] == e {
		s.regCodes = slices.Delete(s.regCodes, i, i+1)
	}
}

// regCodeAt is the entry whose placed code holds addr, or nil.
func (s *jitState) regCodeAt(addr uintptr) *jitRegEntry {
	i, ok := slices.BinarySearchFunc(s.regCodes, addr, func(x *jitRegEntry, at uintptr) int {
		return jitCmpAddr(x.code.Start(), at)
	})
	if !ok {
		i--
	}
	if i < 0 || !s.regCodes[i].code.Contains(addr) {
		return nil
	}
	return s.regCodes[i]
}

// jitCmpAddr compares two addresses, as slices' searches ask.
func jitCmpAddr(a, b uintptr) int {
	switch {
	case a < b:
		return -1
	case a > b:
		return 1
	}
	return 0
}

// jitWalked is a level of a native call of optimized code as its callee's
// frame record names it (jitRegWalk): the code it runs (e), the state of
// the call it makes (st), whose callee returns to its continuation, or to
// its lazy prefix where lazy says so, and its window and operands' first.
type jitWalked struct {
	e             *jitRegEntry
	st            *abi.CallState
	window, stack uintptr
	lazy          bool
}

// jitSlotWord is the word of the VM's slot p: a frame record's
// continuation, a slot's raw word.
func jitSlotWord(p *Value) uint64 { return uint64(*p) }

// jitSetSlotWord writes w as the word of the VM's slot p.
func jitSetSlotWord(p *Value, w uint64) { *p = Value(w) }

// jitSlotPtr reads the word of frame-record slot p as an address.
func jitSlotPtr(p *Value) unsafe.Pointer {
	w := uintptr(*p)
	return nativePtr(&w)
}

// jitCallAt is the code that holds the continuation ret of a native call, or
// its lazy prefix, and the call's state, or nils where it is no such.
func (r *Runtime) jitCallAt(ret uintptr) (*jitRegEntry, *abi.CallState) {
	// The call marker before the continuation, where it lies in a chunk
	// of the runtime's code range that holds code (Arena's CodeWord): the
	// code's id, which names its entry (regSelves), and the call's index
	// among the code's calls, which names its state where the code holds
	// the continuation at that call's offsets (CallOf). No search: a range
	// check, the chunk's liveness word, the marker, the entry, the state.
	var e *jitRegEntry
	var st *abi.CallState
	if m, ok := r.jit.arena.CodeWord(ret - abi.CallMarkerSize); ok {
		id, index := abi.CallMarkerOf(m)
		if s := r.jit; uint64(id) < uint64(len(s.regSelves)) {
			if e = s.regSelves[id]; e != nil && e.self == id {
				st = e.code.CallOf(ret, index)
			}
		}
	}
	if st == nil {
		return nil, nil
	}
	return e, st
}

// jitRegWalk is the level whose native call made the level whose window
// is at index wb of the VM's stack, from the frame record below it, and
// whether it is one: false where the record's continuation is in no
// optimized code placed, or names no call of it.
func (r *Runtime) jitRegWalk(wb int) (jitWalked, bool) {
	if wb < bytecode.RFrameRecRegs || wb > len(r.stack) {
		return jitWalked{}, false
	}
	ret := uintptr(jitSlotWord(&r.stack[wb-bytecode.RFrameRecRegs]))
	e, st := r.jitCallAt(ret)
	if h := r.jitTest.markerCheck; h != nil {
		h(r, ret, e, st)
	}
	if st == nil {
		return jitWalked{}, false
	}
	return jitWalked{
		e:      e,
		st:     st,
		window: uintptr(jitSlotWord(&r.stack[wb-1])),
		stack:  uintptr(jitSlotWord(&r.stack[wb-2])),
		lazy:   ret == e.code.Start()+uintptr(st.Lazy),
	}, true
}

// Where Go reads the levels of native calls, which the package's tests
// check the walk at (jitTestConfig's walkCheck): a call of Go from native
// code, an exit, a throw a frame's handler may take, a level found (the
// unwinding, a generator's resumption, a call of Go from a native
// callee's code), a stack trace's levels, a run entered, the returns
// into invalid code sent to their calls' lazy prefixes.
const (
	jitWalkGoCall = iota
	jitWalkExit
	jitWalkThrow
	jitWalkLevel
	jitWalkTrace
	jitWalkEnter
	jitWalkPatch
	jitWalkPoints
)
