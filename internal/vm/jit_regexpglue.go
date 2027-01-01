//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"context"
	"slices"
	"unsafe"

	"github.com/go-quickjs/go-quickjs/internal/heap"
	"github.com/go-quickjs/go-quickjs/internal/jit/abi"
	"github.com/go-quickjs/go-quickjs/internal/regexp"
	"github.com/go-quickjs/go-quickjs/internal/vm/regexproutines"
)

// jitRegExpCapMax is the maximum number of capture slots (2*(GroupCount+1))
// handled by the native RegExp glue routines (up to 31 groups).
const jitRegExpCapMax = 64

// jitRegExpPoolMax is the maximum match array element count (1..4) served
// from per-realm matchBlock pools.
const jitRegExpPoolMax = 4

// jitRegExpPoolCap bounds each matchBlock pool's size so pooled match
// objects keep peak memory small.
const jitRegExpPoolCap = 64

// jitRegExpStackLen is the backtracking stack depth (in 8-byte words) kept
// in jitRegExpScratch for direct compiled pattern code invocation.
const jitRegExpStackLen = 256

// jitRxSpansMax is the inline int64 capture slot buffer size in
// jitRegExpScratch.spans; larger global matches dynamically grow spansBuf up
// to jitRxSpansLimit and shrink back when exceeding jitRxSpansShrink.
const (
	jitRxSpansMax    = 512
	jitRxSpansShrink = literalSpanLimit
	jitRxSpansLimit  = 1 << 22
	jitRxArrMax      = 1 << 20
)

// jitRxPiecesMax is the maximum number of parsed $-template pieces buffered
// in jitRegExpScratch.pieces for a native replace.
const jitRxPiecesMax = 32

// Action codes for jitRegExpRefillStub and pooled plain Array / groups
// object limits.
const (
	jitRxArrPoolMax         = 8      // pooled plain arrays of 1..8 elements
	jitRxRefillArr0         = 20     // jitRegExpRefillStub code for arrPools[0..7] (20..27)
	jitRxRefillPrepSubj     = 30     // flatten saveSubj (and cache UTF-16 units if non-ASCII)
	jitRxRefillPrepTv       = 31     // flatten saveTv
	jitRxRefillGrowSpans    = 32     // grow spansBuf to at least saveNeed int64 slots
	jitRxRefillShrinkSpans  = 33     // release oversized spansBuf back to inline spans
	jitRxRefillMatchAlloc   = 34     // allocate match result (saveArrObj, saveStrsObj) for saveN in 5..32
	jitRxRefillEmptyArr     = 35     // allocate empty Array (saveArrObj)
	jitRxRefillGroupsLayout = 36     // initialize regexpAnnex.groups and eagerly build groupsLayout.shape
	jitRxRefillGrpAlloc     = 37     // allocate blank groups object (saveGrpObj) for >8 named groups
	jitRxRefillUTF16Slice   = 38     // allocate UTF-16 slice (saveOut) when cutting inside a 4-byte pair
	jitRxRefillPoll         = 39     // nothing: the routine's poll, a call of Go between matches
	jitRxGroupsPoolMax      = 8      // pooled null-prototype groups objects for 1..8 named groups
	jitRxRefillGrp0         = 40     // jitRegExpRefillStub code for groupsPools[0..7] (40..47)
	jitRxRefillTick         = 48     // interrupt check when r.interruptCounter expires in a global loop
	jitRxRefillGrowReplace  = 49     // compact a plain replacement or grow its offsets
	jitRxRefillPrepMatch    = 50     // match may search a wide string by byte
	jitRxRefillPrepReplace  = 51     // likewise for a plain replacement
	jitRxRefillStrExact     = 52     // allocate exact-size flat ASCII string (length in pollRegs[2]) into saveOut
	jitRxRefillListPool     = 53     // the pool of the call's Give was given a RegExp back: list it (jitYoung)
	jitRxFlagHasInt         = 1 << 5 // saveFlag bit: r.abort or r.ctxDone not nil
	jitRxFlagStopped        = 1 << 7 // saveFlag bit: a global loop found the runtime stopped (jitRxStopped)
)

// jitRxPiece is one parsed piece of an ASCII replacement template, stored
// in jitRegExpScratch.pieces with no GC pointers.
type jitRxPiece struct {
	kind uint8 // 0=Text, 1=Group, 2=Before, 3=After
	_    [7]byte
	lo   int64
	hi   int64
	_    [0]func()
}

