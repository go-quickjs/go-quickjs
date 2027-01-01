package vm

import (
	"slices"
	"strconv"
	"unsafe"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
	"github.com/go-quickjs/go-quickjs/internal/heap"
)

// sharedFunc is what the functions of a template share of what they have on
// Go's heap, in the template's realm: their data, their closure -- a template
// has one, for however many functions -- and an arrow's extra. The slot of the
// engine heap's table that names it is the template's, whose record frees it,
// and each of the functions has the slot's address as its payload's and the
// record's number (heap.FunctionHeader).
//
// Of a function's own are its captures and an arrow's this, which lie in the
// object. So no two functions are told apart by their data or their closure:
// a function is its Object.
type sharedFunc struct {
	fd    funcData
	cl    closure
	extra funcExtra
	slot  *heap.ExternSlot
}

// ownFunc is what a function has on Go's heap for itself.
type ownFunc struct {
	fd    funcData
	extra funcExtra
}

// sharedFuncOf is what the functions of tmpl made in the current realm share,
// or nil where they share nothing: another realm's template, and a function
// with typed code, which is linked to its own captures.
func (r *Runtime) sharedFuncOf(tmpl *closure) *sharedFunc {
	if s := tmpl.closureCode.sharedFn; s != nil && s.cl.realm == r.Realm {
		return s
	}
	return r.shareFunc(tmpl)
}

//go:noinline
func (r *Runtime) shareFunc(tmpl *closure) *sharedFunc {
	cc, fn := tmpl.closureCode, tmpl.fn
	if cc.recordDead {
		cc.forgetCaches() // where it is given no record below, too
	}
	if cc.sharedFn != nil || fn.HasRegTyped() || r.registerTemplateClosure(tmpl) == 0 {
		return nil
	}
	s := &sharedFunc{cl: closure{fn: fn, closureCode: cc, realm: r.Realm}}
	s.fd.begin(tmpl, &s.cl, &s.extra)
	s.fd.shared = true
	s.slot = r.heap.ShareExtern(&s.fd, payloadSize(&s.fd))
	cc.sharedFn = s
	return s
}

// begin has fd, zeroed, be the data of a function of tmpl's as it is made, of
// closure cl and, for an arrow, of extra x. It is written in place: returned,
// its fields were read back two at a time before they had left the CPU's store
// buffer one by one, which waits.
func (fd *funcData) begin(tmpl, cl *closure, x *funcExtra) {
	fn := tmpl.fn
	fd.closure = cl
	fd.name = tmpl.closureCode.name
	fd.length = int32(fn.Length)
	fd.ctorKind = ctorKindOf(fn)
	fd.protoPending = fd.ctorKind != ctorNone && fn.Kind == bytecode.KindNormal
	if fn.Kind == bytecode.KindArrow {
		fd.arrow, fd.extra = true, x
		x.thisAt = heap.ArrowThisAt(len(fn.Upvalues))
	}
}

// makesOwn reports whether f gives a function of code fn that it makes what
// other functions of its template have not: the scopes of a with statement or
// of an eval's variables, or, to an arrow, a derived constructor's binding of
// this, new.target, or the part of its maker's class. A class's constructor has
// a home object from the start.
func (r *Runtime) makesOwn(f *frame, fn *bytecode.Function) bool {
	if f.withScopes != nil || f.evalVars != 0 || isClassConstructorKind(fn.Kind) {
		return true
	}
	if fn.Kind != bytecode.KindArrow {
		return false
	}
	if f.thisRef != nil || fn.UsesNewTarget && !f.newTarget.IsUndefined() {
		return true
	}
	if f.callee == 0 {
		return false
	}
	// The class's part is for super, which the arrow's own code says it reads,
	// and what a debugger has it run may.
	outer := r.objFn(f.callee)
	return outer != nil && outer.cls != nil && (fn.ReadsMaker || r.debug != nil)
}

