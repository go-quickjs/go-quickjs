//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import "github.com/go-quickjs/go-quickjs/internal/heap"

// A loop's string builder (internal/jit/ssa's stringBuilders): s += x, at
// each iteration, made by appends to one string (ssa.GoAppend) where
// nothing but those appends sees it in the loop, rather than a string an
// iteration. The string is the builder's while it is building
// (heap.StrFlagBuilding | heap.StrFlagTailed): its tail, a KindExternString
// over a mutable Go []byte buffer with room (capacity in Header.Aux32),
// grows in place, and its length and ends with it. Nothing else holds it
// then -- the loop's code uses it only for its appends, and freezes it
// where it uses it after (ssa.OpFreeze) -- but native code itself, which
// may leave for Go at any exit with it in a slot, where Go freezes every
// builder (jitFreezeBuilders). An append to a string that is not building
// makes a builder of it and what is appended: one flat buffer of the two
// where their join is shorter than ropeThreshold, as concat makes so short
// a join flat, and otherwise a rope whose left side is the string, copied
// nowhere, so that a string a loop goes on building at each entry is not
// copied again at each.

// strJITBuilderMark is kept for jit_stringroutines_layout.go.
const strJITBuilderMark = 0x20

// jitAppend is ssa.GoAppend's answer for s += x: s grown in place, if it is
// a builder, or a builder of the two; or false for what Go makes after an
// exit -- a string past the length limit, or a lone high surrogate at the
// join meeting a low one, which a join makes one code point of.
func (r *Runtime) jitAppend(s, x String) (String, bool) {
	xLen, xBytes, xFlags := r.heap.StringMeta(heap.Ref(x))
	if xLen == 0 {
		return s, true
	}
	sLen, sBytes, sFlags := r.heap.StringMeta(heap.Ref(s))
	if int(sLen)+int(xLen) > maxStringLength-64 {
		return 0, false
	}
	j := r.jit
	if sFlags&heap.StrFlagBuilding != 0 {
		if sFlags&heap.StrFlagTailed != 0 {
			sRef := heap.Ref(s)
			tRef := sRef
			if r.heap.StringKind(sRef) == heap.KindConsString {
				_, tRef = r.heap.StringConsParts(sRef)
			}
			if buf, ok := r.heap.ExternBuilderBuf(tRef); ok {
				tLen, _, tFlags := r.heap.StringMeta(tRef)
				if tFlags&heap.StrFlagEndsHigh != 0 && xFlags&heap.StrFlagStartsLow != 0 {
					return 0, false
				}
				var xView string
				if v, flat := r.heap.StringFlatView(heap.Ref(x)); flat {
					xView = v
				} else {
					xView = r.heap.CopyGo(heap.Ref(x))
				}
				need := len(buf) + len(xView)
				if need > cap(buf) {
					newCap := max(cap(buf)*2, need)
					nb := make([]byte, need, newCap)
					copy(nb, buf)
					copy(nb[len(buf):], xView)
					r.heap.ReplaceExternBuilderBuf(tRef, nb)
				} else {
					nb := append(buf, xView...)
					th := r.heap.StringHdr(tRef)
					th.ByteLen = uint32(len(nb))
				}
				th := r.heap.StringHdr(tRef)
				th.Length = tLen + xLen
				newTFlags := (tFlags & (heap.StrFlagStartsLow | heap.StrFlagBuilding | heap.StrFlagTailed)) |
					(tFlags & xFlags & heap.StrFlagASCII) |
					(xFlags & heap.StrFlagEndsHigh)
				th.Aux16 = newTFlags
				if tRef != sRef {
					sh := r.heap.StringHdr(sRef)
					sh.Length = sLen + xLen
					sh.ByteLen = sBytes + xBytes
					sh.Aux16 = (sFlags & (heap.StrFlagStartsLow | heap.StrFlagBuilding | heap.StrFlagTailed)) |
						(sFlags & xFlags & heap.StrFlagASCII) |
						(xFlags & heap.StrFlagEndsHigh)
				}
				j.appended++
				return s, true
			}
		}
		// Not one of this runtime's loop builders: as if frozen.
		r.heap.Header(heap.Ref(s)).Aux16 &^= heap.StrFlagBuilding
	}
	if sLen == 0 && xFlags&heap.StrFlagBuilding == 0 {
		// '' + x is x: no builder before a second append needs one. A loop
		// that starts from '' and appends once -- most of Buble's, in
		// Web Tooling -- had made a builder at each entry, frozen unused,
		// where a copy of its first turn made by peeling had added the
		// two as Go does. A building x, another loop's, is no string to
		// share: its buffer grows in place.
		return x, true
	}
	if sFlags&heap.StrFlagEndsHigh != 0 && xFlags&heap.StrFlagStartsLow != 0 {
		return 0, false
	}
	if h := r.jitTest.builderMade; h != nil {
		h()
	}
	var xs string
	if v, flat := r.heap.StringFlatView(heap.Ref(x)); flat {
		xs = v
	} else {
		xs = r.heap.CopyGo(heap.Ref(x))
	}
	head := ""
	useHead := false
	if r.heap.StringKind(heap.Ref(s)) != heap.KindConsString && int(sBytes)+len(xs) < ropeThreshold {
		if v, flat := r.heap.StringFlatView(heap.Ref(s)); flat {
			head = v
			useHead = true
		}
	}
	n := len(head) + len(xs)
	buf := heap.NewBuilderBuf(n)
	copy(buf.Bytes()[copy(buf.Bytes(), head):], xs)

	var bRef heap.Ref
	var err error
	if useHead {
		flags := (sFlags & heap.StrFlagStartsLow) | (xFlags & heap.StrFlagEndsHigh) | (sFlags & xFlags & heap.StrFlagASCII)
		bRef, err = r.heap.AllocExternBuilder(buf, sLen+xLen, flags)
		if err != nil {
			return 0, false
		}
	} else {
		tFlags := xFlags & (heap.StrFlagASCII | heap.StrFlagStartsLow | heap.StrFlagEndsHigh)
		bRef, err = r.heap.AllocConsBuilder(heap.Ref(s), buf, xLen, tFlags, sLen, sBytes, sFlags)
		if err != nil {
			return 0, false
		}
	}
	b := String(bRef)
	if len(j.builders) >= max(64, j.buildersFull) {
		// The ones native code has frozen since Go last froze them all are
		// let go of, once the list is twice what the last look kept:
		// looked through at each new one past 64, a loop that built 300
		// strings looked at some 300 for each.
		kept := j.builders[:0]
		for _, bs := range j.builders {
			if r.heap.Header(heap.Ref(bs)).Aux16&heap.StrFlagBuilding != 0 {
				kept = append(kept, bs)
			}
		}
		clear(j.builders[len(kept):])
		j.builders, j.buildersFull = kept, 2*len(kept)
	}
	j.builders = append(j.builders, b)
	return b, true
}

// jitFreezeBuilders freezes every building string: native code has left
// for Go, which may hold any of them now, in a frame.
func (r *Runtime) jitFreezeBuilders() {
	j := r.jit
	for _, s := range j.builders {
		ref := heap.Ref(s)
		h := r.heap.Header(ref)
		h.Aux16 &^= heap.StrFlagBuilding
		if r.heap.StringKind(ref) == heap.KindConsString {
			if _, right := r.heap.StringConsParts(ref); right != heap.RefNull {
				r.heap.Header(right).Aux16 &^= heap.StrFlagBuilding
			}
		}
	}
	clear(j.builders)
	j.builders, j.buildersFull = j.builders[:0], 0
}
