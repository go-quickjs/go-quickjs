package vm

import (
	"github.com/go-quickjs/go-quickjs/internal/bytecode"
)

// The register form's classes, private names, super and this
// (docs/register-interpreter.md, "The operations"): cold operations, each
// what its name says, made with
// the runtime's shared functions.

// regNewClass is new_class.
func (r *Runtime) regNewClass(f *frame, c *regCode, pc int, w bytecode.RInstr, regs *[1 << 16]Value) error {
	a := regs[w.A()]
	b := regs[w.B()]
	return r.linkClass(a, b)
}

// regDefineMethod is define_method.
func (r *Runtime) regDefineMethod(f *frame, c *regCode, pc int, w bytecode.RInstr, regs *[1 << 16]Value) error {
	a := regs[w.A()]
	b := regs[w.B()]
	if a.IsObject() {
		key := regName(f.cl, c, pc, w.C())
		// A static member named after a function's synthesized length
		// or name replaces it in place, so it has to exist first.
		r.materializeFunctionProp(a.Object(), key)
		r.objSetOwnRaw(a.Object(), key, b, propWritable|propConfigurable)
	}
	return nil
}

// regClassAccessor is class_getter, class_setter.
func (r *Runtime) regClassAccessor(f *frame, c *regCode, pc int, w bytecode.RInstr, regs *[1 << 16]Value) error {
	a := regs[w.A()]
	b := regs[w.B()]
	op := w.Op()
	if a.IsObject() && b.IsObject() {
		r.defineHalfAccessor(a.Object(), regName(f.cl, c, pc, w.C()), b.Object(), op == bytecode.RClassGetter, memberFlags(1))
	}
	return nil
}

// regClassAccessorIndex is class_getter_index, class_setter_index.
func (r *Runtime) regClassAccessorIndex(f *frame, c *regCode, pc int, w bytecode.RInstr, regs *[1 << 16]Value) error {
	a := regs[w.A()]
	b := regs[w.B()]
	x := regs[w.C()]
	op := w.Op()
	k, err := r.toPropertyKey(b)
	if err != nil {
		return err
	}
	if a.IsObject() && x.IsObject() {
		return r.defineHalfAccessorChecked(a.Object(), k, x.Object(), op == bytecode.RClassGetterIndex, memberFlags(1))
	}
	return nil
}

// regClassIndex is class_index.
func (r *Runtime) regClassIndex(f *frame, c *regCode, pc int, w bytecode.RInstr, regs *[1 << 16]Value) error {
	a := regs[w.A()]
	b := regs[w.B()]
	x := regs[w.C()]
	k, err := r.toPropertyKey(b)
	if err != nil {
		return err
	}
	if a.IsObject() {
		return r.createDataProperty(a.Object(), k, x, memberFlags(1))
	}
	return nil
}

// regPrivateName is private_name.
func (r *Runtime) regPrivateName(f *frame, c *regCode, pc int, w bytecode.RInstr, regs *[1 << 16]Value) error {
	regs[w.A()] = r.newPrivateName(regName(f.cl, c, pc, w.B()))
	return nil
}

// regNewPrivateMethods is new_private_methods.
func (r *Runtime) regNewPrivateMethods(f *frame, c *regCode, pc int, w bytecode.RInstr, regs *[1 << 16]Value) error {
	regs[w.A()] = r.newPrivateMethods()
	return nil
}

// regAddPrivateMethod is add_private_method.
func (r *Runtime) regAddPrivateMethod(f *frame, c *regCode, pc int, w bytecode.RInstr, regs *[1 << 16]Value) error {
	a := regs[w.A()]
	b := regs[w.B()]
	x := regs[w.C()]
	r.addPrivateMethod(a, regPrivateKey(f, x), b, bytecode.OpAddPrivateMethod)
	return nil
}

// regAddPrivateGetter is add_private_getter.
func (r *Runtime) regAddPrivateGetter(f *frame, c *regCode, pc int, w bytecode.RInstr, regs *[1 << 16]Value) error {
	a := regs[w.A()]
	b := regs[w.B()]
	x := regs[w.C()]
	r.addPrivateMethod(a, regPrivateKey(f, x), b, bytecode.OpAddPrivateGetter)
	return nil
}