// newFunction creates a function of the template tmpl, made by f, with room for
// its captures, none yet: its data, and where its captures go. finishClosure
// ends it.
func (r *Runtime) newFunction(f *frame, tmpl *closure) (Object, *funcData, []upvalue) {
	fn := tmpl.fn
	proto, arrow := r.funcProtoFor(fn), fn.Kind == bytecode.KindArrow
	s := r.sharedFuncOf(tmpl)
	if s == nil || r.makesOwn(f, fn) {
		return r.newOwnFunction(f, tmpl, s, proto)
	}
	sid := r.layoutNumber(r.rootFor(ClassFunction, proto))
	ref, err := r.heap.AllocClosure(sid, uint16(objExtensible|objHasExt|objHasData), len(fn.Upvalues), arrow,
		r.Realm.recordID, tmpl.closureCode.recordID, s.slot)
	if err != nil {
		return 0, &s.fd, make([]upvalue, len(fn.Upvalues))
	}
	o := Object(ref)
	r.setSome(tmpl.closureCode, o)
	return o, &s.fd, r.captures(o)
}

// sharedFunctions fills refs with functions of tmpl that nothing but what they
// capture, none yet, tells apart, all of one layout looked up once. It is false,
// and makes none, where each has something of its own from the start, a layout
// included, or the heap has no room.
func (r *Runtime) sharedFunctions(tmpl *closure, refs []uint32) bool {
	fn := tmpl.fn
	s := r.sharedFuncOf(tmpl)
	if s == nil || len(refs) == 0 || isClassConstructorKind(fn.Kind) || r.instanceProtoFor(fn) != 0 {
		return false
	}
	root := sharedLayout(r.rootFor(ClassFunction, r.funcProtoFor(fn)))
	if root == nil {
		return false
	}
	sid := r.layoutNumber(root)
	for i := range refs {
		ref, err := r.heap.AllocClosure(sid, uint16(objExtensible|objHasExt|objHasData), len(fn.Upvalues), fn.Kind == bytecode.KindArrow,
			r.Realm.recordID, tmpl.closureCode.recordID, s.slot)
		if err != nil {
			return false
		}
		refs[i] = uint32(ref)
	}
	tmpl.closureMade()
	tmpl.closureMade()
	return true
}

// runsSome keeps the function that f runs as the one of its template that the
// JIT asks of (someFn): called where f's code may be compiled, or compiled again.
func (r *Runtime) runsSome(f *frame) {
	if cl := f.cl; f.callee != 0 && cl.upvalues == nil && cl.closureCode != nil {
		r.setSome(cl.closureCode, f.callee)
	}
}

// setSome keeps o, which was just made or is called, as a function of the
// template cc (someFn).
func (r *Runtime) setSome(cc *closureCode, o Object) {
	if !jitBuilt || cc.someFn == o {
		return
	}
	cc.someFn = o
	if !cc.someFnListed {
		cc.someFnListed = true
		r.someFns = append(r.someFns, cc)
		r.heap.NamesWeakly(heap.RecordTemplate, cc.recordID)
	}
}

// sweepSomeFns forgets the functions of someFns that died.
func (r *Runtime) sweepSomeFns(isLive func(heap.Ref) bool) {
	for i, cc := range r.someFns {
		if cc.someFnListed = false; cc.someFn != 0 && !isLive(heap.Ref(cc.someFn)) {
			cc.someFn = 0
		}
		r.someFns[i] = nil
	}
	r.someFns = r.someFns[:0]
}

// someCaptures are the captured bindings' cells of a function of closure cl, as
// good a guess as any at what those of the function that runs hold: its own
// where cl is one function's, else those of the function of its template that
// ran last where it might be compiled (runsSome), or was made last, or none.
// What is compiled of a guess is checked as it runs; of a function known,
// jitCaptures answers.
func (r *Runtime) someCaptures(cl *closure) []upvalue {
	if cl == nil || cl.upvalues != nil || cl.closureCode == nil {
		if cl == nil {
			return nil
		}
		return cl.upvalues
	}
	caps := r.captures(cl.closureCode.someFn)
	return caps[:min(len(caps), len(cl.fn.Upvalues))]
}

