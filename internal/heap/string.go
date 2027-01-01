package heap

import (
	"encoding/binary"
	"fmt"
	"runtime"
	"strings"
	"unicode/utf8"
	"unsafe"
)

// AllocFlatASCIIBytes allocates a FlatASCIIString of n bytes in the heap and
// returns its Ref and a writable slice over its inline byte payload.
func (h *Heap) AllocFlatASCIIBytes(n int) (Ref, []byte, error) {
	if n == 0 {
		return h.ImmortalRefs().EmptyString, nil, nil
	}
	sz := alignUp64(uint64(StringHdrSize)+uint64(n), 8)
	var ref Ref
	if sz < longAligned && uintptr(sz) <= h.limit-h.cursor {
		// A short one, as most are, at the cursor with no call.
		ref = h.cage.refOf(h.cursor)
		h.cursor += uintptr(sz)
		*(*uint64)(h.cage.ptrAt(ref)) = youngWord(KindFlatASCIIString, StrFlagASCII, 0)
	} else {
		h.alignLong(sz, KindFlatASCIIString)
		var err error
		if ref, err = h.allocDynamicNoZero(sz, KindFlatASCIIString); err != nil {
			return RefNull, nil, err
		}
		sh := h.Header(ref)
		sh.Aux16 = StrFlagASCII
		sh.Aux32 = 0
	}
	ptr := h.cage.ptrAt(ref)
	sh := (*StringHeader)(ptr)
	sh.Length = uint32(n)
	sh.ByteLen = uint32(n)
	buf := (*[maxTextBytes]byte)(unsafe.Add(ptr, StringHdrSize))[:n:n]
	return ref, buf, nil
}

// FinishFlatUTF8 updates Length and flags on a FlatUTF8String allocated via
// AllocFlatUTF8Bytes after its byte payload has been populated.
func (h *Heap) FinishFlatUTF8(ref Ref, utf16Len uint32, flags uint16) {
	sh := (*StringHeader)(h.cage.ptrAt(ref))
	sh.Length = utf16Len
	sh.Aux16 = flags &^ StrFlagASCII
}

// AllocConsStringFlags allocates a KindConsString with explicit header flags.
func (h *Heap) AllocConsStringFlags(left, right Ref, utf16Len, byteLen uint32, flags uint16) (Ref, error) {
	// An allocation never collects: left and right need no root.
	var ref Ref
	if ConsStringSize <= h.limit-h.cursor {
		ref = h.cage.refOf(h.cursor)
		h.cursor += ConsStringSize
	} else {
		var err error
		if ref, err = h.slowAlloc(ConsStringSize, KindConsString); err != nil {
			return RefNull, err
		}
	}
	cs := (*ConsStringObj)(h.cage.ptrAt(ref))
	// In one word, as compiled code reads it: a load over several stores
	// waits for them.
	*(*uint64)(unsafe.Pointer(cs)) = youngWord(KindConsString, flags, 0)
	cs.Length = utf16Len
	cs.ByteLen = byteLen
	cs.Left = left
	cs.Right = right
	return ref, nil
}

