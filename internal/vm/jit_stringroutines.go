//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"unsafe"

	"github.com/go-quickjs/go-quickjs/internal/heap"
	"github.com/go-quickjs/go-quickjs/internal/jit/abi"
	"github.com/go-quickjs/go-quickjs/internal/vm/stringroutines"
)

// Size classes for pooled flat strings in jitStringScratch.strPools[0..5].
// Classes 0..4 match newStringBytes (16, 32, 48, 64, 80 bytes: Go size classes
// 64, 80, 96, 112, 128) and class 5 holds up to 128 bytes (176B) in one block.
const (
	jitStrClasses = 6
	jitStrRoom0   = 16
	jitStrRoom1   = 32
	jitStrRoom2   = 48
	jitStrRoom3   = 64
	jitStrRoom4   = 80
	jitStrRoom5   = 128

	// jitStrRefillStub action codes.
	jitStrRefill0           = 0  // refill strPools[0..5] (0..5)
	jitStrRefillRope        = 6  // refill ropePool
	jitStrRefillEnsureMemo  = 7  // allocate r.concatMemo if nil
	jitStrRefillDisableMemo = 8  // turn off r.concatMemo and clear slots/recent
	jitStrRefillPairMemo    = 9  // allocate r.concats (*pairMemo) if nil
	jitStrRefillJoinAlloc   = 10 // allocate flat String of ss.saveTotal bytes into ss.joinOut
	jitStrRefillSlice       = 11 // refill slicePool

	jitJoinMaxElems = 4096
	jitJoinMaxBytes = 16384

	// jitIndexOfMaxSubject is the longest string RoutineIndexOf searches,
	// as the native handlers' search: a longer one is Go's, whose search
	// scans it faster.
	jitIndexOfMaxSubject = 128
)

// jitStringScratch is a runtime's scratch workspace and flat/rope string pools
// for native string routines (internal/vm/stringroutines). Native code holds
// *jitStringScratch in DI (amd64) / R0 (arm64) throughout a routine body so it
// is preserved across jitStrRefillStub calls.
type jitStringScratch struct {
	rt *Runtime

	// Process-constant addresses populated once at allocation.
	slowConcat uintptr
	slowAdd    uintptr
	slowAppend uintptr
	slowJoin   uintptr
	// slowIndexOf is Go's routine of a search (jitIndexOfStub), where
	// RoutineIndexOf goes on for what it does not make.
	slowIndexOf uintptr
	refillStub  uintptr
	cageBase    uintptr
	emptyStr    uintptr
	commaStr    String
	joinOut     String

	// Saved caller state and per-call scratch across storeRef / refill calls.
	saveCtx   uintptr
	saveSt    uintptr
	saveBack  uintptr
	saveN     int64
	saveTotal int64
	saveUnits int64
	saveFlags uint64 // bit0: allASCII, bit1: firstStartsLow, bit2: lastEndsHigh, bit3: recentOK
	saveSlot  uint64

	// Contiguous scratch buffer for short memoized joins (<= 72 bytes).
	tmp [jitStrRoom5]byte

	// Per-part parsed pointers and byte lengths for GoConcat (<= abi.MaxGoArgs).
	partPtr [abi.MaxGoArgs]uintptr
	partLen [abi.MaxGoArgs]int64
	numBuf  [abi.MaxGoArgs][16]byte

	// Size-classed pooled flat strings (16, 32, 48, 64, 80 and 128 bytes of
	// room, jitStrRoom0..5), 24-byte rope nodes, and 32-byte slice strings,
	// allocated and refilled lazily by jitStrRefillGo.
	strPools  [jitStrClasses]*abi.ObjectPool
	ropePool  *abi.ObjectPool
	slicePool *abi.ObjectPool

	_ [0]func()
}

// newJITStringScratch allocates r's string routine workspace once with jitState.
// Pools stay nil until their first use, so runtimes without string work allocate
// no pool storage.
func newJITStringScratch(r *Runtime) *jitStringScratch {
	return &jitStringScratch{
		rt:          r,
		slowConcat:  jitConcatStubAddr(),
		slowAdd:     jitAddStubAddr(),
		slowAppend:  jitAppendSlowStubAddr(),
		slowJoin:    jitLeafFastAddr(),
		slowIndexOf: jitIndexOfStubAddr(),
		refillStub:  jitStrRefillStubAddr(),
		cageBase:    r.heap.Base(),
		emptyStr:    uintptr(emptyString),
		commaStr:    r.commaString(),
	}
}

