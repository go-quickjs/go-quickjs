package heap

import (
	"time"
	"unsafe"

	"github.com/go-quickjs/go-quickjs/internal/spanclock"
)

// Marking a heap larger than the processor's caches waits for one thing: the
// header of each object found, which says whether it is marked. One after
// another, a header is asked for when the last has come and has been looked at.
// drainAhead puts what it finds aside, aheadBatch references at a time, asks for
// the headers of a full batch together (prefetch) and marks the batch before it,
// whose headers have come meanwhile. A tree of 50 MB is marked in 24 ms so and
// in 58 ms one by one (Ryzen Threadripper PRO 9985WX).
//
// That buys nothing where the headers are in the caches: in a small heap, and
// where many objects refer to few, whose headers are read over and over. It
// costs then what putting them aside takes. So a large heap is marked in
// stretches of aheadStretch objects, and which way is taken goes by what an
// object took on each: the other way is tried now and then (drainSome). A
// stretch is some 20 us, which Go's own clock does not resolve on Windows.

const (
	aheadBatch   = 8
	aheadStretch = 1024
	// aheadLeast is how much a heap has in use that is marked so.
	aheadLeast = 8 << 20
	// aheadTries are how many stretches lie between two of the other way, at
	// first and at most.
	aheadTries, aheadTriesMost = 8, 128
)

// ahead is what drainAhead and drainSome work with.
type ahead struct {
	found, asked [aheadBatch]Ref      // the batch being filled, and the one asked for
	n, m         int                  // what they have
	ways         [2]aheadWay          // of minor collections, and of major ones
	clock        func() time.Duration // a test's, for spanclock.Now
}

// aheadWay is which way one kind of collection marks: a minor one finds
// objects just made, which may be in the caches still, a major one the old.
type aheadWay struct {
	_     [0]func()
	took  [2]float64 // what an object takes, in ns, marked one by one and ahead
	on    bool
	left  int // the stretches until the other way is tried
	tries int // how many there are between two
}

// AheadMode is how a heap is marked (drainSome).
type AheadMode int8

const (
	AheadByTime AheadMode = iota // the way that takes less time, in a large heap
	AheadNever                   // for tests
	AheadAlways                  // for tests
)

// drainSome is drainWorklistFast, or drainAhead where that is faster.
func (h *Heap) drainSome(v *Visitor) {
	switch {
	case is64Bit == 0 || h.poisons() || h.cfg.Ahead == AheadNever || h.cfg.Ahead == AheadByTime && h.inUse() < aheadLeast:
		h.drainWorklistFast(v)
		return
	case h.cfg.Ahead == AheadAlways:
		h.drainAhead(v)
		return
	}
	a := &h.ahead.ways[0]
	if v.isMajor {
		a = &h.ahead.ways[1]
	}
	clock := h.ahead.clock
	if clock == nil {
		clock = spanclock.Now
	}
	budget, start := v.budget, clock()
	for len(h.worklist) != 0 && budget != 1 {
		n := aheadStretch
		if budget != 0 {
			n = min(n, budget-1)
		}
		on := a.next()
		v.budget = n + 1
		if on {
			h.drainAhead(v)
		} else {
			h.drainWorklistFast(v)
		}
		now := clock()
		took := float64(now - start)
		start = now
		done := n + 1 - v.budget
		if budget != 0 {
			budget -= done
		}
		if done >= aheadStretch/4 {
			a.note(on, took/float64(done))
		}
	}
	v.budget = budget
}

// next says which way the next stretch is marked.
func (a *aheadWay) next() bool {
	a.left--
	return a.on != (a.left < 0)
}

// note has a go by what an object took one way or the other.
func (a *aheadWay) note(on bool, took float64) {
	i := 0
	if on {
		i = 1
	}
	if a.took[i] == 0 {
		a.took[i] = took
	} else {
		a.took[i] += float64((took - a.took[i]) / 4)
	}
	if on == a.on {
		return
	}
	if a.took[1-i] == 0 {
		a.left = 1 // what this one takes is not known yet
		return
	}
	// The other way was tried.
	if a.took[i] < a.took[1-i] {
		a.on, a.tries = on, aheadTries
	} else {
		a.tries = min(max(2*a.tries, aheadTries), aheadTriesMost)
	}
	a.left = a.tries
}

// put has ref marked with the batch it is in.
func (h *Heap) put(ref Ref) {
	a := &h.ahead
	a.found[a.n&(aheadBatch-1)] = ref
	if a.n++; a.n == aheadBatch {
		h.markFound()
	}
}

