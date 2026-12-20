//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"context"
	"slices"
	"unsafe"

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

// Pooled string block classes for native replace output strings, plus
// pooled plain Array blocks for native match/split result arrays and
// jitRegExpRefillStub action codes.
const (
	jitRxStrClasses         = 6
	jitRxStrRoom0           = 32
	jitRxStrRoom1           = 80
	jitRxStrRoom2           = 144
	jitRxStrRoom3           = 272
	jitRxStrRoom4           = 520
	jitRxStrRoom5           = 1024
	jitRxRefillStr0         = 10 // jitRegExpRefillStub codes 10..15
	jitRxArrPoolMax         = 8  // pooled plain arrays of 1..8 elements
	jitRxRefillArr0         = 20 // jitRegExpRefillStub code for arrPools[0..7] (20..27)
	jitRxRefillPrepSubj     = 30 // flatten saveSubj (and cache UTF-16 units if non-ASCII)
	jitRxRefillPrepTv       = 31 // flatten saveTv
	jitRxRefillGrowSpans    = 32 // grow spansBuf to at least saveNeed int64 slots
	jitRxRefillShrinkSpans  = 33 // release oversized spansBuf back to inline spans
	jitRxRefillMatchAlloc   = 34 // allocate match result (saveArrObj, saveStrsObj) for saveN in 5..32
	jitRxRefillEmptyArr     = 35 // allocate empty Array (saveArrObj)
	jitRxRefillGroupsLayout = 36 // initialize regexpAnnex.groups and eagerly build groupsLayout.shape
	jitRxRefillGrpAlloc     = 37 // allocate blank groups object (saveGrpObj) for >8 named groups
	jitRxRefillUTF16Slice   = 38 // allocate UTF-16 slice (saveOut) when cutting inside a 4-byte pair
	jitRxRefillPoll         = 39 // nothing: the routine's poll, a call of Go between matches
	jitRxGroupsPoolMax      = 8  // pooled null-prototype groups objects for 1..8 named groups
	jitRxRefillGrp0         = 40 // jitRegExpRefillStub code for groupsPools[0..7] (40..47)
	jitRxRefillTick         = 48 // interrupt check when r.interruptCounter expires in a global loop
	jitRxRefillGrowReplace  = 49 // compact a plain replacement or grow its offsets
	jitRxRefillPrepMatch    = 50 // match may search a wide string by byte
	jitRxRefillPrepReplace  = 51 // likewise for a plain replacement
	jitRxRefillAlloc0       = jitRxStrRoom5 + 1
	jitRxFlagHasInt         = 1 << 5 // saveFlag bit: r.abort != nil or cancellable r.ctx
	jitRxFlagStopped        = 1 << 7 // saveFlag bit: a global loop found the runtime stopped (jitRxStopped)
)

// rxStrSlot wraps String with a leading zero-size non-comparable field so
// [N]rxStrSlot has the exact layout of [N]String without generating a
// compiler equality function.
type rxStrSlot struct {
	_ [0]func()
	String
}

// rxArrBlock is a plain result Array for native match/split routines with
// inline element storage and String structs in one allocation. The
// rxStrSlots already keep the block non-comparable. A zero-sized
// field after them would add a word of padding.
type rxArrBlock[E, S any] struct {
	Object
	side   arrayExt
	inline E
	strs   S
}

func newRxArrBlock[E, S any](proto *Object, n int) *Object {
	b := new(rxArrBlock[E, S])
	b.shape, b.class = rootFor(ClassArray, proto), ClassArray
	b.flags = objExtensible | objArrayLengthWritable | objHasExt
	b.side.elems = unsafe.Slice((*Value)(unsafe.Pointer(&b.inline)), n)
	strs := unsafe.Slice((*String)(unsafe.Pointer(&b.strs)), n)
	for i := range strs {
		strs[i].ascii = true
	}
	return &b.Object
}

// jitRxPiece is one parsed piece of an ASCII replacement template, stored
// in jitRegExpScratch.pieces with no GC pointers.
type jitRxPiece struct {
	kind uint8 // 0=Text, 1=Group, 2=Before, 3=After
	_    [7]byte
	lo   int64
	hi   int64
	_    [0]func()
}

