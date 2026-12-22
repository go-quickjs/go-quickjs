package vm

import "unsafe"

// A binding's appends to a string it alone holds: the compiler's ownedAppend
// and localAppend say which additions those are, and what makes them safe.
//
// The string in the binding is an ordinary one at every moment, a rope that
// anything may read, so code that knows nothing of this is right: only the
// additions the compiler marked, in the interpreter and native code, come
// here, and any other is a plain addition.
//
// What is claimed. String.building says that nothing but the binding holds
// the string, and strAppend sets it only on a rope it has just made and is
// about to hand the binding, so there is one holder at the moment it is set.
// From then on the only ways to reach the string are a read of the binding,
// which the compiler follows by a str_freeze (strFreeze) that clears building
// before anything else can use what was read, and the old value an addition
// has on the stack, which is its left operand and nobody else's. So a string
// with building set has one holder, and that holder is about to replace it:
// that string, and the strTail its right side is, may be grown in place.
// Building is never set again on a string that has lost it, so a tail is
// claimed once: a read ends it for good, and the append after the read makes
// a new rope over what was read, which the reader's copy cannot see past.
//
// A rope's left side may keep its building, as nothing clears it there: it is
// reachable only through the rope, which never hands it out as a value, and
// no append takes anything but what is in the binding.
//
// An append makes the rope any addition would, and marks it: x += y and
// return x cost what they did. The strAppendRopes-th append in a row finds its
// left side marked, so no one else can have it, and gives it a right side with
// room, a strTail, which that append and the ones after it grow where it is,
// in bytes, with no node and nothing for the collector to walk. A read clears
// the mark, and the append after it starts again with a rope over what was
// read: appends with a read every few cost a rope each, as they did. A tail
// costs what about three ropes cost, so a run has paid that much in ropes
// before it buys one: bought at the second append, x += a; x += b; read x
// took half as long again, for a tail made and thrown away each time.
//
// A string past the longest, a meter's count, a surrogate's halves meeting
// across the join and an empty operand are concat's, as ever: all of them
// may give back something not new, which is never marked. A meter counts
// every rope's bytes as they are made, which a tail would hide from it.

// strAppendRopes is how many appends in a row make a rope before the next
// gives the string a tail.
const strAppendRopes = 3

// strTailLongest is the most bytes an append copies into a tail. Past it a
// node is cheap for what it holds, and a rope already made need not be
// written out: chunks of a megabyte stay ropes, where a tail took all of them
// again, with room for four times the last.
const strTailLongest = 1024

// nativeAppendMax bounds the byte copy between native dispatches.
const nativeAppendMax = 64

// strTail is the right side of an append's string: a flat string over buf,
// which is grown in place. Bytes below len(buf) are never written again, so a
// flat string cut from s stays right however far buf goes on.
type strTail struct {
	String
	buf []byte
}

// strAppend is a + b at an addition the compiler marked, a and b strings, a
// what the binding held. It gives back what the binding is to hold, a itself
// where it grew.
func strAppend[_ any](r *Runtime, a, b *String) (*String, error) {
	if a.length == 0 || b.length == 0 || a.endsHigh && b.startsLow || r.meter != nil ||
		a.length+b.length > maxStringLength {
		strFreeze[struct{}](Str(a))
		return r.concat(a, b)
	}
	// A rope, unless a has a tail or has earned one and b is short enough
	// for it. Not building: a was read since it was made, or never was the
	// binding's alone. Flat: there is no right side to grow, as in what
	// native code's builder makes (jitAppend), which building alone does not
	// tell from a rope.
	long := b.left != nil || len(b.s) > strTailLongest
	if long || !a.building || a.left == nil || !a.tailed && a.ropes < strAppendRopes-1 {
		// A short string is copied, and has nothing to grow.
		if a.byteLenShallow()+b.byteLenShallow() < ropeThreshold {
			return r.concatShort(a, b), nil
		}
		// Concat's rope, made here for what the checks above have said of
		// the operands: a read after each append spends its time on this
		// path, and a call of Concat asks it all again. A long b starts the
		// count again, so that what a tail starts with is never long.
		s := &String{length: a.length + b.length, ascii: a.ascii && b.ascii,
			endsHigh: b.endsHigh, startsLow: a.startsLow, building: true}
		if a.building && !long {
			s.ropes = a.ropes + 1
		}
		s.left, s.aux = a, unsafe.Pointer(b)
		return s, nil
	}
	if !a.tailed {
		strTailed(a)
	}
	t := (*strTail)(a.aux)
	end := len(t.buf) + len(b.s)
	if end <= cap(t.buf) {
		start := len(t.buf)
		t.buf = t.buf[:end]
		copy(t.buf[start:], b.s)
		// Its pointer stays the same: only the two lengths change. Reading
		// the string's own pointer lets Go omit the redundant write barrier.
		t.s = unsafe.String(unsafe.StringData(t.s), end)
	} else {
		strTailGrow[struct{}](t, b.s)
	}
	t.length += b.length
	// Only a surrogate's join reads a right side's flags, and its pair is no
	// ASCII: ascii here is for what reads a piece by itself.
	t.ascii = t.ascii && b.ascii
	t.endsHigh = b.endsHigh
	a.length += b.length
	a.ascii = a.ascii && b.ascii
	a.endsHigh = b.endsHigh
	return a, nil
}

