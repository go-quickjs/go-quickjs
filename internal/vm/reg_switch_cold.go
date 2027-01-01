package vm

import (
	"unsafe"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
	"github.com/go-quickjs/go-quickjs/internal/heap"
)

// What the register interpreter's handlers run out of line: calls whose
// value only its truth is read, literals, the fail tail's search for a
// handler, iterators' steps.

// regDeadCall is a call of o on recv with args whose value nothing reads
// but its truth: of the realm's exec or replace, the function told so
// (deadCallRest); of anything else, the call.
func (r *Runtime) regDeadCall(o Object, recv Value, args []Value) (Value, error) {
	switch o {
	case r.regexpExecFn:
		var mark Object
		if recv.IsObject() {
			mark = recv.Object()
		}
		fd := r.regexpExecFD
		if fd == nil {
			fd = r.objFn(o)
		}
		return deadCallRest[struct{}](r, r.regexpExecDead, mark, o, fd, recv, args)
	case r.strReplaceFn:
		var mark Object
		if len(args) > 0 && args[0].IsObject() {
			mark = args[0].Object()
		}
		fd := r.strReplaceFD
		if fd == nil {
			fd = r.objFn(o)
		}
		return deadCallRest[struct{}](r, r.strReplaceDead, mark, o, fd, recv, args)
	}
	return r.callRest(o, r.objFn(o), recv, args)
}

// regReuseSlot is the slot of the reuse site of rc's call at register pc
// pc (execReuseSite's): from the call's place in the script's text, the
// same in every run of the program, and another for each call of it.
// Taken from the site's address, as it was, two sites' arrays met in one
// entry, the one made later making the other's new, in some runs and not
// others: TestRegExpReuseSites found 2 of Exec's 3 arrays made again in
// one run of 20.
func regReuseSlot(rc *bytecode.RegCode, pc int) uint8 {
	at, _ := rc.PosAt(pc)
	return uint8(uint32(at)*0x9e3779b1>>24 ^ uint32(pc))
}

// regReuseSites is the sites of rc's calls of exec marked RMarkReuse, by
// call site, whose arrays may be made again (the register compiler's reuseOf): the
// bindings it names, put in the frame's registers.
func regReuseSites(rc *bytecode.RegCode) []*execReuseSite {
	var out []*execReuseSite
	for pc, w := range rc.Code {
		if !w.Op().MethodCall() || pc >= len(rc.Marks) || rc.Marks[pc]&bytecode.RMarkReuse == 0 {
			continue
		}
		l, s, strs := bytecode.ReuseAux(rc.Aux[pc])
		if rc.LocalReg[l] < 0 || s >= 0 && rc.LocalReg[s] < 0 {
			continue
		}
		rs := &execReuseSite{l: int(rc.LocalReg[l]), s: -1, strs: strs, slot: regReuseSlot(rc, pc)}
		if s >= 0 {
			rs.s = int(rc.LocalReg[s])
		}
		// Native code's, its arrays in a slot apart from the
		// interpreter's frames'.
		rs.native = &execReuseSite{l: rs.l, s: rs.s, strs: strs, slot: rs.slot ^ 16}
		if out == nil {
			out = make([]*execReuseSite, rc.CallSites)
		}
		out[w.C()] = rs
	}
	return out
}

