// Package ir defines the pointer-free slot IR used to develop the optional
// native executor. Its Go evaluator is a correctness oracle, not a VM tier.
package ir

import (
	"math"
	"slices"
	"unsafe"
)

// ArrayView borrows dense storage for one bounded native entry. Each cell is
// sixteen bytes: numeric bits followed by a Go reference that native code must
// never change. Bits below NumberLimit identify existing numeric data properties.
// WritableHole, when nonzero, permits replacing that pointer-free hole marker
// with a number. The caller proves ordinary writable/extensible array storage
// and absence of inherited indexed properties before granting this permission.
// The caller owns and roots the storage, and rebuilds views after every callback.
// With NumberLimit zero, Data instead borrows an ordinary object's property
// table, DenseLength counts at most MaxProperties cells, and WritableHole is
// the numeric tag boundary. The two permissions are mutually exclusive.
// With both NumberLimit and WritableHole zero, a nonzero Length grants a
// ReferenceCell table instead: Length is its numeric tag boundary. Numeric
// operations follow Cell to live storage; reference reads additionally check
// the snapshot identity before copying its rooted handle. These permissions
// preserve the same 40-byte view and numeric native-entry ABI.
// Missing or incompatible fields exit to the host.
type ArrayView struct {
	Data         unsafe.Pointer
	DenseLength  uint64
	Length       uint64
	NumberLimit  uint64
	WritableHole uint64
}

// String handles reuse the view ABI: Data borrows flat bytes or UTF-16 units,
// DenseLength counts code units, and Length is the unit width (one or two).
// WritableHole, when nonzero, is the rooted intrinsic charCodeAt handle plus
// one, granted only after an ordinary live prototype lookup. String's distinct
// kind prevents numeric array/property operations from using this storage.
// The intrinsic's Opaque view has DenseLength=CharCodeAtBuiltin and no other
// permissions. The adapter retains all owners and refreshes after callbacks.
const CharCodeAtBuiltin = uint64(1 << 61)

// MaxProperties bounds the native linear search within one IR instruction.
const MaxProperties = 8

// PropertyCell describes borrowed own data. Only Flags' low three bits are
// ordinary attributes; bit zero grants writes. Native stores change Bits only
// after proving the existing value numeric, leaving Reference untouched.
type PropertyCell struct {
	Key       uint32
	Flags     uint8
	_         [3]byte
	Bits      uint64
	Reference unsafe.Pointer
}

// ReferenceCell grants a read of one selected own field. Cell borrows
// the live property; Bits and Reference must still match before Handle is used.
// A Handle past the views' table denies a reference read. Numeric reads and writes
// use Cell's live value. Native code never writes or publishes the Go pointers.
type ReferenceCell struct {
	Key       uint32
	_         [4]byte
	Bits      uint64
	Reference unsafe.Pointer
	Cell      *PropertyCell
	Handle    uint64
}

// Kind identifies a scalar or a handle into Go-owned reference storage.
type Kind uint64

const (
	Undefined Kind = iota
	Number
	Boolean
	Null
	Uninitialized
	Opaque
	String
	// Word is no value of the language's: a word an exit writes as it is,
	// Bits, into a slot -- what a frame state names an object the code does
	// not make by, and its shape and prototype at the object's home, which
	// Go makes it of (ssa's escape.go, abi.VirtualBase). Only the new
	// pipeline's states have it.
	Word
)

// Value is pointer-free. Opaque Bits is an index into a caller-owned root
// table; it is never a Go address. The caller keeps that table alive.
type Value struct {
	Bits uint64
	Kind Kind
}

// Float preserves IEEE bits, including signed zero. The VM adapter must use
// the VM's numeric constructor when publishing it, to canonicalize NaNs.
func Float(n float64) Value { return Value{Bits: math.Float64bits(n), Kind: Number} }

// Bool returns the scalar representation of a JavaScript boolean.
func Bool(b bool) Value {
	if b {
		return Value{Bits: 1, Kind: Boolean}
	}
	return Value{Kind: Boolean}
}

// Operand selects a slot, or Literal when Slot is -1.
type Operand struct {
	Slot    int
	Literal Value
}

// Slot returns an operand that reads slot n.
func Slot(n int) Operand { return Operand{Slot: n} }

// Literal returns an operand that reads a scalar constant.
func Literal(v Value) Operand { return Operand{Slot: -1, Literal: v} }

// Op identifies a slot instruction. Each instruction commits atomically with
// respect to guards: a guard exit retains the entire pre-instruction state.
type Op uint8