// jitStringStubAddr returns the linked native routine entry address for id,
// or fallback if no linked routines are built in (e.g. during layout extraction).
func jitStringStubAddr(id int, fallback uintptr) uint64 {
	base, _, offs := stringroutines.Code()
	if base == 0 || id < 0 || id >= len(offs) {
		return uint64(fallback)
	}
	return uint64(base + uintptr(offs[id]))
}

func jitStrRefillStubAddr() uintptr

// jitStrRefillGo handles cold pool refills and memo state transitions called
// from jitStrRefillStub in jit_leaffast_*.s.
func jitStrRefillGo(ss *jitStringScratch, code uint64) {
	r := ss.rt
	if r.jit != nil && r.jit.bridged != 0 {
		r.jit.bridgeUntaken++
		if h := jitBridgeUntakenCheck; h != nil && ss.saveCtx != 0 {
			h(r, (*abi.Context)(nativePtr(&ss.saveCtx)))
		}
	}
	if r.meter != nil {
		return
	}
	if p := r.heapProf; p != nil {
		p.strRefill = true
		defer func() { p.strRefill = false }()
	}
	switch code {
	case jitStrRefill0:
		if ss.strPools[0] == nil {
			ss.strPools[0] = new(abi.ObjectPool)
		}
		jitFillStrPool16(r, ss.strPools[0])
	case jitStrRefill0 + 1:
		if r.jitTest.noRopeRefill {
			return
		}
		if ss.strPools[1] == nil {
			ss.strPools[1] = new(abi.ObjectPool)
		}
		jitFillStrPool32(r, ss.strPools[1])
	case jitStrRefill0 + 2:
		if ss.strPools[2] == nil {
			ss.strPools[2] = new(abi.ObjectPool)
		}
		jitFillStrPool48(r, ss.strPools[2])
	case jitStrRefill0 + 3:
		if ss.strPools[3] == nil {
			ss.strPools[3] = new(abi.ObjectPool)
		}
		jitFillStrPool64(r, ss.strPools[3])
	case jitStrRefill0 + 4:
		if ss.strPools[4] == nil {
			ss.strPools[4] = new(abi.ObjectPool)
		}
		jitFillStrPool80(r, ss.strPools[4])
	case jitStrRefill0 + 5:
		if ss.strPools[5] == nil {
			ss.strPools[5] = new(abi.ObjectPool)
		}
		jitFillStrPool128(r, ss.strPools[5])
	case jitStrRefillRope:
		if r.jitTest.noRopeRefill {
			return
		}
		if ss.ropePool == nil {
			ss.ropePool = new(abi.ObjectPool)
		}
		jitFillRopePool(r, ss.ropePool)
	case jitStrRefillEnsureMemo:
		if r.concatMemo == nil {
			r.concatMemo = new(concatMemo)
		}
	case jitStrRefillDisableMemo:
		if m := r.concatMemo; m != nil {
			m.off = concatMemoOff
			clear(m.slots[:])
			m.recent = joinRecent{}
			m.seen, m.hits = 0, 0
		}
	case jitStrRefillPairMemo:
		if r.concats == nil {
			r.concats = new(pairMemo)
		}
	case jitStrRefillJoinAlloc:
		ss.joinOut = 0
		n := int(ss.saveTotal)
		if n > 0 && n <= jitJoinMaxBytes {
			if ss.saveFlags&uint64(heap.StrFlagASCII) != 0 {
				out, _ := r.newFlatASCII(n)
				ss.joinOut = out
			} else {
				flags := uint16(ss.saveFlags) & (heap.StrFlagEndsHigh | heap.StrFlagStartsLow)
				if ref, _, err := r.heap.AllocFlatUTF8Bytes(n, uint32(ss.saveUnits), flags); err == nil {
					ss.joinOut = String(ref)
				}
			}
		}
	case jitStrRefillSlice:
		if r.jitTest.noRopeRefill {
			return
		}
		if ss.slicePool == nil {
			ss.slicePool = new(abi.ObjectPool)
		}
		jitFillSlicePool(r, ss.slicePool)
	}
}

