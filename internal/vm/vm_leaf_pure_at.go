package vm

import (
	"github.com/go-quickjs/go-quickjs/internal/bytecode"
	"github.com/go-quickjs/go-quickjs/internal/heap"
)

// vm_leaf_pure.go's, from the evaluation of a pure body on, in a file of
// its own after the layout lock's pad PC (vm_leaf_pure_a_layoutpad.go), so
// that what the files before it add moves none of it (docs/optimizing.md,
// "The layout lock").

// pureCallAt is pureCall of a body depth calls in, which may store only
// where mayStore says that nothing that called it can give up afterwards.
// It evaluates the body's register code (the register compiler's pureBody), its
// registers a window of the runtime's stack above every frame's, each
// depth of pure calls above the one that called it: register 1 the this,
// the parameters' from 2, the arguments read where the caller has them.
func (r *Runtime) pureCallAt(callee Object, fd *funcData, this Value, args []Value, depth int, mayStore bool) (Value, bool) {
	cl := fd.closure
	c := cl.reg
	if c == nil && cl.regTaken {
		// As its next call finds it (idleLook), and not a miss of the
		// body that calls it here.
		c = r.regOf(cl)
	}
	// An arrow is marked pure by the compiler only where its body never
	// reads this, so the this it is called with does not matter.
	if c == nil || depth == 0 && r.checkDue(c) || c.rc.Leaf != bytecode.LeafPure || cl.pureMiss >= pureMissLimit || len(fd.extra.with()) > 0 || fd.extra.evalVars() != 0 {
		return Undefined, false
	}
	if cl.fn.CoerceThis && !this.IsObject() {
		// A sloppy body called without an object for this -- a plain
		// call, f() -- whose this a frame makes: a miss, so that its calls
		// are planned (planCall), the register code's entry making the
		// global object its this, rather than each tried here and then made
		// by runFD.
		cl.pureMiss++
		return Undefined, false
	}
	if jitBuilt {
		cl.jitRanFrameless()
	}
	rc := c.rc
	base := r.stackTop + depth*bytecode.PureRegs
	if base+bytecode.PureRegs > len(r.stack) {
		// The next call has the room. This one is left to a frame: with
		// nothing used after the growth, the function keeps nothing in
		// memory for it.
		r.growStack(base + bytecode.PureRegs)
		return Undefined, false
	}
	if base+bytecode.PureRegs > r.stackHigh {
		r.stackHigh = base + bytecode.PureRegs
	}
	regs := r.stack[base : base+bytecode.PureRegs : base+bytecode.PureRegs]
	regs[1] = this
	for i := range cl.fn.ParamCount {
		regs[2+i] = arg(args, i)
	}
	code := rc.Code
	miss := func() (Value, bool) {
		cl.pureMiss++
		return Undefined, false
	}
	// A store, or a call of a body that may store, only where nothing
	// after it can give up (PureTail).
	tail := int(rc.PureTail)
	for pc := 0; pc < len(code); pc++ {
		w := code[pc]
		switch op := w.Op(); op {
		case bytecode.RMove:
			regs[w.A()] = regs[w.B()]
		case bytecode.RLoadInt:
			regs[w.A()] = Int32(int32(w.BC()))
		case bytecode.RLoadConst:
			regs[w.A()] = cl.consts[w.BC()]
		case bytecode.RLoadUndef:
			regs[w.A()] = Undefined
		case bytecode.RLoadNull:
			regs[w.A()] = Null
		case bytecode.RLoadTrue:
			regs[w.A()] = True
		case bytecode.RLoadFalse:
			regs[w.A()] = False
		case bytecode.RLoadEmpty:
			regs[w.A()] = Str(emptyString)
		case bytecode.RGetProp, bytecode.RGetPropNext:
			o := regs[w.B()]
			if !o.IsObject() {
				return miss()
			}
			ob, ic := o.Object(), &cl.ic[w.C()]
			v, ok := r.cacheOwn(ic, ob)
			if !ok {
				name := cl.names[c.siteName[w.C()]]
				learns := r.jitLearnsNow()
				if v, ok = r.ownScan(ic, ob, name); !ok {
					v, ok = r.cachedData(ic, ob, name)
				}
				r.regFilled(cl, learns)
				if !ok {
					return miss()
				}
			}
			regs[w.A()] = v
		case bytecode.RGetMethodW:
			// A method, read above its receiver: mostly the prototype's,
			// which the cache answers and a scan of the receiver's own
			// table would not.
			o := regs[w.B()]
			if !o.IsObject() {
				return miss()
			}
			ob, name := o.Object(), cl.names[c.siteName[w.C()]]
			learns := r.jitLearnsNow()
			v, ok := r.cachedData(&cl.ic[w.C()], ob, name)
			r.regFilled(cl, learns)
			if !ok {
				if v, ok = r.plainOwn(ob, name); !ok {
					return miss()
				}
			}
			regs[w.A()], regs[w.A()+1] = v, o
		case bytecode.RCallW, bytecode.RCallMW, bytecode.RCallWT:
			a, n := int(w.A()), int(w.X())
			recv := Undefined
			if op == bytecode.RCallMW {
				recv = regs[a+1]
			}
			// A tail call is a call here: a frameless body has no frame to
			// give up, and how deep pure calls go is bounded.
			v, ok := r.pureInvoke(regs[a], recv, regs[a+2:a+2+n], depth, mayStore && pc+1 >= tail)
			if !ok {
				// A store refused below is the miss of the body that called
				// where it could not store, not of a body that was itself
				// called so: that one's caller is answerable.
				if r.pureRefused && !mayStore {
					return Undefined, false
				}
				r.pureRefused = false
				return miss()
			}
			regs[w.B()] = v
		case bytecode.RNewW:
			a, n := int(w.A()), int(w.X())
			v, ok := r.pureConstruct(regs[a], regs[a+2:a+2+n])
			if !ok {
				return miss()
			}
			regs[w.B()] = v
		case bytecode.RSetProp:
			// A write the site's cache answers -- to a property the object
			// has, or one it adds as objects of its shape did before -- is
			// made, calling nothing; anything else gives up before writing.
			// A store where the caller could still give up is refused, but is
			// not this body's miss: called where it may store, it can.
			if !mayStore {
				r.pureRefused = true
				return Undefined, false
			}
			o := regs[w.A()]
			if !o.IsObject() {
				return miss()
			}
			ob, e := o.Object(), &cl.ic[w.C()]
			// An entry for a setter calls it, which no pure body may.
			if s := r.objShape(ob); s == nil || s != e.shape || e.getter {
				return miss()
			}
			if e.next == nil {
				if verifyShapes {
					r.checkShape(ob)
				}
				r.storeProp(ob, e.idx, regs[w.B()])
			} else if r.cacheAdds(e, ob) {
				if verifyShapes {
					r.verifyStoreCache(e, ob, cl.names[c.siteName[w.C()]])
				}
				r.objAppendTransition(ob, regs[w.B()], e.next)
			} else {
				return miss()
			}
		case bytecode.RAddProp, bytecode.RAddPropI:
			// o.k += b and o.k++ of a number the object has, as their
			// handlers' fast paths make them: a store, refused as set_prop
			// refuses one.
			if !mayStore {
				r.pureRefused = true
				return Undefined, false
			}
			b := Int32(w.SB())
			if op == bytecode.RAddProp {
				b = regs[w.B()]
			}
			o := regs[w.A()]
			if !o.IsObject() || !b.IsNumber() {
				return miss()
			}
			ob := o.Object()
			e := &cl.ic[w.C()]
			h := r.head(ob)
			if r.headShape(h) != e.ownShape {
				return miss()
			}
			p := r.headSlot(h, e.idx)
			if !p.IsNumber() {
				return miss()
			}
			p.setImm(regNum(p.Number() + b.Number()))
		case bytecode.RGetLength:
			switch v := regs[w.B()]; {
			case v.IsString():
				regs[w.A()] = Int(r.strLen(v.String()))
			case v.IsObject() && r.objClass(v.Object()) == ClassArray:
				regs[w.A()] = Uint32(r.objArrayLen(v.Object()))
			default:
				return miss()
			}
		case bytecode.RGetGlobal:
			v, ok := r.pureGlobal(cl, uint32(w.C()), cl.names[regNameIdx(c, pc, w.B())])
			if !ok {
				return miss()
			}
			regs[w.A()] = v
		case bytecode.RAdd, bytecode.RSub, bytecode.RMul, bytecode.RBitAnd, bytecode.RBitOr, bytecode.RBitXor,
			bytecode.RShl, bytecode.RShr, bytecode.RUShr:
			v, ok := pureArith(regStackOp[op], regs[w.B()], regs[w.C()])
			if !ok {
				if v, ok = pureBigArith[struct{}](r, regStackOp[op], regs[w.B()], regs[w.C()]); !ok {
					return miss()
				}
			}
			regs[w.A()] = v
		case bytecode.RBin:
			v, ok := pureArith(bytecode.Op(w.X()), regs[w.B()], regs[w.C()])
			if !ok {
				if v, ok = pureBigArith[struct{}](r, bytecode.Op(w.X()), regs[w.B()], regs[w.C()]); !ok {
					return miss()
				}
			}
			regs[w.A()] = v
		case bytecode.RAddI, bytecode.RSubI, bytecode.RAndI, bytecode.ROrI, bytecode.RXorI, bytecode.RShlI,
			bytecode.RShrI, bytecode.RUShrI, bytecode.RMulI:
			o, k := regStackOp[op], w.SC()
			switch op {
			case bytecode.RAddI:
				o = bytecode.OpAdd
			case bytecode.RSubI:
				o = bytecode.OpSub
			}
			v, ok := pureArith(o, regs[w.B()], Int32(k))
			if !ok {
				return miss()
			}
			regs[w.A()] = v
		case bytecode.RAddI32, bytecode.RSubI32, bytecode.RAddII32:
			// (x + y) | 0, (x - y) | 0, (x + k) | 0: the operator, then
			// the | 0, as the int32 forms' slow path makes them.
			var v Value
			var ok bool
			switch {
			case op == bytecode.RAddI32:
				v, ok = pureArith(bytecode.OpAdd, regs[w.B()], regs[w.C()])
			case op == bytecode.RSubI32:
				v, ok = pureArith(bytecode.OpSub, regs[w.B()], regs[w.C()])
			case w.X() == bytecode.RAddII32Sub:
				v, ok = pureArith(bytecode.OpSub, regs[w.B()], Int32(-w.SC()))
			default:
				v, ok = pureArith(bytecode.OpAdd, regs[w.B()], Int32(w.SC()))
			}
			if ok {
				v, ok = pureArith(bytecode.OpBitOr, v, Int32(0))
			}
			if !ok {
				return miss()
			}
			regs[w.A()] = v
		case bytecode.RInc, bytecode.RDec:
			v := regs[w.B()]
			if !v.IsNumber() {
				return miss()
			}
			if op == bytecode.RInc {
				regs[w.A()] = Float(v.Number() + 1)
			} else {
				regs[w.A()] = Float(v.Number() - 1)
			}
		case bytecode.RUnary:
			v := regs[w.B()]
			switch bytecode.Op(w.X()) {
			case bytecode.OpNeg:
				if !v.IsNumber() {
					return miss()
				}
				regs[w.A()] = Float(-v.Number())
			case bytecode.OpNot:
				regs[w.A()] = Bool(!r.Truthy(v))
			default:
				return miss()
			}
		case bytecode.RTypeof:
			regs[w.A()] = Str(r.typeofString(regs[w.B()]))
		case bytecode.RGetUpval:
			regs[w.A()] = r.getUpval(r.upvalAt(callee, uint32(w.BC())))
		case bytecode.RSetUpval:
			// Like a property's store, this is the body's last chance to give
			// up, and is refused where the caller could still give up.
			if !mayStore {
				r.pureRefused = true
				return Undefined, false
			}
			if u := r.upvalAt(callee, uint32(w.BC())); r.setUpval(u, regs[w.A()]) {
				r.heap.ObjectBarrier(heap.Ref(u))
			}
		case bytecode.RStrFreeze:
			r.strFreeze(regs[w.A()])
		case bytecode.RJmp:
			pc += int(int32(w.BC()))
		case bytecode.RJmpF:
			if !r.Truthy(regs[w.A()]) {
				pc += int(int32(w.BC()))
			}
		case bytecode.RJmpT:
			if r.Truthy(regs[w.A()]) {
				pc += int(int32(w.BC()))
			}
		case bytecode.RJSEq, bytecode.RJSNe, bytecode.RJSEqI, bytecode.RJSNeI:
			b := Int32(int32(w.SB()))
			if op == bytecode.RJSEq || op == bytecode.RJSNe {
				b = regs[w.B()]
			}
			if r.StrictEquals(regs[w.A()], b) == (op == bytecode.RJSEq || op == bytecode.RJSEqI) {
				pc += int(w.SC())
			}
		case bytecode.RJNull, bytecode.RJNotNull:
			// == null, document.all's stand-in Go's to answer, or, with
			// RNullStrict, === null: null alone.
			v := regs[w.A()]
			null := v.IsNull()
			if w.X()&bytecode.RNullStrict == 0 {
				if v.IsObject() && r.objFlags(v.object())&objHTMLDDA != 0 {
					return miss()
				}
				null = null || v.IsUndefined()
			}
			if null == (op == bytecode.RJNull) {
				pc += int(w.SC())
			}
		case bytecode.RJBool:
			if r.StrictEquals(regs[w.A()], Bool(w.X()&1 != 0)) == (w.X()&bytecode.RCmpTrue != 0) {
				pc += int(w.SC())
			}
		case bytecode.RJLt, bytecode.RJNLt, bytecode.RJLe, bytecode.RJNLe, bytecode.RJGt, bytecode.RJNGt,
			bytecode.RJGe, bytecode.RJNGe, bytecode.RJEq, bytecode.RJNe, bytecode.RJLtI, bytecode.RJNLtI,
			bytecode.RJLeI, bytecode.RJNLeI, bytecode.RJGtI, bytecode.RJNGtI, bytecode.RJGeI, bytecode.RJNGeI,
			bytecode.RJEqI, bytecode.RJNeI, bytecode.RJLtU, bytecode.RJNLtU, bytecode.RJLeU, bytecode.RJNLeU:
			j := regJumpCmp[op]
			b := Int32(int32(w.SB()))
			switch {
			case j.reg:
				b = regs[w.B()]
			case j.upval:
				b = r.getUpval(r.upvalAt(callee, uint32(w.B())))
			}
			res, ok := r.pureCompare(j.op, regs[w.A()], b)
			if !ok {
				return miss()
			}
			if res != j.not {
				pc += int(w.SC())
			}
		case bytecode.RSwitch:
			if to := c.switches[w.BC()].lookup(r, regs[w.A()], cl.consts); to >= 0 {
				pc = int(to) - 1
			}
		case bytecode.RSwitchTypeof:
			if to := c.switches[w.BC()].typeTo[typeofKind[struct{}](r, regs[w.A()])]; to >= 0 {
				pc = int(to) - 1
			}
		case bytecode.RJTypeof:
			x := w.X()
			if (typeofKind[struct{}](r, regs[w.A()]) == int(x&^bytecode.RCmpTrue)) == (x&bytecode.RCmpTrue != 0) {
				pc += int(w.SC())
			}
		case bytecode.RRet:
			return regs[w.A()], true
		case bytecode.RRetUndef:
			return Undefined, true
		default:
			return miss()
		}
	}
	return miss()
}