// AllocFlatUTF8Bytes allocates a FlatUTF8String of byteLen bytes in the heap
// and returns its Ref and a writable slice over its inline byte payload.
func (h *Heap) AllocFlatUTF8Bytes(byteLen int, utf16Len uint32, flags uint16) (Ref, []byte, error) {
	if byteLen == 0 {
		return h.ImmortalRefs().EmptyString, nil, nil
	}
	sz := alignUp64(uint64(FlatUTF8DataOffset)+uint64(byteLen), 8)
	var ref Ref
	if sz < longAligned && uintptr(sz) <= h.limit-h.cursor {
		// As AllocFlatASCIIBytes'.
		ref = h.cage.refOf(h.cursor)
		h.cursor += uintptr(sz)
		*(*uint64)(h.cage.ptrAt(ref)) = youngWord(KindFlatUTF8String, flags&^StrFlagASCII, 0)
	} else {
		h.alignLong(sz, KindFlatUTF8String)
		var err error
		if ref, err = h.allocDynamicNoZero(sz, KindFlatUTF8String); err != nil {
			return RefNull, nil, err
		}
		sh := h.Header(ref)
		sh.Aux16 = flags &^ StrFlagASCII
		sh.Aux32 = 0
	}
	ptr := h.cage.ptrAt(ref)
	sh := (*StringHeader)(ptr)
	sh.Length = utf16Len
	sh.ByteLen = uint32(byteLen)
	*(*Ref)(unsafe.Add(ptr, StringHdrSize)) = RefNull // units16
	buf := (*[maxTextBytes]byte)(unsafe.Add(ptr, FlatUTF8DataOffset))[:byteLen:byteLen]
	return ref, buf, nil
}

// AllocSliceString creates a substring of parent at [byteOff : byteOff+byteLen]
// (unitOff, unitLen). It creates a 32-byte KindSliceString only when
// byteLen >= 64 and the root parent is at most 4x byteLen
// (docs/engine-heap-design.md, TestHeapSliceRetentionRatio); otherwise it copies
// the bytes into a fresh flat string (or returns an immortal for <= 1 ASCII byte).
func (h *Heap) AllocSliceString(parent Ref, byteOff, byteLen, unitOff, unitLen uint32, flags uint16) (Ref, error) {
	if byteLen == 0 {
		return h.ImmortalRefs().EmptyString, nil
	}
	if sh := (*StringHeader)(h.cage.ptrAt(parent)); sh.Kind == KindFlatASCIIString && byteLen < 64 {
		// Copied at once, as most are.
		sub := textAt(unsafe.Add(unsafe.Pointer(sh), StringHdrSize), sh.ByteLen)[byteOff : byteOff+byteLen]
		if byteLen == 1 {
			return h.ImmortalRefs().Chars[sub[0]], nil
		}
		return h.AllocFlatASCIIString(sub)
	}
	// Unwrap ThinString and SliceString so Parent is always flat or external.
	for {
		ptr := h.cage.ptrAt(parent)
		hdr := (*Header)(ptr)
		if hdr.Kind == KindThinString {
			parent = (*ConsStringObj)(ptr).Left
			continue
		}
		if hdr.Kind == KindSliceString {
			ss := (*SliceStringObj)(ptr)
			byteOff += ss.ByteOffset
			unitOff += ss.UnitOffset
			parent = ss.Parent
			continue
		}
		break
	}
	view, ok := h.StringFlatView(parent)
	if !ok {
		flat, err := h.FlattenString(parent)
		if err != nil {
			return RefNull, err
		}
		parent = flat
		view, _ = h.StringFlatView(parent)
	}
	sub := view[byteOff : byteOff+byteLen]
	if byteLen == 1 && sub[0] < 0x80 {
		return h.ImmortalRefs().Chars[sub[0]], nil
	}
	if flags&StrFlagASCII == 0 && unitLen == 1 {
		if r, sz := utf8.DecodeRuneInString(sub); sz == len(sub) && r >= 0x80 && r <= 0xFF {
			return h.ImmortalRefs().Chars[r], nil
		}
	}
	parentBytes := (*StringHeader)(h.cage.ptrAt(parent)).ByteLen
	if byteLen >= 64 && uint64(parentBytes) <= 4*uint64(byteLen) {
		ref, err := h.AllocImmix(SliceStringSize, KindSliceString)
		if err != nil {
			return RefNull, err
		}
		ss := (*SliceStringObj)(h.cage.ptrAt(ref))
		ss.Aux16 = flags
		ss.Aux32 = 0
		ss.Length = unitLen
		ss.ByteLen = byteLen
		ss.Parent = parent
		ss.Units16 = RefNull
		ss.ByteOffset = byteOff
		ss.UnitOffset = unitOff
		return ref, nil
	}
	// Short slice or oversized parent: copy into a fresh flat string. An
	// allocation never collects: sub, a view into parent's storage, stays.
	if flags&StrFlagASCII != 0 {
		return h.AllocFlatASCIIString(sub)
	}
	ref, buf, err := h.AllocFlatUTF8Bytes(int(byteLen), unitLen, flags)
	if err != nil {
		return RefNull, err
	}
	copy(buf, sub)
	return ref, nil
}