const (
	Nop Op = iota
	Copy
	CopyPair
	StoreLoad
	Swap
	Binary
	Unary
	Update
	Jump
	Branch
	Return
	ArrayRead
	ArrayWrite
	ArrayLength
	ArrayKey
	ArrayUpdate
	Insert3
	Host
	Insert2
	PropertyRead
	PropertyWrite
	BindingRead
	ReferenceRead
	Call
	StringMethod
	StringCode
	// TypeTest is typeof Left === Key's name (TypeNumber...), negated when
	// When is false, as a boolean in Dest: only the new pipeline's lowering
	// makes it, of typeof compared with a string constant.
	TypeTest
	// BindingWrite assigns Left to the global binding of the name Key, as
	// set_global does: the new pipeline's, made natively where the VM knows
	// the binding, a writable data property of the global object.
	BindingWrite
	// BindingCheck is strict mode's check_global_ref: true at Dest if the
	// name Key resolves, natively where the VM knows its binding (the global
	// object's data property), Go's otherwise.
	BindingCheck
	// Resolved is assert_resolved: Right at Dest if Left, the check's
	// answer, is true; else Go throws the ReferenceError.
	Resolved
	// ObjectLiteral is new_object, an object literal's object, at Dest:
	// natively from its site's pool (ssa.LiteralSite), Go's otherwise.
	ObjectLiteral
	// FieldDefine is define_field: Right made Left's own property Key, as
	// a literal makes it, natively along the shapes' transition
	// (ssa.PropertyAdd's Define), Go's otherwise.
	FieldDefine
	// ArrayLiteral is new_array: an array of the Extra operands from Dest
	// on, at Dest, natively from its site's pool (ssa.LiteralSite), Go's
	// otherwise. At most MaxArrayLiteral elements.
	ArrayLiteral
	// StringConst is push_const of a string, constant Key, at Dest: read
	// natively from a cell the VM keeps it in (ssa.ConstantFeedback), Go's
	// otherwise.
	StringConst
	// UpvalueRead is get_upvalue: the captured binding Key's value, at
	// Dest, read from its cell each time (with Check, an uninitialized one
	// is the interpreter's to throw). UpvalueWrite is set_upvalue: Left
	// stored into it (with Check, as set_upvalue_check: not into an
	// uninitialized one).
	UpvalueRead
	UpvalueWrite
	// StringAdd is Binary's Add where an operand may be a string (compile's
	// stringConcats): Left + Right at Dest, which the new pipeline has Go
	// make, called from native code (ssa.GoAdd), and leaves to Go
	// otherwise.
	StringAdd
	// StringFreeze is str_freeze: Left, if it is a string appends own, is
	// not any more. It stays where it is.
	StringFreeze
	// StringConcat is concat: the Extra operands from Dest on, each
	// converted to a string and joined, at Dest, which the new pipeline
	// has Go make, called from native code (ssa.GoConcat) a call's
	// operands at a time, and leaves to Go otherwise. Any number of parts:
	// a template's, or a chain's of up to the compiler's 32.
	StringConcat
	// StringPart is a concat's part converted -- a template's to_string,
	// a chain's '' + part -- whose string that concat alone reads
	// (compile's regStringParts): Left at Dest as it is, where it is a
	// number, a string, a boolean, null or undefined, whose conversion
	// calls nothing and which the concat converts the same; anything else
	// leaves for Go, which converts it there, before the parts after it
	// are computed.
	StringPart
	// Rethrow is rethrow, the end of a finally clause, with Left the kind
	// of its completion record, the operand on top: a normal completion's
	// record (the number 0) is dropped and the code goes on; any other --
	// a throw, a return -- the interpreter reproduces, from a guard's exit.
	// With When, a return's record (the number 2) returns its value, the
	// operand below the kind, natively: no finally clause is in force
	// around it, which the return would run first, and nothing is beneath
	// the record.
	Rethrow
	// IterStep is iter_next_or_jump, a for...of or for...in loop's step:
	// the next value of the cursor at Left at Dest, or, the cursor done, a
	// jump to Target, the cursor kept either way. The new pipeline has Go
	// make it, called from native code (ssa's GoCall, Step), and leaves
	// it to Go otherwise.
	IterStep
	// Closure is closure, the function of constant Key made at Dest,
	// capturing the frame's locals where the frame has them (Program's
	// Captured). The new pipeline has Go make it, called from native code
	// (ssa.GoClosure), and leaves it to Go otherwise.
	Closure
	// CloseUpvalues is close_upvalues, a scope's end: what closures
	// captured of locals Key on is closed, the value kept for them --
	// register code's close_regs, of the Extra registers from Key alone
	// where Extra is not 0. Native code's or Go's, called from native code
	// (ssa.GoClose), or left to it.
	CloseUpvalues
	// IterClose is iter_close_normal, a for...of's or a destructuring's
	// end: the cursor at Left closed, which the new pipeline does natively
	// where there is nothing to close -- the cursor done, or an array's
	// walked in place -- and leaves to Go otherwise. With When, a
	// for...in's cursor, left by a break, a continue or a return: marked
	// done, natively and always, for the runtime's next loop to take, as
	// the interpreter's iter_close marks it.
	IterClose
	// HasProperty is in, Left in Right, as a boolean at Dest: whether the
	// object Right, or one up its chain, has the property Left names, as
	// V8's code calls its HasProperty builtin. The new pipeline has Go
	// answer it, called from native code (ssa.GoHas), where that runs
	// nothing and throws nothing, and leaves it to Go otherwise: a
	// proxy's has trap, a key whose conversion calls a method of its own,
	// a right operand that is no object, which throws. With Private it is
	// #x in o: whether the object itself has the private member.
	HasProperty
	// DeleteProperty is delete, delete Left[Right], as a boolean at Dest
	// where Left was: whether the object Left no longer has the own
	// property Right names, as V8's code calls its DeleteProperty builtin.
	// Strict marks one in strict code, where a property that cannot be
	// deleted throws. The new pipeline has Go make it, called from native
	// code (ssa.GoDelete), where that runs nothing and throws nothing, and
	// leaves it to Go otherwise: a proxy's deleteProperty trap, a key
	// whose conversion calls a method of its own, a property strict code
	// cannot delete, a base that is no object.
	DeleteProperty
	// ArgumentRead is arguments_index, arguments[Left] at Dest, in a
	// function whose arguments object is made only on demand and never
	// pushed (bytecode's ForwardsArguments), lowered for inlining
	// (LowerRegForwardWith): an inlined call has the new pipeline read the
	// call's own argument for a constant index below their count that names
	// no aliased parameter, as V8 eliminates the arguments object, and
	// leaves any other to Go, which makes the object. In a function's own
	// code it is Go's read of the frame's arguments (ssa's GoArgument),
	// while the local Third, which keeps the object once made, holds none;
	// with When, arguments_length, their count.
	ArgumentRead
	// BigIntConst is push_const of a BigInt, constant Key, at Dest: read
	// natively from a cell the VM keeps it in (ssa.BigIntConstFeedback),
	// as StringConst reads a string, Go's otherwise.
	BigIntConst
	// TemplateObject is template_object, the strings a tagged template's
	// site hands its tag, at Dest: one object for as long as the site's
	// function lives, so a constant of its code, as V8's optimizing
	// compiler takes it, read from a cell as StringConst reads a string.
	TemplateObject
	// Coercible is check_coercible, a destructuring's check of its value:
	// nothing where Left is neither null nor undefined; else Go throws the
	// TypeError, from an exit at it.
	Coercible
	// ParamsDead, ParamInit and ParamDefault are a parameter list's
	// prologue, of a list with a default or a pattern (bytecode's
	// ParamsAreLexical): params_to_dead_zone, the first Key parameters'
	// slots uninitialized, their arguments -- the values the slots had at
	// the function's start, where a missing one is undefined -- kept;
	// init_param, the slot at Dest the argument Key; param_needs_default,
	// whether the argument Key is undefined, as a boolean at Dest. Native
	// code runs a prologue from the function's start only, never entered
	// inside it: where it leaves, the interpreter goes on, with the call's
	// arguments.
	ParamsDead
	ParamInit
	ParamDefault
	// Raw is an operation of typed code on raw slots (Program's Kinds),
	// which Instruction's Raw names (raw.go).
	Raw
	// NewTarget is new_target, the frame's new.target at Dest, of a
	// function that is no generator nor async function: the function a
	// construction or a super() was made with, or undefined for a call,
	// which the code's header holds (Program's NewTarget), and an inlined
	// call's what the call makes it.
	NewTarget
)

// LastOp is the last Op: a table by Op has LastOp+1 entries.
const LastOp = NewTarget