// pureConstruct is new F(...args) inside a pure body, made without a frame
// where F is a constructor of this realm whose body only stores its
// parameters in this (LeafSetThis), with nothing to install before it runs,
// and whose prototype property is a plain one holding an object. The object
// is made as construct makes it, and given the stores the sites' caches
// answer; anything else reports false. An object made and then given up with
// the rest of the evaluation was never seen by anything.
func (r *Runtime) pureConstruct(callee Value, args []Value) (Value, bool) {
	if !callee.IsObject() {
		return Undefined, false
	}
	o := callee.Object()
	fd := r.objFn(o)
	if fd == nil || fd.ctorKind != ctorBase || fd.bound || fd.native != nil ||
		fd.closure == nil || fd.closure.realm != r.Realm || leafKind(fd.closure) != bytecode.LeafSetThis ||
		r.objClass(o) != ClassFunction {
		return Undefined, false
	}
	p := r.objGetOwnVisible(o, atomPrototype)
	if !p.ok() || p.flags()&propAccessor != 0 || !p.value().IsObject() {
		return Undefined, false
	}
	proto := p.value().Object()
	root := r.shapes.ctorRoot(o, fd, proto)
	obj := r.newOrdinary(fd, root, proto, root.roomFor(fd))
	if !r.leafStores(fd.closure, obj, args) {
		return Undefined, false
	}
	root.noteBuilt(fd, int(r.objValn(obj)))
	return Obj(obj), true
}