// A prepended rope has a flat left child, its head, in a buffer filled
// from its end, made in one allocation with the rope; its right child is
// the original suffix, whose bytes need never move. strPrefixMark marks
// the head, in its ropes, where no append reads it: the rope's own ropes
// counts it as one append's rope (prefixRopes), so that an append to it
// makes a rope over it as an append to any rope does, and appends take no
// test of their own for it. A cut's root (strRooted) has the high bit.
const strPrefixMark = 0x40

// prefixRopes is a prepended rope's count of appends in a row.
const prefixRopes = strAppendRopes - 2

type strPrefix struct {
	String
	buf []byte
}

func (r *Runtime) prependString(prefix, s *String) (*String, error) {
	// A high surrogate ending the prefix and a low one starting s join as
	// one code point, which concat spells as one (String's endsHigh).
	if r.meter != nil || prefix.endsHigh && s.startsLow || prefix.left != nil ||
		prefix.length == 0 || s.length == 0 || len(prefix.s) > strTailLongest ||
		prefix.length+s.length > maxStringLength {
		strFreeze[struct{}](Str(s))
		return r.concat(prefix, s)
	}
	if s.building && !s.tailed && isPrefixRope(s) {
		head := (*strPrefix)(unsafe.Pointer(s.left))
		// The head's bytes, WTF-8 of one- and two-byte text alike, are
		// counted apart from its length in code units.
		n := len(head.s) + len(prefix.s)
		if n > len(head.buf) {
			// Keep a full large segment in the rope so later prepends need no copy.
			if len(head.buf) >= 4096 {
				s.building = false
				return newPrefixString(prefix, s, len(head.buf)), nil
			}
			buf := make([]byte, max(n, 2*len(head.buf)))
			copy(buf[len(buf)-len(head.s):], head.s)
			head.buf = buf
		}
		head.putPrefix(prefix, s)
		// An ASCII head already rules out a leading low surrogate,
		// even when the immutable suffix is not ASCII.
		if !prefix.ascii || !head.ascii {
			head.ascii, s.ascii = false, false
			head.startsLow, s.startsLow = prefix.startsLow, prefix.startsLow
		}

		return s, nil
	}
	if prefix.byteLenShallow()+s.byteLenShallow() < ropeThreshold {
		return r.concatShort(prefix, s), nil
	}
	strFreeze[struct{}](Str(s))
	return newPrefixString(prefix, s, max(64, 2*len(prefix.s))), nil
}

// newPrefixString starts a writable prefix before an immutable suffix.
func newPrefixString(prefix, s *String, room int) *String {
	p := new(struct {
		root String
		head strPrefix
	})
	head := &p.head
	head.buf = make([]byte, room)
	start := len(head.buf) - len(prefix.s)
	copy(head.buf[start:], prefix.s)
	head.s = unsafe.String(&head.buf[start], len(prefix.s))
	head.length, head.ascii = prefix.length, prefix.ascii
	head.endsHigh, head.startsLow = prefix.endsHigh, prefix.startsLow
	p.root = String{left: &head.String, aux: unsafe.Pointer(s), ascii: prefix.ascii && s.ascii,
		length: prefix.length + s.length, endsHigh: s.endsHigh, startsLow: prefix.startsLow,
		building: true, ropes: prefixRopes}
	head.ropes = strPrefixMark
	return &p.root
}

// isPrefixRope reports whether s is a rope newPrefixString made: its left
// child marked a head and made with it, just after it, so that a head
// another rope came to hold is not taken for its own. The addresses are
// compared as numbers: a String made alone ends where its head would be, and
// no pointer may be made to there.
func isPrefixRope(s *String) bool {
	return s.left != nil && s.left.ropes == strPrefixMark &&
		uintptr(unsafe.Pointer(s.left)) == uintptr(unsafe.Pointer(s))+unsafe.Sizeof(String{})
}