// RethrowNormal and RethrowReturn are the kinds a normal completion's
// record, and a return's, have (Rethrow).
const (
	RethrowNormal = 0
	RethrowReturn = 2
)

// MaxArrayLiteral is the most elements an ArrayLiteral has: new_array
// with more is Go's.
const MaxArrayLiteral = 16

// The types a TypeTest asks about. TypeNone is a name of no type, which
// typeof never answers: typeof x === 'strnig' is false, whatever x is.
const (
	TypeNumber = iota + 1
	TypeString
	TypeBoolean
	TypeUndefined
	TypeFunction
	TypeObject
	TypeSymbol
	TypeBigInt
	TypeNone
	// TypeReceiver is none a TypeTest asks about: whether a value is an
	// object, a function or a proxy included, which a constructor's result
	// is asked (ssa's OpTypeIs).
	TypeReceiver
)

// Operator selects an arithmetic, comparison, or truthiness operation.
type Operator uint8

const (
	Add Operator = iota
	Sub
	Mul
	Div
	Lt
	Le
	Gt
	Ge
	Eq
	Ne
	Neg
	Pos
	Not
	Truth
	Int32
	BitAnd
	BitOr
	BitXor
	Shl
	Shr
	UShr
	BitNot
	// Mod is JavaScript's % on numbers, C's fmod: only the new pipeline's
	// lowering makes it, and a non-number exits to Go, as Eq does.
	Mod
	// Nullish is a Branch's condition that Left is null or undefined, as
	// ?? and ?. test it: nothing converted, and no object with Annex B's
	// [[IsHTMLDDA]], which == null alone takes for null. Only the new
	// pipeline's lowering makes it.
	Nullish
	// Pow is **, as Math.pow computes it of numbers, and a BigInt's power:
	// only the new pipeline's lowering makes it, and what it does not make
	// natively exits to Go.
	Pow
)

// Form is what an operator run by its routine (Instruction's Operate)
// makes beside, or in place of, the plain Operator of Left and Right. An
// operator of one operand is made as one of two: its operand converts as
// the left one of the other does, to a number under the same hint, and of a
// number the other's answer is its own (Pair). Of anything else the two
// differ -- a string adds, a BigInt and a number throw -- and Go makes the
// operator itself.
type Form uint8

const (
	FormNone    Form = iota
	FormInc          // x + 1 of ToNumeric's x, ++'s
	FormDec          // x - 1, --'s
	FormNeg          // -x
	FormPos          // +x
	FormNot          // ~x
	FormNumeric      // ToNumeric, a postfix step's old value
	// FormPostInc and FormPostDec are x++'s and x--'s old value, a number:
	// native code steps it after the call. Of a BigInt Go finishes the
	// instruction.
	FormPostInc
	FormPostDec
	// FormInt32 is the operator's answer | 0.
	FormInt32
	// FormAppend and FormPrepend are a + b where a, or b, may be a string
	// its register alone holds, grown in place (StringAdd's Owned, Prefix).
	FormAppend
	FormPrepend
)

// Pair is the operator and the right operand that make s, of one operand,
// of a number: x - -1, x - 1, x * -1, x ^ -1 and x * 1, -0 and NaN among
// them.
func (s Form) Pair() (Operator, float64) {
	switch s {
	case FormInc:
		return Sub, -1
	case FormDec:
		return Sub, 1
	case FormNeg:
		return Mul, -1
	case FormNot:
		return BitXor, -1
	}
	return Mul, 1
}