// The built-ins the interpreter and native code call without a frame, as
// they call nothing and cannot throw where they are applied (elemOp): the
// array methods a pure body may call, the collections' lookups and additions
// (collectionOp), and the leaves past elemRandom (leafOps) -- the
// collections' deletions, the weak ones' operations, Date.now, String and
// Number of a primitive, Boolean of any value. Each declares its own where
// it is made (setElemOp).
const (
	elemPush = iota + 1
	elemPop
	elemMapGet
	elemMapHas
	elemMapSet
	elemSetHas
	elemSetAdd
	elemRandom
	elemMapDelete
	elemSetDelete
	elemDateNow
	elemWeakMapGet
	elemWeakMapHas
	elemWeakMapSet
	elemWeakMapDelete
	elemWeakSetHas
	elemWeakSetAdd
	elemWeakSetDelete
	elemStringOf
	// Number(x) and Boolean(x) called, of a primitive and of any value.
	elemNumberOf
	elemBooleanOf
	// Map.prototype.size's getter and Set.prototype.size's (sizeleaf.go).
	elemMapSize
	elemSetSize
	// Each DataView type has a getter and a setter (dataview.go).
	elemViewFirst
)

const (
	// Native leaves: the built-in's own function, called without a frame
	// where its op's check says it runs no script, throws nothing and keeps
	// nothing (leafChecks). String.prototype's methods on a string, and
	// String's of numbers; Number's; Array.prototype's searches.
	elemStrAt = elemViewFirst + 2*uint8(len(dataViewTypes)) + iota
	elemStrCharAt
	elemStrCharCodeAt
	elemStrCodePointAt
	elemStrIndexOf
	elemStrLastIndexOf
	elemStrIncludes
	elemStrStartsWith
	elemStrEndsWith
	elemStrSlice
	elemStrSubstring
	elemStrSubstr
	elemStrToUpperCase
	elemStrToLowerCase
	elemStrTrim
	elemStrTrimStart
	elemStrTrimEnd
	elemStrIsWellFormed
	elemStrToWellFormed
	elemStrConcat
	elemStrRepeat
	elemStrPadStart
	elemStrPadEnd
	elemStrNormalize
	elemStrLocaleCompare
	elemStrFromCharCode
	elemStrFromCodePoint
	// Number's: Number.isInteger, isSafeInteger, isFinite and isNaN, of any
	// value; the global isNaN, isFinite, parseInt and parseFloat, of
	// primitives; Number.prototype's toString, valueOf, toFixed,
	// toExponential and toPrecision, on a number.
	elemNumIsInteger
	elemNumIsSafeInteger
	elemNumIsFinite
	elemNumIsNaN
	elemIsNaN
	elemIsFinite
	elemParseInt
	elemParseFloat
	elemNumToString
	elemNumValueOf
	elemNumToFixed
	elemNumToExponential
	elemNumToPrecision
	// Array.prototype's indexOf, lastIndexOf and includes, on an array
	// whose elements are all there is to its indices (searchElems).
	elemArrIndexOf
	elemArrLastIndexOf
	elemArrIncludes
	// RegExp.prototype's exec and test, on a RegExp neither global nor
	// sticky, of a primitive, where the match calls nothing and cannot fail
	// (regexpleaf.go). Next to the searches, which native code's calls
	// of Go do not make without a frame either (jitLeafOp).
	elemRegExpExec
	elemRegExpTest
	// Object.prototype.hasOwnProperty, on an object no proxy nor module
	// namespace, of a key no object (hasownleaf.go).
	elemObjHasOwn
	// Array.isArray, of anything but a proxy (isarrayleaf.go).
	elemArrIsArray
	// Object.create of a prototype alone, an object or null
	// (createleaf.go).
	elemObjCreate
	// Native leaves a construction applies too, where new.target is the
	// built-in itself (constructWithTarget): its call and its construction
	// are the same, as Array's are. Array(...) and new Array(...).
	elemArrayNew
	elemLeafEnd
)

