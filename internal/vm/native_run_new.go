//go:build amd64 || arm64

package vm

import (
	"unsafe"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
)

// native_run.go's, from the native dispatcher's constructions on, in a file
// of its own after the layout lock's pad CN (native_run_n_layoutpad.go), so
// that what the JIT's hooks add before it in native_run_builtin.go moves
// none of it (docs/optimizing.md, "The layout lock").

// nativeNew is new_w's object, made for the native handler through callH
// with no exit, as closure_w's calls nativeClosure: the construction's
// with the constructor its site's cache holds (regCallConstruct), which
// the handler has checked is R[A], made as regCtorThis makes it and put
// in R[A+1], the frame's this -- none, undefined, for a derived class's
// of a built-in (regCallCache's unmade). It reports 1 for the handler to
// enter the constructor with it; 3 where the handler may first make the stores of
// the constructor's initializer plan, or of its forwarder's method's
// (regCode's initPlan, fwdKind), itself, without a frame -- the JIT not
// running, whose frames have feedback to give, and
// the frames the body would have had within the limit, so that its
// RangeError is the frame's -- and enter it where they do not all
// validate; 2 where the constructor is a body that only stores its
// parameters in this, which leafCall has done, R[B] the object; and 0
// where the construction is Go's (rsNewW): a prototype that is no data
// property holding an object, a root whose room is not settled, a leaf
// body leafCall does not answer. It throws nothing and runs no code, and
// reads of the top frame its closure alone, the context's: a frame Go has
// not made stays Go's to make (nativeMake), the constructor's frame,
// written whole, above it.
//
//go:nocheckptr
func nativeNew(regs *[1 << 16]Value, w bytecode.RInstr, pc int, ctx *nativeCtx) int {
	r := ctx.st.r
	at := (*closure)(nativePtr(&ctx.cl)).closureCode
	e := &at.regCalls[w.C()]
	o := e.callee
	fd := r.objFn(o)
	a := int(w.A())
	if e.unmade {
		// A derived class's of a built-in, which makes the object: the
		// frame has none, as constructUnmade runs it.
		regs[a+1] = Undefined
		ctx.thisRef = r.regThisBinding(e.rc, Undefined)
		ctx.scratch[sThisRef] = uint64(uintptr(unsafe.Pointer(ctx.thisRef)))
		return 1
	}
	obj := r.regCtorThis(at, e, fd)
	if obj == 0 {
		return 0
	}
	regs[a+1] = Obj(obj)
	ctx.scratch[sThisRef] = 0
	if fd.ctorKind == ctorDerived {
		// A derived class's frame, with its this binding, which the
		// handler gives the frame, holding the object until super()
		// binds it, as regRunFD makes one.
		ctx.thisRef = r.regThisBinding(e.rc, Obj(obj))
		ctx.scratch[sThisRef] = uint64(uintptr(unsafe.Pointer(ctx.thisRef)))
		return 1
	}
	if c := e.rc; (len(c.initPlan) > 0 && r.frameDepth < r.maxFrames || c.fwdKind != 0 && r.frameDepth+1 < r.maxFrames) &&
		!r.jitOn() {
		if cf := e.ctor; cf != nil && cf.initN == 0 && cf.enterDirect == 0 {
			if cf.initTries == 0 {
				cf.initTries = 1
			} else {
				cf.initTries = 2
				if len(c.initPlan) > 0 {
					r.cacheNativeCtorInit(at, e)
				} else if c.fwdKind == fwdApply {
					r.cacheNativeForwardInit(at, e)
				}
				if cf.initN == 0 {
					cf.enterDirect = r.ctorDirect(e.rc)
				}
			}
		}
		if c.fwdKind != 0 {
			// The handler reads the method of obj's shape at the
			// forwarder's site, or in its table where the site has given
			// up, which leafForward would have filled (fwdCache).
			site := int(c.fwdSites & 0xffff)
			r.fwdCache(e.cl, site, obj, e.cl.names[c.siteName[site]])
		}
		return 3
	}
	if leaf := leafKind(e.cl); leaf != bytecode.LeafNone && leaf != bytecode.LeafPure && leaf != bytecode.LeafForward {
		if _, done := r.leafCall(e.cl, obj, regs[a+2:a+2+int(w.X())]); !done {
			return 0
		}
		if leaf == bytecode.LeafSetThis && e.ctor != nil && e.ctor.initN == 0 {
			r.cacheNativeCtorInit(at, e)
		}
		regs[w.B()] = Obj(obj)
		return 2
	}
	if cf := e.ctor; cf != nil && cf.initN == 0 && cf.enterDirect == 0 && e.rc != nil {
		if cf.initTries == 0 {
			cf.initTries = 1
		} else {
			cf.initTries = 2
			if len(e.rc.initPlan) > 0 {
				r.cacheNativeCtorInit(at, e)
			} else if e.rc.fwdKind == fwdApply {
				r.cacheNativeForwardInit(at, e)
			}
			if cf.initN == 0 {
				cf.enterDirect = r.ctorDirect(e.rc)
			}
		}
	}
	return 1
}

