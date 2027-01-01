package vm

import (
	"math"
)

// Constructions: constructWithTarget's of a compiled constructor
// (constructRun) and of a built-in whose construction is a native leaf,
// applied without a frame (constructNativeAt); super()'s of its parent
// (superConstruct), after the parent's instance initializer;
// a derived constructor's whose object super() makes (constructUnmade);
// and the realm's Array constructor's leaf (setArrayCtor).
//
// Its functions are variables, each assigned a closure in init, laid
// out after every other closure of the package, so that no hot code
// moves for them (see AGENTS.md).

var (
	// constructRun is constructWithTarget's construction of a compiled
	// constructor, with this the object made for it: runFD's.
	constructRun func(r *Runtime, this Value, args []Value, newTarget Value, o Object, fd *funcData) (Value, error)

	// constructUnmade is constructWithTarget's construction with o, a
	// derived constructor, for a new.target whose prototype a script could
	// see read or could change before super() reads it: the constructor run
	// with no object made, its this binding's value Undefined until its
	// super() binds what superConstruct's construction made.
	constructUnmade func(r *Runtime, o Object, fd *funcData, args []Value, newTarget Value) (Value, error)

	// superConstruct is super()'s construction of its parent in frame f,
	// with f's object as this and new.target, after the parent's instance
	// initializer: callObject's. The object is the first super()'s that
	// comes to it, which takes it from the frame's this binding; where that
	// has none -- a super() before this one took it and threw, or has yet to
	// return, or none was made (constructUnmade) -- the parent's whole
	// construction with new.target.
	superConstruct func(r *Runtime, parent Object, f *frame, args []Value, newTarget Value) (Value, error)

	// constructNativeAt is constructWithTarget's construction by a
	// built-in: a native leaf whose construction is its call
	// (elemNewFirst...) applied without a frame where new.target is the
	// built-in itself, and constructNative otherwise, where it had called
	// constructNative.
	constructNativeAt func(r *Runtime, o Object, args []Value, newTarget Value, derived bool) (Value, error)

	// setArrayCtor records the realm's Array constructor, made by
	// initArrayBuiltins, and declares its native leaf (elemArrayNew), in
	// place of the store initArrayBuiltins had made.
	setArrayCtor func(r *Runtime, ctor Object)
)

func init() {
	// Array(...) and new Array(...) make an array and run nothing: of its
	// arguments, or of a length, which only throws where it is not one.
	leafChecks[elemArrayNew] = func(_ *Runtime, _ Value, args []Value) bool {
		if len(args) == 1 && args[0].IsNumber() {
			n := args[0].Number()
			return n >= 0 && n <= math.MaxUint32 && n == math.Trunc(n)
		}
		return true
	}

	setArrayCtor = func(r *Runtime, ctor Object) {
		r.proto.arrayCtor = ctor
		setElemOp(r, ctor, elemArrayNew)
	}

	constructNativeAt = func(r *Runtime, o Object, args []Value, newTarget Value, derived bool) (Value, error) {
		fd := r.objFn(o)
		if op := fd.elemOp; op >= elemNewFirst && !derived && r.meter == nil &&
			(fd.realm == nil || fd.realm == r.Realm) && leafChecks[op](r, Undefined, args) {
			// A leaf whose construction is its call, by new.target itself:
			// applied without a frame, as its call is.
			v, err := r.callNative(fd, Undefined, args)
			if err == nil {
				return v, nil
			}
		}
		return r.constructNative(o, args, newTarget, derived)
	}

	constructRun = func(r *Runtime, this Value, args []Value, newTarget Value, o Object, fd *funcData) (Value, error) {
		return r.runFD(fd.closure, this, args, newTarget, o, fd)
	}
	listHoldsNothing(constructRun) // as runFD

	superConstruct = func(r *Runtime, parent Object, f *frame, args []Value, newTarget Value) (Value, error) {
		if f.thisRef.init {
			// A second super(): the parent's [[Construct]] with new.target
			// makes an object of its own and runs the parent on it, its
			// fields included, and only then is binding this an error
			// (BindThisValue); the object the first super() bound is left as
			// it is.
			if _, err := r.constructWithTarget(Obj(parent), args, newTarget); err != nil {
				return Undefined, err
			}
			return Undefined, r.throwError(errReference, "super() has already been called")
		}
		if !f.thisRef.value.IsObject() {
			// Nor is the object a super() before this one took, or one made
			// for it (nativeSuper), this one's.
			f.this = Undefined
			return r.constructWithTarget(Obj(parent), args, newTarget)
		}
		f.this, f.thisRef.value = f.thisRef.value, Undefined
		// A base parent is entered directly rather than through construct,
		// which would build a second object for the one made for the frame,
		// so its own instance initializer is run on the way in
		// (initInstanceElements, written out: a class without fields or
		// private methods, the common case, has none). A derived parent runs
		// its own in its own super().
		if fd := r.objFn(parent); fd != nil && fd.ctorKind != ctorDerived && fd.fieldInit() != 0 {
			if _, err := r.callObject(fd.fieldInit(), f.this, nil, Undefined); err != nil {
				return Undefined, err
			}
		}
		return r.callObject(parent, f.this, args, newTarget)
	}

	constructUnmade = func(r *Runtime, o Object, fd *funcData, args []Value, newTarget Value) (Value, error) {
		var res Value
		var err error
		if fd.closure != nil && fd.closure.realm == r.Realm {
			if err = r.tick(); err == nil {
				res, err = constructRun(r, Undefined, args, newTarget, o, fd)
				if err == errNoSuper {
					err = r.throwError(errReference, "%s", errNoSuper.Error())
				}
				if !fd.planned {
					planCall(fd)
				}
			}
		} else {
			res, err = r.callObject(o, Undefined, args, newTarget)
		}
		if err != nil {
			return Undefined, err
		}
		if !res.IsObject() {
			return Undefined, r.throwTypeError(errDerivedReturn)
		}
		return res, nil
	}
}

// fixedPrototype reports whether fd is a class's, whose prototype property
// is neither writable nor configurable: when it is read makes no difference.
// Another function's may be made so, and is read when it is to be: that is
// always right.
func (fd *funcData) fixedPrototype() bool {
	return fd.closure != nil && !fd.bound && isClassConstructorKind(fd.closure.fn.Kind)
}