// StringMeta returns a string's UTF-16 code-unit length, WTF-8 byte length,
// and header flags in one header read.
func (h *Heap) StringMeta(ref Ref) (utf16Len, byteLen uint32, flags uint16) {
	sh := (*StringHeader)(h.cage.ptrAt(ref))
	return sh.Length, sh.ByteLen, sh.Aux16
}

// StringKind returns the underlying string Kind (unwrapping KindThinString).
func (h *Heap) StringKind(ref Ref) Kind {
	for {
		ptr := h.cage.ptrAt(ref)
		k := (*Header)(ptr).Kind
		if k == KindThinString {
			ref = (*ConsStringObj)(ptr).Left
			continue
		}
		return k
	}
}

// StringConsParts returns (Left, Right) of a KindConsString (unwrapping ThinString).
func (h *Heap) StringConsParts(ref Ref) (left, right Ref) {
	for {
		ptr := h.cage.ptrAt(ref)
		k := (*Header)(ptr).Kind
		if k == KindThinString {
			ref = (*ConsStringObj)(ptr).Left
			continue
		}
		if k == KindConsString {
			cs := (*ConsStringObj)(ptr)
			return cs.Left, cs.Right
		}
		return RefNull, RefNull
	}
}

// ThinStringText returns the flat string a KindThinString, a rope that has
// been written out, stands for.
func (h *Heap) ThinStringText(ref Ref) (Ref, bool) {
	ptr := h.cage.ptrAt(ref)
	if (*Header)(ptr).Kind != KindThinString {
		return RefNull, false
	}
	return (*ConsStringObj)(ptr).Left, true
}

// StringRootRef unwraps ThinString and SliceString forwarding pointers to
// return the underlying flat or external string Ref.
func (h *Heap) StringRootRef(ref Ref) Ref {
	for ref != RefNull {
		ptr := h.cage.ptrAt(ref)
		switch (*Header)(ptr).Kind {
		case KindThinString:
			ref = (*ConsStringObj)(ptr).Left
		case KindSliceString:
			ref = (*SliceStringObj)(ptr).Parent
		default:
			return ref
		}
	}
	return RefNull
}

// StringSliceParent reports whether ref is a KindSliceString and returns its Parent.
func (h *Heap) StringSliceParent(ref Ref) (Ref, bool) {
	ptr := h.cage.ptrAt(ref)
	if (*Header)(ptr).Kind != KindSliceString {
		return RefNull, false
	}
	return (*SliceStringObj)(ptr).Parent, true
}

// StringFlatASCII returns a zero-copy Go string view of ref if ref is a
// KindFlatASCIIString or a rope made flat into one (the common fast path when
// poison/stress checks are off).
func (h *Heap) StringFlatASCII(ref Ref) (string, bool) {
	if h.poisons() {
		return "", false
	}
	ptr := h.cage.ptrAt(ref)
	if (*Header)(ptr).Kind != KindFlatASCIIString {
		if (*Header)(ptr).Kind != KindThinString {
			return "", false
		}
		// A rope made flat.
		ptr = h.cage.ptrAt((*ConsStringObj)(ptr).Left)
		if (*Header)(ptr).Kind != KindFlatASCIIString {
			return "", false
		}
	}
	n := (*StringHeader)(ptr).ByteLen
	if n == 0 {
		return "", true
	}
	return textAt(unsafe.Add(ptr, StringHdrSize), n), true
}