// regAddPrivateSetter is add_private_setter.
func (r *Runtime) regAddPrivateSetter(f *frame, c *regCode, pc int, w bytecode.RInstr, regs *[1 << 16]Value) error {
	a := regs[w.A()]
	b := regs[w.B()]
	x := regs[w.C()]
	r.addPrivateMethod(a, regPrivateKey(f, x), b, bytecode.OpAddPrivateSetter)
	return nil
}

// regInstallPrivateMethods is install_private_methods.
func (r *Runtime) regInstallPrivateMethods(f *frame, c *regCode, pc int, w bytecode.RInstr, regs *[1 << 16]Value) error {
	return r.installPrivateMethods(regs[w.B()], regs[w.A()])
}

// regDefinePrivateField is define_private, define_private_method.
func (r *Runtime) regDefinePrivateField(f *frame, c *regCode, pc int, w bytecode.RInstr, regs *[1 << 16]Value) error {
	a := regs[w.A()]
	b := regs[w.B()]
	x := regs[w.C()]
	op := w.Op()
	if a.IsObject() {
		key := regPrivateKey(f, x)
		if op == bytecode.RDefinePrivate {
			if e := regKeyedSite(c, f.cl, pc); e != nil {
				return r.regDefineClassField(f.cl, e, key, a, b, true)
			}
			return r.addPrivateField(a.Object(), key, b, propWritable|propPrivate)
		}
		return r.addPrivateField(a.Object(), key, b, propPrivate)
	}
	return nil
}

// addPrivateField adds the private member keyed key to o, its value v and
// its attributes flags: a field's, or a method's, which nothing writes.
func (r *Runtime) addPrivateField(o Object, key Atom, v Value, flags propFlags) error {
	// It can only be added once. A constructor that returns an object it
	// has already built would otherwise give it the same field twice.
	if r.objGetOwn(o, key).ok() {
		return r.throwTypeError("%s is already present on this object", r.atoms.name(key))
	}
	if !r.objIsExtensible(o) {
		return r.throwTypeError("cannot add %s to a non-extensible object", r.atoms.name(key))
	}
	r.objSetOwnRaw(o, key, v, flags)
	return nil
}

// regDefineClassField is define_field's for a class's field, and
// define_private's: v defined as this's own property key by site c, whose
// entries are a keyed define's (keyedDefine).
func (r *Runtime) regDefineClassField(cl *closure, c *propCache, key Atom, this, v Value, private bool) error {
	if !this.IsObject() {
		return nil
	}
	learns := r.jitLearnsNow()
	err := r.siteDefine(c, this.Object(), key, v, private)
	r.regFilled(cl, learns)
	return err
}

// siteDefine defines v as o's property k, CreateDataProperty's of a
// class's field or the addition of a private one, at site c, whose key is
// always k or a private name's each evaluation of the class makes anew: by
// the site's entries (keyedStore); where it has given up, by the realm's
// cache of additions (deepStore), which also asks of the prototypes what a
// define need not; or the long way, and then remembered where it can be
// -- an own property only where its attributes are the define's, and none
// of a private field, which is added once.
func (r *Runtime) siteDefine(c *propCache, o Object, k Atom, v Value, private bool) error {
	if keyedStore(r, c, o, k, v, nil) {
		return nil
	}
	gaveUp := c.fills >= maxCacheFills
	if gaveUp && !k.IsIndex() && r.objFlags(o)&objPolyProto == 0 && r.deepStore(o, k, v) {
		return nil
	}
	before := r.objShape(o)
	if !gaveUp && (before == nil || before.loose && before.generic) {
		before = r.ensureShape(o)
	}
	want := propDefault
	if private {
		want = propWritable | propPrivate
		if err := r.addPrivateField(o, k, v, want); err != nil {
			return err
		}
	} else if err := r.createDataProperty(o, k, v, memberFlags(0)); err != nil {
		return err
	}
	const attrs = propAccessor | propPrivate | propDeleted | propUninit | propDefault
	if before != nil && !before.loose && r.objFlags(o)&objPolyProto == 0 && r.keyedCacheable(o, k) {
		next := r.objShape(o)
		switch {
		case gaveUp:
			r.fillDeepAdd(o, before, k, want)
			return nil
		case next == before:
			if jitBuilt && !r.globalVaries(o, k) {
				break // as fillStoreCache has no entry for one
			}
			if i := r.objFindOwn(o, k); i >= 0 && next.keys[i].flags&attrs == want {
				r.fillCache(c, propCache{shape: remember(before), idx: i, fills: c.fills + 1}, jitBuilt && r.jitOn())
				return nil
			}
		case !before.unique && next != nil && !next.unique && !next.loose && next.parent == before &&
			next.key == k && next.flags&attrs == want:
			r.fillCache(c, propCache{shape: remember(before), next: remember(next), fills: c.fills + 1}, jitBuilt && r.jitOn())
			return nil
		}
	}
	if !gaveUp {
		r.countFill(c)
	}
	return nil
}