// jitRegExpScratch is a runtime's scratch workspace for native RegExp glue
// routines (internal/vm/regexproutines). Native code keeps *jitRegExpScratch
// in DI (amd64) / R0 (arm64) so ctx at offset 0 is passed straight to
// compiled pattern code and preserved across storeRef calls.
type jitRegExpScratch struct {
	// ctx MUST be at offset 0 so DI/R0 is already &ctx for pattern code entry.
	ctx regexp.NativeCtx

	// rt is the owning Runtime (same lifetime as jitState).
	rt *Runtime

	// Process-constant addresses populated once at allocation.
	cageBase    uintptr // r.heap.Base() (immutable per Runtime; 1-load Ref->ptr)
	heapBump    uintptr // &r.heap.cursor (immutable per Runtime; [0]=cursor, [8]=limit)
	charStrings uintptr // &r.jit.charStrings[0] (256 tagged 1-char ASCII/Latin-1 Values)
	shapeTable  uintptr // &r.shapeTable (*[]*shape header)
	leafFast    uintptr
	emptyStr    uintptr
	refillMatch uintptr
	annexType   uintptr // type word of any((*regexpAnnex)(nil))

	// Saved caller and in-flight state across pattern code / storeRef / refill
	// calls. Kept near offset 0 for compact addressing and L1 cache locality.
	// The caller's operands, keep cells and the realm's tables root the
	// objects named by raw addresses here across a safepoint. The collector
	// scans neither GoArgs nor the matcher stack. The typed pointers
	// saveOut, saveArrObj, saveStrsObj and saveGrpObj are roots here.
	saveCtx     uintptr
	saveSt      uintptr
	saveBack    uintptr
	saveRec     uintptr
	saveRd      uintptr // cached *regexpData for saveRec (kept alive by saveRec's ExternSlot)
	saveVals    uintptr // cached cage address of saveRec's o.Vals PropStore (non-moving)
	saveSubj    uintptr
	saveFast    uintptr
	saveArr     uintptr
	saveCaps    uintptr
	saveN       int64
	saveFlag    uint64 // bit 0: test, bit 1: unused(dead), bit 2: wide, bit 3: reuse, bit 4: stateful, bit 5: hasInt, bit 6: replaceAll, bit 7: stopped
	saveStart   int64
	saveIdx     int64
	saveStrs    uintptr
	saveWhich   uint64 // target legacyRegExp.bufs index (which ^ 1)
	saveTv      uintptr
	saveOut     String
	saveArrObj  Object
	saveStrsObj *String
	saveGrpObj  Object
	saveGL      uintptr
	saveGrp     uintptr
	saveCount   int64
	saveWidth   int64
	savePieces  int64
	saveOutLen  int64
	saveRunAt   int64
	savePos     int64
	saveLimit   int64 // split's limit; in a wide replace the bytes of pieces recorded on the matcher stack, -1 where the copy walks the spans
	saveP       int64
	saveHasLast int64
	saveNeed    int64

	// pollLeft is how many steps of pattern code a routine's matches may
	// yet run before it calls Go to poll (regexpgen's emitPollStep), and
	// pollRegs where it keeps its registers across that call.
	pollLeft int64
	pollRegs [13]uint64

	curUnit  int64  // UTF-16 code-unit cursor for WTF-8 slicing
	curByte  int64  // WTF-8 byte offset cursor matching curUnit
	sliceLo  int64  // UTF-16 slice start / saved byte offset
	sliceHi  int64  // UTF-16 slice end
	outUnits int64  // UTF-16 code-unit length of replace output
	outMeta  uint64 // bit 0: ascii, bit 1: startsLow, bit 2: endsHigh, bit 3: nonEmpty
	spansPtr uintptr
	spansCap int64
	spansBuf []int64

	// Large scratch arrays and pooled string blocks at the end.
	counters [32]int64
	marks    [32]int64
	curCaps  [jitRegExpCapMax]int64
	lastCaps [jitRegExpCapMax]int64
	stack    [jitRegExpStackLen]uint64
	spans    [jitRxSpansMax]int64
	pieces   [jitRxPiecesMax]jitRxPiece

	// polls counts the routines' polls (jitRxRefillPoll), and stops the
	// stops their global loops found (jitRxStopped), for the tests.
	polls, stops uint64
	// inRefill is true while jitRegExpRefill is executing on the runtime
	// goroutine so traceJITRoots visits in-flight save* scratch Refs.
	inRefill bool

	_ [0]func()
}

// jitRegExpRealm holds per-realm state read by native RegExp glue routines:
// matchBlock pools for 1..4 captures, plain result array pools for 1..8
// elements, the initial shape of an intrinsic RegExp object, the frozen dummy
// array for unused exec results, and the realm's exec reuse table. Stored on
// Realm so nothing on Runtime retains a realm.
type jitRegExpRealm struct {
	initShape    *shape
	protoShape   *shape
	protoPtr     uintptr // immutable cage address of r.proto.regexp (StickyImmix is non-moving)
	initShapeID  uint32
	protoShapeID uint32
	dummy        Object
	reuseTable   *execReuseTable
	matchPools   [jitRegExpPoolMax]abi.ObjectPool
	arrPools     [jitRxArrPoolMax]abi.ObjectPool
	groupsPools  [jitRxGroupsPoolMax]abi.ObjectPool
	_            [0]func()
}

