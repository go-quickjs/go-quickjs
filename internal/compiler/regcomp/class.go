package regcomp

import (
	"math"
	"slices"

	"github.com/go-quickjs/go-quickjs/internal/ast"
	"github.com/go-quickjs/go-quickjs/internal/bytecode"
	"github.com/go-quickjs/go-quickjs/internal/jsnum"
)

// Classes, private names, super, this and new.target: cold operations, in
// the order the walk lays out their bindings and functions (ClassRec).

func (g *gen) cold(sub bytecode.ROp, a, b, c int) int {
	x := uint8(0)
	switch sub {
	case bytecode.RSuperSet, bytecode.RSuperSetIndex, bytecode.RWithGet, bytecode.RWithGetThis,
		bytecode.RWithDelete, bytecode.RWithSet, bytecode.RWithRead, bytecode.RWithWrite:
		x = g.strictMark()
	}
	return g.emit(bytecode.MakeR(sub, x, r16(a), r16(b), r16(c)))
}

// strict reports whether the code being compiled is strict: the
// function's is, or it is a class's heritage or a key of its elements.
func (g *gen) strict() bool { return g.fn.Strict || g.classes > 0 }

// strictMark is the mark an operation that does otherwise in strict code
// takes where the code is and its function's is not (RMarkStrict).
func (g *gen) strictMark() uint8 {
	if g.classes > 0 && !g.fn.Strict {
		return bytecode.RMarkStrict
	}
	return 0
}

// setProp emits o.name = v: a set_prop, or a keyed store whose key is a
// constant where the store is strict in a function that is not, or where
// there is no site for it (site16).
func (g *gen) setProp(o, v int, name string) {
	if g.strictMark() == 0 {
		if s := g.propSite(bytecode.RSetProp, g.nameIdx(name)); s != 0 {
			g.emit(bytecode.MakeR(bytecode.RSetProp, 0, r16(o), r16(v), s))
			return
		}
	}
	mark := g.top
	g.setIndex(o, g.nameConst(name), v)
	g.top = mark
}

// setIndex emits o[k] = v, k a register.
func (g *gen) setIndex(o, k, v int) {
	if x := g.strictMark(); x != 0 {
		g.emit(bytecode.MakeR(bytecode.RSuperSetIndex, x|bytecode.RSetOwnBase, r16(o), r16(k), r16(v)))
		return
	}
	g.keyedSite(g.emit(bytecode.MakeR(bytecode.RSetIndex, 0, r16(o), r16(k), r16(v))))
}

// setIndexI emits o[k] = v, k an index of 16 bits.
func (g *gen) setIndexI(o int, k int32, v int) {
	if g.strictMark() != 0 {
		g.setIndex(o, g.number(float64(k), -1), v)
		return
	}
	g.emit(bytecode.MakeR(bytecode.RSetIndexI, 0, r16(o), uint16(k), r16(v)))
}

// thisExpr compiles this: register 1, or, where this is a derived
// constructor's binding, its value, checked (this_bound).
func (g *gen) thisExpr(n *ast.This, dst int) int {
	if !g.thisRef || g.thisBound {
		return g.place(regThis, dst)
	}
	d := g.dest(dst)
	g.at(int(n.Start))
	g.cold(bytecode.RThis, d, 0, 0)
	return d
}

// thisInto puts this in register d, as thisExpr reads it, at pos.
func (g *gen) thisInto(d, pos int) {
	if !g.thisRef || g.thisBound {
		g.emit(bytecode.MakeR(bytecode.RMove, 0, r16(d), regThis, 0))
		return
	}
	g.at(pos)
	g.cold(bytecode.RThis, d, 0, 0)
}

// retReg returns register r, through derived_ret in a derived constructor.
func (g *gen) retReg(r int) {
	if g.fn.Kind == bytecode.KindDerivedConstructor {
		t := g.alloc()
		g.cold(bytecode.RDerivedRet, g.place(r, t), 0, 0)
		r = t
	}
	g.emit(bytecode.MakeR(bytecode.RRet, 0, r16(r), 0, 0))
}

// retUndef returns undefined, through derived_ret in a derived constructor.
func (g *gen) retUndef() {
	if g.fn.Kind == bytecode.KindDerivedConstructor {
		t := g.alloc()
		g.emit(bytecode.MakeR(bytecode.RLoadUndef, 0, r16(t), 0, 0))
		g.retReg(t)
		return
	}
	g.emit(bytecode.MakeR(bytecode.RRetUndef, 0, 0, 0, 0))
}