// StringFlatText returns views, without a copy, of a flat string's bytes and,
// where it is not ASCII, of its UTF-16 code units, nil of one that is: of a
// string whose code units have been made (EnsureUnits16) and of a rope made
// flat too. False of every other string, and where the checks poison.
func (h *Heap) StringFlatText(ref Ref) (text string, units []uint16, ok bool) {
	if h.poisons() {
		return "", nil, false
	}
	ptr := h.cage.ptrAt(ref)
	if (*Header)(ptr).Kind == KindThinString {
		ptr = h.cage.ptrAt((*ConsStringObj)(ptr).Left)
	}
	n := (*StringHeader)(ptr).ByteLen
	switch (*Header)(ptr).Kind {
	case KindFlatASCIIString:
		if n != 0 {
			text = textAt(unsafe.Add(ptr, StringHdrSize), n)
		}
		return text, nil, true
	case KindFlatUTF8String:
		if at := *(*Ref)(unsafe.Add(ptr, StringHdrSize)); at != RefNull && n != 0 {
			return textAt(unsafe.Add(ptr, FlatUTF8DataOffset), n),
				unsafe.Slice((*uint16)(unsafe.Add(h.cage.ptrAt(at), RawArrayHdrSize)), (*StringHeader)(ptr).Length), true
		}
	}
	return "", nil, false
}

// StringFlatView returns a zero-copy Go string view of ref's bytes if ref is
// flat, a slice, external, or a ThinString pointing to one; returns ("", false)
// if ref is an unflattened ConsString.
func (h *Heap) StringFlatView(ref Ref) (string, bool) {
	if !h.poisons() {
		ptr := h.cage.ptrAt(ref)
		if (*Header)(ptr).Kind == KindFlatASCIIString {
			n := (*StringHeader)(ptr).ByteLen
			if n == 0 {
				return "", true
			}
			return textAt(unsafe.Add(ptr, StringHdrSize), n), true
		}
	}
	return h.stringFlatViewSlow(ref)
}

//go:noinline
func (h *Heap) stringFlatViewSlow(ref Ref) (string, bool) {
	for {
		ptr := h.cage.ptrAt(ref)
		if h.poisons() && *(*uint64)(ptr) == poisonWord() {
			panic(fmt.Sprintf("heap: StringFlatView on poisoned ref %#x (dangling string reference)", ref))
		}
		hdr := (*Header)(ptr)
		switch hdr.Kind {
		case KindFlatASCIIString:
			sh := (*StringHeader)(ptr)
			if sh.ByteLen == 0 {
				return "", true
			}
			return textAt(unsafe.Add(ptr, StringHdrSize), sh.ByteLen), true
		case KindFlatUTF8String:
			sh := (*StringHeader)(ptr)
			if sh.ByteLen == 0 {
				return "", true
			}
			return textAt(unsafe.Add(ptr, FlatUTF8DataOffset), sh.ByteLen), true
		case KindExternString:
			es := (*ExternStringObj)(ptr)
			switch d := h.externs.get(es.Extern).(type) {
			case string:
				return d, true
			case *BuilderBuf:
				if es.ByteLen == 0 {
					return "", true
				}
				return unsafe.String(d.p, es.ByteLen), true
			case []byte:
				if es.ByteLen == 0 {
					return "", true
				}
				start := 0
				if es.Aux16&StrFlagPrefix != 0 {
					start = int(es.Aux32)
				}
				return unsafe.String(&d[start], es.ByteLen), true
			}
			return "", true
		case KindSliceString:
			ss := (*SliceStringObj)(ptr)
			pv, ok := h.StringFlatView(ss.Parent)
			if !ok {
				return "", false
			}
			return pv[ss.ByteOffset : ss.ByteOffset+ss.ByteLen], true
		case KindThinString:
			ref = (*ConsStringObj)(ptr).Left
		default:
			return "", false
		}
	}
}