// Instruction reads Left and Right and writes Dest (and Extra for paired
// operations). StoreLoad stores Left into Dest before reading Right into
// Extra, so aliased locals match bytecode's sequential store/load behavior.
// Update stores the increment/decrement in Dest and, when Extra >= 0, pushes
// either the old or new value there. Branch takes Target when its condition
// equals When; otherwise execution falls through. Check guards CheckSlot
// against the temporal dead zone before any writes -- or, on an UpvalueRead
// or an UpvalueWrite, the captured binding it names (ChecksSlot).
// ArrayRead/ArrayWrite use Left as the array handle and Right as the numeric
// index; Third is the stored number. ArrayUpdate commits an updated index in
// Extra only after the read succeeds. ArrayKey writes Dest the property key of
// Right, a member of Left that is read and then written: Right itself where it
// is a number, a string or a symbol, whatever Left holds.
// Host exits before executing the corresponding VM instruction.
// PropertyRead/PropertyWrite and BindingRead search Left's table for Key. A
// BindingRead borrows one resolved numeric binding cell. Right supplies
// the stored number; any failed permission or type check takes a host exit.
// Call reads its function from Left, its optional receiver from Right, and
// Extra arguments starting at Third.Slot. Dest receives the result. Key is
// the sequential call-site index. Ordinary evaluation exits before the call;
// a prepared native dispatch graph may transfer to a guarded callee instead.
// StringMethod reads Left's intrinsic permission into Dest. StringCode reads
// the callee from Left, the string receiver from Right and the index from Third.
// Failed string permissions take an uncommitted Host exit.
type Instruction struct {
	_ [0]func() // nothing compares two: no equality function

	Op       Op
	Operator Operator
	// Fourth is a whole Host's fourth register read, where Extra is 4
	// (Whole): super_set_index's this, past its object, key and value.
	// It sits in the room Op and Operator leave before Left, so that it
	// grows no instruction.
	Fourth    int32
	Left      Operand
	Right     Operand
	Third     Operand
	Dest      int
	Extra     int
	Target    int
	When      bool
	Postfix   bool
	Check     bool
	CheckSlot int
	Key       uint32
	// Bools marks, bit 0 for Left and bit 1 for Right, an operand of a
	// Binary that is no equality, or of a Unary but Not, that a comparison
	// or a Not wrote in the same block -- with only Binary, Unary, Copy,
	// CopyPair, StoreLoad and Nop instructions between -- a boolean: the operator takes its
	// number, 1 or 0, as ToNumber has it, which the new pipeline makes
	// natively (ssa.OpBoolToF64). Emscripten's code combines comparisons
	// with | and &, and Octane's zlib had left native code at two such
	// operators in every call of its hottest functions.
	Bools uint8
	// Raw is a Raw instruction's operation, or, on a Branch, a typed
	// compare of raw slots (RawBrI, RawBrU, RawBrF); 0 elsewhere.
	Raw RawOp
	// Strict marks an Eq or Ne that is === or !==. On numbers the two
	// agree; the new pipeline compares with null and undefined natively,
	// where they do not. It marks a DeleteProperty in strict code, too.
	Strict bool
	// Reference marks an ArrayRead whose result no native operation takes
	// as a number: the new pipeline reads the element's cell, whatever the
	// element holds, as it reads a property's; and an ArrayWrite whose key
	// none speculates a number.
	Reference bool
	// An IterStep with When is a destructuring's step, which goes on with
	// undefined once the iterator is done rather than branching to Target.
	//
	// Tail marks a Host that is a call in tail position, which gives up
	// its frame deep enough in the stack: the new pipeline makes it as a
	// call, but there, where it makes a call of the function itself a
	// jump to its start, and Go makes any other as the interpreter does.
	// Extra is its arguments' count; When marks a method's call, whose
	// receiver is below the function.
	Tail bool
	// Owned is, on a StringAdd, that its result is the binding's alone and
	// may be grown in place (compiler's ownedAppend, the VM's strAppend).
	Owned bool
	// Prefix makes the right operand the owned string of a StringAdd.
	Prefix bool
	// Private marks a PropertyRead or PropertyWrite of a private member,
	// whose key -- a symbol each evaluation of its class mints -- is in
	// the binding Third names: the read or write is native where the key
	// is the one the code was compiled for. It marks a HasProperty of a
	// private member too, #x in o, whose key is its Left.
	Private bool
	// Define marks a PropertyWrite that defines a class's field, or adds a
	// private one: nothing up the receiver's prototypes is asked, no setter
	// is called, and Go makes what the site's shapes do not answer.
	Define bool
	// Suspend marks a Host that is a generator's yield, which code a loop's
	// step resumed natively makes itself, returning the value to the step
	// (ssa.Block's Yield), and Go makes otherwise.
	Suspend bool
	// Await marks a Host that is an async function's await, R[Dest] what
	// R[Left] settles to, which native code goes on past in place where
	// the interpreter's await would (ssa's await), and leaves at to
	// suspend the frame otherwise.
	Await bool
	// Rest marks a destructuring's step (IterStep, When) that is its rest
	// element, iter_rest: an array of what the cursor has left.
	Rest bool
	// Frame marks a Host that reads only its operands and the frame Go
	// entered a function's own code with -- its function object, its this,
	// its arguments: a super reference's read or write, a rest
	// parameter's array, the arguments object -- which Go makes from
	// native code there (ssa's GoHost), its Extra operands popped and its
	// result, unless Dest is -1, at Dest.
	Frame bool
	// Window marks a Host of register code that is a call (call_w,
	// call_method_w, new_w): its window's first register, the function's,
	// at Left -- the receiver past it, then the Extra arguments -- and its
	// result's register at Dest, which the new pipeline makes as the stack
	// form's call (ssa's CallSite), its operands read from the registers;
	// or a typeof, its operand at Left and no Extra; or an instanceof, its
	// object at Left, its constructor at Right and Extra 1; or a derived
	// constructor's super(...), its Extra arguments from Left, the this it
	// binds to Dest (and register 1 and the this slot, ssa's superCall).
	Window bool
	// Whole marks a Host of register code that Go runs whole on the
	// register frame, called from native code (ssa's GoCall, Whole), which
	// goes on after it: the registers it reads, Extra of them, at Left,
	// Right, Third and Fourth in order, and the one it writes at Dest, or
	// -1. On a Branch of register code's loose equality (Eq, not Strict)
	// or relational comparison, it marks one Go compares whole, called
	// from native code where an operand's conversion to a primitive may
	// run script: its operands the registers at Left and Right, a literal
	// being the instruction's immediate, its result the comparison's,
	// which the branch takes as its condition.
	Whole bool
	// Operate marks such a Host of an arithmetic, bitwise or shift operator
	// whose native code passes the values of its operands, an immediate
	// among them, to its routine (ssa.CallSite's Operate): Operator is the
	// operator, Left and Right its operands, Right a literal past the
	// registers Extra counts where it is the instruction's immediate, and
	// Dest a scratch slot where a step of its expansion follows it
	// (FormPostInc).
	Operate bool
	// Form is what an Operate makes beside its Operator, or in its place.
	Form Form
	// Generic marks a component of a register instruction's expansion
	// (Program's Origin) that follows one that may have committed: it never
	// leaves at its own state, which would run the instruction again from
	// its start, so what it does not expect is Go's to make, whatever that
	// runs, and native code goes on after it -- as the new pipeline builds
	// an operation whose speculation failed before (ssa.Feedback's
	// Generic). The evaluator has no Go: one whose check fails after a
	// commit is ErrGeneric (Evaluate).
	Generic bool
}

// ChecksSlot reports whether in guards CheckSlot against the temporal dead
// zone (Check), and so reads it: not a captured binding's read or write,
// whose check is of the binding's cell and whose CheckSlot is unset.
func (in *Instruction) ChecksSlot() bool {
	return in.Check && in.Op != UpvalueRead && in.Op != UpvalueWrite
}

// MayExit reports whether in may leave native code at its state: a guard
// or a host exit. A Generic instruction does not (Commits).
func (in *Instruction) MayExit() bool {
	if in.Check {
		return true
	}
	if in.Generic {
		return false
	}
	switch in.Op {
	case Nop, Copy, CopyPair, StoreLoad, Swap, Insert2, Insert3, Jump:
		return false
	case Raw:
		// Typed code's leave only where Go converts or computes (raw.go).
		switch in.Raw {
		case RawConvI, RawConvF:
			return in.Key != RawNumber
		case RawFMod, RawFMath:
			return true
		}
		return false
	}
	return true
}

// MayRunCode reports whether running in may run code of the program's
// besides p's: Go's, which a Generic instruction calls, and an exit, whose
// instruction the interpreter runs, may be a conversion's, an accessor's
// or a call's. One it does not know of may.
func (in *Instruction) MayRunCode() bool { return in.Generic || in.MayExit() }

// Commits reports whether in, where it does not leave, may do what running
// its register instruction again would do twice: write one of the frame's
// first regs slots, a register; change memory a script can see; or run
// code -- a host operation, a call, an accessor a property's read or write
// finds, an iterator's step, a Generic instruction's Go. A write to a
// scratch slot, past the registers, an allocation and a read that runs
// nothing do not commit.
func (in *Instruction) Commits(regs int) bool {
	if in.Generic {
		return true
	}
	if in.Op == Raw && (in.Raw == RawStore || in.Raw == RawCellSetI || in.Raw == RawCellSetF) {
		return true
	}
	switch in.Op {
	case Host, Call, PropertyRead, PropertyWrite, ReferenceRead, ArrayWrite, FieldDefine, UpvalueWrite, BindingWrite,
		IterStep, IterClose, CloseUpvalues, DeleteProperty, StringFreeze, ParamsDead, ParamInit, Rethrow:
		return true
	case StringAdd:
		if in.Owned {
			return true
		}
	}
	a, b := in.Writes()
	return a >= 0 && a < regs || b >= 0 && b < regs
}