// jitRxLiteral reads the arguments of match or replace before the
// routine has checked their tags. A missing UTF-16 cache sends it to
// the leaf, which checks the receiver and the built-ins as usual.
func jitRxLiteral[_ any](rx *jitRegExpScratch, s String, action int64) bool {
	ctx := *(**abi.Context)(unsafe.Pointer(&rx.saveCtx))
	arg := jitGoArg(ctx, 2)
	if fl, ok := rx.rt.builtinFlagBits(arg); !ok || fl&regexp.FlagGlobal == 0 {
		return false
	}
	var tv String
	if action == jitRxRefillPrepReplace {
		v := jitGoArg(ctx, 3)
		if !v.IsString() {
			return false
		}
		tv = v.String()
	}
	lit, u := longLiteral[struct{}](rx.rt, rx.rt.objData(arg.Object()).(*regexpData).re, s, tv)
	return lit != "" || u != nil
}

// jitRegExpRefillStub is the assembly thunk (jit_leaffast_*.s) that calls
// jitRegExpRefillGo from native RegExp glue code when a match pool is empty.
func jitRegExpRefillStub()
func jitRegExpRefillStubAddr() uintptr

// jitRegExpStubAddr returns the entry address of routine id from
// regexproutines, or 0 if routines are not linked in this build.
func jitRegExpStubAddr(id int) uint64 {
	addr, _, offs := regexproutines.Code()
	if addr == 0 || id >= len(offs) {
		return 0
	}
	return uint64(addr) + uint64(offs[id])
}

// jitRegExpEnsure lazily initializes the runtime's jitRegExpScratch and the
// active realm's jitRegExpRealm on the first JIT RegExp use.
func (r *Runtime) jitRegExpEnsure() {
	s := r.jit
	if s == nil {
		return
	}
	if s.rx == nil {
		if s.charStrings == nil {
			s.charStrings = new([256]Value)
			for b := range s.charStrings {
				if b < 0x80 {
					s.charStrings[b] = Str(r.asciiCharString(byte(b)))
				} else {
					s.charStrings[b] = Str(r.latin1CharString(byte(b)))
				}
			}
		}
		var annexIface any = (*regexpAnnex)(nil)
		bumpCur, bumpLim := r.heap.BumpPtrs()
		if uintptr(unsafe.Pointer(bumpLim)) != uintptr(unsafe.Pointer(bumpCur))+8 {
			panic("vm: heap BumpPtrs cursor/limit are not adjacent")
		}
		rx := &jitRegExpScratch{
			rt:          r,
			cageBase:    r.heap.Base(),
			heapBump:    uintptr(unsafe.Pointer(bumpCur)),
			charStrings: uintptr(unsafe.Pointer(s.charStrings)),
			shapeTable:  uintptr(unsafe.Pointer(&r.shapeTable)),
			leafFast:    jitLeafFastAddr(),
			emptyStr:    uintptr(emptyString),
			refillMatch: jitRegExpRefillStubAddr(),
			annexType:   *(*uintptr)(unsafe.Pointer(&annexIface)),
			spansCap:    jitRxSpansMax,
		}
		rx.spansPtr = uintptr(unsafe.Pointer(&rx.spans[0]))
		s.rx = rx
	}
	if r.Realm.rx == nil {
		if r.regexpInitShape == nil {
			tmp := r.newLiteralObject(r.proto.regexp, ClassRegExp, 1)
			r.objSetOwnRaw(tmp, atomLastIndex, Int(0), propWritable)
			r.keepRegExpLayout(r.objShape(tmp))
		}
		protoShape := r.objShape(r.proto.regexp)
		var protoShapeID uint32
		if protoShape != nil {
			protoShapeID = r.ensureShapeRecord(protoShape)
		}
		rx := &jitRegExpRealm{
			initShape:    r.regexpInitShape,
			initShapeID:  r.ensureShapeRecord(r.regexpInitShape),
			protoShape:   protoShape,
			protoPtr:     r.heap.Addr(heap.Ref(r.proto.regexp)),
			protoShapeID: protoShapeID,
		}

		if r.regexpExecDead != nil {
			l := execReuseLeaf[struct{}](r)
			rx.dummy = l.dummyOf(r)
			if l.reuseTable == nil {
				l.reuseTable = new(execReuseTable)
			}
			rx.reuseTable = l.reuseTable
		}
		// Pre-size the legacy statics capture buffers so native code can
		// write captures straight into bufs[which^1] without copying.
		for i := range r.legacyRegExp.bufs {
			if cap(r.legacyRegExp.bufs[i]) < jitRegExpCapMax {
				b := make([]int, jitRegExpCapMax)
				copy(b, r.legacyRegExp.bufs[i])
				r.legacyRegExp.bufs[i] = b
			} else if len(r.legacyRegExp.bufs[i]) < jitRegExpCapMax {
				r.legacyRegExp.bufs[i] = r.legacyRegExp.bufs[i][:jitRegExpCapMax]
			}
		}
		r.Realm.rx = rx
	}
}

// jitRegExpLayoutKept has the realm's native RegExp code compare with the layout just
// kept (keepRegExpLayout), where it was made while none was: it had taken no RegExp for
// one as the realm makes them.
func (r *Runtime) jitRegExpLayoutKept() {
	if rx := r.Realm.rx; rx != nil {
		rx.initShape, rx.initShapeID = r.regexpInitShape, r.ensureShapeRecord(r.regexpInitShape)
	}
}