// elemNewFirst is the first native leaf a construction applies.
const elemNewFirst = elemArrayNew

// elemNativeFirst is the first native leaf's op. A call applies a native
// leaf itself (leafChecks), never by pureElemOp.
const elemNativeFirst = elemStrAt

// The kinds of built-in whose call of one argument the native handlers
// answer themselves (funcData's callOp): String.prototype's at, charAt,
// charCodeAt and codePointAt, each its own, in their elemOps' order, so
// that the handlers tell them apart as they told their elemOps (the
// first, callOpStrUnit, and the three after it); its indexOf, includes,
// startsWith and endsWith; RegExp.prototype.test; String.prototype.search;
// and Array.prototype.join.
const (
	callOpStrUnit   = 1
	callOpStrSearch = callOpStrUnit + 3 + iota
	callOpRegExpTest
	callOpStrSearchRegExp
	callOpArrJoin
)

// pureElemOp is the built-in push or pop called from a pure body, where it
// may store and the array is one the built-in's own fast path takes: a dense
// array of its own, whose push adds elements at the end and whose pop takes
// the last one off, calling nothing. It reports false for anything else.
func (r *Runtime) pureElemOp(op uint8, this Value, args []Value, mayStore bool) (Value, bool) {
	if op > elemPop {
		return r.collectionOp(op, this, args, mayStore)
	}
	if !mayStore {
		r.pureRefused = true
		return Undefined, false
	}
	if op == elemPush {
		return r.pushDense(this, args)
	}
	if op == elemPop {
		if o := r.plainArray(this); o != 0 {
			return r.popDense(o)
		}
	}
	return Undefined, false
}