// isSuper reports whether e is super.
func isSuper(e ast.Expr) bool {
	_, ok := e.(*ast.Super)
	return ok
}

// special reports whether m is a super property or a private member, which
// the backend reaches through cold operations.
func special(m *ast.Member) bool {
	if isSuper(m.Object) {
		return true
	}
	_, ok := m.Property.(*ast.PrivateName)
	return ok
}

// sref is a super property or a private member, its parts evaluated: for
// super[k], the base and the key; for o.#x, the object and the key's
// binding; for super.x, nothing.
type sref struct {
	m        *ast.Member
	super    bool
	obj, key int
	name     string
	// pos is where a read throws: the member's, or a called private
	// method's name.
	pos int
}

// specialRef evaluates m's parts: super[k]'s base,
// then its key, converted where convert says (an update's); o.#x's object.
func (g *gen) specialRef(m *ast.Member, convert bool) sref {
	s := sref{m: m, pos: int(m.Start)}
	if isSuper(m.Object) {
		s.super = true
		if m.Computed {
			s.obj = g.alloc()
			g.at(int(m.Start))
			g.cold(bytecode.RSuperBase, s.obj, 0, 0)
			s.key = g.alloc()
			g.into(m.Property, s.key)
			if convert {
				g.at(m.Property.Pos())
				g.cold(bytecode.RToPropertyKey, s.key, 0, 0)
			}
			return s
		}
		name := memberName(m)
		s.name = name
		return s
	}
	pn := m.Property.(*ast.PrivateName)
	s.obj = g.expr(m.Object, -1)
	if g.isBinding(s.obj) {
		// What is evaluated after may assign the binding.
		s.obj = g.place(s.obj, g.alloc())
	}
	s.key = g.privateKey(pn)
	return s
}

// privateKey is the register holding private name pn's key.
func (g *gen) privateKey(pn *ast.PrivateName) int {
	// The walk resolves every private name it walks, as a
	// binding of the function's, which layout gives a register, or an
	// upvalue; anything else is its bug.
	res, ok := g.rec.PrivateOf(pn)
	switch {
	case !ok:
		panic("regcomp: a private name the record does not resolve: #" + pn.Name)
	case res.Kind == ResLocal:
		if int(res.Index) >= len(g.slotReg) || g.slotReg[res.Index] < 0 {
			panic("regcomp: a private name's key without a register: #" + pn.Name)
		}
		return int(g.slotReg[res.Index])
	}
	d := g.alloc()
	g.emit(bytecode.MakeRBC(bytecode.RGetUpval, 0, r16(d), res.Index))
	return d
}

// specialGet reads s into dst.
func (g *gen) specialGet(s sref, dst int) int {
	d := g.dest(dst)
	m := s.m
	switch {
	case s.super && m.Computed:
		g.at(int(m.Start))
		g.cold(bytecode.RSuperGetIndex, d, s.obj, s.key)
	case s.super:
		g.at(int(m.Start))
		g.far(g.cold(bytecode.RSuperGet, d, int(g.name16(s.name)), 0), s.name)
	default:
		g.at(s.pos)
		g.privateAux(bytecode.RGetPrivate, g.emit(bytecode.MakeR(bytecode.RGetPrivate, 0, r16(d), r16(s.obj), r16(s.key))), s)
	}
	return d
}

// specialSet stores v to s.
func (g *gen) specialSet(s sref, v, pos int) {
	m := s.m
	g.at(pos)
	switch {
	case s.super && m.Computed:
		g.cold(bytecode.RSuperSetIndex, s.obj, s.key, v)
	case s.super:
		g.far(g.cold(bytecode.RSuperSet, v, int(g.name16(s.name)), 0), s.name)
	default:
		g.privateAux(bytecode.RSetPrivate, g.emit(bytecode.MakeR(bytecode.RSetPrivate, 0, r16(s.obj), r16(v), r16(s.key))), s)
	}
}

// privateAux is the Aux of op, a private member's read or write: a cache
// site of its own in the high 16 bits, 0 where there is none to be had
// (site16), the name, with its #, for the errors in the low.
func (g *gen) privateAux(op bytecode.ROp, pc int, s sref) {
	name := "#" + s.m.Property.(*ast.PrivateName).Name
	g.aux(pc, uint32(g.site16(siteKey{op: op, name: g.nameIdx(name)}))<<16|uint32(g.name16(name)))
	g.far(pc, name)
}