// A replacement's String and its bytes share one allocation. Keep the
// zero-size field first: at the end it adds a word, putting 32 and 80
// bytes of text with their 48-byte String in the next size class.
type jitRxStrBlock[B any] struct {
	_ [0]func()
	String
	b B
}

// A refill makes at most 16 strings, far fewer than an ObjectPool holds.
type jitRxStrPool struct {
	_           [0]func()
	objects     [16]*String
	count, size uint64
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
	leafFast    uintptr
	emptyStr    uintptr
	refillMatch uintptr
	bgCtxItab   uintptr // itab word of context.Background() (Done() == nil)
	todoCtxItab uintptr // itab word of context.TODO() (Done() == nil)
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
	saveOut     *String
	saveArrObj  *Object
	saveStrsObj *String
	saveGrpObj  *Object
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
	strPools [jitRxStrClasses]jitRxStrPool

	// polls counts the routines' polls (jitRxRefillPoll), and stops the
	// stops their global loops found (jitRxStopped), for the tests.
	polls, stops uint64

	_ [0]func()
}

// jitRegExpRealm holds per-realm state read by native RegExp glue routines:
// matchBlock pools for 1..4 captures, plain result array pools for 1..8
// elements, the initial shape of an intrinsic RegExp object, the frozen dummy
// array for unused exec results, and the realm's exec reuse table. Stored on
// Realm so nothing on Runtime retains a realm.
type jitRegExpRealm struct {
	matchPools  [jitRegExpPoolMax]abi.ObjectPool
	arrPools    [jitRxArrPoolMax]abi.ObjectPool
	groupsPools [jitRxGroupsPoolMax]abi.ObjectPool
	initShape   *shape
	dummy       *Object
	reuseTable  *execReuseTable
	_           [0]func()
}