// FlattenAndView flattens ref if needed and returns the flat Ref and its zero-copy view.
func (h *Heap) FlattenAndView(ref Ref) (Ref, string, error) {
	if s, ok := h.StringFlatView(ref); ok {
		return ref, s, nil
	}
	flat, err := h.FlattenString(ref)
	if err != nil {
		return RefNull, "", err
	}
	s, _ := h.StringFlatView(flat)
	return flat, s, nil
}

// decodeWTF8Rune decodes one WTF-8 code point (including 3-byte encoded lone
// surrogates 0xD800..0xDFFF) from s.
func decodeWTF8Rune(s string) (rune, int) {
	b0 := s[0]
	if b0 < 0x80 {
		return rune(b0), 1
	}
	if b0&0xE0 == 0xC0 && len(s) >= 2 {
		return rune(b0&0x1F)<<6 | rune(s[1]&0x3F), 2
	}
	if b0&0xF0 == 0xE0 && len(s) >= 3 {
		return rune(b0&0x0F)<<12 | rune(s[1]&0x3F)<<6 | rune(s[2]&0x3F), 3
	}
	if b0&0xF8 == 0xF0 && len(s) >= 4 {
		return rune(b0&0x07)<<18 | rune(s[1]&0x3F)<<12 | rune(s[2]&0x3F)<<6 | rune(s[3]&0x3F), 4
	}
	return utf8.RuneError, 1
}

// FlattenString flattens a ConsString (or ThinString) into a flat string,
// turning the ConsString in place into a ThinString through the object barrier.
func (h *Heap) FlattenString(ref Ref) (Ref, error) {
	for {
		hdr := h.Header(ref)
		switch hdr.Kind {
		case KindFlatASCIIString, KindFlatUTF8String, KindExternString, KindSliceString:
			return ref, nil
		case KindThinString:
			ref = (*ConsStringObj)(h.cage.ptrAt(ref)).Left
		case KindConsString:
			cs := (*ConsStringObj)(h.cage.ptrAt(ref))
			isASCII := cs.Aux16&StrFlagASCII != 0
			origLen := cs.Length
			byteLen := cs.ByteLen
			origFlags := cs.Aux16
			var flat Ref
			var dst []byte
			var err error
			if isASCII {
				sz := alignUp64(uint64(StringHdrSize)+uint64(byteLen), 8)
				h.alignLong(sz, KindFlatASCIIString)
				flat, err = h.allocDynamicNoZero(sz, KindFlatASCIIString)
				if err == nil {
					ptr := h.cage.ptrAt(flat)
					sh := (*StringHeader)(ptr)
					sh.Aux16 = StrFlagASCII
					sh.Aux32 = 0
					sh.Length = origLen
					sh.ByteLen = byteLen
					if byteLen > 0 {
						dst = unsafe.Slice((*byte)(unsafe.Add(ptr, StringHdrSize)), byteLen)
					}
				}
			} else {
				sz := alignUp64(uint64(FlatUTF8DataOffset)+uint64(byteLen), 8)
				h.alignLong(sz, KindFlatUTF8String)
				flat, err = h.allocDynamicNoZero(sz, KindFlatUTF8String)
				if err == nil {
					ptr := h.cage.ptrAt(flat)
					sh := (*StringHeader)(ptr)
					sh.Aux16 = origFlags &^ StrFlagASCII
					sh.Aux32 = 0
					sh.Length = origLen
					sh.ByteLen = byteLen
					*(*Ref)(unsafe.Add(ptr, StringHdrSize)) = RefNull // units16
					if byteLen > 0 {
						dst = unsafe.Slice((*byte)(unsafe.Add(ptr, FlatUTF8DataOffset)), byteLen)
					}
				}
			}
			if err != nil {
				return RefNull, err
			}
			if len(dst) > 0 {
				h.writeStringBytesEnd(dst, ref)
			}
			// Re-fetch pointer after allocation (non-moving, safe) and rewrite to ThinString.
			cs = (*ConsStringObj)(h.cage.ptrAt(ref))
			cs.Kind = KindThinString
			cs.Left = flat
			cs.Right = RefNull
			h.ObjectBarrier(ref)
			return flat, nil
		default:
			return ref, nil
		}
	}
}