// regNewObjectLit is new_object_lit: the literal made with the room its
// site's objects came to need, as new_object makes it, and each property
// defined as define_field defines it, the values read from their
// registers. A fresh ordinary object takes each new key by a transition,
// and defining one can neither throw nor run code.
func (r *Runtime) regNewObjectLit(cl *closure, c *regCode, k *regKept, regs *[1 << 16]Value) {
	pc := k.pc - 1
	w := regAt(c.code, pc)
	n := int(w.X())
	ic := &cl.ic[w.C()]
	was := siteHeldOf(ic)
	r.regLiteralKeyedRoot(c, pc, ic)
	root := r.shapes.siteRoot(ic, r.proto.object)
	m := n
	if root != nil && int(root.slack) > m {
		m = int(root.slack)
	}
	vals := regs[w.B() : int(w.B())+n]
	if final := ic.next; final != nil && root != nil && ic.s1 == root && n <= m {
		// The shape the keys led to from this root before, which the
		// site keeps: transitions are
		// never undone, so the values go in place.
		o := r.newShapedLiteral(final, ClassObject, m)
		r.heap.ObjSetValn(heap.Ref(o), uint32(n))
		for i, v := range vals {
			r.storeProp(o, int32(i), v)
		}
		if verifyShapes {
			r.checkShape(o)
		}
		regs[w.A()] = Obj(o)
		return
	}
	keys := c.rc.ObjKeys[c.rc.Aux[pc]]
	if n >= literalMapCacheSize && root != nil {
		// A literal of many keys: a layout of the site's own, not a chain
		// of one shape a key (literalLayout).
		regs[w.A()] = Obj(literalLayout[struct{}](r, cl, ic, root, keys, vals))
		cl.siteLearned(ic, was)
		return
	}
	sh := root
	if sh == nil {
		sh = r.rootFor(ClassObject, r.proto.object)
	}
	o := r.newShapedLiteral(sh, ClassObject, m)
	along := root != nil
	for i, key := range keys {
		name := cl.names[key]
		if next := r.objTransition(o, name, propDefault); next != nil {
			r.objAppendTransition(o, vals[i], next)
		} else {
			// No transition where the shape tree is full: the long way,
			// which for a fresh extensible object of distinct keys
			// cannot fail.
			along = false
			_ = r.defineOwnProp(o, name, vals[i], propDefault)
		}
	}
	markProgram(r.objShape(o))
	if s := r.objShape(o); along && s != nil && !s.unique && !s.loose && int(s.n) == n && int(r.objValn(o)) == n &&
		(s.index != nil || n <= linearScanLimit) {
		ic.next, ic.s1 = s, root
		r.cacheTook(ic)
	}
	cl.siteLearned(ic, was)
	regs[w.A()] = Obj(o)
}

// regNewArrayE is new_array_empty: the literal's arrayEmptyNode, made
// here, its site in the closure's arrays, named to native code by its
// pc. Making an array throws nothing, so the frame's pc is
// left as it is.
func (r *Runtime) regNewArrayE(cl *closure, c *regCode, k *regKept, regs *[1 << 16]Value) {
	pc := k.pc - 1
	w := regAt(c.code, pc)
	n := arrayEmptyNode[struct{}]{site: int(w.B()), pc: int32(uint32(pc))}
	regs[w.A()] = n.make(r, cl.closureCode)
}

// regCharCodeAtSlow is char_code_at as get_method_w and call_method_w make
// it: the method read, with the read's position (Aux), then the argument
// read, and the call, with the call's.
func (r *Runtime) regCharCodeAtSlow(f *frame, c *regCode, pc int, regs *[1 << 16]Value) error {
	w := regAt(c.code, pc)
	o := regs[w.B()]
	f.pc = c.rc.Aux[pc] + 1
	m, err := r.regGetMethod(f.cl, c, w, o)
	if err != nil {
		return err
	}
	a := regs[w.X()]
	f.pc = uint32(pc) + 1
	v, err := r.regCall(m, o, []Value{a})
	if err != nil {
		return err
	}
	regs[w.A()] = v
	return nil
}

// regCatch is where a register frame goes on after the instruction at
// k.pc-1 threw err: the pc of its handler, the innermost whose ranges hold
// the instruction, with the exception's value in the handler's register;
// or -1 where none does, or err is no JavaScript exception -- an interrupt,
// a memory limit -- which no handler catches. A call that threw has left
// the stack and the frames as they were before it.
//
//go:noinline
func (r *Runtime) regCatch(f *frame, c *regCode, k *regKept, regs *[1 << 16]Value, err error) int {
	if r.debug != nil {
		// A debugger may stop where it is thrown.
		r.debugThrow(err)
	}
	if len(c.rc.Handlers) == 0 {
		return -1
	}
	th, ok := err.(*Thrown)
	if !ok {
		return -1
	}
	h := c.rc.HandlerAt(k.pc - 1)
	if h == nil {
		return -1
	}
	switch regAt(c.code, k.pc-1).Op() {
	case bytecode.RSuperCall, bytecode.RSuperForward, bytecode.RSuperSpread:
		// The object made for the frame was the super()'s that threw,
		// whoever made it, the handlers and native code leaving it in the
		// binding: the next makes its own (superConstruct).
		if f.thisRef != nil && !f.thisRef.init {
			f.thisRef.value = Undefined
		}
	}
	regs[h.Reg] = th.Value
	r.releaseCaught(th)
	return int(h.To)
}

