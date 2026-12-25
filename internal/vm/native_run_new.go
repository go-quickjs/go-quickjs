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
// in R[A+1], the frame's this. It reports 1 for the handler to enter the
// constructor with it; 3 where the handler may first make the stores of
// the constructor's initializer plan, or of its forwarder's method's
// (regCode's initPlan, fwdKind), itself, without a frame -- the JIT not
// running, whose frames have feedback to give, an interrupt not due, and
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
	e := &(*closure)(nativePtr(&ctx.cl)).regCalls[w.C()]
	o := e.callee
	fd := o.fn()
	obj := r.regCtorThis(e, fd)
	if obj == nil {
		return 0
	}
	a := int(w.A())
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
		r.interruptCounter > 1 && !r.jitOn() {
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
		regs[w.B()] = Obj(obj)
		return 2
	}
	return 1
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
		f.callee == nil || !f.newTarget.IsObject() {
		return 0
	}
	fd := f.callee.fn()
	if fd == nil || fd.fieldInit() != nil {
		return 0
	}
	if c := fd.superCtor(); c != nil && c != f.callee {
		if cfd := c.fn(); cfd == nil || cfd.fieldInit() != nil {
			return 0
		}
	}
	parent := r.parentConstructorOf(f)
	if parent == nil {
		return 0
	}
	pfd := parent.fn()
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
	// Past the frame record's two registers (nativeRecord).
	wb := r.stackTop + bytecode.RFrameRecRegs
	if wb+2+len(args) > len(r.stack) {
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
			p := nt.getOwnVisible(atomPrototype)
			if nt.class != ClassFunction || !p.ok() || p.flags()&propAccessor != 0 || !p.value().IsObject() {
				return 0
			}
			obj := targetThis(r, parent, pfd, nt, p.value().Object())
			if obj == nil {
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
	ctx.scratch[sNewTgt] = uint64(uintptr(unsafe.Pointer(f.newTarget.Object())))
	return 1
}
