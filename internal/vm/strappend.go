package vm

import "github.com/go-quickjs/go-quickjs/internal/heap"

// A binding's appends and prepends to a string it alone holds. An append makes
// a rope's node or a short flat string, whoever makes it, and so does the
// interpreter's prepend (regPrepend). Repeated prepends in native code earn a
// head that may be written (heap.StrFlagBuilding | heap.StrFlagPrefix): an
// extern string at the end of a buffer of Go's, which grows down into the room
// before it, no node made a prepend (prependString, stringgen's RoutineAdd).
//
// Only the binding may hold such a string: a str_freeze after each read of the
// binding clears StrFlagBuilding, and the next prepend makes another.

const (
	strAppendRopes  = 3
	strTailLongest  = 1024
	nativeAppendMax = 64
)

// strAppend is a + b at an addition the compiler marked, a and b strings.
func strAppend[_ any](r *Runtime, a, b String) (String, error) {
	return r.concat(a, b)
}

// strAppendOp is a + b at an append instruction (RAddAppend / RAppend).
func strAppendOp[_ any](r *Runtime, a, b Value) (Value, error) {
	if a.IsString() && b.IsString() {
		s, err := r.concat(a.String(), b.String())
		if err != nil {
			return Undefined, err
		}
		return Str(s), nil
	}
	return r.add(a, b)
}

// strFreeze clears StrFlagBuilding on a string value read from a binding an
// append or prepend owns. It writes only when the flag is set, so immortal
// strings on read-only pages are never touched.
func (r *Runtime) strFreeze(v Value) {
	if v.IsString() {
		h := r.heap.Header(heap.Ref(v.String()))
		if h.Aux16&heap.StrFlagBuilding != 0 {
			h.Aux16 &^= heap.StrFlagBuilding
		}
	}
}