// regStepNext is iter_next of a cursor neither of an array, a for-in nor
// a generator, as iterNext steps it (stepIter): a next of script called as
// register code calls (regCall), its register code entered directly rather
// than through the frames a call from Go makes, and its result's done and
// value read; a Map's or a Set's iterator of this realm stepped directly;
// anything else by stepIter. The cursor is
// done once it is, or once a step fails.
func (r *Runtime) regStepNext(st *iterState) (Value, bool, error) {
	var fd *funcData
	if st.next.IsObject() {
		fd = r.objFn(st.next.Object())
	}
	if fd == nil || fd.closure == nil || fd.native != nil {
		if fd != nil && fd.iterNext == iterNextMap && (fd.realm == nil || fd.realm == r.Realm) && st.iter.IsObject() {
			if d, ok := r.objData(st.iter.Object()).(*mapIterData); ok {
				if err := r.tick(); err != nil {
					st.done = true
					return Undefined, false, err
				}
				if d.kind == mapIterKeys || d.kind == mapIterValues {
					st.mapStep = d
				}
				v, ok := r.mapIterStep(d)
				if !ok {
					st.done = true
				}
				return v, ok, nil
			}
		}
		v, ok, err := r.stepIter(st.iter, st.next)
		if !ok {
			st.done = true
		}
		return v, ok, err
	}
	res, err := r.regCall(st.next, st.iter, nil)
	return r.regStepOf(st, res, err)
}

// regStepOf is the iterator protocol on res, what st's iterator's next
// returned, or err, what it threw, as regStepNext steps st: an object, its
// done, then its value; st done once the iterator is, or throws.
func (r *Runtime) regStepOf(st *iterState, res Value, err error) (Value, bool, error) {
	if err == nil && !res.IsObject() {
		err = r.throwTypeError("an iterator result must be an object")
	}
	if err != nil {
		st.done = true
		return Undefined, false, err
	}
	if o := res.Object(); r.objClass(o) == ClassObject {
		// An ordinary result's own data properties, read where they are,
		// as Get reads them.
		if d := r.objGetOwn(o, atomDone); d.ok() && d.flags()&(propAccessor|propPrivate|propDeleted) == 0 {
			if r.Truthy(d.value()) {
				st.done = true
				return Undefined, false, nil
			}
			if v := r.objGetOwn(o, atomValue); v.ok() && v.flags()&(propAccessor|propPrivate|propDeleted) == 0 {
				return v.value(), true, nil
			}
			v, err := r.getValueProp(res, atomValue)
			if err != nil {
				st.done = true
				return Undefined, false, err
			}
			return v, true, nil
		}
	}
	done, err := r.getValueProp(res, atomDone)
	if err != nil {
		st.done = true
		return Undefined, false, err
	}
	if r.Truthy(done) {
		st.done = true
		return Undefined, false, nil
	}
	v, err := r.getValueProp(res, atomValue)
	if err != nil {
		st.done = true
		return Undefined, false, err
	}
	return v, true, nil
}