// regDefinePrivateAccessor is define_private_getter, define_private_setter.
func (r *Runtime) regDefinePrivateAccessor(f *frame, c *regCode, pc int, w bytecode.RInstr, regs *[1 << 16]Value) error {
	a := regs[w.A()]
	b := regs[w.B()]
	x := regs[w.C()]
	op := w.Op()
	if a.IsObject() && b.IsObject() {
		r.definePrivateAccessor(a.Object(), regPrivateKey(f, x), b.Object(), op == bytecode.RDefinePrivateGetter)
	}
	return nil
}

// regPrivateIn is private_in. Its site remembers the shapes of the objects
// found to have the member, a field, a method or an accessor, for native
// code compiled for them (jitPrivatePropertyOf); an object without it
// teaches nothing.
func (r *Runtime) regPrivateIn(f *frame, c *regCode, pc int, w bytecode.RInstr, regs *[1 << 16]Value) error {
	b := regs[w.B()]
	x := regs[w.C()]
	if !b.IsObject() {
		return r.throwTypeError("the right operand of \"in\" must be an object, not %s", r.describe(b))
	}
	ob, key := b.Object(), regPrivateKey(f, x)
	e := &f.cl.ic[c.rc.Aux[pc]]
	if s := r.objShape(ob); s == e.ownShape && s.keys[e.idx].key == key {
		regs[w.A()] = True
		return nil
	}
	i := r.objFindOwn(ob, key)
	if i >= 0 {
		r.privateMet(f.cl, e, ob, i)
	}
	regs[w.A()] = Bool(i >= 0)
	return nil
}

// privateMet has site e of cl's, a #x in o's, remember the shape of ob,
// which has the member at index i, unless it does already or has given up.
func (r *Runtime) privateMet(cl *closure, e *propCache, ob Object, i int32) {
	s := r.objShape(ob)
	if e.fills >= maxCacheFills || s == e.ownShape && e.idx == i {
		return
	}
	if p, h := r.polyEntry(e, ob, s); h == ob && p.idx == i {
		return
	}
	learns := r.jitLearnsNow()
	r.noteOwn(e, ob, i)
	r.regFilled(cl, learns)
}

// regSuperCallOf is super_call, super_forward, super_spread.
func (r *Runtime) regSuperCallOf(f *frame, c *regCode, pc int, w bytecode.RInstr, regs *[1 << 16]Value) error {
	b := regs[w.B()]
	op := w.Op()
	var args []Value // gcroot: a register or the frame has them, or the list in one
	switch op {
	case bytecode.RSuperForward:
		args = f.args
	case bytecode.RSuperSpread:
		if b.IsObject() {
			args = r.objElems(b.Object())
		}
	default:
		// The arguments in their registers, as a call passes them: the
		// parent's frame is made above this one's window, and no callee
		// keeps the slice it is given.
		lo := int(w.C())
		args = regs[lo : lo+int(w.B()) : lo+int(w.B())]
	}
	if err := r.superCall(f, args); err != nil { // elems: registers, or an array made for the call, which no script has
		return err
	}
	regSuperBound(f, w, regs)
	return nil
}

// regSuperBound is super_call's, super_forward's and super_spread's end
// once super() has bound this: R[A] the this, and, in the constructor's
// own frame, its register 1.
func regSuperBound(f *frame, w bytecode.RInstr, regs *[1 << 16]Value) {
	regs[w.A()] = f.this
	if f.cl.fn.Kind == bytecode.KindDerivedConstructor {
		// The constructor's own call: this, bound for good, is its
		// register 1 from here (RegCode.ThisRef's thisBound).
		regs[1] = f.this
	}
}