// CommitsAt is Commits of register code's instruction i, in its origin
// (Origin): a field's definition, a property's or an element's write, to an
// object the origin made in a scratch slot -- a literal's, which nothing
// else can see yet -- commits nothing, as an exit before the object is
// given to a register makes another.
func (p *Program) CommitsAt(i int) bool {
	in := &p.Code[i]
	if in.Generic || p.Origin == nil {
		return in.Commits(p.Regs)
	}
	switch in.Op {
	case FieldDefine, PropertyWrite, ArrayWrite:
		if s := in.Left.Slot; s >= p.Regs {
			for q := i - 1; q >= 0 && p.Origin[q] == p.Origin[i]; q-- {
				if a, b := p.Code[q].Writes(); a == s || b == s {
					return p.Code[q].Op != ObjectLiteral && p.Code[q].Op != ArrayLiteral
				}
			}
		}
	}
	return in.Commits(p.Regs)
}

// Writes is the slots in writes, -1 for none: its Dest and, for a pair's
// or an update's second result, its Extra. Insert2 and Insert3, which move
// the operand stack's top, write from Dest to Dest+3: Writes reports their
// first and last.
func (in *Instruction) Writes() (int, int) {
	switch in.Op {
	case Copy, Binary, StringAdd, Unary, StringMethod, TypeTest, BindingCheck, Resolved, HasProperty, DeleteProperty,
		ArgumentRead, ObjectLiteral, StringConst, BigIntConst, TemplateObject, Closure, ParamInit, ParamDefault, ArrayLiteral, StringPart,
		StringConcat, StringCode, ArrayRead, ArrayKey, ArrayLength, PropertyRead, BindingRead, ReferenceRead, UpvalueRead, IterStep, NewTarget:
		return in.Dest, -1
	case CopyPair, StoreLoad, Swap, ArrayUpdate:
		return in.Dest, in.Extra
	case Update:
		return in.Dest, in.Extra
	case Insert2:
		return in.Dest, in.Dest + 2
	case Insert3:
		return in.Dest, in.Dest + 3
	case Host:
		if in.Frame || in.Whole {
			return in.Dest, -1
		}
	case Raw:
		if in.Raw == RawStore || in.Raw == RawCellSetI || in.Raw == RawCellSetF {
			return -1, -1
		}
		return in.Dest, -1
	}
	return -1, -1
}

// WholeOperands is, for register code's instruction in, the only one of
// its origin, which Go may run whole on the register frame (ssa's
// CallSite Whole), the registers it reads, n of them, in order, and the
// one it writes, or -1: a whole Host's (Whole), or those of an operation
// whose operands are its register instruction's own -- a field's
// definition, a destructuring's step, a cursor's close, an element's or a property's read
// or write, a length's read, a private member's with its key's register
// last, in, delete, a loose equality's or a relational comparison's branch
// compared whole -- a literal operand being the instruction's immediate, a
// captured bound read into a scratch slot the instruction's own read (Program's
// WholeAlone); ok is false for any other, or for a slot past the regs
// registers, but an operator's result (Operate) in one, which is dest -1.
func (in *Instruction) WholeOperands(regs int) (reads [4]int, n int, dest int, ok bool) {
	// The operands' slots, -1 for a literal: no Operand copied, as Go asks
	// at each such call.
	slots := [4]int{in.Left.Slot, in.Right.Slot, in.Third.Slot, int(in.Fourth)}
	dest = -1
	switch {
	case in.Op == Host && in.Whole:
		if in.Extra > 4 {
			return reads, 0, -1, false
		}
		n, dest = in.Extra, in.Dest
	case in.Op == Branch && in.Whole:
		n = 2
	case in.Op == FieldDefine, in.Op == PropertyWrite && !in.Private:
		n = 2
	case (in.Op == PropertyRead || in.Op == ReferenceRead) && in.Private:
		// A private member's read: its object and its key's register.
		slots, n, dest = [4]int{in.Left.Slot, in.Third.Slot}, 2, in.Dest
	case in.Op == PropertyWrite && in.Private:
		n = 3
	case in.Op == ArrayWrite:
		n = 3
	case in.Op == IterStep && in.When, in.Op == PropertyRead && !in.Private, in.Op == ReferenceRead && !in.Private, in.Op == ArrayLength:
		n, dest = 1, in.Dest
	case in.Op == IterClose && !in.When:
		n = 1
	case in.Op == ArrayRead && !in.Reference, in.Op == ArrayKey, in.Op == HasProperty, in.Op == DeleteProperty:
		n, dest = 2, in.Dest
	default:
		return reads, 0, -1, false
	}
	if dest >= regs {
		if !in.Operate {
			return reads, 0, -1, false
		}
		// A postfix's old value, for the step after it (FormPostInc): no
		// register's.
		dest = -1
	}
	k := 0
	for _, slot := range slots[:n] {
		if slot < 0 {
			// The instruction's immediate.
			continue
		}
		if slot >= regs {
			if in.Op == Branch && in.Whole && slot == in.Right.Slot {
				// The bound a branch compared whole read from its cell
				// (Program's WholeAlone), which its register instruction
				// reads itself.
				continue
			}
			return reads, 0, -1, false
		}
		reads[k] = slot
		k++
	}
	return reads, k, dest, true
}

// WholeAlone reports whether p's instruction at pc, of register code, may
// be run whole by Go as its register instruction (WholeOperands): the only
// one of its origin; or a branch compared whole (Whole) whose origin's one
// other instruction, before it, reads its bound from its cell into the
// scratch slot it compares (register code's jlt_upval and its kind), which
// the register instruction reads itself and which commits nothing.
func (p *Program) WholeAlone(pc int) bool {
	o := p.Origin
	if o == nil || pc < 0 || pc >= len(o) {
		return false
	}
	if in := &p.Code[pc]; in.Operate && (in.Form == FormPostInc || in.Form == FormPostDec) {
		// The step native code makes of the old value follows it.
		return pc == 0 || o[pc-1] != o[pc]
	}
	if pc+1 < len(o) && o[pc+1] == o[pc] {
		return false
	}
	if pc == 0 || o[pc-1] != o[pc] {
		return true
	}
	in, prev := &p.Code[pc], &p.Code[pc-1]
	return in.Op == Branch && in.Whole && prev.Op == UpvalueRead && prev.Dest == in.Right.Slot && prev.Dest >= p.Regs &&
		(pc == 1 || o[pc-2] != o[pc])
}