// prependString is p + s for native code, where s is a binding being prepended
// to. After strAppendRopes prepends in a row it makes a rope whose left is a
// head that grows down in place.
func (r *Runtime) prependString(p, s String) (String, error) {
	if r.meter == nil && r.heap.TryPrependPrefixASCII(heap.Ref(p), heap.Ref(s), maxStringLength) {
		return s, nil
	}
	pRef, sRef := heap.Ref(p), heap.Ref(s)
	pLen, pBytes, pFlags := r.heap.StringMeta(pRef)
	sLen, sBytes, sFlags := r.heap.StringMeta(sRef)
	if p == s || pLen == 0 || sLen == 0 ||
		(pFlags&heap.StrFlagEndsHigh != 0 && sFlags&heap.StrFlagStartsLow != 0) ||
		r.meter != nil || int(pLen)+int(sLen) > maxStringLength {
		if sFlags&heap.StrFlagBuilding != 0 {
			r.heap.Header(sRef).Aux16 &^= heap.StrFlagBuilding
		}
		return r.concat(p, s)
	}
	pView, pFlat := r.heap.StringFlatView(pRef)
	if !pFlat || pBytes > strTailLongest {
		if sFlags&heap.StrFlagBuilding != 0 {
			r.heap.Header(sRef).Aux16 &^= heap.StrFlagBuilding
		}
		return r.concat(p, s)
	}
	const prefixMask = heap.StrFlagBuilding | heap.StrFlagPrefix
	const prefixKeep = heap.StrFlagEndsHigh | heap.StrFlagBuilding | heap.StrFlagPrefix
	if sFlags&prefixMask == prefixMask {
		hRef := heap.RefNull
		switch r.heap.StringKind(sRef) {
		case heap.KindExternString:
			hRef = sRef
		case heap.KindConsString:
			left, _ := r.heap.StringConsParts(sRef)
			if left != heap.RefNull && r.heap.StringKind(left) == heap.KindExternString {
				hRef = left
			}
		}
		if hRef != heap.RefNull {
			hh := r.heap.StringHdr(hRef)
			if pBytes <= hh.Aux32 {
				r.heap.PrependExternPrefix(hRef, pView)
				hh.Length += pLen
				hh.Aux16 = (hh.Aux16 & prefixKeep) | (hh.Aux16 & pFlags & heap.StrFlagASCII) | (pFlags & heap.StrFlagStartsLow)
				if hRef != sRef {
					sh := r.heap.StringHdr(sRef)
					sh.Length += pLen
					sh.ByteLen += pBytes
					sh.Aux16 = (sh.Aux16 & prefixKeep) | (sh.Aux16 & pFlags & heap.StrFlagASCII) | (pFlags & heap.StrFlagStartsLow)
				}
				return s, nil
			}
			if buf, start, ok := r.heap.ExternPrefixBuf(hRef); ok {
				used := len(buf) - start
				need := used + int(pBytes)
				newCap := max(len(buf)*2, need)
				newBuf := make([]byte, newCap)
				newStart := newCap - need
				copy(newBuf[newStart:], pView)
				copy(newBuf[newStart+int(pBytes):], buf[start:])
				r.heap.ReplaceExternPrefixBuf(hRef, newBuf, newStart)
				hh = r.heap.StringHdr(hRef)
				hh.Length += pLen
				hh.Aux16 = (hh.Aux16 & prefixKeep) | (hh.Aux16 & pFlags & heap.StrFlagASCII) | (pFlags & heap.StrFlagStartsLow)
				if hRef != sRef {
					sh := r.heap.StringHdr(sRef)
					sh.Length += pLen
					sh.ByteLen += pBytes
					sh.Aux16 = (sh.Aux16 & prefixKeep) | (sh.Aux16 & pFlags & heap.StrFlagASCII) | (pFlags & heap.StrFlagStartsLow)
				}
				return s, nil
			}
		}
	}
	if pBytes+sBytes < ropeThreshold {
		if sFlags&heap.StrFlagBuilding != 0 {
			r.heap.Header(sRef).Aux16 &^= heap.StrFlagBuilding
		}
		return r.concat(p, s)
	}
	if sFlags&heap.StrFlagBuilding != 0 && sFlags&(heap.StrFlagTailed|heap.StrFlagPrefix) == 0 &&
		r.heap.StringKind(sRef) == heap.KindConsString {
		ropes := r.heap.Header(sRef).Aux32
		if ropes >= strAppendRopes-1 {
			r.heap.Header(sRef).Aux16 &^= heap.StrFlagBuilding
			room := max(64, 4*int(pBytes))
			buf := make([]byte, room)
			start := room - int(pBytes)
			copy(buf[start:], pView)
			ref, err := r.heap.AllocConsPrefix(buf, start, pLen, pFlags, sRef, sLen, sBytes, sFlags)
			if err != nil {
				return 0, err
			}
			return String(ref), nil
		}
		flags := (pFlags & heap.StrFlagStartsLow) | (sFlags & heap.StrFlagEndsHigh) |
			(pFlags & sFlags & heap.StrFlagASCII) | heap.StrFlagBuilding
		ref, err := r.heap.AllocConsStringFlags(pRef, sRef, pLen+sLen, pBytes+sBytes, flags)
		if err != nil {
			return 0, err
		}
		r.heap.Header(ref).Aux32 = ropes + 1
		return String(ref), nil
	}
	if sFlags&heap.StrFlagBuilding != 0 {
		r.heap.Header(sRef).Aux16 &^= heap.StrFlagBuilding
	}
	flags := (pFlags & heap.StrFlagStartsLow) | (sFlags & heap.StrFlagEndsHigh) |
		(pFlags & sFlags & heap.StrFlagASCII) | heap.StrFlagBuilding
	ref, err := r.heap.AllocConsStringFlags(pRef, sRef, pLen+sLen, pBytes+sBytes, flags)
	if err != nil {
		return 0, err
	}
	r.heap.Header(ref).Aux32 = 1
	return String(ref), nil
}