// jitRegExpEnsureMatchLayout initializes r.matchLayout for the active realm
// if no match result has populated it yet.
func (r *Runtime) jitRegExpEnsureMatchLayout() *shape {
	if t := r.matchLayout; t != nil && t.proto == r.proto.array {
		return t
	}
	arr := r.newArrayFrom(nil)
	r.objSetOwnRaw(arr, atomIndex, Int(0), propDefault)
	r.objSetOwnRaw(arr, atomInput, Str(emptyString), propDefault)
	r.objSetOwnRaw(arr, atomGroups, Undefined, propDefault)
	t := r.layoutShapeOf(arr)
	r.matchLayout = t
	return t
}

// jitRegExpRefillGo services pool refills and large flat ASCII string
// allocations from native RegExp glue routines via jitRegExpRefillStub.
// Its body is jitRegExpRefill's, a generic function instantiated with struct{} alone, so that it lies after the
// package's functions and closures and moves none of them (jit_regexpleaf.go).
func jitRegExpRefillGo(rx *jitRegExpScratch, n int64) {
	jitRegExpRefill[struct{}](rx, n)
}

func jitRegExpRefill[_ any](rx *jitRegExpScratch, n int64) {
	if rx == nil || rx.rt == nil {
		return
	}
	rx.inRefill = true
	defer func() { rx.inRefill = false }()
	r := rx.rt
	if n == jitRxRefillListPool {
		st := (*abi.GoCallState)(*(*unsafe.Pointer)(unsafe.Pointer(&rx.saveSt)))
		r.jit.young.pool((*abi.ObjectPool)(*(*unsafe.Pointer)(unsafe.Pointer(&st.Give))))
		return
	}
	if r.gcYield.on && r.gcMarking() {
		r.gcYieldNow()
	}
	if r.meter != nil {
		return
	}
	if n < 0 {
		k := int(-n)
		if k < 1 || k > jitRxArrMax {
			rx.saveArrObj = 0
			rx.saveStrsObj = nil
			return
		}
		arr := r.newArrObj(r.proto.array, k)
		rx.saveArrObj = arr
		rx.saveStrsObj = nil
		return
	}
	switch n {
	case jitRxRefillPrepSubj, jitRxRefillPrepMatch, jitRxRefillPrepReplace:
		if rx.saveSubj != 0 {
			s := String(rx.saveSubj)
			_, _ = r.heap.FlattenString(heap.Ref(s))
			if !r.strASCII(s) && r.strLen(s) > 0 && r.heap.CachedUnits16View(heap.Ref(s)) == nil {
				// The routine checks for missing units on return. Leave
				// them missing when its leaf can scan the original bytes.
				if n != jitRxRefillPrepSubj && r.strLen(s) > literalSpanLimit/2 && jitRxLiteral[struct{}](rx, s, n) {
					return
				}
				r.strUnits(s)
			}
		}
		return
	case jitRxRefillPrepTv:
		if rx.saveTv != 0 {
			tv := String(rx.saveTv)
			_, _ = r.heap.FlattenString(heap.Ref(tv))
		}
		return
	case jitRxRefillGrowReplace:
		// A dense global replacement can exceed even the largest
		// native buffer. Let the leaf collect batches before growing
		// beyond the retained buffer, once we know it is not sparse.
		if rx.spansCap >= jitRxSpansShrink && rx.saveSubj != 0 {
			s := String(rx.saveSubj)
			if r.strLen(s) >= jitRxSpansLimit/2 {
				return
			}
		}
		// A plain template needs just the bounds of each hit. Leave
		// the last hit complete for the legacy statics. Compact only
		// when the hits would otherwise need a larger allocation.
		if rx.savePieces == 0 && rx.saveN > 2 && rx.saveCount > 1 {
			spans := rx.spans[:]
			if len(rx.spansBuf) != 0 {
				spans = rx.spansBuf
			}
			width := rx.saveWidth
			last := rx.saveIdx - width
			w := int64(0)
			for i := int64(0); i < last; i += width {
				spans[w], spans[w+1] = spans[i], spans[i+1]
				w += 2
			}
			copy(spans[w:], spans[last:rx.saveIdx])
			rx.saveN = 2
			rx.saveIdx = w + width
			rx.saveNeed = rx.saveIdx + width
		}
		fallthrough
	case jitRxRefillGrowSpans:
		need := rx.saveNeed
		if need <= rx.spansCap {
			return
		}
		if need > jitRxSpansLimit {
			return
		}
		newCap := rx.spansCap * 2
		if newCap < need {
			newCap = need
		}
		if newCap > jitRxSpansLimit {
			newCap = jitRxSpansLimit
		}
		old := rx.spans[:]
		if len(rx.spansBuf) > 0 {
			old = rx.spansBuf
		}
		next := make([]int64, newCap)
		copy(next, old)
		rx.spansBuf = next
		rx.spansPtr = uintptr(unsafe.Pointer(&next[0]))
		rx.spansCap = newCap
		return
	case jitRxRefillPoll:
		// The routines' poll (regexpgen's emitPollStep): a call of Go,
		// where the goroutine may be preempted and the collector stop it,
		// once a loop's matches have run nativePoll steps of pattern code.
		rx.polls++
		return
	case jitRxRefillTick:
		// A global loop's tick, its counter run out (regexpgen's
		// emitLoopTick): the check, whose stop the routine sees as the
		// poll's. Under a test's switch (jitTestConfig's rxStop) the
		// counter the routine's entry set ran out after the matches the
		// switch says, and the runtime stops here.
		if r.jitTest.rxStop != 0 {
			_ = r.stop(context.Canceled)
			return
		}
		_ = r.checkInterruptWithin()
		return
	case jitRxRefillShrinkSpans:
		rx.spansBuf = nil
		rx.spansPtr = uintptr(unsafe.Pointer(&rx.spans[0]))
		rx.spansCap = jitRxSpansMax
		return
	case jitRxRefillMatchAlloc:
		k := int(rx.saveN)
		rx.saveArrObj = 0
		rx.saveStrsObj = nil
		if k < 1 || k > jitRegExpCapMax/2 {
			return
		}
		t := r.jitRegExpEnsureMatchLayout()
		if t == nil || t.proto != r.proto.array {
			return
		}
		var arr Object
		if k <= matchBlockMax {
			arr = matchBlockOf[struct{}](r, r.proto.array, k)
		} else {
			arr = r.newMatchResult(r.proto.array, k, false)
		}
		r.heap.ObjSetValn(heap.Ref(arr), 3)
		r.objSetShape(arr, t)
		r.storeProp(arr, 0, Undefined)
		r.storeProp(arr, 1, Undefined)
		r.storeProp(arr, 2, Undefined)
		rx.saveArrObj = arr
		rx.saveStrsObj = nil
		return
	case jitRxRefillEmptyArr:
		rx.saveArrObj = r.newArrObj(r.proto.array, 0)
		return
	case jitRxRefillGroupsLayout:
		if rx.saveRec != 0 {
			o := Object(rx.saveRec)
			if d, ok := r.objData(o).(*regexpData); ok && d.re != nil {
				g := r.groupsLayoutOf(d.re)
				if g != nil && g.shape == nil && !g.made {
					tmp := r.newLiteralObject(0, ClassObject, len(g.names))
					for _, name := range g.names {
						r.objSetOwnRaw(tmp, name, Undefined, propDefault)
					}
					g.made = true
					if s := r.objShape(tmp); s != nil && s.loose && s.index == nil && int(s.n) == len(g.names) {
						g.shape = &shape{proto: s.proto, loose: true, n: s.n, keys: slices.Clone(s.keys[:s.n])}
						r.ensureShapeRecord(g.shape)
						r.groupsTold(g)
					}
				}
			}
		}
		return
	case jitRxRefillGrpAlloc:
		rx.saveGrpObj = 0
		if rx.saveGL == 0 {
			rx.saveArrObj = 0
			rx.saveStrsObj = nil
			return
		}
		g := (*groupsLayout)(*(*unsafe.Pointer)(unsafe.Pointer(&rx.saveGL)))
		m := len(g.names)
		if m < 1 || m > 64 {
			rx.saveArrObj = 0
			rx.saveStrsObj = nil
			return
		}
		o := r.newLiteralObject(0, ClassObject, m)
		for _, name := range g.names {
			r.objSetOwnRaw(o, name, Undefined, propDefault)
		}
		rx.saveGrpObj = o
		return
	case jitRxRefillStrExact:
		need := rx.pollRegs[2]
		if need == 0 || need > maxStringLength {
			rx.saveOut = 0
			return
		}
		out, _ := r.newFlatASCII(int(need))
		rx.saveOut = out
		return
	case jitRxRefillUTF16Slice:
		rx.saveOut = 0
		if rx.saveSubj != 0 {
			s := String(rx.saveSubj)
			u := r.strCodeUnits(s)
			lo, hi := int(rx.sliceLo), int(rx.sliceHi)
			if lo >= 0 && hi >= lo && hi <= len(u) {
				rx.saveOut = r.fromUnits(u[lo:hi])
			}
		}
		return
	}
	if n >= jitRxRefillGrp0 && n < jitRxRefillGrp0+jitRxGroupsPoolMax {
		if r.Realm.rx == nil {
			return
		}
		idx := int(n - jitRxRefillGrp0)
		pool := &r.Realm.rx.groupsPools[idx]
		if pool.Count != 0 {
			return
		}
		maxCap := uint64(32)
		if idx >= 4 {
			maxCap = 16
		}
		sz := min(2*max(pool.Size, 4), maxCap)
		pool.Size = sz
		defer r.jit.filled(r.jit.fill(pool))
		m := idx + 1
		for i := range int(sz) {
			o := r.newLiteralObject(0, ClassObject, m)
			r.objSetValn(o, uint32(m))
			for j := range m {
				r.storeProp(o, int32(j), Undefined)
			}
			pool.Refs[i] = uint32(o)
			pool.Count = uint64(i + 1)
		}
		return
	}
	if n >= jitRxRefillArr0 && n < jitRxRefillArr0+jitRxArrPoolMax {
		if r.Realm.rx == nil {
			return
		}
		idx := int(n - jitRxRefillArr0)
		pool := &r.Realm.rx.arrPools[idx]
		if pool.Count != 0 {
			return
		}
		maxCap := uint64(16)
		if idx >= 4 {
			maxCap = 8
		}
		sz := min(2*max(pool.Size, 4), maxCap)
		pool.Size = sz
		defer r.jit.filled(r.jit.fill(pool))
		proto := r.proto.array
		for i := range int(sz) {
			arr := r.newArrObj(proto, idx+1)
			pool.Refs[i] = uint32(arr)
			pool.Count = uint64(i + 1)
		}
		return
	}
	if n < 1 || n > jitRegExpPoolMax || r.Realm.rx == nil {
		return
	}
	pool := &r.Realm.rx.matchPools[n-1]
	if pool.Count != 0 {
		return
	}
	t := r.jitRegExpEnsureMatchLayout()
	if t == nil || t.proto != r.proto.array {
		return
	}
	sid := r.layoutNumber(t)
	arrFlags := uint16(objExtensible | objArrayLengthWritable | objInlineProps | objHasExt)
	sz := min(2*max(pool.Size, abi.PoolSize), jitRegExpPoolCap)
	pool.Size = sz
	defer r.jit.filled(r.jit.fill(pool))
	for i := range int(sz) {
		ref, err := r.heap.AllocArrayWithFlags(sid, 3, arrFlags)
		if err != nil {
			break
		}
		sc := r.heap.OpenHandleScope()
		r.heap.PinValue(Obj(Object(ref)).HeapValue())
		store, err := r.heap.AllocValueArray(heap.KindValueArray, uint32(n))
		r.heap.CloseHandleScope(sc)
		if err != nil {
			break
		}
		dst := unsafe.Slice((*Value)(unsafe.Add(r.heap.Ptr(store), heap.ValueArrayHdrSize)), int(n))
		clear(dst)
		r.heap.ValueArrayHeader(store).InitLen = uint32(n)
		r.heap.ObjSetElems(ref, store)
		r.heap.ObjSetValn(ref, 3)
		vp := unsafe.Add(r.heap.Ptr(ref), heap.ArrayHdrSize)
		*(*Value)(vp) = Undefined
		*(*Value)(unsafe.Add(vp, 8)) = Undefined
		*(*Value)(unsafe.Add(vp, 16)) = Undefined
		pool.Refs[i] = uint32(ref)
		pool.Count = uint64(i + 1)
	}
}

