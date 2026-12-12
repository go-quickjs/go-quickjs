//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"slices"
	"unsafe"

	"github.com/go-quickjs/go-quickjs/internal/jit/abi"
)

// The levels of native calls by their frame records. A level a native
// call of optimized code entered has its record below its window, which
// its call entry wrote (mir's frameRecord): the continuation, where its
// return goes in its caller's code, in the first slot's number word; its
// caller's operands' first, the call word (mir's callWord), in the
// second's; and its caller's window in the second's pointer word. The
// continuation lies in the caller's code, which Go finds among the codes
// placed (regCodes), and names the call's state there (jit's
// SSACode.CallAt): the code, its frame and the call's state are the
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
	if s.regCodeBuckets == nil {
		s.regCodeBuckets = map[uintptr][]*jitRegEntry{}
	}
	for b := at >> jitCodeBucket; b <= (at+uintptr(e.code.Len())-1)>>jitCodeBucket; b++ {
		s.regCodeBuckets[b] = append(s.regCodeBuckets[b], e)
	}
}

// jitCodeBucket is the bits of the address space a bucket of regCodeBuckets
// spans: 4 KB.
const jitCodeBucket = 12

// jitCodeHints is the number of regCodeHints, a power of two.
const jitCodeHints = 64

// jitCodeHint is an entry a bucket gave (regCodeAtBucket), with where
// its code begins and its length.
type jitCodeHint struct {
	start, n uintptr
	e        *jitRegEntry
}

// regCodeAtBucket is regCodeAt by the buckets (regCodeBuckets): the
// entry whose placed code holds addr, of the few in addr's bucket, or nil,
// which it notes as the bucket's hint (regCodeHints). jitRegWalk tries the
// hint first, which is the answer if its code holds addr: codes do not
// overlap, and a code's hint goes as it is dropped (regCodeDrop).
func (s *jitState) regCodeAtBucket(addr uintptr) *jitRegEntry {
	b := addr >> jitCodeBucket
	for _, e := range s.regCodeBuckets[b] {
		if e.code.Contains(addr) {
			s.regCodeHints[b&(jitCodeHints-1)] = jitCodeHint{e.code.Start(), uintptr(e.code.Len()), e}
			return e
		}
	}
	return nil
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
	for k := range s.regCodeHints {
		if s.regCodeHints[k].e == e {
			s.regCodeHints[k] = jitCodeHint{}
		}
	}
	if ok && s.regCodes[i] == e {
		s.regCodes = slices.Delete(s.regCodes, i, i+1)
		for b := at >> jitCodeBucket; b <= (at+uintptr(e.code.Len())-1)>>jitCodeBucket; b++ {
			l := s.regCodeBuckets[b]
			if k := slices.Index(l, e); k >= 0 {
				l = slices.Delete(l, k, k+1)
			}
			if len(l) == 0 {
				delete(s.regCodeBuckets, b)
			} else {
				s.regCodeBuckets[b] = l
			}
		}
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

// jitSlotWord is the number word of the VM's slot p, read in place: a
// frame record's continuation, a slot's raw word. Not math.Float64bits of
// a copy, whose argument checkptr's instrumentation moves to the heap,
// an allocation at every read (TestJITCalledClosuresAllocate and its
// siblings under -d=checkptr).
func jitSlotWord(p *Value) uint64 { return *(*uint64)(unsafe.Pointer(&p.num)) }

// jitSetSlotWord writes w as the number word of the VM's slot p, in place
// (jitSlotWord).
func jitSetSlotWord(p *Value, w uint64) { *(*uint64)(unsafe.Pointer(&p.num)) = w }

// jitRegWalk is the level whose native call made the level whose window
// is at index wb of the VM's stack, from the frame record below it, and
// whether it is one: false where the record's continuation is in no
// optimized code placed, or names no call of it.
func (r *Runtime) jitRegWalk(wb int) (jitWalked, bool) {
	if wb < 2 || wb > len(r.stack) {
		return jitWalked{}, false
	}
	ret := uintptr(jitSlotWord(&r.stack[wb-2]))
	// The code that holds the continuation, by its address's bucket, and
	// the call's state by the marker laid before it (CallByMarker): no
	// search, the marker's code its entry's.
	var e *jitRegEntry
	if h := &r.jit.regCodeHints[ret>>jitCodeBucket&(jitCodeHints-1)]; ret-h.start < h.n {
		e = h.e
	} else {
		e = r.jit.regCodeAtBucket(ret)
	}
	var st *abi.CallState
	if e != nil {
		var id uint32
		if id, st = e.code.CallByMarker(ret); id != uint32(e.self) {
			st = nil
		}
	}
	if h := r.jitTest.markerCheck; h != nil {
		h(r, ret, e, st)
	}
	if st == nil {
		return jitWalked{}, false
	}
	call := &r.stack[wb-1]
	return jitWalked{
		e:      e,
		st:     st,
		window: uintptr(call.ref),
		stack:  uintptr(jitSlotWord(call)),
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