// pushDense adds elements at the end of an array that takes them: a plain
// one (plainArray), extensible, its length writable.
func (r *Runtime) pushDense(this Value, args []Value) (Value, bool) {
	if !this.IsObject() {
		return Undefined, false
	}
	o := this.object()
	h := r.head(o)
	f := headFlags(h)
	const takes = objExtensible | objArrayLengthWritable
	s := r.headShape(h)
	if headClass(h) != ClassArray || f&(takes|objHasSparseElements) != takes || s == nil || s.proto != r.proto.array {
		return Undefined, false
	}
	n := int64(r.refs.ElemsLen(h)) + int64(len(args))
	if n > maxArrayLength || headFlags(r.head(s.proto))&objElemsWatched == 0 && !r.noInheritedIndices(o) {
		return Undefined, false
	}
	if f&objSharedElems != 0 {
		r.objUnshareElems(o)
	}
	if len(args) == 1 {
		v := args[0].HeapValue()
		if va := r.refs.ElemsEnd(h); va == nil {
			if !r.objAppendElemGrow(o, args[0]) {
				return Undefined, false
			}
		} else if end := heap.AppendElem(h, va, v); v.IsHeapRef() {
			r.heap.ElementBarrier(r.refs.ElemsStore(h), va, end)
		}
	} else if !r.heap.AppendElems(h, heapValues(args)) && !r.objAppendElemsGrow(o, args) {
		return Undefined, false
	}
	return Float(float64(n)), true
}