// jitRegExpStringLeafForm returns the jitLeafForm for String.prototype.match,
// split, or search when called as an ssa.GoLeaf and falling back from the
// native RegExp glue routines into jitLeafFast. Generic, instantiated with struct{} alone, so that it lies after the
// package's functions and closures and moves none of them (jit_regexpleaf.go).
func jitRegExpStringLeafForm[_ any](r *Runtime, st *abi.GoCallState, o Object, first, argc int) *jitLeafForm {
	var check func(r *Runtime, this Value, args []Value) bool
	var native NativeFunc
	switch {
	case o == r.strReplaceAllFn && argc == 2:
		check, native = jitReplaceAllLeafObj.check, jitReplaceLeafs[0].native
	case o == r.strMatchFn && argc == 1:
		check, native = jitMatchLeafObj.check, jitMatchLeafObj.native
	case o == r.strSplitFn && (argc == 1 || argc == 2):
		check, native = jitSplitLeafObj.check, jitSplitLeafObj.native
	case o == r.strSearchFn && argc == 1:
		check, native = jitSearchLeafObj.check, jitSearchLeafObj.native
	default:
		return nil
	}
	r.jitRegExpEnsure()
	form := &jitLeafForm{check: check, native: native, first: first, argc: argc, keep: st.Keep, method: true}
	if st.Give != 0 {
		form.give, form.giveArg = (*abi.ObjectPool)(*(*unsafe.Pointer)(unsafe.Pointer(&st.Give))), true
	}
	st.LeafForm = unsafe.Pointer(form)
	return form
}