// jitRxLiteral reads the arguments of match or replace before the
// routine has checked their tags. A missing UTF-16 cache sends it to
// the leaf, which checks the receiver and the built-ins as usual.
func jitRxLiteral[_ any](rx *jitRegExpScratch, s *String, action int64) bool {
	ctx := *(**abi.Context)(unsafe.Pointer(&rx.saveCtx))
	arg := *(*Value)(unsafe.Pointer(&ctx.GoArgs[2]))
	if fl, ok := rx.rt.builtinFlagBits(arg); !ok || fl&regexp.FlagGlobal == 0 {
		return false
	}
	var tv *String
	if action == jitRxRefillPrepReplace {
		v := *(*Value)(unsafe.Pointer(&ctx.GoArgs[3]))
		if !v.IsString() {
			return false
		}
		tv = v.String()
	}
	lit, u := longLiteral[struct{}](arg.Object().dataOf().(*regexpData).re, s, tv)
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
		bgCtx, todoCtx := context.Background(), context.TODO()
		var annexIface any = (*regexpAnnex)(nil)
		rx := &jitRegExpScratch{
			rt:          r,
			leafFast:    jitLeafFastAddr(),
			emptyStr:    uintptr(unsafe.Pointer(emptyString)),
			refillMatch: jitRegExpRefillStubAddr(),
			bgCtxItab:   *(*uintptr)(unsafe.Pointer(&bgCtx)),
			todoCtxItab: *(*uintptr)(unsafe.Pointer(&todoCtx)),
			annexType:   *(*uintptr)(unsafe.Pointer(&annexIface)),
			spansCap:    jitRxSpansMax,
		}
		rx.spansPtr = uintptr(unsafe.Pointer(&rx.spans[0]))
		s.rx = rx
	}
	if r.Realm.rx == nil {
		if r.regexpInitShape == nil {
			var tmp Object
			tmp.shape, tmp.class, tmp.flags = rootFor(ClassRegExp, r.proto.regexp), ClassRegExp, objExtensible|objInlineProps
			var slot [1]Value
			tmp.setRoom(&slot[0], 1)
			tmp.setOwnRaw(atomLastIndex, Int(0), propWritable)
			r.regexpInitShape = tmp.shape
		}
		rx := &jitRegExpRealm{initShape: r.regexpInitShape}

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

// jitRegExpEnsureMatchLayout initializes r.matchLayout for the active realm
// if no match result has populated it yet.
func (r *Runtime) jitRegExpEnsureMatchLayout() *shape {
	if t := r.matchLayout; t != nil && t.proto == r.proto.array {
		return t
	}
	arr := r.newArrayFrom(nil)
	arr.setOwnRaw(atomIndex, Int(0), propDefault)
	arr.setOwnRaw(atomInput, Str(emptyString), propDefault)
	arr.setOwnRaw(atomGroups, Undefined, propDefault)
	t := layoutShapeOf(arr)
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
	r := rx.rt
	if r.gcYield.on && r.gcMarking() {
		r.gcYieldNow()
	}
	if r.meter != nil {
		return
	}
	if n < 0 {
		k := int(-n)
		if k < 1 || k > jitRxArrMax {
			rx.saveArrObj = nil
			rx.saveStrsObj = nil
			return
		}
		arr := newArrayObject(r.proto.array, k)
		strs := make([]String, k)
		for i := range strs {
			strs[i].ascii = true
		}
		rx.saveArrObj = arr
		rx.saveStrsObj = &strs[0]
		return
	}
	switch n {
	case jitRxRefillPrepSubj, jitRxRefillPrepMatch, jitRxRefillPrepReplace:
		if rx.saveSubj != 0 {
			s := (*String)(*(*unsafe.Pointer)(unsafe.Pointer(&rx.saveSubj)))
			s.flatten()
			if !s.ascii && s.length > 0 && s.aux == nil {
				// The routine checks for missing units on return. Leave
				// them missing when its leaf can scan the original bytes.
				if n != jitRxRefillPrepSubj && s.length > literalSpanLimit/2 && jitRxLiteral[struct{}](rx, s, n) {
					return
				}
				s.cachedUnits()
			}
		}
		return
	case jitRxRefillPrepTv:
		if rx.saveTv != 0 {
			tv := (*String)(*(*unsafe.Pointer)(unsafe.Pointer(&rx.saveTv)))
			tv.flatten()
		}
		return
	case jitRxRefillGrowReplace:
		// A dense global replacement can exceed even the largest
		// native buffer. Let the leaf collect batches before growing
		// beyond the retained buffer, once we know it is not sparse.
		if rx.spansCap >= jitRxSpansShrink && rx.saveSubj != 0 {
			s := (*String)(*(*unsafe.Pointer)(unsafe.Pointer(&rx.saveSubj)))
			if s.length >= jitRxSpansLimit/2 {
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
		_ = r.checkInterruptNow()
		return
	case jitRxRefillShrinkSpans:
		rx.spansBuf = nil
		rx.spansPtr = uintptr(unsafe.Pointer(&rx.spans[0]))
		rx.spansCap = jitRxSpansMax
		return
	case jitRxRefillMatchAlloc:
		k := int(rx.saveN)
		rx.saveArrObj = nil
		rx.saveStrsObj = nil
		if k < 1 || k > jitRegExpCapMax/2 {
			return
		}
		t := r.jitRegExpEnsureMatchLayout()
		if t == nil || t.proto != r.proto.array {
			return
		}
		var arr *Object
		var strs []String
		if k <= matchBlockMax {
			arr, strs = matchBlockOf[struct{}](r.proto.array, k, k)
		} else {
			arr, _ = newMatchResult(r.proto.array, k, false)
			strs = make([]String, k)
		}
		arr.setVals(arr.vals()[:3])
		arr.shape = t
		arr.vals()[2] = Undefined
		for i := range strs {
			strs[i].ascii = true
		}
		rx.saveArrObj = arr
		rx.saveStrsObj = &strs[0]
		return
	case jitRxRefillEmptyArr:
		rx.saveArrObj = newArrayObject(r.proto.array, 0)
		return
	case jitRxRefillGroupsLayout:
		if rx.saveRec != 0 {
			o := (*Object)(*(*unsafe.Pointer)(unsafe.Pointer(&rx.saveRec)))
			if d, ok := o.dataOf().(*regexpData); ok && d.re != nil {
				g := r.groupsLayoutOf(d.re)
				if g != nil && g.shape == nil && !g.made {
					tmp := newLiteralObject(nil, ClassObject, len(g.names))
					for _, name := range g.names {
						tmp.setOwnRaw(name, Undefined, propDefault)
					}
					g.made = true
					if s := tmp.shape; s != nil && s.loose && s.index == nil && int(s.n) == len(g.names) {
						g.shape = &shape{proto: s.proto, loose: true, n: s.n, keys: slices.Clone(s.keys[:s.n])}
					}
				}
			}
		}
		return
	case jitRxRefillGrpAlloc:
		rx.saveGrpObj = nil
		if rx.saveGL == 0 {
			rx.saveArrObj = nil
			rx.saveStrsObj = nil
			return
		}
		g := (*groupsLayout)(*(*unsafe.Pointer)(unsafe.Pointer(&rx.saveGL)))
		m := len(g.names)
		if m < 1 || m > 64 {
			rx.saveArrObj = nil
			rx.saveStrsObj = nil
			return
		}
		o := newLiteralObject(nil, ClassObject, m)
		for _, name := range g.names {
			o.setOwnRaw(name, Undefined, propDefault)
		}
		rx.saveGrpObj = o
		return
	case jitRxRefillUTF16Slice:
		rx.saveOut = nil
		if rx.saveSubj != 0 {
			s := (*String)(*(*unsafe.Pointer)(unsafe.Pointer(&rx.saveSubj)))
			u := s.cachedUnits()
			lo, hi := int(rx.sliceLo), int(rx.sliceHi)
			if lo >= 0 && hi >= lo && hi <= len(u) {
				rx.saveOut = fromUnits(u[lo:hi])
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
		m := idx + 1
		for i := range int(sz) {
			o := newLiteralObject(nil, ClassObject, m)
			o.valn = uint32(m)
			pool.Objects[i] = unsafe.Pointer(o)
		}
		pool.Count = sz
		return
	}
	if n >= jitRxRefillAlloc0 {
		if n > maxStringLength {
			rx.saveOut = nil
			return
		}
		out, b := newFlatBytes(int(n))
		out.setBytes(b)
		out.length, out.ascii = int(n), true
		rx.saveOut = out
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
		proto := r.proto.array
		for i := range int(sz) {
			var arr *Object
			switch idx + 1 {
			case 1:
				arr = newRxArrBlock[[1]Value, [1]rxStrSlot](proto, 1)
			case 2:
				arr = newRxArrBlock[[2]Value, [2]rxStrSlot](proto, 2)
			case 3:
				arr = newRxArrBlock[[3]Value, [3]rxStrSlot](proto, 3)
			case 4:
				arr = newRxArrBlock[[4]Value, [4]rxStrSlot](proto, 4)
			case 5:
				arr = newRxArrBlock[[5]Value, [5]rxStrSlot](proto, 5)
			case 6:
				arr = newRxArrBlock[[6]Value, [6]rxStrSlot](proto, 6)
			case 7:
				arr = newRxArrBlock[[7]Value, [7]rxStrSlot](proto, 7)
			case 8:
				arr = newRxArrBlock[[8]Value, [8]rxStrSlot](proto, 8)
			}
			pool.Objects[i] = unsafe.Pointer(arr)
		}
		pool.Count = sz
		return
	}
	if n >= jitRxRefillStr0 && n < jitRxRefillStr0+jitRxStrClasses {
		cls := int(n - jitRxRefillStr0)
		pool := &rx.strPools[cls]
		if pool.count != 0 {
			return
		}
		// Bound the bytes held idle by halving the refill limit every two classes.
		maxCap := uint64(len(pool.objects)) >> (cls / 2)
		sz := min(2*max(pool.size, 4), maxCap)
		pool.size = sz
		for i := range int(sz) {
			var s *String
			var buf []byte
			switch cls {
			case 0:
				x := new(jitRxStrBlock[[jitRxStrRoom0]byte])
				s, buf = &x.String, x.b[:]
			case 1:
				x := new(jitRxStrBlock[[jitRxStrRoom1]byte])
				s, buf = &x.String, x.b[:]
			case 2:
				x := new(jitRxStrBlock[[jitRxStrRoom2]byte])
				s, buf = &x.String, x.b[:]
			case 3:
				x := new(jitRxStrBlock[[jitRxStrRoom3]byte])
				s, buf = &x.String, x.b[:]
			case 4:
				x := new(jitRxStrBlock[[jitRxStrRoom4]byte])
				s, buf = &x.String, x.b[:]
			case 5:
				x := new(jitRxStrBlock[[jitRxStrRoom5]byte])
				s, buf = &x.String, x.b[:]
			}
			s.s = unsafe.String(&buf[0], len(buf))
			s.ascii = true
			pool.objects[i] = s
		}
		pool.count = sz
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
	sz := min(2*max(pool.Size, abi.PoolSize), jitRegExpPoolCap)
	pool.Size = sz
	proto := r.proto.array
	for i := range int(sz) {
		var arr *Object
		var strs []String
		switch n {
		case 1:
			arr, strs = newMatchBlock[[1]Value, [1]String](proto, 1, 1)
		case 2:
			arr, strs = newMatchBlock[[2]Value, [2]String](proto, 2, 2)
		case 3:
			arr, strs = newMatchBlock[[3]Value, [3]String](proto, 3, 3)
		case 4:
			arr, strs = newMatchBlock[[4]Value, [4]String](proto, 4, 4)
		}
		arr.setVals(arr.vals()[:3])
		arr.shape = t
		arr.vals()[2] = Undefined
		for k := range strs {
			strs[k].ascii = true
		}
		pool.Objects[i] = unsafe.Pointer(arr)
	}
	pool.Count = sz
}

// jitRegExpStringLeafForm returns the jitLeafForm for String.prototype.match,
// split, or search when called as an ssa.GoLeaf and falling back from the
// native RegExp glue routines into jitLeafFast. Generic, instantiated with struct{} alone, so that it lies after the
// package's functions and closures and moves none of them (jit_regexpleaf.go).
func jitRegExpStringLeafForm[_ any](r *Runtime, st *abi.GoCallState, o *Object, first, argc int) *jitLeafForm {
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
	return ok && fl&regexp.FlagGlobal != 0 && propsIntact(r.proto.regexp, r.regexpSymMatchProps)
}

// jitRxStopped is a routine's leaf's answer where the runtime is stopped:
// the stop itself, with what Go's loop would have committed of the
// matches the routine made before it found the stop in its loop
// (jitRxFlagStopped, regexpgen's emitStopped) -- lastIndex past the last,
// where o is the RegExp of a global match or replace, and the legacy
// statics of the last. A routine that went to Go at its entry, the runtime
// stopped already, made none. The call made again with a frame then stops
// at its first tick, before any step.
func (r *Runtime) jitRxStopped(o *Object, d *regexpData, s *String) error {
	rx := r.jit.rx
	if rx == nil || rx.saveFlag&jitRxFlagStopped == 0 {
		return r.stopped
	}
	rx.saveFlag &^= jitRxFlagStopped
	rx.stops++
	made := rx.saveCount > 0
	if o == nil {
		made = rx.saveHasLast != 0
	}
	if !made {
		return r.stopped
	}
	if o != nil {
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
	if !ok || !propsIntact(r.proto.regexp, r.regexpSymMatchProps) || !r.builtinExecOf(args[0]) {
		return false
	}
	o := args[0].Object()
	if fl&regexp.FlagGlobal != 0 {
		return o.shape.keys[0].flags&propWritable != 0
	}
	if !o.vals()[0].IsNumber() {
		return false
	}
	return fl&regexp.FlagSticky == 0 || o.shape.keys[0].flags&propWritable != 0
}

func (jitMatchLeaf[_]) native(r *Runtime, this Value, args []Value) (Value, error) {
	s, rx := this.String(), args[0]
	o := rx.Object()
	d := o.dataOf().(*regexpData)
	re := d.re
	if r.stopped != nil {
		return Undefined, r.jitRxStopped(o, d, s)
	}
	var check func() error
	if (r.abort != nil || r.ctx != nil && r.ctx.Done() != nil) && !re.NeverFails(s.ascii) {
		check = r.checkInterruptNow
	}
	if re.Flags()&regexp.FlagGlobal == 0 {
		li, err := r.toLength(o.vals()[0])
		if err != nil {
			return Undefined, r.leafAgain()
		}
		sticky := re.Flags()&regexp.FlagSticky != 0
		start := 0
		if sticky {
			start = int(min(li, maxStringLength+1))
		}
		j := subjectOf(s)
		var caps []int
		if start <= j.len() {
			if re.Flags()&(regexp.FlagUnicode|regexp.FlagUnicodeSets) != 0 && j.inPair(start) {
				start--
			}
			if caps, err = j.match(re, r.legacyRegExp.spare(), start, check); err != nil {
				return Undefined, r.leafAgain()
			}
		}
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
	if s.length > literalSpanLimit/2 && r.meter == nil {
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
	v := globalMatches[struct{}](r, s, spans)
	r.giveSpans(spans)
	return v, nil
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
	return ok && propsIntact(r.proto.regexp, r.regexpSymSplitProps)
}

func (jitSplitLeaf[_]) native(r *Runtime, this Value, args []Value) (Value, error) {
	if !args[0].IsObject() {
		if r.stopped != nil {
			return Undefined, r.stopped
		}
		return stringSplit(r, this, args)
	}
	s := this.String()
	re := args[0].Object().dataOf().(*regexpData).re
	d := regexpData{re: re, realm: r.Realm}
	if r.stopped != nil {
		return Undefined, r.jitRxStopped(nil, &d, s)
	}
	limit, _ := r.splitLimit(arg(args, 1))
	if limit == 0 {
		return Obj(r.newArrayFrom(nil)), nil
	}
	j := subjectOf(s)
	var check func() error
	if r.abort != nil || r.ctx != nil && r.ctx.Done() != nil {
		check = r.checkInterruptNow
	}
	size := j.len()
	if size == 0 {
		caps, err := j.search(re, r.legacyRegExp.spare(), 0, check)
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
		r.giveSpans(spans)
		return Undefined, err
	}
	p, q := 0, 0
	for q < size {
		if err := r.tick(); err != nil {
			// The stop: the last match's statics, as splitPieces leaves them.
			return r.splitPieces(&d, s, spans, last, err)
		}
		caps, err := j.search(re, r.capsBuf, q, check)
		if caps != nil {
			r.capsBuf = caps
		}
		if err != nil {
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
				return r.splitPieces(&d, s, spans, last, nil)
			}
		}
		q = p
	}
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
	if o.class != ClassRegExp || o.proto() != r.proto.regexp || int(o.valn) != 1 ||
		o.shape.keys[0].key != atomLastIndex || o.shape.keys[0].flags&propWritable == 0 ||
		r.proto.regexp.shape == nil || !r.proto.regexp.shape.pristine {
		return false
	}
	_, ok := o.dataOf().(*regexpData)
	return ok
}

func (jitSearchLeaf[_]) native(r *Runtime, this Value, args []Value) (Value, error) {
	if r.stopped != nil {
		return Undefined, r.stopped
	}
	s, o := this.String(), args[0].Object()
	d := o.dataOf().(*regexpData)
	re := d.re
	var check func() error
	if (r.abort != nil || r.ctx != nil && r.ctx.Done() != nil) && !re.NeverFails(s.ascii) {
		check = r.checkInterruptNow
	}
	j := subjectOf(s)
	caps, err := j.match(re, r.legacyRegExp.spare(), 0, check)
	if err != nil {
		return Undefined, r.leafAgain()
	}
	if caps == nil {
		return Int(-1), nil
	}
	r.takeLegacyMatch(d.legacy(), s, caps)
	return Int(caps[0]), nil
}