// popDense removes an own last element from an array with writable length.
func (r *Runtime) popDense(o Object) (Value, bool) {
	h := r.head(o)
	n := r.refs.ElemsLen(h)
	if n == 0 || headFlags(h)&objArrayLengthWritable == 0 {
		return Undefined, false
	}
	n--
	v := Value(r.refs.Elem(h, n))
	if isHole(v) {
		return Undefined, false
	}
	if headFlags(h)&objSharedElems != 0 {
		r.objUnshareElems(o)
	}
	if !r.refs.CutElems(h, n) {
		r.objSetElemsLen(o, int(n))
	}
	return v, true
}

// pureGlobal is get_global's fast paths: a script-level lexical binding
// already initialized, or a plain data property of the global environment's
// own table, which the site may already know the place of.
func (r *Runtime) pureGlobal(cl *closure, at uint32, name Atom) (Value, bool) {
	const plain = propAccessor | propPrivate | propDeleted | propUninit
	if at == 0 {
		// No site (regNoteGlobal): none of the leaf's to read.
		return Undefined, false
	}
	site := &cl.ic[at]
	// The environment the site found the name in, as the interpreter's read
	// takes it (see propCache): no scope to ask for, no key to compare.
	if env := site.p1; env != 0 && (r.objValn(r.globalLex) == 0 || !r.lexShadows(name)) {
		if i := uint(site.idx); i < uint(int(r.objValn(env))) {
			if p := r.objShape(env).keys[i]; p.flags&plain == 0 {
				return r.objVals(env)[i], true
			}
		}
	}
	return r.pureGlobalSlow(cl, site, name)
}