// markFound asks for the headers of the batch and marks the one before it.
func (h *Heap) markFound() {
	a := &h.ahead
	prefetch(h.cage.basePtr, &a.found)
	refs, n := a.asked, a.m
	a.asked, a.m, a.n = a.found, a.n, 0
	h.markBatch(&refs, n)
}

// markBatch marks the first n of refs, whichever are not marked, as visit does.
// n is how many put had found when the batch was handed over, never more than
// aheadBatch, which puts it there, and none before the first batch.
func (h *Heap) markBatch(refs *[aheadBatch]Ref, n int) {
	v := h.aheadFor
	base := h.cage.basePtr
	liveColor, lineMark, scanning := h.liveColor, h.lineMark, h.goStack.on
	marked := uint32(1)<<liveColor | uint32(1)<<(h.alsoLive&ColorMask) | 1<<ColorImmortal
	var bytes, count uint64
	for _, r := range refs[:n] {
		ptr := unsafe.Add(base, uintptr(r)<<refShift)
		hdr := (*Header)(ptr)
		flags := hdr.Flags
		if marked&(1<<(flags&ColorMask)) != 0 {
			continue
		}
		var sz uintptr
		push := true
		if flags&FlagLargeObj != 0 {
			goto other
		}
		switch hdr.Kind {
		case KindObject:
			oh := (*ObjectHeader)(ptr)
			if oh.Aux16&ObjFlagHasExt != 0 {
				goto other
			}
			sz = ObjectHdrSize + uintptr(oh.InlineCap)*ValueSize
		case KindArray:
			ah := (*ArrayHeader)(ptr)
			sz = ArrayHdrSize + uintptr(ah.InlineCap)*ValueSize
			// An array with no properties or payload has only its
			// elements to trace in a minor collection. Shared elements
			// often belong to an old block.
			if !v.isMajor && flags&FlagHasExtern == 0 && ah.Vals == RefNull {
				push = ah.Elems != RefNull && !(v.skipsOld && h.inOldBlock(ah.Elems-(ValueArrayHdrSize>>refShift)))
			}
		case KindFlatASCIIString:
			sz = uintptr(alignUp64(uint64(StringHdrSize)+uint64((*StringHeader)(ptr).ByteLen), 8))
			push = false
		case KindFunction:
			fn := (*FunctionHeader)(ptr)
			sz = FunctionHdrSize + uintptr(FunctionCaptureBytes(fn.FuncFlags, fn.Extra16)) + uintptr(fn.InlineCap)*ValueSize
		case KindValueArray, KindPropStore:
			if hdr.IsCarded() {
				goto other
			}
			sz = ValueArrayHdrSize + uintptr((*ValueArrayHeader)(ptr).AllocCap)*ValueSize
		case KindCell:
			sz = CellSize
		default:
			goto other
		}
		hdr.Flags = flags&^(ColorMask|FlagLogged) | liveColor
		if scanning {
			h.noteStart(r)
		}
		{
			off := (uintptr(r) << refShift) & BlockMask
			blk := (*blockHeader)(unsafe.Add(ptr, -int(off)))
			l, last := off>>LineShift, (off+sz-1)>>LineShift
			blk.lineMarks[l] |= lineMark
			for l < last {
				l++
				blk.lineMarks[l] |= lineMark
			}
		}
		bytes += uint64(sz)
		count++
		if push {
			h.worklist = append(h.worklist, r)
		}
		continue
	other:
		h.visit(r, v)
	}
	v.liveBytes += bytes
	v.liveCount += count
}