// jitCaptures are the captured bindings' cells of the function callee, or, of
// 0, of some function of closure cl (someCaptures).
func (r *Runtime) jitCaptures(cl *closure, callee Object) []upvalue {
	if callee == 0 || cl == nil || cl.upvalues != nil {
		return r.someCaptures(cl)
	}
	caps := r.captures(callee)
	return caps[:min(len(caps), len(cl.fn.Upvalues))]
}

// jitApart reports whether the functions of closure cl may capture different
// bindings, so that what the JIT asks of one is not what it asks of another:
// more than one was made, sharing the closure, and they capture something.
func jitApart(cl *closure) bool {
	return cl != nil && cl.upvalues == nil && cl.closureCode != nil && len(cl.fn.Upvalues) != 0 && cl.made.Load() >= 2
}

// newOwnFunction is newFunction's of a function with data of its own, its
// closure that of s, what its template's functions share, or its own too where
// that is nil.
func (r *Runtime) newOwnFunction(f *frame, tmpl *closure, s *sharedFunc, proto Object) (Object, *funcData, []upvalue) {
	fn := tmpl.fn
	own := &ownFunc{}
	fd := &own.fd
	var cl *closure
	if s != nil {
		cl = &s.cl
	} else {
		cl = &closure{fn: fn, closureCode: tmpl.closureCode, realm: r.Realm}
	}
	fd.begin(tmpl, cl, &own.extra)
	// A function created inside a `with` body keeps the objects: the names
	// in its own body resolve against them too, and the frame that pushed
	// them is gone by the time it runs. What a direct eval declared in the
	// enclosing function travels the same way.
	if f.withScopes != nil || f.evalVars != 0 {
		fd.extra = &own.extra
		fd.extra.rare = f.captureScopes()
	}
	if fd.arrow {
		fd.extra.lexThisRef = f.thisRef
		if t := f.thisRef; t != nil && !t.init && !t.listed {
			t.arrows = true
			r.listUnboundThis(t)
		}
		if fn.UsesNewTarget {
			fd.extra.setNewTarget(f.newTarget)
		}
		if f.callee != 0 {
			if outer := r.objFn(f.callee); outer != nil {
				// super resolves against the enclosing method's home object,
				// and super() calls its constructor's parent: the arrow shares
				// the part that says them (funcData's classPart).
				fd.cls = outer.cls
			}
		}
	}
	room := uint8(0)
	if isClassConstructorKind(fn.Kind) {
		// A class has its prototype from the start, and may have static
		// members: as many as a first store of its own would have room for.
		room = 4
	}
	o, caps := r.newScriptFuncObjectInParts(proto, ClassFunction, len(fn.Upvalues), fd.arrow, room, fd)
	if o != 0 {
		r.heap.FunctionHeader(heap.Ref(o)).Template = tmpl.closureCode.recordID
		r.setSome(tmpl.closureCode, o)
	}
	return o, fd, caps
}

// takeCaptures gives the closure cl of o, a function with one of its own that is being
// linked to its typed code, the numbers of what the function captures (asmLink). Until
// then it has none, as the closure that a template's functions share has none: who asks
// does so of the function (jitCaptures). It has numbers and not a slice into the
// function's object, for Go's collector may come to a closure that is dead when the
// object's memory is Go's own (package addrwait).
//
// The numbers stay right. A function's captures are written only as it is made, or, in one
// that native code takes from a pool (jitFillClosures), before anything can call it, and it
// is linked for a call. What is captured is a cell, which does not move: an eval, a
// debugger or a frame that ends writes the cell. The object has them still, for the heap's
// collector and for the code.
func (r *Runtime) takeCaptures(o Object, cl *closure, caps []upvalue) {
	if r.heap.Checked() && slices.Contains(caps, 0) {
		panic("vm: a function is linked before its captures are written")
	}
	cl.upvalues = append([]upvalue{}, caps...)
	r.heap.ObjectBarrier(heap.Ref(o))
	r.payloadResized(o, r.objFn(o))
}