// CopyStringBytes copies the canonical WTF-8 bytes of any spike string into a
// fresh Go byte slice iteratively (safe for arbitrarily deep left-leaning ropes).
func (h *Heap) CopyStringBytes(ref Ref) []byte {
	sh := (*StringHeader)(h.cage.ptrAt(ref))
	if sh.ByteLen == 0 {
		return nil
	}
	out := make([]byte, sh.ByteLen)
	h.writeStringBytesEnd(out, ref)
	return out
}

// writeStringBytesEnd writes ref's bytes at the end of dst (which has room for
// them) and returns how many bytes were written. Walks left spines iteratively
// without recursion so deep s += x ropes never overflow the Go stack.
func (h *Heap) writeStringBytesEnd(dst []byte, ref Ref) int {
	end := len(dst)
	for {
		ptr := h.cage.ptrAt(ref)
		hdr := (*Header)(ptr)
		switch hdr.Kind {
		case KindThinString:
			ref = (*ConsStringObj)(ptr).Left
		case KindConsString:
			cs := (*ConsStringObj)(ptr)
			right := cs.Right
			left := cs.Left
			if n := shortText(h.cage.ptrAt(right)); n != 0 && end >= 8 {
				putShort(dst[end-8:end], h.cage.ptrAt(right), n)
				end -= n
			} else if s, ok := h.StringFlatView(right); ok {
				end -= copy(dst[end-len(s):end], s)
			} else {
				// Iterative stack walk for a non-flat right subtree.
				var stack [16]Ref
				sp := stack[:0]
				sp = append(sp, right)
				for len(sp) > 0 {
					n := sp[len(sp)-1]
					sp = sp[:len(sp)-1]
					for {
						np := h.cage.ptrAt(n)
						nk := (*Header)(np).Kind
						if nk == KindThinString {
							n = (*ConsStringObj)(np).Left
							continue
						}
						if nk == KindConsString {
							ncs := (*ConsStringObj)(np)
							sp = append(sp, ncs.Left, ncs.Right)
							break
						}
						if m := shortText(np); m != 0 && end >= 8 {
							putShort(dst[end-8:end], np, m)
							end -= m
							break
						}
						if s, ok := h.StringFlatView(n); ok {
							end -= copy(dst[end-len(s):end], s)
						}
						break
					}
				}
			}
			ref = left
		default:
			if s, ok := h.StringFlatView(ref); ok {
				end -= copy(dst[end-len(s):end], s)
			}
			return len(dst) - end
		}
	}
}

// shortText is the length of the string at p, if it is flat ASCII text of
// eight bytes or fewer, its first word, or 0.
func shortText(p unsafe.Pointer) int {
	if sh := (*StringHeader)(p); sh.Kind == KindFlatASCIIString && sh.ByteLen <= 8 {
		return int(sh.ByteLen)
	}
	return 0
}

// putShort writes the text of n bytes (shortText) of the string at p at the end
// of dst, eight bytes, all in one store: what is before the text is to be
// written yet.
func putShort(dst []byte, p unsafe.Pointer, n int) {
	w := binary.LittleEndian.Uint64((*[8]byte)(unsafe.Add(p, StringHdrSize))[:])
	binary.LittleEndian.PutUint64(dst, w<<((64-8*uint(n))&63))
}