// drainAhead is drainWorklistFast with the headers of what it finds read
// together.
func (h *Heap) drainAhead(v *Visitor) {
	h.aheadFor = v
	a := &h.ahead
	base := h.cage.basePtr
	isMajor, skipsOld := v.isMajor, v.skipsOld
	shapes, markGen := h.records[RecordShape].slots, h.recordMarkGen
	left := v.budget - 1
	for {
		if len(h.worklist) == 0 || left == 0 {
			if a.n == 0 && a.m == 0 {
				break
			}
			h.markFound()
			continue
		}
		left--
		top := len(h.worklist) - 1
		ref := h.worklist[top]
		h.worklist = h.worklist[:top]
		ptr := unsafe.Add(base, uintptr(ref)<<refShift)
		hdr := (*Header)(ptr)
		if hdr.Flags&FlagHasExtern != 0 {
			if s := h.externAt(ptr, hdr); s != nil {
				v.payloads += s.bytes
				if p, ok := s.Data.(Payload); ok {
					p.TracePayload(v)
				}
			}
		}
		var p unsafe.Pointer
		cnt := 0
		switch hdr.Kind {
		case KindObject, KindArray:
			oh := (*ObjectHeader)(ptr)
			size := uintptr(ObjectHdrSize)
			if hdr.Kind == KindArray {
				size = ArrayHdrSize
				if e := (*ArrayHeader)(ptr).Elems; e != RefNull {
					if s := e - (ValueArrayHdrSize >> refShift); !(skipsOld && h.inOldBlock(s)) {
						h.put(s)
					}
				}
			} else if oh.Aux16&ObjFlagHasExt != 0 {
				h.scanOwn(ref, hdr, v)
				continue
			}
			if isMajor && oh.Aux32 != 0 && (oh.Aux32 >= uint32(len(shapes)) || shapes[oh.Aux32].mark != markGen) {
				h.visitRecord(RecordShape, oh.Aux32, v)
				shapes = h.records[RecordShape].slots
			}
			if oh.Vals == RefNull {
				continue
			}
			if oh.Vals != ref+Ref(size>>refShift) {
				h.scanObjectVals(ref, oh, size, v)
				continue
			}
			p, cnt = unsafe.Add(ptr, size), int(oh.Valn)
		case KindValueArray, KindPropStore:
			va := (*ValueArrayHeader)(ptr)
			if isMajor && va.IsCarded() {
				h.clearCards(ref, va.AllocCap)
			}
			if va.InitLen > stepLargeArray && v.stepping {
				h.steps.large = append(h.steps.large, arrayScan{ref: ref})
				continue
			}
			p, cnt = unsafe.Add(ptr, ValueArrayHdrSize), int(va.InitLen)
		case KindCell:
			c := (*CellHeader)(ptr)
			if c.Aux16&CellOpen != 0 {
				continue
			}
			p, cnt = unsafe.Pointer(&c.Value), 1
		case KindFunction:
			fn := (*FunctionHeader)(ptr)
			if isMajor {
				if fn.Aux32 != 0 {
					h.visitRecord(RecordShape, fn.Aux32, v)
				}
				if fn.Realm != 0 {
					h.visitRecord(RecordRealm, fn.Realm, v)
				}
				if fn.Template != 0 {
					h.visitRecord(RecordTemplate, fn.Template, v)
				}
			}
			capBytes := uintptr(FunctionCaptureBytes(fn.FuncFlags, fn.Extra16))
			if fn.Vals != RefNull {
				h.scanObjectVals(ref, &fn.ObjectHeader, FunctionHdrSize+capBytes, v)
			}
			if fn.Elems != RefNull {
				v.VisitRef(fn.Elems - (ValueArrayHdrSize >> refShift))
			}
			caps := unsafe.Add(ptr, FunctionHdrSize)
			for i, n := uintptr(1), uintptr(FunctionValues(fn.FuncFlags, fn.Extra16)); i <= n; i++ {
				v.VisitValue(*(*Value)(unsafe.Add(caps, capBytes-i*ValueSize)))
			}
			for i, n := 0, FunctionCaptures(fn.FuncFlags, fn.Extra16); i < n; i++ {
				if c := *(*Ref)(unsafe.Add(caps, uintptr(i)*CaptureRefSize)); c != RefNull && !(skipsOld && h.inOldBlock(c)) {
					h.put(c)
				}
			}
			continue
		default:
			h.scanOwn(ref, hdr, v)
			continue
		}
		for ; cnt > 0; cnt-- {
			val := *(*Value)(p)
			p = unsafe.Add(p, ValueSize)
			if val.IsHeapRef() {
				if r := val.Ref(); r != RefNull && !(skipsOld && h.inOldBlock(r)) {
					a.found[a.n&(aheadBatch-1)] = r
					if a.n++; a.n == aheadBatch {
						h.markFound()
					}
				}
			} else if isMajor && val.IsRecordNumber() {
				table, id := val.Record()
				h.visitRecord(table, id, v)
			} else if cnt > numbersLeast && val.IsNumber() {
				k := numbersFrom(p, cnt-1)
				p, cnt = unsafe.Add(p, k*ValueSize), cnt-k
			}
		}
	}
	h.aheadFor = nil
	if v.budget != 0 {
		v.budget = left + 1
	}
}
