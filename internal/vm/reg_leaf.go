package vm

import "math"

// Leaves: built-ins the interpreter and native code call without a frame,
// where they call nothing and cannot throw (elemOp past elemRandom), as V8's
// optimized code calls fast API functions with no frame of JavaScript's. A
// built-in declares its own where it is made (setElemOp); the interpreter's
// calls and pure bodies apply it before they would make a frame (callDirect,
// callRest, pureInvoke, by pureElemOp and collectionOp, or a native leaf by
// its check), and native code's calls of Go do too (jitGoCallPlain), none of
// them keeping a list of functions. Each is applied as the built-in applies
// it, and reports false wherever the built-in would throw or do anything
// else -- a receiver of another kind, a key a weak collection takes none of,
// an object String would convert by its methods -- which the built-in,
// called the ordinary way, is left to do.
//
// Its functions are variables, each assigned a closure in init, laid
// out after every other closure of the package, so that no hot code
// moves for them (see AGENTS.md).

// leafFunc applies a leaf to this and args, and reports whether it did,
// having changed nothing where it did not. A store -- an addition, a
// deletion, a DataView's write -- is made only where mayStore: a pure body
// that may not store is evaluated again from its start once refused
// (pureRefused), and would store twice.
type leafFunc func(r *Runtime, this Value, args []Value, mayStore bool) (Value, bool)

// leafOps are the hand-made leaves' functions, by their elemOp: an index
// and a call, where one function asking which op it was had cost a Map's
// deletion of a String's key, with the JIT, 7% more than the two calls' own
// lists. A DataView's accessors are among them (dataview.go), one a type,
// because a check of their own would find the bytes the accessor finds.
var leafOps [elemNativeFirst]leafFunc

// leafChecks are the native leaves' checks, by their elemOp: whether the
// built-in's own function, called with this and args, runs no script,
// makes no error and keeps nothing -- a string receiver and arguments that
// convert without calling anything, results within a string's length --
// so that it is called without a frame. A check must be exact: a function
// called on what it passes, that made an error after all, had run what
// making one may run (Error.stackTraceLimit's getter) with no frame to show
// for it. RegExp's exec and test are the one kind that may still fail
// where their check passed -- a match that spends the step budget or
// meets an interrupt -- and then make no error: they err with
// errRegExpLeafAgain, having made nothing, and are made again with a
// frame, which throws (see regexpleaf.go).
//
// Each call that applies leaves asks the check itself and calls the
// function it holds (funcData.native) -- callDirect, callRest, pureInvoke,
// jitPlainCall -- as the memory meter allows: a function of leafOps' that
// did, with the runtime's list of the functions, had cost a string's at()
// in the interpreter 10% more than its frame, in the four calls between.
//
// A leaf may be applied and then made again: where its function returns
// an error, each of those calls makes the call again with a frame, and a
// pure body that gives up after it is evaluated again from its start
// (pureCallAt). So none of these writes: each only reads, or has effects
// that are the same made twice (a RegExp's exec or test, neither global nor
// sticky: a fresh result, the legacy statics set to the same match,
// lastIndex read and not written).
var leafChecks [elemLeafEnd]func(r *Runtime, this Value, args []Value) bool

// setElemOp gives the built-in function o the frameless application op
// (elemOp), and notes it among the runtime's leaves (leafFns), which native
// code's calls of Go are asked to be of before anything else of them is
// looked at (jitPlainSet).
var setElemOp func(r *Runtime, o *Object, op uint8)