type jitReplaceAllLeaf[_ any] struct{}
type jitMatchLeaf[_ any] struct{}
type jitSplitLeaf[_ any] struct{}
type jitSearchLeaf[_ any] struct{}

var (
	jitReplaceAllLeafObj jitReplaceAllLeaf[struct{}]
	jitMatchLeafObj      jitMatchLeaf[struct{}]
	jitSplitLeafObj      jitSplitLeaf[struct{}]
	jitSearchLeafObj     jitSearchLeaf[struct{}]
)

func (jitReplaceAllLeaf[_]) check(r *Runtime, this Value, args []Value) bool {
	if !jitReplaceLeafs[0].check(r, this, args) {
		return false
	}
	fl, ok := r.builtinFlagBits(args[0])
	return ok && fl&regexp.FlagGlobal != 0 && r.propsIntact(r.proto.regexp, r.regexpSymMatchProps)
}

// jitRxStopped is a routine's leaf's answer where the runtime is stopped:
// the stop itself, with what Go's loop would have committed of the
// matches the routine made before it found the stop in its loop
// (jitRxFlagStopped, regexpgen's emitStopped) -- lastIndex past the last,
// where o is the RegExp of a global match or replace, and the legacy
// statics of the last. A routine that went to Go at its entry, the runtime
// stopped already, made none. The call made again with a frame then stops
// at its first tick, before any step.
func (r *Runtime) jitRxStopped(o Object, d *regexpData, s String) error {
	rx := r.jit.rx
	if rx == nil || rx.saveFlag&jitRxFlagStopped == 0 {
		return r.stopped
	}
	rx.saveFlag &^= jitRxFlagStopped
	rx.stops++
	made := rx.saveCount > 0
	if o == 0 {
		made = rx.saveHasLast != 0
	}
	if !made {
		return r.stopped
	}
	if o != 0 {
		if err := r.setLastIndex(o, Int(int(rx.savePos))); err != nil {
			return err
		}
	}
	caps := r.legacyRegExp.spare()[:0]
	for _, c := range rx.lastCaps[:rx.saveWidth] {
		caps = append(caps, int(c))
	}
	r.takeLegacyMatch(d.legacy(), s, caps)
	return r.stopped
}

