package vm

import (
	"math"
	"strings"
	"unsafe"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
	"github.com/go-quickjs/go-quickjs/internal/heap"
)

// Materializing a compiled template.
//
// A bytecode.Function refers to names and constants by index into tables of
// plain strings and numbers, because the compiler must not depend on the value
// representation. A runtime converts those tables once into atoms and values,
// and keeps the result with what the template's closures share (closureCode),
// so that a property access in a loop costs an array index rather than a hash
// lookup.
//
// It does so one function at a time. A program's own code is prepared as it is
// about to run (prepareIn), and a function's as it first runs in the runtime,
// with its register code (regExtend). Preparing a function gives each function
// it makes a template with no tables, which is all that making a closure of
// one reads; a function inside one that has not run has nothing at all. Only a
// function whose code another runtime sharing the program has built is given
// its tables sooner, as a closure of it is made, which learns its code then
// (planCall). So a
// runtime pays for the functions of a program that run in it and for those
// they make, and not for the rest, most of a bundle's. V8 is alike: it makes
// a function's SharedFunctionInfo as it compiles the function around it.
//
// What a closure shows of itself without running -- its name, length and text,
// its position in a stack trace -- is the compiled Function's, shared by the
// runtimes running it and never changed by them. The tables are a runtime's
// own, made on its goroutine alone.

// prepare converts a compiled template into a closure ready to run.
func (r *Runtime) prepare(fn *bytecode.Function) *closure {
	return r.prepareIn(fn, 0)
}

// prepareIn is prepare for code that resolves its names in env, which its
// template and those of the functions it makes, at any depth, hold before any
// closure is made of them. Scripts use nil, modules their module environment,
// and direct eval the environment of its caller.
func (r *Runtime) prepareIn(fn *bytecode.Function, env Object) *closure {
	r.EnterNoGC()
	defer r.LeaveNoGC()
	if r.debug != nil && fn.TopLevel && fn.Debug != nil {
		r.debugLoad(fn)
	}
	if verifyShapes {
		r.Realm.ranCode = true
	}
	cl := newTemplate(fn, r.Realm, env)
	r.makeTables(cl, fn.Names, fn.Constants, fn.PropSites)
	return cl
}

// newTemplate is a template of fn in realm and env with none of its tables,
// which makeTables makes.
func newTemplate(fn *bytecode.Function, realm *Realm, env Object) *closure {
	cc := &closureCode{env: env, name: nameOf(fn.Name)}
	cl := &closure{fn: fn, realm: realm, closureCode: cc}
	if realm != nil && realm.agent != nil {
		realm.agent.registerTemplateClosure(cl)
	}
	return cl
}

// makeTables makes what cl's tables lack of names, consts and the caches of
// sites property sites, keeping what they hold: all of it for a template that
// has none, and what its register code added for one prepared before the code
// was compiled (regExtend).
func (r *Runtime) makeTables(cl *closure, names []string, consts []bytecode.Constant, sites uint32) {
	r.EnterNoGC()
	defer r.LeaveNoGC()
	grew := 0
	// Names and strings the register code added are slices of the source,
	// which under a limit a value made of them must not hold; the function's
	// own have been copied already where they must be (ownEvaluator).
	if n := len(names); len(cl.names) < n {
		made := make([]Atom, n)
		for i := copy(made, cl.names); i < n; i++ {
			name := names[i]
			if i >= len(cl.fn.Names) {
				name = r.ownText(name)
			}
			made[i] = r.atoms.intern(name)
		}
		cl.names = made
		if cl.recordID != 0 {
			r.heap.TouchRecord(heap.RecordTemplate, cl.recordID)
		}
		grew += n * int(unsafe.Sizeof(Atom(0)))
	}
	if n := len(consts); len(cl.consts) < n {
		made := make([]Value, n)
		for i := copy(made, cl.consts); i < n; i++ {
			c := consts[i]
			if i >= len(cl.fn.Constants) {
				c.Str, c.Flags = r.ownText(c.Str), r.ownText(c.Flags)
			}
			made[i] = r.materialize(c, cl)
			if t := r.templateOf(made[i]); t != nil {
				t.constAt = uint16(min(i, math.MaxUint16))
			}
		}
		cl.consts = made
		grew += n * int(unsafe.Sizeof(Value(0)))
		if cl.recordID != 0 {
			r.heap.TouchRecord(heap.RecordTemplate, cl.recordID)
		}
	}
	if len(cl.ic) <= int(sites) {
		ic := newPropCaches(int(sites))
		copy(ic, cl.ic)
		for i := range cl.ic {
			r.cacheMoved(&ic[i])
		}
		cl.ic = ic
		if cl.recordID != 0 {
			r.heap.TouchRecord(heap.RecordTemplate, cl.recordID)
		}
		grew += len(ic) * int(unsafe.Sizeof(propCache{}))
	}
	r.templateGrew(cl.closureCode, grew)
}

