package vm

import "github.com/go-quickjs/go-quickjs/internal/bytecode"

// leafKind is the leaf cl's register code is (bytecode.RegCode.Leaf), once
// the code is the closure's (regOf, regBindPlan), whose tables then have
// the code's names and cache sites; LeafNone before. A function's code is
// compiled at its first call, which is made with a frame.
func leafKind(cl *closure) bytecode.LeafKind {
	if c := cl.reg; c != nil {
		return c.rc.Leaf
	}
	return bytecode.LeafNone
}

// leafCall answers a call of a function whose body bytecode.LeafKind names,
// with o as its `this`, without a frame. It does so only where nothing the
// body does could call code or throw -- its reads are of plain data
// properties, of an array's dense elements and of an array's or a string's
// length, and its writes are the ones the sites' caches answer -- so that no
// stack trace, caller or interrupt could have seen the frame. For anything
// else it reports false, having changed nothing, and the body is run as
// usual. A body that only writes answers undefined.
func (r *Runtime) leafCall(cl *closure, o Object, args []Value) (Value, bool) {
	c := cl.reg
	if c == nil || r.checkDue(c) {
		return Undefined, false
	}
	switch c.rc.Leaf {
	case bytecode.LeafSetThis:
		return Undefined, r.leafStores(cl, o, args)
	case bytecode.LeafNone, bytecode.LeafForward, bytecode.LeafPure:
		// A construction is answered by leafForward, and a call of a pure
		// body by pureCall.
		return Undefined, false
	}
	if jitBuilt {
		cl.jitRanFrameless()
	}
	// get_prop of this, the body's first instruction.
	code := c.rc.Code
	site := code[0].C()
	if c.rc.Leaf == bytecode.LeafGetThis {
		return r.leafGet(cl, o, site, cl.names[c.siteName[site]])
	}
	v, ok := r.leafGet(cl, o, site, cl.names[c.siteName[site]])
	if !ok {
		return Undefined, false
	}
	switch c.rc.Leaf {
	case bytecode.LeafGetThisLength:
		if v.IsString() {
			return Int(r.strLen(v.String())), true
		}
		if v.IsObject() && r.objClass(v.Object()) == ClassArray {
			return Uint32(r.objArrayLen(v.Object())), true
		}
	case bytecode.LeafGetThisIndex:
		// As the interpreter's get_index reads an element first thing.
		key := Undefined
		if p := int(code[1].C()) - 2; p < len(args) {
			key = args[p]
		}
		if v.IsObject() && key.IsNumber() {
			a := v.Object()
			if i := uint32(key.Number()); float64(i) == key.Number() &&
				uint(i) < uint(len(r.objElems(a))) && r.objFlags(a)&objMappedArguments == 0 {
				if e := r.objElems(a)[i]; !isHole(e) {
					return e, true
				}
			}
		}
	}
	return Undefined, false
}

// leafGet is the read of o's property name by cl's site, if it is of plain data:
// plainOwn, written out here, and the site's cache where that has no answer.
func (r *Runtime) leafGet(cl *closure, o Object, site uint16, name Atom) (Value, bool) {
	h := r.head(o)
	if headClass(h) == ClassObject {
		if s := r.headShape(h); s != nil && s.index == nil {
			for i, p := range s.keys[:r.refs.PropsLen(h)] {
				if p.key != name {
					continue
				}
				if p.flags&(propAccessor|propPrivate|propDeleted) != 0 {
					break
				}
				return r.headVal(h, int32(i)), true
			}
		}
	}
	return r.leafGetCached(cl, o, site, name)
}

// leafGetCached is leafGet by the site's cache, out of line, for few reads come
// to it.
//
//go:noinline
func (r *Runtime) leafGetCached(cl *closure, o Object, site uint16, name Atom) (Value, bool) {
	learns := r.jitLearnsNow()
	v, ok := r.cachedData(&cl.ic[site], o, name)
	r.regFilled(cl, learns)
	return v, ok
}