// genericOp reports whether an instruction of op may be Generic: one whose
// slow path is Go's making of the same operation, which goes on after it.
func genericOp(op Op) bool {
	switch op {
	case Binary, Unary, Update, Branch, PropertyRead, PropertyWrite, ReferenceRead, ArrayRead, ArrayWrite, ArrayLength,
		FieldDefine, StringAdd, StringConcat, StringPart, BindingRead, BindingWrite, UpvalueRead, UpvalueWrite, HasProperty,
		DeleteProperty, ObjectLiteral, ArrayLiteral, StringConst, BigIntConst, TemplateObject, Closure:
		return true
	}
	return false
}

// StateMap describes state immediately before a bytecode instruction. PC is
// the instruction to resume, not the VM's PC after fetching it. Depth is the
// live operand count; -1 marks unreachable code. Slots [0, Locals) hold locals
// and read-only captured bindings, receiver snapshots and binding-view handles;
// the next Depth slots hold operands.
type StateMap struct {
	PC    uint32
	Depth int
}

// Inlineability is what a function's register code alone decides of its
// inlining, before any program is lowered of it or any feedback asked of
// it (the compile package's InlineabilityOf): Inlineable, or why no site
// inlines it. A candidate's inlineability is so decided of its bytecode
// when a call's candidates are collected, before the callee's graph is
// built or its feedback read (V8's js-inlining-heuristic.cc 75-120,
// SharedFunctionInfo's GetInlineability).
type Inlineability uint8

const (
	// Inlineable is register code whose program may be inlined, as far as
	// the code says: the program and its feedback decide.
	Inlineable Inlineability = iota
	// TooLarge is code larger than any callee inlined may be (ssa's
	// MaxInline, in the compile package's InlineSize).
	TooLarge
	// HasHandlers is code with exception handlers, which an inlined frame
	// registers none of.
	HasHandlers
	// DerivedConstructor is a derived class's constructor, whose super()
	// is Go's, on a frame of its own.
	DerivedConstructor
	// LoopTooLarge is code with a loop, larger than a callee with a loop
	// may be (ssa's MaxInlineLoop): refused where a callee is decided by
	// its own calls alone (ssa's InlineCalls), not where the build inlines
	// the calls of what a callee is given (InlineCallsGiven), whose loops
	// may be larger.
	LoopTooLarge
)