// materialize converts one entry of the constant pool of cl's function into a
// value.
func (r *Runtime) materialize(c bytecode.Constant, cl *closure) Value {
	switch c.Kind {
	case bytecode.ConstNumber:
		return Float(c.Num)
	case bytecode.ConstString:
		return Str(r.constString(c.Str))
	case bytecode.ConstBigInt:
		if v, ok, _ := r.parseBigIntVal(c.Str, nil); ok {
			return v
		}
		return shortBigConst(0)
	case bytecode.ConstFunction:
		// A closure with no upvalues bound, which closure_w copies and binds
		// them in, of cl's realm, whichever is current. Its tables are made as it
		// first runs (regExtend).
		return r.newTemplateValue(newTemplate(c.Fn, cl.realm, cl.env))
	case bytecode.ConstRegExp:
		// A regexp literal is built fresh each time it is evaluated, so the
		// pool entry stays unmaterialized and new_regexp reads it directly.
		return Undefined
	}
	return Undefined
}

// Run executes a compiled top-level program and returns its completion value.
func (r *Runtime) Run(fn *bytecode.Function) (Value, error) {
	if r.unwound != nil {
		return Undefined, ErrUnwound
	}
	defer r.hostLeave(r.hostEnter())
	if r.initErr != nil {
		return Undefined, r.initErr
	}
	if r.frameDepth == 0 && r.noGC == 0 {
		r.PollGoGC()
	}
	cl := prepareRun[struct{}](r, fn)
	// `this` at the top level of a script is the global object regardless of
	// strictness. Only a strict function invoked without a receiver, and module
	// code, see undefined.
	this := r.globalThis
	if fn.IsModule {
		this = Undefined
	}
	if r.frameDepth == 0 {
		r.turnStarts()
	}
	b := r.levelBegin()
	v, err := r.runProgram(cl, this)
	r.levelEnd(b)
	r.endTurn()
	return v, err
}

// runProgram runs cl, a program's or a module's body, as run does, for a level
// that holds nothing.
func (r *Runtime) runProgram(cl *closure, this Value) (Value, error) {
	v, err, ok := r.regRunFD(cl, this, nil, Undefined, 0, nil)
	if !ok {
		return Undefined, errNoRegCode(cl.fn)
	}
	return v, err
}

// Call invokes a callable value from Go.
func (r *Runtime) Call(fn Value, this Value, args []Value) (Value, error) {
	if r.unwound != nil {
		return Undefined, ErrUnwound
	}
	defer r.hostLeave(r.hostEnter())
	if r.initErr != nil {
		return Undefined, r.initErr
	}
	b := r.levelBegin()
	if r.frameDepth != 0 {
		v, err := r.callHost(fn, this, args)
		r.levelEnd(b)
		return v, err
	}
	if r.turnAsked() {
		r.turnStarts()
	}
	v, err := r.callHost(fn, this, args)
	r.levelEnd(b)
	if r.turnHeld() {
		r.turnCachesAway()
	}
	return v, err
}