// specialMember reads super.x, super[k] or o.#x into dst.
func (g *gen) specialMember(m *ast.Member, dst int) int {
	return g.specialGet(g.specialRef(m, false), dst)
}

// specialStore compiles m = value.
func (g *gen) specialStore(m *ast.Member, value ast.Expr, dst int) int {
	s := g.specialRef(m, false)
	v := g.expr(value, -1)
	if g.isBinding(v) {
		v = g.place(v, g.alloc())
	}
	g.specialSet(s, v, int(m.Start))
	return g.place(v, dst)
}

// specialCompound compiles m op= value.
func (g *gen) specialCompound(m *ast.Member, bop ast.Op, op bytecode.Op, value ast.Expr, pos, dst int) int {
	s := g.specialRef(m, true)
	cur := g.specialGet(s, g.alloc())
	v := g.operate(bop, op, nil, value, cur, cur, pos)
	g.specialSet(s, v, int(m.Start))
	return g.place(v, dst)
}

// specialUpdate compiles ++m, m++, --m and m--.
func (g *gen) specialUpdate(n *ast.Update, m *ast.Member, step bytecode.ROp, keep bool, dst int) int {
	s := g.specialRef(m, true)
	cur := g.specialGet(s, g.alloc())
	return g.stepped(n, cur, step, keep, dst, func(v int) { g.specialSet(s, v, int(n.Start)) })
}

// specialCallee puts the function m names and its receiver in window w:
// super.m's this, checked, or o.#m's object.
func (g *gen) specialCallee(m *ast.Member, w int) {
	if isSuper(m.Object) {
		g.thisInto(w+1, int(m.Start))
		g.specialGet(g.specialRef(m, false), w)
		return
	}
	s := g.specialRef(m, false)
	g.emit(bytecode.MakeR(bytecode.RMove, 0, r16(w+1), r16(s.obj), 0))
	s.obj, s.pos = w+1, m.Property.Pos()
	g.specialGet(s, w)
}

// superCall compiles super(...): the parent constructed, this bound, and
// its value this, which a derived constructor's own call also puts in
// register 1.
func (g *gen) superCall(n *ast.Call, dst int) int {
	d := g.dest(dst)
	init, hasInit := g.rec.InstanceInit()
	switch {
	case n.Forward && hasInit:
		g.superForwardCounted(n, d)
	case n.Forward:
		g.at(n.TracePos())
		g.cold(bytecode.RSuperForward, d, 0, 0)
		g.forwardsArgs = true
	case wideArgs(n.Args):
		a := g.alloc()
		g.spreadArray(n.Args, a)
		g.at(n.TracePos())
		g.cold(bytecode.RSuperSpread, d, a, 0)
	default:
		w := g.allocN(len(n.Args))
		g.args(n.Args, w)
		g.at(n.TracePos())
		g.cold(bytecode.RSuperCall, d, len(n.Args), w)
	}
	if hasInit {
		g.instanceInit(init, d)
	}
	return d
}

// superForwardMax is the most arguments superForwardCounted hands on by a
// super call of their count.
const superForwardMax = 4

// superForwardCounted compiles the super call of a derived class that
// declares no constructor but has members to give its instances: the call's
// own arguments handed on, as super_forward hands them, by a super_call of
// each count up to superForwardMax and super_forward past it.
//
// A constructor that only forwards is passed over by native code, which
// constructs its parent in its place (the VM's jitRegForwardsSuper). One that
// goes on to its initializer has code to run after the parent, and its super
// must be a call native code makes, which a count known at the call is.
func (g *gen) superForwardCounted(n *ast.Call, d int) {
	none, count := g.alloc(), g.alloc()
	g.emit(bytecode.MakeR(bytecode.RLoadUndef, 0, r16(none), 0, 0))
	g.emit(bytecode.MakeR(bytecode.RArgsLen, 0, r16(count), r16(none), 0))
	w := g.allocN(superForwardMax)
	key := g.alloc()
	end := g.newMark()
	for argc := range superForwardMax + 1 {
		next := g.newMark()
		g.jump(bytecode.MakeR(bytecode.RJSNeI, 0, r16(count), uint16(argc), 0), next, true)
		for i := range argc {
			g.number(float64(i), key)
			g.emit(bytecode.MakeR(bytecode.RArgsIndex, 0, r16(w+i), r16(none), r16(key)))
		}
		g.at(n.TracePos())
		g.cold(bytecode.RSuperCall, d, argc, w)
		g.jump(bytecode.MakeR(bytecode.RJmp, 0, 0, 0, 0), end, false)
		g.bind(next)
	}
	g.at(n.TracePos())
	g.cold(bytecode.RSuperForward, d, 0, 0)
	g.forwardsArgs = true
	g.bind(end)
}