func (jitMatchLeaf[_]) check(r *Runtime, this Value, args []Value) bool {
	if r.Realm.rx == nil {
		r.jitRegExpEnsure()
	}
	if !this.IsString() || len(args) < 1 || !args[0].IsObject() {
		return false
	}
	fl, ok := r.builtinFlagBits(args[0])
	if !ok || !r.propsIntact(r.proto.regexp, r.regexpSymMatchProps) || !r.builtinExecOf(args[0]) {
		return false
	}
	o := args[0].Object()
	if !r.objValAt(o, 0).IsNumber() {
		// A global match writes over it (jitReplaceLeaf's check).
		return false
	}
	return fl&(regexp.FlagGlobal|regexp.FlagSticky) == 0 || r.objShape(o).keys[0].flags&propWritable != 0
}

func (jitMatchLeaf[_]) native(r *Runtime, this Value, args []Value) (Value, error) {
	s, rx := this.String(), args[0]
	o := rx.Object()
	d := r.objData(o).(*regexpData)
	re := d.re
	if r.stopped != nil {
		return Undefined, r.jitRxStopped(o, d, s)
	}
	var check func() error
	if (r.abort != nil || r.ctxDone != nil) && !re.NeverFails(r.strASCII(s)) {
		check = r.checkInterruptInside
	}
	if re.Flags()&regexp.FlagGlobal == 0 {
		li, err := r.toLength(r.objValAt(o, 0))
		if err != nil {
			return Undefined, r.leafAgain()
		}
		sticky := re.Flags()&regexp.FlagSticky != 0
		start := 0
		if sticky {
			start = int(min(li, maxStringLength+1))
		}
		var j subject
		j.enter(r, s)
		var caps []int
		if start <= j.len() {
			if re.Flags()&(regexp.FlagUnicode|regexp.FlagUnicodeSets) != 0 && j.inPair(start) {
				start--
			}
			if caps, err = j.match(re, r.legacyRegExp.spare(), start, check); err != nil {
				r.LeaveNoGC()
				return Undefined, r.leafAgain()
			}
		}
		r.LeaveNoGC()
		if caps == nil {
			if sticky {
				if err := r.setLastIndex(o, Int(0)); err != nil {
					return Undefined, r.leafAgain()
				}
			}
			return Null, nil
		}
		if sticky {
			if err := r.setLastIndex(o, Int(caps[1])); err != nil {
				return Undefined, r.leafAgain()
			}
		}
		r.takeLegacyMatch(d.legacy(), s, caps)
		return Obj(matchResultOf[struct{}](r, re, caps, s)), nil
	}
	if r.strLen(s) > literalSpanLimit/2 && r.meter == nil {
		if v, ok, err := matchFixed[struct{}](r, rx, s, true); ok {
			return v, err
		}
	}
	spans, err := jitReplaceMatches[struct{}](r, o, d, s, r.takeSpans(), check, true)
	if err != nil {
		r.giveSpans(spans)
		if r.stopped != nil {
			return Undefined, r.stopped
		}
		return Undefined, r.leafAgain()
	}
	if len(spans) == 0 {
		r.giveSpans(spans)
		return Null, nil
	}
	v, err := globalMatches[struct{}](r, s, spans)
	r.giveSpans(spans)
	return v, err
}

func (jitSplitLeaf[_]) check(r *Runtime, this Value, args []Value) bool {
	if r.Realm.rx == nil {
		r.jitRegExpEnsure()
	}
	if !this.IsString() || len(args) < 1 {
		return false
	}
	if len(args) >= 2 && !args[1].IsUndefined() && !args[1].IsNumber() {
		return false
	}
	if args[0].IsString() || args[0].IsUndefined() {
		return true
	}
	if !args[0].IsObject() {
		return false
	}
	_, ok := r.splitDirect(args[0])
	return ok && r.propsIntact(r.proto.regexp, r.regexpSymSplitProps)
}