// callHost is call for the host, and for any level that holds nothing: a function
// of a script's in this realm, which most are, is entered here (regRunFD), without
// what callObject and callClosure ask of every callee. A bound function and one of
// the host's have a way of their own (callHostOther), and any other is theirs.
func (r *Runtime) callHost(fn, this Value, args []Value) (Value, error) {
	if !fn.IsObject() {
		return r.call(fn, this, args)
	}
	o := fn.Object()
	fd := r.objFn(o)
	if fd == nil || fd.closure == nil || fd.bound || fd.closure.realm != r.Realm {
		return r.callHostOther(o, fd, this, args)
	}
	// Counted as callObject counts a call.
	if r.interruptCounter--; r.interruptCounter <= 0 {
		if err := r.checkInterruptCall(o, this, args, Undefined); err != nil {
			return Undefined, err
		}
	}
	// With the JIT each call has a frame, which counts toward the function's compile.
	if c := fd.regCall; c != nil && fd.closure.reg != nil && !r.jitCounting() {
		return r.regHostDirect(o, fd, c, this, args)
	}
	if fn := fd.closure.fn; isGeneratorTemplate(fn) || isClassConstructorKind(fn.Kind) {
		return r.callClosureOpen(o, fd, this, args, Undefined)
	}
	newTarget := Undefined
	if fd.arrow {
		this, newTarget = r.arrowThis(o), fd.extra.newTarget()
	}
	v, err, ok := r.regRunFD(fd.closure, this, args, newTarget, o, fd)
	if !ok {
		return Undefined, errNoRegCode(fd.closure.fn)
	}
	if err == errNoSuper {
		err = r.throwError(errReference, "%s", errNoSuper.Error())
	}
	return v, err
}

// callOpen is callDirect for a level that holds nothing: what it calls finds the levels
// below open where they are. A function of a script's is planned after its first call,
// as it is likely to be called again.
func (r *Runtime) callOpen(callee, this Value, args []Value) (Value, error) {
	if !callee.IsObject() {
		return r.call(callee, this, args)
	}
	o := callee.Object()
	fd := r.objFn(o)
	if fd == nil || fd.closure == nil || fd.bound {
		return r.callHostOther(o, fd, this, args)
	}
	if c := fd.regCall; c != nil && fd.closure.realm == r.Realm && fd.closure.reg != nil {
		if err := r.tick(); err != nil {
			return Undefined, err
		}
		return r.regHostDirect(o, fd, c, this, args)
	}
	v, err := r.callHost(callee, this, args)
	if !fd.planned {
		planCall(fd)
	}
	return v, err
}

// regHostDirect is callHost of the function regPlan has given its register code c: as
// regDirect calls one, but for what the levels below are said to be where it is run with
// a frame. The caller has counted the call.
func (r *Runtime) regHostDirect(o Object, fd *funcData, c *regCode, this Value, args []Value) (Value, error) { // gcroot: a frame has them, and a leaf that failed has not collected (watchLeaf)
	if c.leaf != regLeafNone && c.leaf != regLeafPure && c.leaf != regLeafThis {
		return r.regDirect(o, fd, c, this, args) // the body calls nothing
	}
	if c.fn.HasTailCall || r.nodeQuirks || c.coerceThis && !fd.arrow && !this.IsObject() && !this.IsNullish() {
		// What its tail calls come to, the arguments kept for f.arguments and a this
		// made an object are regRunFD's.
		if fd.arrow {
			this = r.arrowThis(o)
		}
		v, err, _ := r.regRunFD(fd.closure, this, args, Undefined, o, fd)
		return v, err
	}
	if fd.arrow {
		this = r.arrowThis(o)
	} else if c.coerceThis && !this.IsObject() {
		this = r.globalThis
	}
	base := r.stackTop
	if top := base + int(c.numRegs); (top > r.stackEnd || r.frameDepth >= r.maxFrames) && !r.frameRoom(top) {
		return Undefined, r.throwRangeError("maximum call stack size exceeded") // as regDirect
	}
	if c.leaf == regLeafPure {
		if fd.closure.pureMiss < pureMissLimit {
			if v, ok := r.pureCall(o, fd, this, args); ok {
				return v, nil
			}
		}
	} else if c.leaf == regLeafThis && this.IsObject() {
		if v, ok := r.leafCall(fd.closure, this.Object(), args); ok {
			return v, nil
		}
	}
	m := min(int(c.params), len(args))
	w := r.stack[base : base+2+m : base+2+m]
	w[0] = Obj(o)
	w[1] = this
	for i, a := range args[:m] {
		w[2+i] = a
	}
	return r.regEnterW(o, fd.closure, c, base, m, args, Undefined)
}