// captureBytes is what cl, or nil, has for its captures beside the function's object.
func (cl *closure) captureBytes() uint64 {
	if cl == nil {
		return 0
	}
	return uint64(cap(cl.upvalues)) * uint64(unsafe.Sizeof(upvalue(0)))
}

// setHome makes home the home object of the function o, where something may ask
// for it: a super reference in its code or in an arrow's in it
// (bytecode.Function's FrameCallee), a direct eval, of strict code too, or a
// debugger. Each method of a literal is given one, and few ask.
func (r *Runtime) setHome(o, home Object) {
	fd := r.objFn(o)
	if fd == nil {
		return
	}
	if fd.shared && r.debug == nil {
		if fn := fd.closure.fn; !fn.FrameCallee && len(fn.EvalScopes) == 0 {
			return
		}
	}
	r.ownFn(o).setHomeObject(home)
	r.heap.ObjectBarrier(heap.Ref(o))
}

// verifyShared panics where a function has written what others share, at each
// collection of a heap that checks itself, but minor ones that checksAll leaves
// out.
func (r *Runtime) verifyShared() {
	r.sharedChecked++
	if why := r.sharedFault(); why != "" {
		panic("vm: " + why)
	}
}

// sharedFault says which template's functions share data that is not what a
// function of the template has as it is made, or is "" for none.
func (r *Runtime) sharedFault() string {
	want, extra := new(funcData), new(funcExtra)
	for _, tmpl := range r.templateTable {
		if tmpl == nil || tmpl.closureCode == nil || tmpl.closureCode.sharedFn == nil {
			continue
		}
		s := tmpl.closureCode.sharedFn
		fd := &s.fd
		*want, *extra = funcData{}, funcExtra{}
		want.begin(tmpl, &s.cl, extra)
		what := ""
		switch {
		case !fd.shared || fd.closure != &s.cl || s.cl.fn != tmpl.fn || s.cl.closureCode != tmpl.closureCode || s.cl.upvalues != nil:
			what = "closure"
		case fd.name.s != want.name.s || fd.name.made() && fd.name.v != tmpl.closureCode.name.v:
			what = "name"
		case fd.length != want.length || fd.propsMaterialized || fd.callerMade:
			what = "properties"
		case fd.ctorKind != want.ctorKind || fd.protoPending != want.protoPending || fd.ctorRoot != nil:
			what = "part as a constructor"
		case fd.cls != nil:
			what = "part of a class"
		case fd.native != nil || fd.realm != nil || fd.bound || fd.mathOp|fd.elemOp|fd.iterNext|fd.callOp != 0:
			what = "part of a built-in"
		case fd.arrow != want.arrow || (fd.extra != nil) != (want.extra != nil):
			what = "surroundings"
		case fd.extra != nil && (fd.extra != &s.extra || s.extra != *want.extra):
			what = "surroundings"
		}
		if what != "" {
			return "the functions of " + strconv.Quote(tmpl.fn.Name) + " share a " + what + " that one of them wrote"
		}
	}
	return ""
}

// ownFn is the data of the function o for what writes it: o's own, a copy of
// what it shared until now, or nil where o is no function. What had o's data
// before has the shared one, which stays as it is: it reads it no more for what
// a function may have of its own.
func (r *Runtime) ownFn(o Object) *funcData {
	fd := r.objFn(o)
	if fd == nil || !fd.shared {
		return fd
	}
	own := &ownFunc{fd: *fd}
	own.fd.shared = false
	if fd.extra != nil {
		own.extra = *fd.extra
		own.fd.extra = &own.extra
	}
	r.objSetData(o, &own.fd)
	return &own.fd
}