func init() {
	initDataViewLeaves()
	setElemOp = func(r *Runtime, o *Object, op uint8) {
		fd := o.fn()
		fd.elemOp = op
		switch op {
		case elemStrAt, elemStrCharAt, elemStrCharCodeAt, elemStrCodePointAt:
			fd.callOp = callOpStrUnit + op - elemStrAt
		case elemStrIndexOf, elemStrIncludes, elemStrStartsWith, elemStrEndsWith:
			fd.callOp = callOpStrSearch
		}
		r.leafFns = append(r.leafFns, o)
	}
	initStringLeafChecks = func() {
		str := leafStrArgs
		for _, op := range []uint8{elemStrAt, elemStrCharAt, elemStrCharCodeAt, elemStrCodePointAt, elemStrIndexOf,
			elemStrLastIndexOf, elemStrIncludes, elemStrStartsWith, elemStrEndsWith, elemStrSlice, elemStrSubstring,
			elemStrSubstr, elemStrToUpperCase, elemStrToLowerCase, elemStrTrim, elemStrTrimStart, elemStrTrimEnd,
			elemStrIsWellFormed, elemStrToWellFormed} {
			leafChecks[op] = str
		}
		leafChecks[elemStrConcat] = func(r *Runtime, this Value, args []Value) bool {
			if !str(r, this, args) {
				return false
			}
			// What the arguments' strings may come to: a string's length, or
			// at most a number's, true's or null's.
			n := int64(this.String().length)
			for _, a := range args {
				if a.IsString() {
					n += int64(a.String().length)
				} else {
					n += 32
				}
			}
			return n <= maxStringLength
		}
		// repeat and the pads of a string by a number count first
		// (leafStrRepeat, leafStrPad).
		leafChecks[elemStrRepeat] = leafStrRepeat
		leafChecks[elemStrPadStart], leafChecks[elemStrPadEnd] = leafStrPad, leafStrPad
		leafChecks[elemStrNormalize] = func(r *Runtime, this Value, args []Value) bool {
			if !str(r, this, args) {
				return false
			}
			if f := arg(args, 0); !f.IsUndefined() {
				if !f.IsString() {
					return false
				}
				if _, ok := normalizationForms[f.String().Go()]; !ok {
					return false
				}
			}
			// A form's expansion of a code unit is at most 18 of them.
			return int64(this.String().length)*18 <= maxStringLength
		}
		leafChecks[elemStrLocaleCompare] = func(r *Runtime, this Value, args []Value) bool {
			// Without locales and options, which the collator's choice may
			// refuse.
			return len(args) <= 1 && str(r, this, args)
		}
		leafChecks[elemStrFromCharCode] = func(_ *Runtime, _ Value, args []Value) bool {
			return leafPrimitives(args)
		}
		leafChecks[elemStrFromCodePoint] = func(_ *Runtime, _ Value, args []Value) bool {
			for _, a := range args {
				if !a.IsNumber() || a.num != math.Trunc(a.num) || a.num < 0 || a.num > 0x10FFFF {
					return false
				}
			}
			return true
		}
	}

	leafPrimitives = func(args []Value) bool {
		for _, a := range args {
			if !a.IsNumber() && !a.IsString() && !a.IsBool() && !a.IsUndefined() && !a.IsNull() {
				return false
			}
		}
		return true
	}
	initStringLeafChecks()
	// Number's: Number.is* of any value, converting nothing; the global
	// functions of primitives; the prototype's methods on a number, of a
	// count each takes -- a radix from 2 to 36, digits from 0 to 100, a
	// precision from 1 to 100, a number's or none -- where anything else
	// may throw or convert by a call.
	for _, op := range []uint8{elemNumIsInteger, elemNumIsSafeInteger, elemNumIsFinite, elemNumIsNaN} {
		leafChecks[op] = func(*Runtime, Value, []Value) bool { return true }
	}
	for _, op := range []uint8{elemIsNaN, elemIsFinite, elemParseInt, elemParseFloat} {
		leafChecks[op] = func(_ *Runtime, _ Value, args []Value) bool { return leafPrimitives(args) }
	}
	numberCount := func(lo, hi float64) func(*Runtime, Value, []Value) bool {
		return func(_ *Runtime, this Value, args []Value) bool {
			if !this.IsNumber() {
				return false
			}
			if len(args) == 0 || args[0].IsUndefined() {
				return true
			}
			// Truncated, as ToIntegerOrInfinity has it: NaN, whose 0 may be
			// out of range, is refused.
			if n := args[0]; n.IsNumber() {
				t := math.Trunc(n.num)
				return t >= lo && t <= hi
			}
			return false
		}
	}
	leafChecks[elemNumToString] = numberCount(2, 36)
	leafChecks[elemNumToFixed] = numberCount(0, 100)
	leafChecks[elemNumToExponential] = numberCount(0, 100)
	leafChecks[elemNumToPrecision] = numberCount(1, 100)
	leafChecks[elemNumValueOf] = func(_ *Runtime, this Value, _ []Value) bool { return this.IsNumber() }
	// Array.prototype's searches, on an array in dense storage whose
	// prototypes have no index (plainArray, noInheritedIndices), which
	// searchElems answers comparing with === or SameValueZero, which call
	// nothing, of a start that is a number or none, which converts without
	// a call: anything else, a hole a prototype may fill, a start's
	// valueOf, is the built-in's to make with a frame.
	search := func(r *Runtime, this Value, args []Value) bool {
		if o := r.plainArray(this); o == nil || !r.noInheritedIndices(o) {
			return false
		}
		return len(args) < 2 || args[1].IsNumber() || args[1].IsUndefined()
	}
	leafChecks[elemArrIndexOf], leafChecks[elemArrLastIndexOf], leafChecks[elemArrIncludes] = search, search, search
	leafOps[elemNumberOf] = func(r *Runtime, _ Value, args []Value, _ bool) (Value, bool) {
		// As Number called converts it, of a primitive: a BigInt to the
		// nearest number, which only this conversion accepts; a symbol
		// throws. Called with new, it is not a call's.
		if len(args) == 0 {
			return Float(0), true
		}
		x := args[0]
		switch {
		case x.IsNumber():
			return x, true
		case x.IsBigInt():
			return Float(bigIntToFloat(x.BigInt())), true
		case x.IsObject() || x.IsSymbol():
			return Undefined, false
		}
		n, err := r.toNumber(x)
		if err != nil {
			return Undefined, false
		}
		return Float(n), true
	}
	leafOps[elemBooleanOf] = func(_ *Runtime, _ Value, args []Value, _ bool) (Value, bool) {
		return Bool(arg(args, 0).Truthy()), true
	}
	leafOps[elemDateNow] = func(r *Runtime, _ Value, _ []Value, _ bool) (Value, bool) {
		return Float(r.now()), true
	}
	leafOps[elemStringOf] = func(r *Runtime, _ Value, args []Value, _ bool) (Value, bool) {
		// As String called converts it, of a primitive: a symbol its
		// description, which only this conversion accepts. A string made is
		// the memory meter's to count, by the ordinary call.
		if len(args) == 0 {
			return Str(emptyString), true
		}
		x := args[0]
		if x.IsObject() || r.meter != nil {
			return Undefined, false
		}
		if x.IsSymbol() {
			return Str(NewString(x.Symbol().String())), true
		}
		s, err := r.toString(x)
		if err != nil {
			return Undefined, false
		}
		return Str(s), true
	}
	leafOps[elemMapDelete] = func(r *Runtime, this Value, args []Value, mayStore bool) (Value, bool) {
		return leafMapDelete(r, this, args, mayStore, ClassMap)
	}
	leafOps[elemSetDelete] = func(r *Runtime, this Value, args []Value, mayStore bool) (Value, bool) {
		return leafMapDelete(r, this, args, mayStore, ClassSet)
	}
	leafOps[elemWeakMapGet] = func(r *Runtime, this Value, args []Value, _ bool) (Value, bool) {
		m := leafWeakMap(this)
		if m == nil {
			return Undefined, false
		}
		v, _ := m.get(r, arg(args, 0))
		return v, true
	}
	leafOps[elemWeakMapHas] = func(r *Runtime, this Value, args []Value, _ bool) (Value, bool) {
		m := leafWeakMap(this)
		if m == nil {
			return Undefined, false
		}
		_, ok := m.get(r, arg(args, 0))
		return Bool(ok), true
	}
	leafOps[elemWeakMapSet] = func(r *Runtime, this Value, args []Value, mayStore bool) (Value, bool) {
		m := leafWeakMap(this)
		if m == nil {
			return Undefined, false
		}
		if !mayStore {
			r.pureRefused = true
			return Undefined, false
		}
		k := arg(args, 0)
		if !r.canBeWeak(k) {
			return Undefined, false
		}
		if k.IsObject() && k.Object().weakMapRefsOf() == nil && jitBreaksCode(k.Object()) {
			// A key's first entry adds to its layout (newWeakMapRefs),
			// which may break code that depends on it, the code calling
			// among them: the call with a frame makes it (jitBreaksCode).
			return Undefined, false
		}
		m.set(r, k, arg(args, 1))
		return this, true
	}
	leafOps[elemWeakMapDelete] = func(r *Runtime, this Value, args []Value, mayStore bool) (Value, bool) {
		m := leafWeakMap(this)
		if m == nil {
			return Undefined, false
		}
		if !mayStore {
			r.pureRefused = true
			return Undefined, false
		}
		return Bool(m.delete(arg(args, 0))), true
	}
	leafOps[elemWeakSetHas] = func(r *Runtime, this Value, args []Value, _ bool) (Value, bool) {
		s := leafWeakSet(this)
		if s == nil {
			return Undefined, false
		}
		return Bool(s.has(arg(args, 0))), true
	}
	leafOps[elemWeakSetAdd] = func(r *Runtime, this Value, args []Value, mayStore bool) (Value, bool) {
		s := leafWeakSet(this)
		if s == nil {
			return Undefined, false
		}
		if !mayStore {
			r.pureRefused = true
			return Undefined, false
		}
		v := arg(args, 0)
		if !r.canBeWeak(v) {
			return Undefined, false
		}
		s.add(v)
		return this, true
	}
	leafOps[elemWeakSetDelete] = func(r *Runtime, this Value, args []Value, mayStore bool) (Value, bool) {
		s := leafWeakSet(this)
		if s == nil {
			return Undefined, false
		}
		if !mayStore {
			r.pureRefused = true
			return Undefined, false
		}
		return Bool(s.delete(arg(args, 0))), true
	}
	leafMapDelete = func(r *Runtime, this Value, args []Value, mayStore bool, class Class) (Value, bool) {
		if !this.IsObject() {
			return Undefined, false
		}
		o := this.Object()
		m, ok := o.dataOf().(*jsMap)
		if !ok || o.class != class {
			return Undefined, false
		}
		if !mayStore {
			r.pureRefused = true
			return Undefined, false
		}
		return Bool(m.delete(arg(args, 0))), true
	}
	leafWeakMap = func(this Value) *weakMap {
		if !this.IsObject() {
			return nil
		}
		o := this.Object()
		if m, ok := o.dataOf().(*weakMap); ok && o.class == ClassWeakMap {
			return m
		}
		return nil
	}
	leafWeakSet = func(this Value) *weakSet {
		if !this.IsObject() {
			return nil
		}
		o := this.Object()
		if s, ok := o.dataOf().(*weakSet); ok && o.class == ClassWeakSet {
			return s
		}
		return nil
	}
}