// pureGlobalSlow is pureGlobal where the site has not got the slot.
func (r *Runtime) pureGlobalSlow(cl *closure, site *propCache, name Atom) (Value, bool) {
	const plain = propAccessor | propPrivate | propDeleted | propUninit
	env := cl.scope()
	if r.objValn(r.globalLex) != 0 {
		if p := r.globalLexProp(env, name); p.ok() {
			if p.value().IsUninitialized() {
				return Undefined, false
			}
			return p.value(), true
		}
	}
	if i := uint(site.idx); i < uint(int(r.objValn(env))) {
		if p := r.objShape(env).keys[i]; p.key == name && p.flags&plain == 0 {
			if site.p1 != env {
				r.cacheGlobal(site, env)
			}
			return r.objVals(env)[i], true
		}
	}
	if i := r.objFindOwn(env, name); i >= 0 {
		if p := r.objShape(env).keys[i]; p.flags&plain == 0 {
			r.noteGlobalSlot(site, env, i)
			return r.objVals(env)[i], true
		}
	}
	return Undefined, false
}

// pureArith is an arithmetic or bitwise operator on two numbers, and false
// for anything else.
func pureArith(op bytecode.Op, a, b Value) (Value, bool) {
	if !a.IsNumber() || !b.IsNumber() {
		return Undefined, false
	}
	x, y := a.Number(), b.Number()
	switch op {
	case bytecode.OpAdd:
		return Float(x + y), true
	case bytecode.OpSub:
		return Float(x - y), true
	case bytecode.OpMul:
		return Float(x * y), true
	case bytecode.OpDiv:
		return Float(x / y), true
	case bytecode.OpBitAnd:
		return Int32(toInt32(x) & toInt32(y)), true
	case bytecode.OpBitOr:
		return Int32(toInt32(x) | toInt32(y)), true
	case bytecode.OpBitXor:
		return Int32(toInt32(x) ^ toInt32(y)), true
	case bytecode.OpShl:
		return Int32(toInt32(x) << (uint32(toInt32(y)) & 31)), true
	case bytecode.OpShr:
		return Int32(toInt32(x) >> (uint32(toInt32(y)) & 31)), true
	case bytecode.OpUShr:
		return Uint32(uint32(toInt32(x)) >> (uint32(toInt32(y)) & 31)), true
	}
	return Undefined, false
}