// CopyGo returns a Go string safe to escape the runtime (copies heap bytes;
// zero-copy for ExternString).
func (h *Heap) CopyGo(ref Ref) string {
	ptr := h.cage.ptrAt(ref)
	if (*Header)(ptr).Kind == KindExternString {
		es := (*ExternStringObj)(ptr)
		switch d := h.externs.get(es.Extern).(type) {
		case string:
			return d
		case *BuilderBuf:
			return string(d.text(es.ByteLen))
		case []byte:
			start := 0
			if es.Aux16&StrFlagPrefix != 0 {
				start = int(es.Aux32)
			}
			return string(d[start : start+int(es.ByteLen)])
		}
		return ""
	}
	var s string
	if flat, ok := h.StringFlatView(ref); ok {
		s = strings.Clone(flat)
	} else {
		b := h.CopyStringBytes(ref) // which nothing else has
		s = unsafe.String(unsafe.SliceData(b), len(b))
	}
	runtime.KeepAlive(h.cage.owner)
	return s
}

// IsFlat reports whether the string ref has its bytes in itself.
func (h *Heap) IsFlat(ref Ref) bool {
	k := h.Header(ref).Kind
	return k == KindFlatASCIIString || k == KindFlatUTF8String
}

// EnsureUnits16 builds (if absent) and caches the UTF-16 RawArray on a
// FlatUTF8String, SliceString, or ExternString, writing the Ref through the
// object barrier so an old string keeps its newly allocated young units alive
// (TestHeapUnitsKept).
func (h *Heap) EnsureUnits16(ref Ref) (Ref, error) {
	flat, err := h.FlattenString(ref)
	if err != nil {
		return RefNull, err
	}
	ptr := h.cage.ptrAt(flat)
	hdr := (*Header)(ptr)

	var unitsSlotOff uintptr
	switch hdr.Kind {
	case KindFlatUTF8String:
		unitsSlotOff = StringHdrSize
	case KindExternString:
		unitsSlotOff = 28 // offset of ExternStringObj.Units16
	case KindSliceString:
		unitsSlotOff = 20 // offset of SliceStringObj.Units16
	default:
		return RefNull, nil
	}

	if existing := *(*Ref)(unsafe.Add(ptr, unitsSlotOff)); existing != RefNull {
		return existing, nil
	}

	sh := (*StringHeader)(ptr)
	// Keep flat rooted while allocating the RawArray in case a collection runs.
	unitsRef, err := h.allocRawArray(sh.Length * 2)
	if err != nil {
		return RefNull, err
	}

	s, ok := h.StringFlatView(flat)
	if !ok {
		s = string(h.CopyStringBytes(flat))
	}
	dst := unsafe.Slice((*uint16)(unsafe.Add(h.cage.ptrAt(unitsRef), RawArrayHdrSize)), sh.Length)
	clear(dst[decodeUnits16(dst, s):])

	// Publish unitsRef into flat through the object write barrier (old string -> young units).
	slotPtr := (*Ref)(unsafe.Add(h.cage.ptrAt(flat), unitsSlotOff))
	h.StoreRef(flat, slotPtr, unitsRef)
	return unitsRef, nil
}

// decodeUnits16 writes the UTF-16 code units of s, WTF-8, to dst, which has
// room for them, and returns how many there are. The sequences of one, two and
// three bytes are decoded in place: decodeWTF8Rune is a call for each unit,
// and with it a string took three times as long.
func decodeUnits16(dst []uint16, s string) int {
	n := 0
	for i := 0; i < len(s); n++ {
		c := s[i]
		if c < 0x80 {
			dst[n] = uint16(c)
			i++
			continue
		}
		if c&0xF0 == 0xE0 && i+2 < len(s) {
			dst[n] = uint16(c)<<12 | uint16(s[i+1]&0x3F)<<6 | uint16(s[i+2]&0x3F)
			i += 3
			continue
		}
		if c&0xE0 == 0xC0 && i+1 < len(s) {
			dst[n] = uint16(c&0x1F)<<6 | uint16(s[i+1]&0x3F)
			i += 2
			continue
		}
		cp, sz := decodeWTF8Rune(s[i:])
		if cp > 0xFFFF {
			cp -= 0x10000
			dst[n] = uint16(0xD800 + (cp >> 10))
			n++
			cp = 0xDC00 + cp&0x3FF
		}
		dst[n] = uint16(cp)
		i += sz
	}
	return n
}