// leafMapDelete is Map.prototype.delete's or Set.prototype.delete's leaf,
// of a receiver of class; leafWeakMap and leafWeakSet are the receiver's
// weak collection, nil for another kind of receiver.
var (
	leafMapDelete func(r *Runtime, this Value, args []Value, mayStore bool, class Class) (Value, bool)
	leafWeakMap   func(this Value) *weakMap
	leafWeakSet   func(this Value) *weakSet
)

// initStringLeafChecks gives String's native leaves their checks: a string
// receiver, and arguments that are primitives converting without calling
// anything (as leafPrimitives), each method's results within a string's
// length. Like leafPrimitives, a closure assigned in init, not a package
// variable's function literal, which the compiler lays out among the
// package's other closures: 3.5 KB of them moved. The checks the most
// leaves ask, at every call, are named functions it hands out
// (leafStrArgs).
var initStringLeafChecks func()

// leafPrimitives reports whether each of args is a primitive that converts
// to a number and to a string without calling anything or throwing: a
// number, a string, a boolean, undefined or null -- not an object, a
// symbol or a BigInt.
var leafPrimitives func(args []Value) bool

// leafStrArgs is the check of String's leaves that take a string receiver
// and arguments converting without calling anything (initStringLeafChecks).
// It, leafStrRepeat and leafStrPad, which native code's calls of the leaves
// ask at every call, are named functions rather than closures of the init,
// so that the layout lock holds them: a closure is laid out after every
// function, where nothing pins it, and any closure added before it moves it
// (docs/optimizing.md, "The layout lock"). The repeat check, its code the
// same, had moved 608 bytes with closures grown elsewhere and taken twice
// the time, string_repeat 12% slower on a Ryzen 5 3600.
func leafStrArgs(_ *Runtime, this Value, args []Value) bool {
	if !this.IsString() {
		return false
	}
	for _, a := range args {
		if !a.IsNumber() && !a.IsString() && !a.IsBool() && !a.IsUndefined() && !a.IsNull() {
			return false
		}
	}
	return true
}