// ctorDirect is what a constructor's ctorFast says of new_w's handler making
// its object itself (enterDirect): 2 where the handler then tries the native
// initializer, as nativeNew's 3 has it, and 1 where it enters the frame.
func (r *Runtime) ctorDirect(c *regCode) uint8 {
	if c != nil && (len(c.initPlan) > 0 || c.fwdKind != 0) && !r.jitOn() {
		return 2
	}
	return 1
}

// cacheNativeCtorPlan populates cf's final shape, arg mapping, zeroMask, and
// prototype-chain guard from an initializer closure cl whose regCode.initPlan
// stores <= 8 inline properties from cf.root.
func (r *Runtime) cacheNativeCtorPlan(cf *ctorFast, cl *closure) bool {
	if cf == nil || cf.root == nil || cl == nil || cl.reg == nil || cl.ic == nil {
		return false
	}
	plan := cl.reg.initPlan
	if len(plan) == 0 || len(plan) > 8 || len(plan) > int(cf.room) {
		return false
	}
	s := cf.root
	var p1, p2 Object
	var s1, s2 *shape
	var argIdx uint64
	var zeroMask uint8
	for i, w := range plan {
		site := int(w >> 16)
		p := int((w >> 1) & 0x7fff)
		if site >= len(cl.ic) || p > 255 {
			return false
		}
		ic := &cl.ic[site]
		if ic.shape != s || ic.next == nil || ic.getter || ic.cell != nil || ic.next.recordID == 0 || int(ic.next.n) != i+1 {
			return false
		}
		if i == 0 {
			p1, s1, p2, s2 = ic.p1, ic.s1, ic.p2, ic.s2
		} else if ic.p1 != p1 || ic.s1 != s1 || ic.p2 != p2 || ic.s2 != s2 {
			return false
		}
		argIdx |= uint64(p) << (8 * uint(i))
		if w&1 != 0 {
			zeroMask |= 1 << uint(i)
		}
		s = ic.next
	}
	if s.recordID == 0 || int(s.n) != len(plan) {
		return false
	}
	if (p1 != 0 && (s1 == nil || s1.recordID == 0)) || (p2 != 0 && (s2 == nil || s2.recordID == 0)) {
		return false
	}
	cf.final = remember(s)
	cf.p1 = p1
	if s1 != nil {
		cf.s1 = remember(s1)
	}
	cf.p2 = p2
	if s2 != nil {
		cf.s2 = remember(s2)
	}
	cf.argIdx = argIdx
	cf.zeroMask = zeroMask
	cf.initN = uint8(len(plan))
	return true
}

// cacheNativeCtorInit caches a direct constructor's initPlan (or pure RSetProp
// LeafSetThis body) on e.ctor so RNewW can bump-allocate and populate the
// instance in native code.
func (r *Runtime) cacheNativeCtorInit(at *closureCode, e *regCallCache) {
	if !at.regCallsYoung {
		r.regCallsHold(at)
	}
	cf := e.ctor
	if cf == nil || cf.root == nil {
		return
	}
	if e.cl.reg != nil && len(e.cl.reg.initPlan) > 0 {
		r.cacheNativeCtorPlan(cf, e.cl)
		return
	}
	c := e.cl.reg
	if c == nil {
		return
	}
	code := c.rc.Code
	s := cf.root
	var p1, p2 Object
	var s1, s2 *shape
	var argIdx uint64
	n := 0
	for i := 0; i < len(code) && code[i].Op() == bytecode.RSetProp; i++ {
		if i >= 8 {
			return
		}
		w := code[i]
		p := int(w.B()) - 2
		if p < 0 || p > 255 {
			return
		}
		ic := &e.cl.ic[w.C()]
		if ic.shape != s || ic.next == nil || ic.getter || ic.cell != nil || ic.next.recordID == 0 || int(ic.next.n) != i+1 {
			return
		}
		if i == 0 {
			p1, s1, p2, s2 = ic.p1, ic.s1, ic.p2, ic.s2
		} else if ic.p1 != p1 || ic.s1 != s1 || ic.p2 != p2 || ic.s2 != s2 {
			return
		}
		argIdx |= uint64(p) << (8 * uint(i))
		s = ic.next
		n++
	}
	if n == 0 || n > int(cf.room) || s.recordID == 0 || int(s.n) != n {
		return
	}
	if (p1 != 0 && (s1 == nil || s1.recordID == 0)) || (p2 != 0 && (s2 == nil || s2.recordID == 0)) {
		return
	}
	cf.final = remember(s)
	cf.p1 = p1
	if s1 != nil {
		cf.s1 = remember(s1)
	}
	cf.p2 = p2
	if s2 != nil {
		cf.s2 = remember(s2)
	}
	cf.argIdx = argIdx
	cf.zeroMask = 0
	cf.initN = uint8(n)
}

