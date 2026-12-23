package vm

import (
	"math"
	"unsafe"
)

// funcName is a function's name while it is no property of its own
// (funcData's propsMaterialized), in the words of a Value: the string value
// a read of the name gives, once one has asked for it, and until then the
// Go string it is made of, its length a number's bits and its text the
// pointer. It takes what the Go string took, so that a function whose name
// nothing reads costs nothing for it, and once made it is where native code
// loads it from, as any property's value. The zero value is the empty name.
type funcName struct{ v Value }

// nameOf is the funcName of s, its string value not made.
func nameOf(s string) funcName {
	if s == "" {
		return funcName{}
	}
	return funcName{Value{num: math.Float64frombits(uint64(len(s))), ref: unsafe.Pointer(unsafe.StringData(s))}}
}

// made reports whether the name's string value has been made.
func (n funcName) made() bool { return n.v.IsString() }

// text is the name.
func (n funcName) text() string {
	if s := n.v.String(); s != nil {
		return s.Go()
	}
	return unsafe.String((*byte)(n.v.ref), int(math.Float64bits(n.v.num)))
}

// none reports whether the name is the zero one, what a frame that runs no
// built-in has: by its pointer, one instruction of a call's (rhCallW). An
// empty name that has been made is not: what asks for the empty name itself
// asks its text.
func (n funcName) none() bool { return n.v.ref == nil }

// nameValue is the function's name as a string value, made at the first ask
// and kept in the function -- and in its template, where it is the
// template's: a function made from it after has it from the start, and one
// made before takes it at its own first ask. fd owns its name: the store is
// a pointer's, through the barrier the collector marks by.
func (fd *funcData) nameValue() Value {
	if fd.name.made() {
		return fd.name.v
	}
	if cl := fd.closure; cl != nil && cl.closureCode != nil {
		t := &cl.closureCode.name
		if t.made() {
			if t.text() == fd.name.text() {
				fd.name = *t
				return t.v
			}
		} else if t.v.sameBits(fd.name.v) {
			// The template's own name, by its text's address: a function
			// named after a computed key has another.
			t.v = Str(NewString(t.text()))
			fd.name = *t
			return t.v
		}
	}
	fd.name.v = Str(NewString(fd.name.text()))
	return fd.name.v
}

// ownNameAt is the read of a function's name or length that it answers
// itself, at a property read's site ic of cl's: the site is marked by its
// first name so read (siteOwnNames), which is a learning of cl's. It is
// false for any other key.
func (r *Runtime) ownNameAt(cl *closure, ic *propCache, fd *funcData, key Atom) (Value, bool) {
	if fd == nil {
		return Undefined, false
	}
	switch key {
	case atomLength:
		return Int(int(fd.length)), true
	case atomName:
		if ic.instanceProto != siteOwnNames {
			learns := r.jitLearnsNow()
			ic.instanceProto = siteOwnNames
			if jitBuilt && r.jitOn() {
				r.jitCacheLearned()
			}
			r.regFilled(cl, learns)
		}
		return fd.nameValue(), true
	}
	return Undefined, false
}