// strTailGrow appends text to a tail that needs room. Large tails double
// rather than grow by a quarter; short tails keep Go's growth, where the
// spare room would often go unused. A doubling past an int on a 32-bit
// platform comes out negative, and is what the text needs instead.
//
//go:noinline
func strTailGrow[_ any](t *strTail, text string) {
	t.buf = growStringBuffer(t.buf, text)
	t.s = unsafe.String(unsafe.SliceData(t.buf), len(t.buf))
}

// growStringBuffer appends text when the tail needs a larger backing array.
func growStringBuffer(buf []byte, text string) []byte {
	if cap(buf) >= 16384 {
		b := make([]byte, len(buf), max(2*cap(buf), len(buf)+len(text)))
		copy(b, buf)
		buf = b
	}
	return append(buf, text...)
}

// strAppendOp is an add marked bytecode.AddOwned: a + b, a a local's value. A
// number is made a string here, so that it costs a run of appends nothing; an
// object's conversion, which runs code, is add's, with what add does for it.
//
//go:noinline
func strAppendOp[_ any](r *Runtime, a, b Value) (Value, error) {
	if a.IsString() {
		s := b
		if b.IsNumber() {
			t, err := r.toString(b)
			if err != nil {
				return Undefined, err
			}
			s = Str(t)
		}
		if s.IsString() {
			t, err := strAppend[struct{}](r, a.String(), s.String())
			if err != nil {
				return Undefined, err
			}
			return Str(t), nil
		}
	}
	if a.IsNumber() && b.IsNumber() {
		return Float(a.num + b.num), nil
	}
	return r.add(a, b)
}

// strTailBuf is strTailed's tail with its first buffer in it: a right side
// of 18 bytes or fewer is given room for four times as many in one
// allocation, of Go's 144-byte size class, rather than its tail's and its
// buffer's.
type strTailBuf struct {
	strTail
	_ [0]func()
	b [72]byte
}

// strTailed gives a, a rope, a right side with room, holding what it had,
// which is short, as a's count of appends says (strAppend). Whoever else
// holds what the right side was keeps it: it is copied, not grown.
//
//go:noinline
func strTailed(a *String) {
	right := a.rightSide()
	s := right.Go()
	var t *strTail
	if 4*len(s) <= len(strTailBuf{}.b) {
		bt := new(strTailBuf)
		copy(bt.b[:], s)
		bt.buf = bt.b[:len(s):len(bt.b)]
		bt.s = unsafe.String(&bt.b[0], len(s))
		t = &bt.strTail
	} else {
		t = &strTail{buf: make([]byte, len(s), max(64, 4*len(s)))}
		copy(t.buf, s)
		t.s = unsafe.String(unsafe.SliceData(t.buf), len(t.buf))
	}
	t.length, t.ascii, t.endsHigh, t.startsLow = right.length, right.ascii, right.endsHigh, right.startsLow
	a.aux, a.tailed = unsafe.Pointer(&t.String), true
}

// strFreeze is str_freeze: v, if it is a string an append owns, is not any
// more. It writes only such a string: another may be one every runtime
// reads, as the empty string is, and a store would be a data race and bounce
// its cache line between them.
//
//go:noinline
func strFreeze[_ any](v Value) {
	if v.IsString() {
		if s := v.String(); s.building {
			s.building = false
		}
	}
}

// asciiHead returns the owned head if p fits and neither its
// encoding nor its leading surrogate flag needs updating.
func asciiHead(p, s *String) *strPrefix {
	if !s.building || s.tailed || !isPrefixRope(s) || !s.left.ascii ||
		!p.ascii || p.left != nil || uint(len(p.s)-1) >= strTailLongest {
		return nil
	}
	h := (*strPrefix)(unsafe.Pointer(s.left))
	if len(p.s) > len(h.buf)-len(h.s) {
		return nil
	}
	return h
}

// putPrefix writes prefix's bytes before the head's in its buffer, which
// has room for them, and adds its length to the head's and to s's, the rope
// whose head it is. The flags are the caller's to update.
func (head *strPrefix) putPrefix(prefix, s *String) {
	b := head.buf[len(head.buf)-len(head.s)-len(prefix.s):]
	if len(prefix.s) == 1 {
		b[0] = prefix.s[0]
	} else {
		copy(b, prefix.s)
	}
	head.setBytes(b)
	head.length += prefix.length
	s.length += prefix.length
}