// leafStrRepeat is String.prototype.repeat's leaf's check: a count asked
// first with no call, where leafStrArgs' and toInteger's, beside the
// conversion the built-in makes again, had cost repeat in the interpreter
// more than the frame they save.
func leafStrRepeat(r *Runtime, this Value, args []Value) bool {
	if len(args) == 1 && this.IsString() && args[0].IsNumber() {
		n := args[0].num
		return n >= 0 && n <= maxStringLength && float64(this.String().length)*math.Trunc(n) <= maxStringLength
	}
	if !leafStrArgs(r, this, args) {
		return false
	}
	n, err := r.toInteger(arg(args, 0))
	return err == nil && n >= 0 && !math.IsInf(n, 0) && float64(this.String().length)*n <= maxStringLength
}

// leafStrPad is padStart's and padEnd's leaf's check, a count asked first
// as leafStrRepeat's is.
func leafStrPad(r *Runtime, this Value, args []Value) bool {
	if len(args) >= 1 && len(args) <= 2 && this.IsString() && args[0].IsNumber() {
		if len(args) == 2 {
			if f := args[1]; !f.IsString() && !f.IsUndefined() {
				return leafStrArgs(r, this, args) && args[0].num <= maxStringLength
			}
		}
		return args[0].num <= maxStringLength
	}
	if !leafStrArgs(r, this, args) {
		return false
	}
	n, err := r.toInteger(arg(args, 0))
	return err == nil && n <= maxStringLength
}