// instanceInit compiles the call of the class's instance initializer, which
// upvalue init holds, on this, in register this: what gives the instance its
// private methods and its fields.
func (g *gen) instanceInit(init uint32, this int) {
	w := g.window(2)
	g.emit(bytecode.MakeRBC(bytecode.RGetUpval, 0, r16(w), init))
	g.emit(bytecode.MakeR(bytecode.RMove, 0, r16(w+1), r16(this), 0))
	g.emit(bytecode.MakeR(bytecode.RCallMW, 0, r16(w), r16(w), g.callSite(bytecode.RCallMW)))
}

// deleteSuper compiles delete super.x and delete super[k], which throw
// once the reference is made: this checked, then the key evaluated.
func (g *gen) deleteSuper(n *ast.Unary, m *ast.Member) {
	if m.Computed {
		g.cold(bytecode.RCheckThis, 0, 0, 0)
		g.discard(m.Property)
	}
	g.at(int(n.Start))
	g.cold(bytecode.RDeleteSuper, 0, 0, 0)
}

// privateIn compiles #x in o, its cache site its own: the site may hold a
// member no read or write of the class's could take from it, an accessor
// or a method, which only its presence is asked of.
func (g *gen) privateIn(pn *ast.PrivateName, obj ast.Expr, pos, dst int) int {
	o := g.expr(obj, -1)
	k := g.privateKey(pn)
	d := g.dest(dst)
	g.at(pos)
	g.keyedSite(g.cold(bytecode.RPrivateIn, d, o, k))
	return d
}

// classSlot is the register of a class scope's binding in slot.
func (g *gen) classSlot(slot int32) int {
	if slot < 0 || int(slot) >= len(g.slotReg) || g.slotReg[slot] < 0 {
		// layout gives each of a class's bindings a register.
		panic("regcomp: a class binding without a register")
	}
	return int(g.slotReg[slot])
}

// classNamed compiles e, where it is an anonymous class, named after the key
// in register k, and reports whether it was one. Any other function is named
// once it is made, as nothing can read it before.
func (g *gen) classNamed(e ast.Expr, k int) (int, bool) {
	cls, ok := e.(*ast.ClassLit)
	if !ok || cls.Name != nil || g.err != "" {
		return 0, false
	}
	return g.class(cls, -1, k), true
}