// cacheNativeForwardInit inspects a fwdApply constructor (such as Class.create's
// `this.initialize.apply(this, arguments)`) and, when proto's method is a plain
// closure of this realm with a warmed initPlan and Function.prototype.apply is
// intact, caches the forwarded initializer plan on e.ctor so RNewW can
// bump-allocate and populate the instance without entering either frame.
func (r *Runtime) cacheNativeForwardInit(at *closureCode, e *regCallCache) {
	if !at.regCallsYoung {
		r.regCallsHold(at)
	}
	cf := e.ctor
	if cf == nil || cf.root == nil || cf.proto == 0 || e.rc == nil || e.rc.fwdKind != fwdApply {
		return
	}
	methodSite := int(e.rc.fwdSites & 0xffff)
	fnSite := int(e.rc.fwdSites >> 16)
	if methodSite >= len(e.rc.siteName) || fnSite >= len(e.rc.siteName) {
		return
	}
	methodAtom := e.cl.names[e.rc.siteName[methodSite]]
	fnAtom := e.cl.names[e.rc.siteName[fnSite]]
	// Look up methodAtom as an own plain data property on cf.proto.
	protoSh := r.objShape(cf.proto)
	if protoSh == nil || protoSh.loose || protoSh.recordID == 0 {
		return
	}
	mIdx := r.objFindOwn(cf.proto, methodAtom)
	if mIdx < 0 || protoSh.keys[mIdx].flags&(propAccessor|propPrivate|propDeleted|propUninit) != 0 {
		return
	}
	mVal := r.objValAt(cf.proto, int(mIdx))
	if !mVal.IsObject() {
		return
	}
	initFn := mVal.Object()
	fd := r.objFn(initFn)
	if fd == nil || fd.closure == nil || fd.bound || fd.arrow || fd.extra != nil || fd.closure.realm != r.Realm {
		return
	}
	initCl := fd.closure
	if initCl.reg == nil || len(initCl.reg.initPlan) == 0 || initCl.reg.args || initCl.reg.newTarget {
		return
	}
	// Verify initFn has no own fnAtom and inherits intrinsic apply from Function.prototype.
	initFnSh := r.objShape(initFn)
	if initFnSh == nil || initFnSh.loose || initFnSh.recordID == 0 || initFnSh.proto != r.proto.function ||
		r.objFindOwn(initFn, fnAtom) >= 0 {
		return
	}
	fnProto := r.proto.function
	fnProtoSh := r.objShape(fnProto)
	if fnProtoSh == nil || fnProtoSh.loose || fnProtoSh.recordID == 0 {
		return
	}
	aIdx := r.objFindOwn(fnProto, fnAtom)
	if aIdx < 0 || fnProtoSh.keys[aIdx].flags&(propAccessor|propPrivate|propDeleted|propUninit) != 0 {
		return
	}
	aVal := r.objValAt(fnProto, int(aIdx))
	if !aVal.IsObject() || aVal.Object() != r.applyFn {
		return
	}
	if !r.cacheNativeCtorPlan(cf, initCl) {
		return
	}
	// Ensure cf.p1 covers cf.proto so leafInit validates cf.proto's shape!
	if cf.p1 == 0 {
		cf.p1 = cf.proto
		cf.s1 = remember(protoSh)
	} else if cf.p1 != cf.proto {
		cf.initN = 0
		return
	}
	cf.initFn = initFn
	cf.initFnShape = remember(initFnSh)
	cf.initCC = initCl.closureCode
	cf.fnProto = fnProto
	cf.fnProtoShape = remember(fnProtoSh)
	cf.applyFn = r.applyFn
	cf.initMethodIdx = int32(mIdx)
	cf.applyIdx = int32(aIdx)
}