// leafStores does the writes of a body LeafSetThis marks -- this.k = p, for
// parameters p, each a set_prop of register 1 from p's -- if the sites'
// caches answer every one of them, and reports whether it did. Each is then
// a write to a plain writable property o has, or the addition of one past a
// prototype chain that cannot intercept it: nothing is called, and nothing
// throws. Every write is checked before any is made, against the shape the
// ones before it leave o with.
func (r *Runtime) leafStores(cl *closure, o Object, args []Value) bool {
	c := cl.reg
	if c == nil {
		return false
	}
	code := c.rc.Code
	s := r.objShape(o)
	for i := 0; i < len(code) && code[i].Op() == bytecode.RSetProp; i++ {
		e := &cl.ic[code[i].C()]
		// An entry for a setter calls it, which is no write of a leaf's.
		if e.shape != s || s == nil || e.getter {
			return false
		}
		if e.next != nil {
			if !r.cacheAdds(e, o) {
				return false
			}
			s = e.next
		}
	}
	if jitBuilt {
		cl.jitRanFrameless()
	}
	for i := 0; i < len(code) && code[i].Op() == bytecode.RSetProp; i++ {
		w := code[i]
		e := &cl.ic[w.C()]
		v := Undefined
		if p := int(w.B()) - 2; p < len(args) {
			v = args[p]
		}
		if verifyShapes {
			r.verifyStoreCache(e, o, cl.names[c.siteName[w.C()]])
		}
		if e.next == nil {
			r.storeProp(o, e.idx, v)
		} else {
			r.objAppendTransition(o, v, e.next)
		}
	}
	return true
}

// leafForwardTo is the method that a constructor LeafForward marks, whose
// body is this.k.apply(this, arguments), would call of o, for leafForward to
// call it: where this.k and its apply are plain data properties the sites'
// caches answer, apply the built-in one, and k a function. It is undefined
// for anything else, nothing having been done, and the body is run as usual.
func (r *Runtime) leafForwardTo(cl *closure, o Object) Value {
	c := cl.reg
	if c == nil || c.rc.Leaf != bytecode.LeafForward {
		return Undefined
	}
	code := c.rc.Code
	site := code[0].C()
	key := cl.names[c.siteName[site]]
	m, ok := r.plainOwn(o, key)
	// Neither read forgets an entry (dictRead), so neither learns: o is
	// the object the construction has just made, read here first, and an
	// entry naming its prototype was made for another object on it, so
	// that o does not keep its prototype in its table; m is a function,
	// which neither is a dictionary object nor keeps its prototype so.
	if !ok {
		m, ok = r.cachedData(r.fwdCache(cl, int(site), o, key), o, key)
	}
	if !ok || !r.isCallable(m) {
		return Undefined
	}
	site = code[1].C()
	if ap, ok := r.cachedData(&cl.ic[site], m.Object(), cl.names[c.siteName[site]]); !ok || !ap.IsObject() || ap.Object() != r.applyFn {
		return Undefined
	}
	if jitBuilt {
		cl.jitRanFrameless()
	}
	if r.frameDepth >= r.maxFrames {
		// run throws the RangeError.
		return Undefined
	}
	return m
}

// leafForward constructs o with cl, whose body calls m so (leafForwardTo), by
// calling m itself. The constructor's frame is pushed as it would stand at its
// apply, though the body is not run in it, and apply's as regApplyArgs pushes
// it, so that a stack trace, f.caller and f.arguments find what they would
// have.
func (r *Runtime) leafForward(cl *closure, m Value, callee, o Object, args []Value, newTarget Value) error {
	f := r.pushFrame()
	f.cl = cl
	f.locals = nil
	f.base = r.stackTop
	// The saved pc is past the instruction a frame is at: apply_args, the
	// body's fourth.
	f.pc = 4
	f.regKind = 0
	f.this = Obj(o)
	f.thisRef = nil
	f.newTarget = newTarget
	f.callee = callee
	f.args = args
	f.paramsOnly = false
	f.openUpvalues = f.openUpvalues[:0]
	f.evalVars = 0
	f.withScopes = nil
	f.handlers = f.handlers[:0]
	f.native = ""
	f.savedSP = 0
	// What the method returns, the body drops.
	_, err := r.applyCall(m, Obj(o), args)
	r.frameDepth--
	return err
}