// class compiles class cls into dst, as compileClass makes it. name is the
// register of the key an anonymous class is named after where only running
// it says the key (computed), or -1: the class has its name before any of
// its elements is defined, which its static fields and blocks can read and
// a static member called name replaces.
func (g *gen) class(cls *ast.ClassLit, dst, name int) int {
	cr := g.rec.ClassOf(cls)
	if cr == nil {
		// The walk records every class it walks.
		panic("regcomp: a class the record does not name")
	}
	var scope []int
	if cr.Self >= 0 {
		scope = append(scope, g.classSlot(cr.Self))
	}
	for _, p := range cr.Privates {
		scope = append(scope, g.classSlot(int32(p.Slot)))
	}
	if cr.Install >= 0 {
		scope = append(scope, g.classSlot(cr.Install))
	}
	if cr.InitSlot >= 0 {
		scope = append(scope, g.classSlot(cr.InitSlot))
	}
	for _, k := range cr.Keys {
		if k >= 0 {
			scope = append(scope, g.classSlot(k))
		}
	}
	// Each evaluation's bindings are new ones, which its closures keep. In
	// a loop those of the evaluation before are closed first, which one
	// that threw left where it was.
	closeScope := func() {
		for _, r := range scope {
			if g.capturedReg(r) {
				g.cold(bytecode.RCloseRegs, r, 1, 0)
			}
		}
	}
	if g.inLoop() {
		closeScope()
	}
	if cr.Self >= 0 {
		r := g.classSlot(cr.Self)
		g.emit(bytecode.MakeR(bytecode.RLoadUninit, 0, r16(r), 0, 0))
	}
	g.classes++
	defer func() { g.classes-- }()
	parent := -1
	if cls.Extends != nil {
		parent = g.alloc()
		g.into(cls.Extends, parent)
	}
	for _, p := range cr.Privates {
		r := g.classSlot(int32(p.Slot))
		g.at(cls.Start)
		g.far(g.cold(bytecode.RPrivateName, r, int(g.name16(p.Name)), 0), p.Name)
	}
	install := -1
	if cr.Install >= 0 {
		install = g.classSlot(cr.Install)
		g.cold(bytecode.RNewPrivateMethods, install, 0, 0)
	}
	ctor := g.alloc()
	g.closureConst(int(cr.Ctor), ctor)
	extend := func() {
		g.at(cls.Start)
		g.cold(bytecode.RNewClass, ctor, parent, 0)
	}
	if parent >= 0 && !cr.LateParent {
		extend()
	}
	if name >= 0 {
		g.at(cls.Start)
		g.cold(bytecode.RSetFuncName, ctor, name, 0)
	}
	setSelf := func() {
		g.emit(bytecode.MakeR(bytecode.RMove, 0, r16(g.classSlot(cr.Self)), r16(ctor), 0))
	}
	if cr.Self >= 0 && !cr.LateSelf {
		setSelf()
	}
	prototype := func() int {
		p := g.alloc()
		g.getNamed(bytecode.RGetProp, p, ctor, "prototype")
		return p
	}
	fieldInit := func() {
		proto := prototype()
		fn := g.alloc()
		g.closureConst(int(cr.Init), fn)
		g.cold(bytecode.RSetHomeObject, fn, proto, 0)
		g.emit(bytecode.MakeR(bytecode.RMove, 0, r16(g.classSlot(cr.InitSlot)), r16(fn), 0))
	}
	// The fields' computed keys are evaluated among the methods and their
	// keys, in the order the elements are written, and the fields'
	// initializer, which reads them, is made after them.
	field, keyed := 0, slices.ContainsFunc(cr.Keys, func(slot int32) bool { return slot >= 0 })
	fieldKeys := func(before int) {
		for ; field < len(cls.Fields) && field < len(cr.Keys) && cls.Fields[field].Start < before; field++ {
			if cr.Keys[field] < 0 {
				continue
			}
			key, t := cls.Fields[field].Key, g.alloc()
			g.into(key, t)
			g.at(key.Pos())
			g.cold(bytecode.RToPropertyKey, t, 0, 0)
			g.emit(bytecode.MakeR(bytecode.RMove, 0, r16(g.classSlot(cr.Keys[field])), r16(t), 0))
		}
	}
	if cr.Init >= 0 && !keyed {
		fieldInit()
	}
	for i, m := range cls.Members {
		if g.err != "" {
			break
		}
		if i >= len(cr.Members) || cr.Members[i] < 0 {
			continue
		}
		if keyed {
			fieldKeys(m.Start)
		}
		g.classMember(m, int(cr.Members[i]), ctor, install, prototype)
	}
	if keyed {
		fieldKeys(math.MaxInt)
	}
	if cr.LateParent {
		extend()
	}
	if cr.LateSelf {
		setSelf()
	}
	if cr.Init >= 0 && keyed {
		fieldInit()
	}
	for _, st := range cr.Statics {
		if g.err != "" {
			break
		}
		w := g.window(2)
		g.closureConst(int(st.Const), w)
		g.cold(bytecode.RSetHomeObject, w, ctor, 0)
		g.emit(bytecode.MakeR(bytecode.RMove, 0, r16(w+1), r16(ctor), 0))
		pos := cls.Start
		if st.Field >= 0 && int(st.Field) < len(cls.Fields) {
			pos = cls.Fields[st.Field].Start
		}
		g.at(pos)
		g.emit(bytecode.MakeR(bytecode.RCallMW, 0, r16(w), r16(w), g.callSite(bytecode.RCallMW)))
	}
	if !g.inLoop() {
		closeScope()
	}
	return g.place(ctor, dst)
}

// capturedReg reports whether a closure may capture the binding in register r.
func (g *gen) capturedReg(r int) bool {
	for slot, sr := range g.slotReg {
		if int(sr) == r {
			return slot < len(g.fn.Locals) && g.fn.Locals[slot].Captured
		}
	}
	return false
}