// nativeSuper is super_call's and super_forward's entry of the parent
// constructor, made for the native handler through callH with no exit:
// in a derived class's constructor's own frame whose this super() has
// not bound yet, of a class with no fields of its own, the parent its
// constructor's prototype, a constructor the handler enters as a register
// frame (regCtorEntered), its window made at the stack's top -- the
// parent, the frame's this and the arguments, the registers' from C or
// the frame's own -- with its this binding where it is a derived class's,
// and its new.target the frame's, as superCall makes the call. The this of
// a frame no object was made for (constructUnmade) is made here, as
// superConstruct has constructWithTarget make it, for a base parent
// (targetThis); a derived parent's frame is given none either. It reports
// 1 for the handler to enter it, the context's super the entry, and 0
// where super() is Go's (rhSuperCall). It throws nothing and runs no
// code.
//
//go:nocheckptr
func nativeSuper(regs *[1 << 16]Value, w bytecode.RInstr, pc int, ctx *nativeCtx) int {
	if ctx.framed < ctx.depth {
		ctx.st.r.nativeMakeTop(ctx)
	}
	f := (*frame)(nativePtr(&ctx.nf))
	r := ctx.st.r
	if f.cl.fn.Kind != bytecode.KindDerivedConstructor || f.thisRef == nil || f.thisRef.init ||
		f.callee == 0 || !f.newTarget.IsObject() {
		return 0
	}
	parent := r.parentConstructorOf(f)
	if parent == 0 {
		return 0
	}
	pfd := r.objFn(parent)
	if pfd == nil {
		return 0
	}
	cl, rc, ok := r.regCtorEntered(parent, pfd)
	if !ok {
		return 0
	}
	var args []Value
	if w.Op() == bytecode.RSuperForward {
		args = f.args
	} else {
		lo := int(w.C())
		args = regs[lo : lo+int(w.B()) : lo+int(w.B())]
	}
	// Past the frame record's four registers (nativeRecord).
	wb := r.stackTop + bytecode.RFrameRecRegs
	if end := wb + 2 + len(args); end > r.stackEnd && !r.growStack(end) {
		return 0
	}
	if f.thisRef.value.IsObject() {
		// The object made for the frame, which this super() takes: one
		// after it, should it throw, makes its own (regCatch). An arrow of
		// the constructor's may call super() while the parent runs, and is
		// to find it taken: taken now, unless the handler is to leave the
		// call to Go, for a parent whose calls go to the JIT. Where it
		// leaves one for another reason, superConstruct makes an object.
		if !(*regCode)(nativePtr(&ctx.rc)).cellThis {
			if cl.jitEnters {
				return 0
			}
			f.this, f.thisRef.value = f.thisRef.value, Undefined
		}
	} else {
		// No object yet, nor one a super() before this one, which threw,
		// made or took: that was its own.
		this := Undefined
		if pfd.ctorKind != ctorDerived {
			nt := f.newTarget.Object()
			p := r.objGetOwnVisible(nt, atomPrototype)
			if r.objClass(nt) != ClassFunction || !p.ok() || p.flags()&propAccessor != 0 || !p.value().IsObject() {
				return 0
			}
			obj := targetThis(r, parent, pfd, nt, p.value().Object())
			if obj == 0 {
				return 0
			}
			this = Obj(obj)
		}
		f.this = this
	}
	regNextFrameClear(r)
	win := r.nativeWindow(wb, len(args))
	win[0], win[1] = Obj(parent), f.this
	copy(win[2:], args)
	ctx.scratch[sThisRef] = 0
	if pfd.ctorKind == ctorDerived {
		ctx.thisRef = r.regThisBinding(rc, f.this)
		ctx.scratch[sThisRef] = uint64(uintptr(unsafe.Pointer(ctx.thisRef)))
	}
	ctx.super = regCallCache{callee: parent, cl: cl, rc: rc, kind: regCallEnter}
	ctx.scratch[sE] = uint64(uintptr(unsafe.Pointer(&ctx.super)))
	ctx.scratch[sWin] = uint64(uintptr(unsafe.Pointer(&win[0])))
	ctx.scratch[sArgc] = uint64(len(args))
	ctx.scratch[sNewTgt] = uint64(f.newTarget)
	return 1
}