// callHostOther is callHost of what is no function of a script's in this realm.
func (r *Runtime) callHostOther(o Object, fd *funcData, this Value, args []Value) (Value, error) {
	bound := fd != nil && fd.bound
	if !bound && (fd == nil || fd.native == nil || !fd.planned || fd.realm != nil && fd.realm != r.Realm) {
		return r.callDirect(Obj(o), this, args)
	}
	if r.interruptCounter--; r.interruptCounter <= 0 {
		if err := r.checkInterruptCall(o, this, args, Undefined); err != nil {
			return Undefined, err
		}
	}
	if bound {
		return r.callBoundOpen(fd, args)
	}
	// A function of the host's, called as regHost calls one.
	if err := r.nativeFrame(o, fd, this, args, Undefined); err != nil {
		return Undefined, err
	}
	b := r.below
	r.sayHost(o)
	v, err := r.callNative(fd, this, args)
	r.below = b // as regHost
	r.frameDepth--
	if r.meter != nil && err == nil {
		err = r.chargeResult(v)
	}
	return v, err
}

// CallPinned is Call with the arguments that are pinned in scope, but for the first skip
// of what is.
func (r *Runtime) CallPinned(fn, this Value, scope heap.HandleScope, skip int) (Value, error) {
	return r.Call(fn, this, pinnedValues(r.heap.PinnedSince(scope, skip)))
}

// ConstructPinned is Construct with such arguments.
func (r *Runtime) ConstructPinned(fn Value, scope heap.HandleScope, skip int) (Value, error) {
	return r.Construct(fn, pinnedValues(r.heap.PinnedSince(scope, skip)))
}

func pinnedValues(vals []heap.Value) []Value {
	return unsafe.Slice((*Value)(unsafe.SliceData(vals)), len(vals))
}

// Construct invokes a constructor from Go.
func (r *Runtime) Construct(fn Value, args []Value) (Value, error) {
	if r.unwound != nil {
		return Undefined, ErrUnwound
	}
	defer r.hostLeave(r.hostEnter())
	if r.initErr != nil {
		return Undefined, r.initErr
	}
	if r.frameDepth != 0 {
		return r.construct(fn, args)
	}
	if r.turnAsked() {
		r.turnStarts()
	}
	v, err := r.construct(fn, args)
	if r.turnHeld() {
		r.turnCachesAway()
	}
	return v, err
}

// NewFunction wraps a Go function as a callable JavaScript value.
func (r *Runtime) NewFunction(name string, length int, fn NativeFunc) Value {
	o, fd := r.newGoFuncObject()
	*fd = funcData{native: hostFunc[struct{}](fn), name: nameOf(name), length: int32(length), ctorKind: ctorNone, realm: r.Realm, planned: true}
	return Obj(o)
}

// hostFunc is a host's function fn, which may have stopped the script that
// calls it, by its context say: native code comes to its next poll within the
// budget it has (Runtime.edgeStamp).
//
// Not inlined: the closure is known to hold nothing by its name
// (holdsNothing), which before Go 1.27 begins with the function that hostFunc
// is inlined into.
//
//go:noinline
func hostFunc[_ any](fn NativeFunc) NativeFunc {
	return func(r *Runtime, this Value, args []Value) (Value, error) {
		sc := r.openHeld()
		v, err := fn(r, this, args)
		r.closeHeld(sc)
		r.edgeStamp = 0
		return v, err
	}
}

// NewObject returns an empty object with the standard prototype.
func (r *Runtime) NewObject() Object {
	return r.newObj(r.proto.object, ClassObject)
}