func (jitSplitLeaf[_]) native(r *Runtime, this Value, args []Value) (Value, error) {
	if !args[0].IsObject() {
		if r.stopped != nil {
			return Undefined, r.stopped
		}
		return stringSplit(r, this, args)
	}
	s := this.String()
	re := r.objData(args[0].Object()).(*regexpData).re
	d := regexpData{re: re, realm: r.Realm}
	if r.stopped != nil {
		return Undefined, r.jitRxStopped(0, &d, s)
	}
	limit, _ := r.splitLimit(arg(args, 1))
	if limit == 0 {
		return Obj(r.newArrayFrom(nil)), nil
	}
	var j subject
	j.enter(r, s)
	var check func() error
	if r.abort != nil || r.ctxDone != nil {
		check = r.checkInterruptInside
	}
	size := j.len()
	if size == 0 {
		caps, err := j.search(re, r.legacyRegExp.spare(), 0, check)
		r.LeaveNoGC()
		if err != nil {
			return Undefined, r.leafAgain()
		}
		if caps != nil {
			r.takeLegacyMatch(d.legacy(), s, caps)
			return Obj(r.newArrayFrom(nil)), nil
		}
		return Obj(r.newArrayFrom([]Value{Str(s)})), nil
	}
	fullUnicode := re.Flags()&(regexp.FlagUnicode|regexp.FlagUnicodeSets) != 0
	var lastRoom [8]int
	spans, last := r.takeSpans(), lastRoom[:0]
	if err := r.regexpLoopStop(true); err != nil {
		r.LeaveNoGC()
		r.giveSpans(spans)
		return Undefined, err
	}
	p, q := 0, 0
	for q < size {
		if err := r.tick(); err != nil {
			r.LeaveNoGC()
			// The stop: the last match's statics, as splitPieces leaves them.
			return r.splitPieces(&d, s, spans, last, err)
		}
		caps, err := j.search(re, r.capsBuf, q, check)
		if caps != nil {
			r.capsBuf = caps
		}
		if err != nil {
			r.LeaveNoGC()
			if r.stopped != nil {
				return r.splitPieces(&d, s, spans, last, err)
			}
			r.giveSpans(spans)
			return Undefined, r.leafAgain()
		}
		if caps == nil || caps[0] >= size {
			break
		}
		at := caps[0]
		last = append(last[:0], caps...)
		e := min(caps[1], size)
		if e == p {
			q = j.advance(at, fullUnicode)
			continue
		}
		spans = append(spans, p, at)
		if int64(len(spans)/2) == limit {
			r.LeaveNoGC()
			return r.splitPieces(&d, s, spans, last, nil)
		}
		p = e
		for g := 2; g < len(caps); g += 2 {
			lo, hi := caps[g], caps[g+1]
			if lo < 0 || hi < 0 {
				lo, hi = -1, -1
			}
			spans = append(spans, lo, hi)
			if int64(len(spans)/2) == limit {
				r.LeaveNoGC()
				return r.splitPieces(&d, s, spans, last, nil)
			}
		}
		q = p
	}
	r.LeaveNoGC()
	spans = append(spans, p, size)
	return r.splitPieces(&d, s, spans, last, nil)
}

func (jitSearchLeaf[_]) check(r *Runtime, this Value, args []Value) bool {
	if r.Realm.rx == nil {
		r.jitRegExpEnsure()
	}
	if !this.IsString() || len(args) < 1 || !args[0].IsObject() {
		return false
	}
	o := args[0].Object()
	os := r.objShape(o)
	ps := r.objShape(r.proto.regexp)
	if r.objClass(o) != ClassRegExp || r.objProto(o) != r.proto.regexp || int(r.objValn(o)) != 1 ||
		os == nil || os.keys[0].key != atomLastIndex || os.keys[0].flags&propWritable == 0 ||
		ps == nil || !ps.pristine {
		return false
	}
	_, ok := r.objData(o).(*regexpData)
	return ok
}

func (jitSearchLeaf[_]) native(r *Runtime, this Value, args []Value) (Value, error) {
	if r.stopped != nil {
		return Undefined, r.stopped
	}
	s, o := this.String(), args[0].Object()
	d := r.objData(o).(*regexpData)
	re := d.re
	var check func() error
	if (r.abort != nil || r.ctxDone != nil) && !re.NeverFails(r.strASCII(s)) {
		check = r.checkInterruptInside
	}
	var j subject
	j.enter(r, s)
	caps, err := j.match(re, r.legacyRegExp.spare(), 0, check)
	r.LeaveNoGC()
	if err != nil {
		return Undefined, r.leafAgain()
	}
	if caps == nil {
		return Int(-1), nil
	}
	r.takeLegacyMatch(d.legacy(), s, caps)
	return Int(caps[0]), nil
}