// regColdWrap is wrap, R[A] = R[B] op R[C] for X.asUintN(w, x op y) or
// asIntN's, the call right after it: where the callee is BigInt.asUintN
// or asIntN and x and y BigInts of a word at most, the call's value
// made at once, x op y of the call's width (wrapShort), and the call
// passed over -- a built-in that has nothing
// else to do; anything else the operator's value as ever, for the call.
func (r *Runtime) regColdWrap(cl *closure, c *regCode, k *regKept, w bytecode.RInstr, regs *[1 << 16]Value) error {
	op := regStackOp[bytecode.ROp(regAuxAt(c, k.pc-1))&127]
	a, b := regs[w.B()], regs[w.C()]
	if a.IsBigInt() && b.IsBigInt() {
		cw := regAt(c.code, k.pc)
		if fv := regs[cw.A()]; fv.IsObject() {
			if fd := r.objFn(fv.Object()); fd != nil && (fd.mathOp == mathAsUintN || fd.mathOp == mathAsIntN) {
				if v, ok := r.wrapShort(fd.mathOp == mathAsIntN, regs[int(cw.A())+2], op, a, b); ok {
					regs[w.A()] = v
					regs[cw.B()] = v
					k.pc++
					if r.jitOn() {
						r.regColdWrapJIT(cl, c, k, cw, fv.Object(), fd, op, a, b)
					}
					return nil
				}
			}
		}
	}
	var v Value
	var err error
	switch op {
	case bytecode.OpAdd:
		v, err = r.add(a, b)
	case bytecode.OpSub, bytecode.OpMul:
		v, err = r.arith(op, a, b)
	default:
		v, err = r.regBinary(op, a, b)
	}
	if err != nil {
		return err
	}
	if r.jitOn() && v.IsBigInt() {
		r.regBigOf(c, k.pc-1, a, b, v)
	}
	regs[w.A()] = v
	return nil
}

// regGenCursor is the generator of register code st steps, or nil: its
// step is regGenStep's, with no recover, its body throwing as register
// code throws, with an error.
func (r *Runtime) regGenCursor(st *iterState) *generator {
	if !st.iter.IsObject() {
		return nil
	}
	if h := r.head(st.iter.Object()); headClass(h) == ClassGenerator {
		if g, _ := r.refs.Payload(h).(*generator); g != nil && g.reg {
			return g
		}
	}
	return nil
}

// regFar is far register i of the window regs starts: past the 65,536
// registers regs' type covers, within the NumRegs the window was made with
// (the verifier checks each far register an instruction names).
func regFar(regs *[1 << 16]Value, i uint32) *Value {
	return (*Value)(unsafe.Add(unsafe.Pointer(regs), uintptr(i)*unsafe.Sizeof(Value(0))))
}

// regCallSiteNative fills the cache of call w's site, of cl, with o, fd its
// function data, a built-in of realm, as the call path fills it
// (regCallSlow), where it holds nothing.
func regCallSiteNative(cl *closure, w bytecode.RInstr, o Object, fd *funcData, realm *Realm) {
	calls := cl.regCalls
	if uint(w.C()) >= uint(len(calls)) || calls[w.C()].callee != 0 || fd.native == nil || fd.bound || fd.realm != nil && fd.realm != realm {
		return
	}
	calls[w.C()] = regCallCache{callee: o, kind: regCallNative}
}

// regLiteralKeyedRoot has new_object_lit's site at pc of c, whose cache is
// ic, start from the realm's root for literals of its keys where it has
// made no object along its root yet (shape.untaken): literals of the same
// keys in other functions, and the closures of each made anew, make objects
// of one layout, which what reads them has met. The JIT's literal takes its
// root so too (jitRegFeedback's literalAt), whichever makes the site's
// first object.
func (r *Runtime) regLiteralKeyedRoot(c *regCode, pc int, ic *propCache) {
	if s := ic.shape; s != nil && s.next == nil {
		r.regLiteralKeyedRootSlow(c, pc, ic, s)
	}
}

func (r *Runtime) regLiteralKeyedRootSlow(c *regCode, pc int, ic *propCache, s *shape) {
	if s.weakOut != 0 {
		// Its first transition made weak by a sweep, not untaken.
		return
	}
	if hs := c.rc.ObjKeysHash; pc < len(c.rc.Aux) && int(c.rc.Aux[pc]) < len(hs) && (s == noShape || s.proto == r.proto.object) {
		if h := hs[c.rc.Aux[pc]]; h != 0 {
			keyedRoot[struct{}](r, h, ic)
		}
	}
}

// releaseCaught gives a lent Thrown (Thrown's local, regThrow) back to the
// runtime once its value is in the handler's register, for the next throw
// certain to be caught to take; any other is left alone.
func (r *Runtime) releaseCaught(th *Thrown) {
	if th.local {
		th.Value = Undefined
		r.caught = th
	}
}