// NewArray returns an array holding the given values.
func (r *Runtime) NewArray(vals []Value) (Object, error) {
	if err := r.elemsFit(int64(len(vals))); err != nil {
		return 0, err
	}
	return r.newArrayFrom(vals), nil
}

// arrayOf is an array of the given values, as many as a script had made.
func (r *Runtime) arrayOf(vals []Value) (Value, error) {
	if err := r.elemsFit(int64(len(vals))); err != nil {
		return Undefined, err
	}
	return Obj(r.newArrayFrom(vals)), nil
}

// NewArrayWith returns an array of n elements, each of which one gives. Each is in the
// array, which a collection reads, before one is asked for the next: it may run a script.
func (r *Runtime) NewArrayWith(n int, one func(i int) (Value, error)) (Object, error) {
	if err := r.elemsFit(int64(n)); err != nil {
		return 0, err
	}
	o := r.newArrObj(r.proto.array, n)
	for i := range n {
		v, err := one(i)
		if err != nil {
			return 0, err
		}
		r.storeElem(o, uint32(i), v)
	}
	return o, nil
}

// GetProp reads a property from a value.
func (r *Runtime) GetProp(v Value, key Atom) (Value, error) {
	if v.IsObject() {
		switch got, how := r.plainProp(v.Object(), key); how {
		case propPlain:
			return got, nil
		case propGetter:
			return r.getByGetter(got, v)
		}
	}
	return r.getGuarded(v, key)
}

// getByGetter is a property's value got from its getter, for a host.
func (r *Runtime) getByGetter(getter, v Value) (Value, error) {
	defer r.hostLeave(r.hostEnter())
	return r.callScriptMethod(getter, v, nil)
}

// getGuarded is GetProp where the read may run script in another way.
func (r *Runtime) getGuarded(v Value, key Atom) (Value, error) {
	defer r.hostLeave(r.hostEnter())
	return r.getValueProp(v, key)
}

// What plainProp found: the value; a getter to call for it; or an object
// that says for itself what its properties are.
const (
	propPlain = iota
	propGetter
	propAsk
)

// plainProp is getProp as far as it runs none of a script's code: a data
// property of o's or of its chain's, one a class makes as it is read,
// undefined where no object of the chain has key, or an accessor's getter,
// not called. It asks at a proxy, a module's namespace, whose read may
// evaluate the module, and a mapped arguments object.
func (r *Runtime) plainProp(o Object, key Atom) (Value, int) {
	receiver := Obj(o)
	for ; o != 0; o = r.objProto(o) {
		if r.objClass(o) != ClassObject {
			if r.objClass(o) == ClassProxy || r.objClass(o) == ClassModuleNamespace || r.objFlags(o)&objMappedArguments != 0 {
				return Undefined, propAsk
			}
			if !key.IsIndex() {
				if v, ok, err := r.getExoticNamed(o, key, receiver); err != nil {
					return Undefined, propAsk
				} else if ok {
					return v, propPlain
				}
			}
		}
		if key.IsIndex() {
			if v, ok := r.objGetElem(o, key.Index()); ok {
				return v, propPlain
			}
			if r.objClass(o) != ClassObject {
				if v, ok, err := r.getExoticIndex(o, key.Index()); err != nil {
					return Undefined, propAsk
				} else if ok {
					return v, propPlain
				}
			}
		}
		i := r.objFindOwn(o, key)
		if i < 0 {
			continue
		}
		switch p := (ownProp{r, o, i}); {
		case p.flags()&propPrivate != 0:
		case p.flags()&propAccessor == 0:
			return p.value(), propPlain
		default:
			if g, _, ok := r.accessorOf(p.value()); ok && g != 0 {
				return Obj(g), propGetter
			}
			return Undefined, propPlain
		}
	}
	return Undefined, propPlain
}