// jitArrayJoinLeafForm returns the jitLeafForm for Array.prototype.join when
// RoutineArrayJoin falls back to jitLeafFast. Generic, instantiated with struct{} alone, so that it lies after the
// package's functions and closures and moves none of them (jit_regexpleaf.go).
func jitArrayJoinLeafForm[_ any](r *Runtime, st *abi.GoCallState, fd *funcData, first, argc int) *jitLeafForm {
	form := &jitLeafForm{
		check:  jitArrayJoinLeafObj.check,
		native: fd.native,
		first:  first,
		argc:   argc,
		keep:   st.Keep,
		method: true,
	}
	st.LeafForm = unsafe.Pointer(form)
	return form
}

type jitArrayJoinLeaf[_ any] struct{}

var jitArrayJoinLeafObj jitArrayJoinLeaf[struct{}]

func (jitArrayJoinLeaf[_]) check(r *Runtime, this Value, args []Value) bool {
	if !this.IsObject() || len(r.joining) != 0 {
		return false
	}
	o := this.Object()
	if r.objClass(o) != ClassArray || r.objFlags(o)&objHasSparseElements != 0 {
		return false
	}
	if len(args) > 0 {
		a := args[0]
		if !a.IsUndefined() && !a.IsString() && !a.IsNumber() && !a.IsBool() && !a.IsNull() && !a.IsBigInt() {
			return false
		}
	}
	elems := r.objElems(o)
	for _, v := range elems {
		if !v.IsString() && !v.IsNumber() && !v.IsBool() && !v.IsNullish() && !v.IsBigInt() {
			return false
		}
	}
	return true
}

func jitStrPoolGrow(pool *abi.ObjectPool) int {
	if pool.Count != 0 {
		return 0
	}
	pool.Size = poolGrown(pool)
	return int(pool.Size)
}

func jitFillStrPool(r *Runtime, pool *abi.ObjectPool, room int) {
	n := jitStrPoolGrow(pool)
	pool.Count = 0
	if n == 0 {
		return
	}
	if r.jit != nil {
		defer r.jit.filled(r.jit.fill(pool))
	}
	_ = r.heap.AllocFlatASCIIBatch(room, pool.Refs[:n], &pool.Count)
}

func jitFillStrPool16(r *Runtime, pool *abi.ObjectPool)  { jitFillStrPool(r, pool, jitStrRoom0) }
func jitFillStrPool32(r *Runtime, pool *abi.ObjectPool)  { jitFillStrPool(r, pool, jitStrRoom1) }
func jitFillStrPool48(r *Runtime, pool *abi.ObjectPool)  { jitFillStrPool(r, pool, jitStrRoom2) }
func jitFillStrPool64(r *Runtime, pool *abi.ObjectPool)  { jitFillStrPool(r, pool, jitStrRoom3) }
func jitFillStrPool80(r *Runtime, pool *abi.ObjectPool)  { jitFillStrPool(r, pool, jitStrRoom4) }
func jitFillStrPool128(r *Runtime, pool *abi.ObjectPool) { jitFillStrPool(r, pool, jitStrRoom5) }

func jitFillRopePool(r *Runtime, pool *abi.ObjectPool) {
	n := jitStrPoolGrow(pool)
	pool.Count = 0
	if r.jit != nil {
		defer r.jit.filled(r.jit.fill(pool))
	}
	_ = r.heap.AllocStringBatch(heap.KindConsString, heap.ConsStringSize, 0, pool.Refs[:n], &pool.Count)
}

func jitFillSlicePool(r *Runtime, pool *abi.ObjectPool) {
	n := jitStrPoolGrow(pool)
	pool.Count = 0
	if n == 0 {
		return
	}
	if r.jit != nil {
		defer r.jit.filled(r.jit.fill(pool))
	}
	_ = r.heap.AllocStringBatch(heap.KindSliceString, heap.SliceStringSize, heap.StrFlagASCII, pool.Refs[:n], &pool.Count)
}