// regSuperGet is super_get.
func (r *Runtime) regSuperGet(f *frame, c *regCode, pc int, w bytecode.RInstr, regs *[1 << 16]Value) error {
	regSyncThis(f, regs)
	v, err := r.superGet(f, regName(f.cl, c, pc, w.B()))
	if err != nil {
		return err
	}
	regs[w.A()] = v
	return nil
}

// regStrict reports whether w, an operation of f's, is strict code's: the
// function's is, or w is marked a class's in one whose is not.
func regStrict(f *frame, w bytecode.RInstr) bool {
	return f.cl.fn.Strict || w.X()&bytecode.RMarkStrict != 0
}

// regSuperSet is super_set.
func (r *Runtime) regSuperSet(f *frame, c *regCode, pc int, w bytecode.RInstr, regs *[1 << 16]Value) error {
	a := regs[w.A()]
	regSyncThis(f, regs)
	return r.superSet(f, regName(f.cl, c, pc, w.B()), a, regStrict(f, w))
}

// regSuperBase is super_base.
func (r *Runtime) regSuperBase(f *frame, c *regCode, pc int, w bytecode.RInstr, regs *[1 << 16]Value) error {
	regSyncThis(f, regs)
	base, _, err := r.superRef(f)
	if err != nil {
		return err
	}
	if base == 0 {
		// No prototype to reach: the reference has a null base, which the
		// read or the write reports once it gets there.
		regs[w.A()] = Null
		return nil
	}
	regs[w.A()] = Obj(base)
	return nil
}

// regSuperGetIndex is super_get_index.
func (r *Runtime) regSuperGetIndex(f *frame, c *regCode, pc int, w bytecode.RInstr, regs *[1 << 16]Value) error {
	b := regs[w.B()]
	x := regs[w.C()]
	if !b.IsObject() {
		return r.throwTypeError("\"super\" has no prototype to read from")
	}
	key, err := r.toPropertyKey(x)
	if err != nil {
		return err
	}
	this, _ := regThisValue(f, regs)
	v, err := r.getProp(b.Object(), key, this)
	if err != nil {
		return err
	}
	regs[w.A()] = v
	return nil
}

// regSuperSetIndex is super_set_index.
func (r *Runtime) regSuperSetIndex(f *frame, c *regCode, pc int, w bytecode.RInstr, regs *[1 << 16]Value) error {
	a := regs[w.A()]
	b := regs[w.B()]
	x := regs[w.C()]
	if w.X()&bytecode.RSetOwnBase != 0 {
		return r.setIndexed(a, b, x, true)
	}
	if !a.IsObject() {
		return r.throwTypeError("\"super\" has no prototype to assign to")
	}
	key, err := r.toPropertyKey(b)
	if err != nil {
		return err
	}
	regSyncThis(f, regs)
	return r.superSetFrom(f, a, key, x, regStrict(f, w))
}

// regThis is this_bound.
func (r *Runtime) regThis(f *frame, c *regCode, pc int, w bytecode.RInstr, regs *[1 << 16]Value) error {
	v, bound := regThisValue(f, regs)
	if !bound {
		return r.throwError(errReference, "\"this\" is not bound until super() has been called")
	}
	regs[w.A()] = v
	return nil
}

// regCheckThis is check_this_init.
func (r *Runtime) regCheckThis(f *frame, c *regCode, pc int, w bytecode.RInstr, regs *[1 << 16]Value) error {
	if _, bound := regThisValue(f, regs); !bound {
		return r.throwError(errReference, "\"this\" is not bound until super() has been called")
	}
	return nil
}

// regNewTarget is new_target.
func (r *Runtime) regNewTarget(f *frame, c *regCode, pc int, w bytecode.RInstr, regs *[1 << 16]Value) error {
	regs[w.A()] = f.newTarget
	return nil
}

// regDerivedRet is derived_ret.
func (r *Runtime) regDerivedRet(f *frame, c *regCode, pc int, w bytecode.RInstr, regs *[1 << 16]Value) error {
	a := regs[w.A()]
	v, err := r.derivedResult(f, f.cl, a)
	if err != nil {
		return err
	}
	regs[w.A()] = v
	return nil
}