// SetProp writes a property on a value. The writes that run none of a
// script's code are done before the guard: one to a writable data property
// an ordinary object has, and one of a name (addPlain).
func (r *Runtime) SetProp(v Value, key Atom, val Value) error {
	if v.IsObject() && !key.IsIndex() {
		if o := v.Object(); r.objClass(o) == ClassObject {
			i := r.objFindOwn(o, key)
			if i < 0 {
				if r.addPlain(o, key, val) {
					return nil
				}
			} else if r.objShape(o).keys[i].flags&(propPrivate|propAccessor|propUninit|propWritable) == propWritable {
				r.objWritten(o, i, val)
				r.storeProp(o, i, val)
				return nil
			}
		}
	}
	return r.setGuarded(v, key, val)
}

// setGuarded is SetProp where the write may run script.
func (r *Runtime) setGuarded(v Value, key Atom, val Value) error {
	defer r.hostLeave(r.hostEnter())
	return r.setValueProp(v, key, val, true)
}

// addPlain is setProp where o is an ordinary object without key, which is
// no index, and nothing of its chain has key: o gets the property. It
// reports whether it wrote.
func (r *Runtime) addPlain(o Object, key Atom, val Value) bool {
	if r.objFlags(o)&objExtensible == 0 || !r.noneHas(r.objProto(o), key) {
		return false
	}
	r.objAppendProp(o, Property{key: key, flags: propDefault, value: val})
	return true
}

// DefineProp installs an own data property with the default attributes.
func (r *Runtime) DefineProp(o Object, key Atom, val Value) error {
	return r.defineOwnProp(o, key, val, propDefault)
}

// OwnKeys returns an object's own enumerable string keys.
func (r *Runtime) OwnKeys(o Object) []Atom {
	if c := r.objClass(o); c == ClassProxy || c == ClassModuleNamespace {
		return r.scriptKeys(o)
	}
	r.materializeFunctionProto(o)
	keys := r.objOwnKeys(o, false, r.atoms)
	sc := r.heap.OpenHandleScope()
	defer r.heap.CloseHandleScope(sc)
	r.heap.PinRef(heap.Ref(o))
	r.pinKeys(keys)
	out := keys[:0]
	for _, k := range keys {
		if yes, err := r.isEnumerable(o, k); err == nil && yes {
			out = append(out, k)
		}
	}
	return out
}

// scriptKeys is OwnKeys of a proxy, whose traps are the script's, or of a
// module's namespace, which may evaluate the module.
func (r *Runtime) scriptKeys(o Object) []Atom {
	defer r.hostLeave(r.hostEnter())
	keys := r.objOwnKeys(o, false, r.atoms)
	// What is asked of each key may run script, which may leave the names of
	// the others to the list alone.
	sc := r.heap.OpenHandleScope()
	defer r.heap.CloseHandleScope(sc)
	r.heap.PinRef(heap.Ref(o))
	r.pinKeys(keys)
	out := keys[:0]
	for _, k := range keys {
		// A key whose enumerability cannot be decided without running code
		// that fails is left out: this is the Go-facing view of an object, and
		// it reports what it can rather than an error.
		if yes, err := r.isEnumerable(o, k); err == nil && yes {
			out = append(out, k)
		}
	}
	return out
}

// ToString converts a value to a string, which may call user code.
func (r *Runtime) ToString(v Value) (String, error) {
	if v.IsNumber() {
		return r.numberString(v.Number()), nil
	}
	if v.IsObject() {
		return r.objectToString(v)
	}
	return r.toString(v)
}

// objectToString is ToString of an object, whose conversion may be a script's.
func (r *Runtime) objectToString(v Value) (String, error) {
	defer r.hostLeave(r.hostEnter())
	return r.toString(v)
}

// ToNumber converts a value to a number, which may call user code.
func (r *Runtime) ToNumber(v Value) (float64, error) {
	if v.IsObject() {
		return r.objectToNumber(v)
	}
	return r.toNumber(v)
}

// objectToNumber is ToNumber of an object, whose conversion may be a script's.
func (r *Runtime) objectToNumber(v Value) (float64, error) {
	defer r.hostLeave(r.hostEnter())
	return r.toNumber(v)
}

// IsHole reports whether an array element is absent.
func IsHole(v Value) bool { return isHole(v) }