// classMember defines member m, whose function is constant k, on the class
// ctor: a method or an accessor of the prototype or of the class, keyed by
// a name, a computed key or a private name.
func (g *gen) classMember(m ast.Property, k, ctor, install int, prototype func() int) {
	key := ""
	if !m.Computed {
		key = keyName(m.Key)
	}
	nameKind := 0
	switch m.Kind {
	case ast.PropGet:
		nameKind = 1
	case ast.PropSet:
		nameKind = 2
	}
	if pn, private := m.Key.(*ast.PrivateName); private && !m.Static {
		proto := prototype()
		fn := g.alloc()
		g.closureConst(k, fn)
		g.cold(bytecode.RSetHomeObject, fn, proto, 0)
		sub := bytecode.RAddPrivateMethod
		switch m.Kind {
		case ast.PropGet:
			sub = bytecode.RAddPrivateGetter
		case ast.PropSet:
			sub = bytecode.RAddPrivateSetter
		}
		g.cold(sub, install, fn, g.privateKey(pn))
		return
	}
	target := ctor
	if !m.Static {
		target = prototype()
	}
	if m.Computed {
		kr := g.alloc()
		g.into(m.Key, kr)
		g.at(m.Key.Pos())
		g.cold(bytecode.RToPropertyKey, kr, 0, 0)
		fn := g.alloc()
		g.closureConst(k, fn)
		g.cold(bytecode.RSetFuncName, fn, kr, nameKind)
		g.cold(bytecode.RSetHomeObject, fn, target, 0)
		sub := bytecode.RClassIndex
		switch m.Kind {
		case ast.PropGet:
			sub = bytecode.RClassGetterIndex
		case ast.PropSet:
			sub = bytecode.RClassSetterIndex
		}
		g.cold(sub, target, kr, fn)
		return
	}
	fn := g.alloc()
	g.closureConst(k, fn)
	g.cold(bytecode.RSetHomeObject, fn, target, 0)
	if pn, private := m.Key.(*ast.PrivateName); private {
		sub := bytecode.RDefinePrivateMethod
		switch m.Kind {
		case ast.PropGet:
			sub = bytecode.RDefinePrivateGetter
		case ast.PropSet:
			sub = bytecode.RDefinePrivateSetter
		}
		g.cold(sub, target, fn, g.privateKey(pn))
		return
	}
	sub := bytecode.RDefineMethod
	switch m.Kind {
	case ast.PropGet:
		sub = bytecode.RClassGetter
	case ast.PropSet:
		sub = bytecode.RClassSetter
	}
	g.far(g.cold(sub, target, fn, int(g.name16(key))), key)
}

// keyName is the name a key that is not computed gives a class's member,
// as the walk's propKeyName gives it.
func keyName(key ast.Expr) string {
	switch k := key.(type) {
	case *ast.Ident:
		return k.Name
	case *ast.StringLit:
		return k.Value
	case *ast.NumberLit:
		return jsnum.FormatFloat(k.Value)
	case *ast.PrivateName:
		return "#" + k.Name
	}
	return ""
}

// fieldInit compiles one field of a field initializer: created on this,
// a private one added, as compileFieldInit makes it.
func (g *gen) fieldInit(n *ast.FieldInit) {
	this := g.thisExpr(&ast.This{Start: n.Start}, -1)
	if pn, private := n.Key.(*ast.PrivateName); private {
		v := g.expr(n.Value, -1)
		k := g.privateKey(pn)
		g.at(int(n.Start))
		g.keyedSite(g.cold(bytecode.RDefinePrivate, this, v, k))
		return
	}
	if !n.Computed {
		name := keyName(n.Key)
		v := g.expr(n.Value, -1)
		g.at(int(n.Start))
		g.keyedSite(g.far(g.emit(bytecode.MakeR(bytecode.RDefineField, 1, r16(this), r16(v), g.name16(name))), name))
		return
	}
	k := g.alloc()
	g.into(n.Key, k)
	g.at(n.Key.Pos())
	g.cold(bytecode.RToPropertyKey, k, 0, 0)
	v, named := g.classNamed(n.Value, k)
	if !named {
		v = g.expr(n.Value, -1)
		if anonymousFn(n.Value) {
			if g.isBinding(v) {
				v = g.place(v, g.alloc())
			}
			g.cold(bytecode.RSetFuncName, v, k, 0)
		}
	}
	g.at(int(n.Start))
	g.keyedSite(g.cold(bytecode.RDefineIndex, this, k, v))
}

// installPrivate compiles the installation of the class's private methods
// on this.
func (g *gen) installPrivate(n *ast.InstallPrivateMethods) {
	l := g.expr(n.Binding, -1)
	this := g.alloc()
	g.thisInto(this, n.Start)
	g.at(int(n.Start))
	g.cold(bytecode.RInstallPrivateMethods, l, this, 0)
}

// newTarget compiles new.target.
func (g *gen) newTarget(dst int) int {
	d := g.dest(dst)
	g.cold(bytecode.RNewTarget, d, 0, 0)
	return d
}
