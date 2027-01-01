package vm

import (
	"unsafe"

	"github.com/go-quickjs/go-quickjs/internal/heap"
)

// funcName is a function's name while it is no property of its own
// (funcData's propsMaterialized): its text, and the string value a read of
// the name gives, made at the first read (nameValue) and then where native
// code loads it from, as any property's value. The zero value is the empty
// name, its value not made.
type funcName struct {
	s string
	v Value
}

// nameOf is the funcName of s, its string value not made.
func nameOf(s string) funcName { return funcName{s: s} }

// made reports whether the name's string value has been made.
func (n *funcName) made() bool { return n.v.IsString() }

// text is the name.
func (n *funcName) text() string { return n.s }

// none reports whether the name is the empty one.
func (n *funcName) none() bool { return n.s == "" }

// nameValue is the name of o, a function of data fd, as a string value,
// made at the first ask and kept in the function -- and in its template,
// where it is the template's: a function made from it after has it from the
// start, and one made before takes it at its own first ask. The object and
// the template's record own the string, so each store of it is followed by
// its owner's barrier.
func (r *Runtime) nameValue(o Object, fd *funcData) Value {
	if fd.name.made() {
		return fd.name.v
	}
	if cl := fd.closure; cl != nil && cl.closureCode != nil {
		// The template's own name, by its text's address: a function named
		// after a computed key has another.
		t := &cl.closureCode.name
		if len(t.s) == len(fd.name.s) && unsafe.StringData(t.s) == unsafe.StringData(fd.name.s) {
			if !t.made() {
				t.v = Str(r.newString(t.s))
			}
			fd.name.v = t.v
			// What the functions of a template share is its record's.
			r.heap.TouchRecord(heap.RecordTemplate, cl.recordID)
			r.heap.ObjectBarrier(heap.Ref(o))
			return t.v
		}
	}
	fd.name.v = Str(r.newString(fd.name.s))
	r.heap.ObjectBarrier(heap.Ref(o))
	return fd.name.v
}

// ownNameAt is the read of a function's name or length that it answers
// itself, at a property read's site ic of cl's: the site is marked by its
// first name so read (siteOwnNames), which is a learning of cl's. It is
// false for any other key.
func (r *Runtime) ownNameAt(cl *closure, ic *propCache, o Object, key Atom) (Value, bool) {
	fd := r.objFn(o)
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
		return r.nameValue(o, fd), true
	}
	return Undefined, false
}

// funcLengthOf is o.length, o a function, where reading it runs nothing: up the
// chain, the length of the first function that has one, a data property of its table
// or what it answers itself while it has made it no property (getExoticNamed) --
// Function.prototype's, for a class whose length was deleted. Where no function up to
// there has one, past is the first object that is none, whose table is to be asked.
// An accessor's it leaves to a frame, with a past of 0.
func (r *Runtime) funcLengthOf(o Object) (v Value, past Object, ok bool) {
	for range maxChainDepth {
		if o == 0 {
			break
		}
		h := r.head(o)
		if headClass(h) != ClassFunction {
			return Undefined, o, false
		}
		fd, _ := r.refs.Payload(h).(*funcData)
		if fd == nil {
			break
		}
		if !fd.propsMaterialized {
			return Int(int(fd.length)), 0, true // none in its table (materializeFunctionProp)
		}
		s := r.headShape(h)
		if j := s.find(int(r.refs.PropsLen(h)), atomLength); j >= 0 {
			if s.keys[j].flags&(propAccessor|propPrivate|propDeleted|propUninit) != 0 {
				break
			}
			return r.headVal(h, j), 0, true
		}
		o = r.headProto(h, s)
	}
	return Undefined, 0, false
}