// ThrowTypeError builds a TypeError for a native function to return.
func (r *Runtime) ThrowTypeError(format string, args ...any) error {
	return r.throwTypeError(format, args...)
}

// ThrowRangeError builds a RangeError for a native function to return.
func (r *Runtime) ThrowRangeError(format string, args ...any) error {
	return r.throwRangeError(format, args...)
}

// NewError builds an error object of the standard kind named by name.
func (r *Runtime) NewError(name, msg string) Value {
	for k := errorKind(0); k < errorKindCount; k++ {
		if errorKindNames[k] == name {
			return Obj(r.newError(k, msg))
		}
	}
	return Obj(r.newError(errError, msg))
}

// ThrowError converts a Go error into a JavaScript exception.
//
// A *Thrown passes through unchanged, so a JavaScript value that was thrown,
// caught by Go code and returned again keeps its identity rather than being
// reduced to its message.
func (r *Runtime) ThrowError(err error) error {
	if t, ok := err.(*Thrown); ok {
		return t
	}
	o := r.newError(errError, err.Error())
	r.objData(o).(*Thrown).cause = err
	return r.throw(Obj(o))
}

// ThrowValue raises a value that is already a JavaScript value, which is what
// a host function passing on an error it caught from script needs.
func (r *Runtime) ThrowValue(v Value) error { return r.throw(v) }

// ThrowSyntaxError raises a SyntaxError, which is what a host function that
// compiled source on the script's behalf reports.
func (r *Runtime) ThrowSyntaxError(format string, args ...any) error {
	return r.throwSyntaxError(format, args...)
}

// ThrowReferenceError builds a ReferenceError for a native function to return.
func (r *Runtime) ThrowReferenceError(format string, args ...any) error {
	return r.throwReferenceError(format, args...)
}

// ThrowEvalError builds an EvalError for a native function to return.
func (r *Runtime) ThrowEvalError(format string, args ...any) error {
	return r.throwEvalError(format, args...)
}

// ThrowURIError builds a URIError for a native function to return.
func (r *Runtime) ThrowURIError(format string, args ...any) error {
	return r.throwURIError(format, args...)
}

// ThrowPlainError builds an Error for a native function to return, its
// message formatted; ThrowError is the one for a Go error.
func (r *Runtime) ThrowPlainError(format string, args ...any) error {
	return r.throwError(errError, format, args...)
}

// LooseEquals applies the == operator, which may call user code.
func (r *Runtime) LooseEquals(a, b Value) (Value, error) {
	if a.IsObject() == b.IsObject() {
		// Neither is converted: two objects are the same one or not.
		eq, err := r.looseEquals(a, b)
		return Bool(eq), err
	}
	defer r.hostLeave(r.hostEnter())
	eq, err := r.looseEquals(a, b)
	if err != nil {
		return Undefined, err
	}
	return Bool(eq), nil
}

// Constructing reports whether the native function currently running was
// invoked with `new`.
//
// The wrapper constructors need it: Boolean(x) produces a primitive while
// new Boolean(x) produces an object, and nothing else distinguishes the two
// calls from inside the implementation.
func (r *Runtime) Constructing() bool {
	if r.jitTopPutOff() != 0 {
		return false
	}
	f := r.topFrame()
	if f == nil {
		return false
	}
	return !f.newTarget.IsUndefined()
}

// newTarget returns the new.target of the running native call, which a
// constructor needs when its behaviour depends on whether it was subclassed.
func (r *Runtime) newTarget() Value {
	if r.jitTopPutOff() != 0 {
		return Undefined
	}
	f := r.topFrame()
	if f == nil {
		return Undefined
	}
	return f.newTarget
}

// SetEvaluator installs eval and the Function constructor.
func (r *Runtime) SetEvaluator(fn Evaluator) {
	defer r.hostLeave(r.hostEnter())
	r.evaluator = fn
	if r.meter != nil {
		r.evaluator = ownEvaluator[struct{}](fn)
	}
	r.installEval()
}