// pureCompare is a comparison that runs nothing: two numbers ordered,
// strict equality of anything, and == of two primitives. It reports false
// in ok for anything else -- an object, whose valueOf could be called, or
// strings ordered.
func (r *Runtime) pureCompare(op bytecode.Op, a, b Value) (res, ok bool) {
	if a.IsNumber() && b.IsNumber() {
		// Two numbers are equal, loosely or strictly, as floats are: NaN
		// to nothing, and 0 to -0.
		switch op {
		case bytecode.OpEq, bytecode.OpStrictEq:
			return a.Number() == b.Number(), true
		case bytecode.OpNe, bytecode.OpStrictNe:
			return a.Number() != b.Number(), true
		}
		return compareFloats(op, a.Number(), b.Number()), true
	}
	switch op {
	case bytecode.OpStrictEq:
		return r.StrictEquals(a, b), true
	case bytecode.OpStrictNe:
		return !r.StrictEquals(a, b), true
	case bytecode.OpEq, bytecode.OpNe:
		if a.IsObject() || b.IsObject() {
			return false, false
		}
		eq, err := r.looseEquals(a, b)
		if err != nil {
			return false, false
		}
		return eq == (op == bytecode.OpEq), true
	}
	if !a.IsNumber() || !b.IsNumber() {
		return pureBigCompare[struct{}](r, op, a, b)
	}
	return compareFloats(op, a.Number(), b.Number()), true
}

// pureInvoke is a call inside a pure body, made without a frame where it can
// be: a Math function given numbers, as a call from the interpreter
// would apply it, a body that only reads one property of this, or another
// pure one. It reports false for any other callee.
func (r *Runtime) pureInvoke(callee, this Value, args []Value, depth int, mayStore bool) (Value, bool) {
	if !callee.IsObject() {
		return Undefined, false
	}
	fd := r.objFn(callee.Object())
	if fd == nil {
		return Undefined, false
	}
	if fd.mathOp != 0 {
		if v, ok := r.mathCall(fd.mathOp, args); ok {
			return v, true
		}
	}
	if op := fd.elemOp; op >= elemNativeFirst {
		if r.meter != nil || !leafChecks[op](r, this, args) {
			return Undefined, false
		}
		v, err := r.callNative(fd, this, args)
		return v, err == nil
	} else if op != 0 {
		return r.pureElemOp(op, this, args, mayStore)
	}
	if fd.native != nil || fd.bound || fd.closure == nil || fd.closure.realm != r.Realm ||
		!fd.closure.fn.DirectCall {
		return Undefined, false
	}
	switch leafKind(fd.closure) {
	case bytecode.LeafPure:
		if depth+1 >= pureCallDepth {
			return Undefined, false
		}
		return r.pureCallAt(callee.Object(), fd, this, args, depth+1, mayStore)
	case bytecode.LeafGetThis, bytecode.LeafGetThisLength, bytecode.LeafGetThisIndex:
		if !this.IsObject() || fd.arrow {
			return Undefined, false
		}
		return r.leafCall(fd.closure, this.Object(), args)
	}
	return Undefined, false
}