// Units16View returns a direct slice view of the cached UTF-16 RawArray of a
// non-ASCII string in the heap (no Go copy). A KindSliceString shares its
// parent's cached UTF-16 RawArray at UnitOffset without per-slice copies.
// Caller must not let the slice escape past GC or Runtime.Close().
func (h *Heap) Units16View(ref Ref) ([]uint16, error) {
	flat, err := h.FlattenString(ref)
	if err != nil {
		return nil, err
	}
	ptr := h.cage.ptrAt(flat)
	if (*Header)(ptr).Kind == KindSliceString {
		sl := (*SliceStringObj)(ptr)
		if sl.Units16 == RefNull && sl.Parent != RefNull {
			parent := sl.Parent
			unitOff := sl.UnitOffset
			unitLen := sl.Length
			if unitLen == 0 {
				return nil, nil
			}
			pu, err := h.Units16View(parent)
			if err != nil || pu == nil {
				return nil, err
			}
			end := uint64(unitOff) + uint64(unitLen)
			if end <= uint64(len(pu)) {
				return pu[unitOff:end], nil
			}
		}
	}
	unitsRef, err := h.EnsureUnits16(flat)
	if err != nil || unitsRef == RefNull {
		return nil, err
	}
	uh := h.RawArrayHeader(unitsRef)
	n := uh.ByteLen / 2
	if n == 0 {
		return nil, nil
	}
	return unsafe.Slice((*uint16)(unsafe.Add(h.cage.ptrAt(unitsRef), RawArrayHdrSize)), n), nil
}

// Units16Of is where the UTF-16 code units of the string ref lie that it has
// itself, RefNull for none: a slice may have its parent's (Units16View), and a
// rope written out those of its text.
func (h *Heap) Units16Of(ref Ref) Ref {
	switch ptr := h.cage.ptrAt(ref); (*Header)(ptr).Kind {
	case KindFlatUTF8String:
		return *(*Ref)(unsafe.Add(ptr, StringHdrSize))
	case KindExternString:
		return (*ExternStringObj)(ptr).Units16
	case KindSliceString:
		return (*SliceStringObj)(ptr).Units16
	}
	return RefNull
}

// CachedUnits16View returns the already-cached UTF-16 RawArray view without
// building one if absent.
func (h *Heap) CachedUnits16View(ref Ref) []uint16 {
	for {
		ptr := h.cage.ptrAt(ref)
		hdr := (*Header)(ptr)
		var unitsRef Ref
		switch hdr.Kind {
		case KindThinString:
			ref = (*ConsStringObj)(ptr).Left
			continue
		case KindFlatUTF8String:
			unitsRef = *(*Ref)(unsafe.Add(ptr, StringHdrSize))
		case KindExternString:
			unitsRef = (*ExternStringObj)(ptr).Units16
		case KindSliceString:
			sl := (*SliceStringObj)(ptr)
			unitsRef = sl.Units16
			if unitsRef == RefNull && sl.Parent != RefNull {
				if pu := h.CachedUnits16View(sl.Parent); pu != nil {
					end := uint64(sl.UnitOffset) + uint64(sl.Length)
					if end <= uint64(len(pu)) {
						return pu[sl.UnitOffset:end]
					}
				}
				return nil
			}
		default:
			return nil
		}
		if unitsRef == RefNull {
			return nil
		}
		uh := h.RawArrayHeader(unitsRef)
		n := uh.ByteLen / 2
		if n == 0 {
			return nil
		}
		return unsafe.Slice((*uint16)(unsafe.Add(h.cage.ptrAt(unitsRef), RawArrayHdrSize)), n)
	}
}