// regDeleteSuper is delete_super.
func (r *Runtime) regDeleteSuper(f *frame, c *regCode, pc int, w bytecode.RInstr, regs *[1 << 16]Value) error {
	return r.throwError(errReference, "a super reference cannot be deleted")
}

// regCloseRegsOp is close_regs.
func (r *Runtime) regCloseRegsOp(f *frame, c *regCode, pc int, w bytecode.RInstr, regs *[1 << 16]Value) error {
	r.regCloseRegs(f, regs, int(w.A()), int(w.B()))
	return nil
}

// regGetPrivate is get_private, a slow path of runReg's, R[A] = R[B].#R[C]:
// the member where the site's cache (Aux's high 16 bits) remembers it for
// the object's shape, or found and remembered, and getPrivate's answer
// otherwise. A function's caches are its
// closures', which every evaluation of the class shares, each with names
// of its own: the key at the remembered index is checked.
//
//go:noinline
func (r *Runtime) regGetPrivate(f *frame, c *regCode, k *regKept, regs *[1 << 16]Value) error {
	pc := k.pc - 1
	w := regAt(c.code, pc)
	b := regs[w.B()]
	if !b.IsObject() {
		f.pc = uint32(pc) + 1
		return r.throwTypeError("cannot read a private member of %s", r.describe(b))
	}
	aux := c.rc.Aux[pc]
	ob, key := b.Object(), regPrivateKey(f, regs[w.C()])
	if site := aux >> 16; site != 0 {
		e := &f.cl.ic[site]
		h := r.head(ob)
		s := r.headShape(h)
		if s == e.ownShape && s.keys[e.idx].key == key {
			regs[w.A()] = r.headVal(h, e.idx)
			return nil
		}
		var fn Object
		if p, at := r.privateEntry(e, ob, s); at == ob && s.keys[p.idx].key == key {
			if !p.getter {
				regs[w.A()] = r.headVal(h, p.idx)
				return nil
			}
			fn = r.privateAccessorFn(ob, p.idx, false)
		} else if i := s.find(int(r.refs.PropsLen(h)), key); i >= 0 {
			learns := r.jitLearnsNow()
			switch s.keys[i].flags & (propAccessor | propDeleted | propUninit) {
			case 0:
				r.noteOwn(e, ob, i)
				r.regFilled(f.cl, learns)
				regs[w.A()] = r.headVal(h, i)
				return nil
			case propAccessor:
				r.notePrivateAccessor(e, ob, i, false)
				r.regFilled(f.cl, learns)
				fn = r.privateAccessorFn(ob, i, false)
			}
		}
		if fn != 0 {
			f.pc = uint32(pc) + 1
			v, err := r.call(Obj(fn), b, nil)
			if err == nil {
				regs[w.A()] = v
			}
			return err
		}
	}
	f.pc = uint32(pc) + 1
	v, err := r.getPrivate(ob, key, regName(f.cl, c, pc, uint16(aux)))
	if err != nil {
		return err
	}
	regs[w.A()] = v
	return nil
}

// regSetPrivate is set_private, a slow path of runReg's, R[A].#R[C] = R[B]:
// cached as regGetPrivate's read is, a writable field's.
//
//go:noinline
func (r *Runtime) regSetPrivate(f *frame, c *regCode, k *regKept, regs *[1 << 16]Value) error {
	pc := k.pc - 1
	w := regAt(c.code, pc)
	a := regs[w.A()]
	if !a.IsObject() {
		f.pc = uint32(pc) + 1
		return r.throwTypeError("cannot write a private member of %s", r.describe(a))
	}
	aux := c.rc.Aux[pc]
	ob, key, v := a.Object(), regPrivateKey(f, regs[w.C()]), regs[w.B()]
	if site := aux >> 16; site != 0 {
		e := &f.cl.ic[site]
		h := r.head(ob)
		s := r.headShape(h)
		if s == e.ownShape && s.keys[e.idx].key == key {
			r.storeProp(ob, e.idx, v)
			return nil
		}
		var fn Object
		if p, at := r.privateEntry(e, ob, s); at == ob && s.keys[p.idx].key == key {
			if !p.getter {
				r.storeProp(ob, p.idx, v)
				return nil
			}
			fn = r.privateAccessorFn(ob, p.idx, true)
		} else if i := s.find(int(r.refs.PropsLen(h)), key); i >= 0 {
			learns := r.jitLearnsNow()
			switch flags := s.keys[i].flags; {
			case flags&(propAccessor|propDeleted|propUninit|propWritable) == propWritable:
				r.noteOwn(e, ob, i)
				r.regFilled(f.cl, learns)
				r.storeProp(ob, i, v)
				return nil
			case flags&(propAccessor|propDeleted|propUninit) == propAccessor:
				r.notePrivateAccessor(e, ob, i, true)
				r.regFilled(f.cl, learns)
				fn = r.privateAccessorFn(ob, i, true)
			}
		}
		if fn != 0 {
			f.pc = uint32(pc) + 1
			_, err := r.call(Obj(fn), a, []Value{v})
			return err
		}
	}
	f.pc = uint32(pc) + 1
	return r.setPrivate(ob, key, regName(f.cl, c, pc, uint16(aux)), v)
}