// Program is immutable after lowering. Code and Maps have one entry per
// bytecode instruction, including unreachable instructions -- or, a
// register instruction's lowering (Origin), one or more an instruction.
// Construction is the responsibility of a validated bytecode adapter.
type Program struct {
	// Origin is, for register code's program (the compile package's
	// LowerReg and LowerTyped, which make every program the JIT
	// compiles), the register pc of each instruction; nil for a slot
	// program, one built by hand as ir's and ssa's tests build them, whose
	// instructions are their own pcs and whose operands are on its
	// operand stack. A register instruction that
	// does several things -- add_prop's read, addition and store, a
	// literal's object and its fields -- is several instructions of the
	// same origin, in order, each state's PC that pc: an exit anywhere in
	// them runs the register instruction again from its start, in the
	// interpreter. So none may leave once one has committed (Instruction's
	// Commits): those after it are Generic, which Validate checks. A jump
	// goes only to the first instruction of an origin, and a Host, which
	// Go runs as the whole register instruction, is alone in its own.
	// Origins rise through the program, but where a loop's test is also
	// lowered before its loop (the compile package's loopTest): the copy's
	// instructions have the test's origins, each origin's together, after
	// the jump's into the loop.
	Origin []uint32
	// Starts is, for register code's program, the first instruction of
	// each register pc's lowering, by register pc, and its length past the
	// last: At's answer, which a copy's origins do not change.
	Starts []int32
	// Bytes is, for register code's program, by register pc, the
	// estimated bytes of V8's bytecode for the register instructions
	// before it, and for all of them past the last (the compile package's
	// RegBytes): a loop's size, from its header to its back edge, is the
	// difference of two, in the unit the builder's loop peeling bounds.
	// nil for a slot program.
	Bytes []int32
	// Regs is, for register code's program, how many of its first slots
	// are the frame's registers: what an exit writes, and what Live is
	// of. The slots after them, to Locals, are the captured bindings'
	// (UpvalueBase), the receiver's (This) and the expansions' scratch
	// slots, which no state holds: every state's Depth is 0, and
	// StackSize 0.
	Regs int
	// ParamBase is the slot of the first parameter (Params): 2 in register
	// code's frame, whose registers 0 and 1 are the function and its this;
	// 0 in a program built by hand, as ir's and ssa's tests build them.
	ParamBase int
	Locals    int
	StackSize int
	// This reserves a read-only receiver snapshot after captured bindings.
	This bool
	// ArrowThis marks an arrow that reads this, the one it captured: a call
	// of itself in tail position, made a jump to its start (ssa's
	// OpTailSelf), would give it the call's receiver in its place, so
	// native code makes its calls in tail position as calls, and Go those
	// deep in the stack, which give its frame up (OpTailRoom).
	ArrowThis bool
	// ClassConstructor marks a class's constructor, which a call without
	// new throws on: a call of itself in tail position is made as a call,
	// for Go to throw, not a jump to its start (ssa's OpTailSelf).
	ClassConstructor bool
	// TailOwn marks register code whose frame the VM gives in place to a
	// call of the function itself in tail position, deep in the stack
	// (regTailTo), which native code makes a jump to its start (ssa's
	// OpTailSelf): a strict plain function's, method's, arrow's, getter's
	// or setter's -- not a sloppy one's, whose f.arguments reads its count
	// from its caller's instruction and which the call gives a frame of its
	// own, nor a class's constructor's, which a call throws for.
	TailOwn bool
	// DerivedConstructor marks a derived class's constructor, whose this
	// slot (This) holds the uninitialized value until its super() binds
	// it: register code's derived_ret makes the construction's result
	// the operand of its return, and a check of this unbound leaves to
	// Go, which throws (ssa's thisCheckKind).
	DerivedConstructor bool
	// Globals contains source-name indices for reserved binding-view slots,
	// following captured bindings and the optional receiver snapshot.
	Globals []uint32
	Code    []Instruction
	Maps    []StateMap
	// Live says, for each instruction, which of the first Live.N slots
	// -- the function's locals -- the code from there on may read before
	// it writes them, each instruction's set sharing what it has of the
	// next one's (Liveness). A local not live there need not be written
	// for the interpreter to resume at it, as V8's frame states leave out
	// dead registers. Nil where it is not known.
	Live *Liveness
	// Upvalues is how many captured bindings the new pipeline reads and
	// assigns in their cells (UpvalueRead, UpvalueWrite), their slots from
	// UpvalueBase on.
	UpvalueBase, Upvalues int
	// Params is how many of the function's locals, from the first, are
	// its parameters, which a call's arguments are.
	Params int
	// Handlers are the exception handlers the function registers, and
	// HandlerAt, for each instruction, the innermost of those in force
	// there, 1 plus its index, 0 for none: the interpreter's frame has them
	// (its handlers) wherever native code leaves it. Nil where the function
	// has none.
	Handlers  []Handler
	HandlerAt []int32
	// Entries are instructions native code is entered at besides the
	// first: where a generator's or an async function's resumptions first
	// enter it, past its parameters (end_params), which run when the
	// generator is made.
	Entries []int
	// Captured marks the locals inner closures capture, by slot, or is nil
	// for none: a closure reads and assigns such a local where the frame
	// has it, so native code does too, as it does a captured binding in
	// its cell (IsCaptured).
	Captured []bool
	// Assigned marks, of those, the locals a closure assigns, or is nil for
	// none: a call may change those, which run no closure that assigns the
	// others (IsAssigned).
	Assigned []bool
	// Cells marks a program whose captured locals are in cells of their
	// own from each entry, as V8 allocates a function's context, rather
	// than read in its frame's slots (the VM's GoCells): open on the frame
	// Go entered the code with, which closes them as it is popped; closed
	// for a native callee, whose frame Go does not keep. A closure it makes
	// captures those cells, which native code may write into one it takes
	// from a pool, and no return closes anything.
	Cells bool
	// PrologueArgs, where not 0, is how many parameters a parameter list's
	// prologue (ParamsDead) puts in the dead zone, whose arguments every
	// state inside it holds past its operands: at a PC after ParamsDead's,
	// PrologueStart, and before PrologueEnd, the one past the prologue's
	// last ParamInit or ParamDefault, the frame's operands from Depth on
	// are the call's arguments, PrologueArgs of them, as V8's frame states
	// keep an arguments adaptor's -- and at PrologueStart and before, the
	// parameters' slots still are. Go gives a frame it makes there of a
	// native callee's, or of an inlined one's, those arguments (the VM's
	// f.args), which the interpreter goes on binding the parameters from:
	// such a frame has no call's arguments of its own. Every such state
	// has room for them, PrologueArgs past its depth within StackSize.
	// PrologueFrameOnly marks a prologue whose states had no room for
	// them: only a frame of the VM's, which has its arguments, may run it,
	// one Go enters -- no native caller's.
	PrologueArgs, PrologueStart, PrologueEnd int
	PrologueFrameOnly                        bool
	// ParamsHome says the parameters' slots hold the call's arguments for
	// as long as the code runs: no instruction writes one -- an
	// assignment, an update, a prologue's binding -- and nothing else may,
	// no sloppy arguments object aliasing them, no direct eval, no closure
	// capturing one, no generator's or async function's frame restored
	// over them. A spilled entry's load of one is read back from its slot
	// (mir's homeSpills), as V8 spills a parameter to its own stack slot.
	ParamsHome bool
	// FrameArgs marks code that reads its call's arguments from the frame
	// of the VM's -- a rest parameter's, the arguments object's, a
	// prologue's -- which a call in tail position that jumps to the code's
	// start (ssa's OpTailSelf) would leave as the first call's: Go makes
	// those calls.
	FrameArgs bool
	// FrameCallee marks code that reads its frame's function object -- a
	// super reference's home object, push_callee's, a mapped arguments
	// object's callee -- which a frame Go made for a call has, and a native
	// call writes to its callee's context (abi.Context's Function), where
	// Go finds it for the frames it makes of the callee's level.
	FrameCallee bool
	// ReadsThis marks code that reads its this, register code's register 1
	// (bytecode.Function's UsesThis), as far as the compiler records it:
	// it does not for a program's code, taken to, nor for a class's fields'
	// initializer, whose reads of the register the liveness has. A plain
	// native call writes a receiver to the callee's window for no other.
	ReadsThis bool
	// NewTarget marks code that reads new.target, or makes an arrow that
	// does (bytecode.Function's UsesNewTarget), whose frame keeps the one
	// its construction gave it in its header
	// (abi.LevelNewTarget), where Go reads it for the frames it makes of
	// the code's level: every level's context is the run's, which a nested
	// construction writes over.
	NewTarget bool
	// Kinds is, for typed code, each of the first Regs slots' kind
	// (SlotValue, SlotI32, SlotF64): a raw slot holds an int32 or a
	// float64 in its word, which an entry loads and an exit writes
	// as such; nil for register code, every slot a value.
	Kinds []uint8
	// ArgumentParams, where not 0, is how many parameters a sloppy
	// function's mapped arguments object aliases where the code assigns
	// one, or a closure may, and never makes the object: a read of
	// arguments[k] (ArgumentRead) gives Go them -- the slots from
	// ParamBase -- past its operands, as they are -- in a cell where a
	// closure captured one -- and Go answers a key that is one's alias
	// with it, the call's argument otherwise, as the object would.
	ArgumentParams int
	// HomeParams marks, by parameter, those a sloppy function under
	// WithNodeQuirks assigns, or is nil for none: legacy
	// Function.arguments, which any call may run, reads them from the
	// frame's slots of another activation, so native code writes each
	// assignment of one there too, as the interpreter's register does (the
	// ssa builder's assign), rather than only at its exits. An entry reads
	// one from its slot as from a cell (Homed): the slot does not hold
	// what was read there once the assignment has written it.
	HomeParams []bool
	// ShownParams marks a sloppy function under WithNodeQuirks, whose
	// parameters any call it makes may read through legacy
	// Function.arguments: Live has them live throughout.
	ShownParams bool
	// Forwards marks code whose apply_arguments -- f.apply(x, arguments),
	// a Host -- hands on the arguments its frame was given, which it reads
	// natively from its context (abi.Context's Args): a native call writes
	// them there for its callee (FrameArgs), and Go for the frame it
	// enters the code with. The call of f is made natively where the VM
	// has seen it call a function native code may call (ssa.CallSite's
	// Forward), by Go from native code otherwise. An inlined frame has no
	// context of its own: the inliner takes no such program (ssa's
	// InlineCalls), a forwarding function's frame being inlined from its
	// forwarding lowering (compile's LowerRegForwardWith), which has none.
	Forwards bool
	// Checked says Validate has accepted the program, which its maker
	// changes no more: kept and compiled again and again, as the VM keeps
	// a function's lowerings, it is not checked again at each build, nor
	// at each of a build's asks to inline it (ssa's InlineCalls). A
	// program made otherwise is checked wherever it is built.
	Checked bool
	// Size is, for register code's program, the function's size in the
	// unit inlining's bounds count, estimated bytes of V8's bytecode for
	// it (the compile package's InlineSize); ssa's inlineSize counts a
	// slot program's instructions instead.
	Size int
	// HintSteps are, for register code's program, the entries of the
	// hints' lists (the compile package's Hints) its lowering looked at:
	// a count of work, as ssa.Func's HolderSteps, for the tests that hold
	// a compile's work linear in a function's size.
	HintSteps int
}