// installEval defines the global eval and the Function constructor.
func (r *Runtime) installEval() {
	r.evalFn = r.defMethod(r.global, "eval", 1, func(rt *Runtime, this Value, args []Value) (Value, error) {
		src := arg(args, 0)
		// eval returns anything that is not a string unchanged, which is what
		// makes eval(42) safe.
		if !src.IsString() {
			return src, nil
		}
		if rt.evaluator == nil {
			return Undefined, rt.throwTypeError("code generation from strings is disabled")
		}
		// Reaching this function through anything but a plain call is an
		// indirect eval, which runs in global scope. A direct call never gets
		// here: the interpreter recognizes it and evaluates in the caller's
		// scope instead.
		return rt.evalIndirect(rt.strGo(src.String()))
	})

	fnProto := r.proto.function
	ctorVal, err := r.getProp(r.global, r.atoms.intern("Function"), Obj(r.global))
	if err != nil || !ctorVal.IsObject() {
		return
	}
	_ = fnProto
	ctor := ctorVal.Object()
	r.objSetData(ctor, &funcData{
		realm:    r.Realm,
		name:     nameOf("Function"),
		length:   1,
		ctorKind: ctorBase,
		native: r.watchHeld("Function", func(rt *Runtime, this Value, args []Value) (Value, error) {
			return rt.evalDynamicFunction("function anonymous(", args)
		}),
	})

	// The three function kinds that are not ordinary each have a constructor of
	// their own. They are not global: the only way to name one is
	// Object.getPrototypeOf(function* () {}).constructor, which is precisely
	// what makes them worth defining -- code that reaches for one is
	// introspecting, and finding Function there is wrong.
	r.defDerivedFunctionCtor("GeneratorFunction", r.genFuncProto, ctor, "function* anonymous(")
	r.defDerivedFunctionCtor("AsyncFunction", r.asyncFuncProto, ctor, "async function anonymous(")
	r.defDerivedFunctionCtor("AsyncGeneratorFunction", r.asyncGenFuncProto, ctor, "async function* anonymous(")
}

// defDerivedFunctionCtor builds one of the intrinsic constructors that sit
// alongside Function, whose functions' texts begin with head.
func (r *Runtime) defDerivedFunctionCtor(name string, proto Object, base Object, head string) {
	if proto == 0 {
		return
	}
	c := r.newObj(base, ClassFunction)
	r.objSetData(c, &funcData{
		name: nameOf(name), length: 1, ctorKind: ctorBase, realm: r.Realm,
		native: r.watchHeld(name, func(rt *Runtime, this Value, args []Value) (Value, error) {
			return rt.evalDynamicFunction(head, args)
		}),
	})
	r.objSetOwnRaw(c, atomPrototype, Obj(proto), 0)
	r.objSetOwnRaw(proto, atomConstructor, Obj(c), propConfigurable)
}

// wrapEvalError turns a compile failure into a thrown SyntaxError.
//
// The Go error says which engine it came from and what kind of error it is,
// both of which the thrown object says for itself -- so the message it carries
// is what is left after those are taken off.
func (r *Runtime) wrapEvalError(err error) error {
	if _, ok := err.(*Thrown); ok {
		return err
	}
	msg := strings.TrimPrefix(r.errText(err), "quickjs: ")
	msg = strings.TrimPrefix(msg, "SyntaxError: ")
	return r.throwError(errSyntax, "%s", msg)
}

// constString is the string of a string constant of text s: the one the
// runtime made for another constant of that text while it lives, so that
// two literals of one text are one string, which === finds equal by
// identity (the native jseq's first test) rather than by their text. The
// strings are held weakly, the dead swept out as the table doubles: each
// NewString's own allocation, or, for the empty text, the runtime's one
// empty string (emptyString), static data, whose weak pointer never goes
// nil.
func (r *Runtime) constString(s string) String {
	if v, ok := r.strConsts[s]; ok && v != 0 {
		return v
	}
	v := r.newString(s)
	if r.strConsts == nil {
		r.strConsts = map[string]String{}
	}
	r.strConsts[s] = v
	r.young.consts = append(r.young.consts, s)
	return v
}