// privateEntry is the entry of a private member's site, whose cache is c,
// that remembers a member for objects of o's shape, s, and o: an accessor's
// (notePrivateAccessor) that c itself holds, or one of the site's others.
// Or none.
func (r *Runtime) privateEntry(c *propCache, o Object, s *shape) (*propCache, Object) {
	if c.getter && s == c.shape {
		return c, o
	}
	return r.polyEntry(c, o, s)
}

// privateAccessorFn is the getter, or write the setter, of the private
// accessor o has at index i of its table, or 0 where it has none.
func (r *Runtime) privateAccessorFn(o Object, i int32, write bool) Object {
	pair := r.objVals(o)[i].accessorPair()
	if pair == 0 {
		return 0
	}
	if write {
		return r.accessorSetter(pair)
	}
	return r.accessorGetter(pair)
}

// notePrivateAccessor remembers, in the cache c of a private member's read
// or write, the accessor o has at index i of its table, for objects of
// o's shape: an entry marked an accessor's, which no fast path takes for
// a value's, and the function for the JIT's code (jitNoteOwnAccessor).
func (r *Runtime) notePrivateAccessor(c *propCache, o Object, i int32, write bool) {
	if c.fills >= maxCacheFills || r.cacheShape(o) == nil {
		return
	}
	n := propCache{shape: r.rememberObj(o), idx: i, getter: true, fills: c.fills + 1}
	if write {
		n.next = setterNext
	}
	jit := jitBuilt && r.jitOn()
	r.fillCache(c, n, jit)
	if jit {
		r.jitNoteOwnAccessor(c, o, i, write)
	}
}

// regPrivateKey is the key of the private name whose binding holds v, as
// privateKey reads it.
func regPrivateKey(f *frame, v Value) Atom {
	if !v.IsSymbol() {
		return atomEmpty
	}
	return f.cl.realm.agent.atoms.internSymbol(v.Symbol())
}

// regThisValue is the this of register frame f and whether it is bound: a
// derived constructor's binding, and an arrow's written inside one, or its
// register 1.
func regThisValue(f *frame, regs *[1 << 16]Value) (Value, bool) {
	if f.thisRef != nil {
		return f.thisRef.value, f.thisRef.init
	}
	return regs[1], true
}

// regSyncThis writes the frame's this, its register 1, to the frame record
// the runtime's super functions read it from.
func regSyncThis(f *frame, regs *[1 << 16]Value) {
	if f.thisRef == nil {
		f.this = regs[1]
	}
}

// regCloseRegs closes the upvalues f's closures keep open on its n
// registers from first: a scope's bindings, which its next entry makes new.
func (r *Runtime) regCloseRegs(f *frame, regs *[1 << 16]Value, first, n int) {
	if len(f.openUpvalues) == 0 {
		return
	}
	kept := f.openUpvalues[:0]
	for _, u := range f.openUpvalues {
		closed := false
		slot := r.upvalSlotPtr(u)
		for i := first; i < first+n; i++ {
			if slot == &regs[i] {
				r.closeUpval(u)
				closed = true
				break
			}
		}
		if !closed {
			kept = append(kept, u)
		}
	}
	clear(f.openUpvalues[len(kept):])
	f.openUpvalues = kept
}