// PrologueAt reports whether a frame at pc, its operands depth deep, has
// its call's arguments past its operands (PrologueArgs), or, before
// ParamsDead, in its parameters' slots (inSlots), as states inside a
// parameter list's prologue keep them.
func (p *Program) PrologueAt(pc int) (n int, inSlots, ok bool) {
	if p == nil || p.PrologueArgs == 0 || pc < 0 || pc >= p.PrologueEnd {
		return 0, false, false
	}
	return p.PrologueArgs, pc <= p.PrologueStart, true
}

// Homed reports whether slot is a parameter's whose assignments the code
// writes to the frame too (HomeParams).
func (p *Program) Homed(slot int) bool {
	k := slot - p.ParamBase
	return k >= 0 && k < len(p.HomeParams) && p.HomeParams[k]
}

// GivesFrame reports whether the code of p, called itself, may give its
// frame to the callee of a call in tail position deep in the stack (ssa's
// OpTailSelf): not one that keeps its arguments, whose calls there leave
// for Go. Registers a closure captures are no hindrance in cells of their
// own (Cells), as register code's are.
func (p *Program) GivesFrame() bool {
	return p.TailOwn && !p.FrameArgs && (p.Captured == nil || p.Cells)
}

// IsCaptured reports whether local i is one an inner closure captures
// (Captured).
func (p *Program) IsCaptured(i int) bool { return i >= 0 && i < len(p.Captured) && p.Captured[i] }

// IsAssigned reports whether captured local i is one a closure assigns
// (Assigned).
func (p *Program) IsAssigned(i int) bool { return i >= 0 && i < len(p.Assigned) && p.Assigned[i] }

// Handler is an exception handler, as push_catch or push_finally registers
// it: the clause at PC, entered with the operand stack cut to Depth, a
// finally clause's if Finally, and Outer the handler in force around it, 1
// plus its index in Program.Handlers, 0 for none. Reg is, for register
// code's program, the register the handler is given what was thrown in
// (bytecode.RHandler's Reg).
type Handler struct {
	PC      uint32
	Depth   int32
	Outer   int32
	Reg     int32
	Finally bool
}

// Footprint is the memory p holds: its instructions, state maps and
// liveness, which a runtime that keeps p counts (the VM's JIT budget).
func (p *Program) Footprint() int {
	if p == nil {
		return 0
	}
	return int(unsafe.Sizeof(*p)) + cap(p.Globals)*4 + cap(p.Origin)*4 + cap(p.Starts)*4 + cap(p.Code)*int(unsafe.Sizeof(Instruction{})) +
		cap(p.Maps)*int(unsafe.Sizeof(StateMap{})) + p.Live.Size() + cap(p.Handlers)*int(unsafe.Sizeof(Handler{})) + cap(p.HandlerAt)*4 + cap(p.Captured) + cap(p.Assigned)
}

// LiveAt reports whether local i may be read from pc on before it is
// written (Live); true where that is not known.
func (p *Program) LiveAt(pc, i int) bool {
	if p.Live == nil || i >= p.Live.N {
		return true
	}
	return p.Live.Has(pc, i)
}

// At is the first instruction of register pc's lowering (Origin), or, in
// a program without Origin, pc itself; -1 where there is none.
func (p *Program) At(pc uint32) int {
	if p.Origin == nil {
		if int(pc) < len(p.Code) {
			return int(pc)
		}
		return -1
	}
	if p.Starts != nil {
		if int(pc) >= len(p.Starts)-1 {
			return -1
		}
		return int(p.Starts[pc])
	}
	i, ok := slices.BinarySearch(p.Origin, pc)
	if !ok {
		return -1
	}
	return i
}

// copied reports whether instruction pc, the first of its origin's own
// lowering (Starts), comes after a copy of a loop's test: the instruction
// before it is outside its origin's own.
func (p *Program) copied(pc int) bool {
	if p.Starts == nil || pc <= 0 || pc >= len(p.Origin) {
		return false
	}
	o, q := p.Origin[pc-1], p.Origin[pc]
	if int(o)+1 >= len(p.Starts) || int(q)+1 >= len(p.Starts) {
		return false
	}
	return (pc-1 < int(p.Starts[o]) || pc-1 >= int(p.Starts[o+1])) && int(p.Starts[q]) == pc
}

// starts reports whether instruction i is the first of its origin's.
func (p *Program) starts(i int) bool {
	return p.Origin == nil || i <= 0 || i >= len(p.Origin) || p.Origin[i] != p.Origin[i-1]
}

// windowLast reports whether register code's instruction pc is a call (a
// Window Host) that ends its origin, of a window of scratch slots, every
// instruction before it in the origin writing only scratch slots -- a
// literal from its pool, a property's read, a copy -- as regexp_lit's
// call is lowered: what it writes before the call nothing outside the
// origin sees, and the builder makes its read commit nothing (its
// atomicity rule), so that an exit at the call runs the instruction whole
// again.
func (p *Program) windowLast(pc int) bool {
	in := &p.Code[pc]
	if p.Origin == nil || in.Op != Host || !in.Window || in.Left.Slot < p.Regs || p.starts(pc) || !p.starts(pc+1) {
		return false
	}
	for q := pc - 1; q >= 0 && p.Origin[q] == p.Origin[pc]; q-- {
		switch c := &p.Code[q]; c.Op {
		case ObjectLiteral, ReferenceRead, PropertyRead, Copy:
			if c.Dest < p.Regs || c.Generic {
				return false
			}
		default:
			return false
		}
	}
	return true
}

// ExitKind identifies a completed return or a resumable exit.
type ExitKind uint8

const (
	Returned ExitKind = iota
	GuardExit
	BudgetExit
	HostExit
)

// MaxCallSites bounds the call instructions in one program; each has its
// index in Key.
const MaxCallSites = 16

// Exit records a result or the exact interpreter state to resume. Steps counts
// committed IR instructions; a failing guard does not consume a step.
type Exit struct {
	Kind  ExitKind
	State StateMap
	Value Value
	Steps uint64
}
