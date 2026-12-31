// Package ssa is the JIT's optimizing IR: a typed SSA form built from the
// slot IR (internal/jit/ir), whose state maps become the frame states that
// every guard and exit carries. See internal/jit/README.md.
//
// A function has several entries: the function's start, each loop header
// (where a poll returns and on-stack replacement enters), and the instruction
// after each instruction left to Go whole and each call (where Go resumes it
// after running that instruction). After a guard's exit to Go the
// interpreter goes on to the next loop header, as after V8's
// deoptimizations: nothing enters the code in a loop's body but where Go
// ran an instruction. Every exit names the exact interpreter state to resume,
// so deoptimization stays exact by construction, as it is in the slot IR.
//
// Values are typed. A slot holds a Tagged value -- an ir.Value, a kind and
// its bits -- and arithmetic works on unboxed Float64, Int32 and Bool values,
// reached through guards that exit when a value is not what the operation
// needs.
package ssa

import (
	"fmt"
	"strings"
	"unsafe"

	"github.com/go-quickjs/go-quickjs/internal/jit/ir"
)

// Type is a value's representation.
type Type uint8

const (
	// Tagged is a slot value: an ir.Value of any kind.
	Tagged Type = iota
	Float64
	// Int32 also carries ToUint32's results, as their bits.
	Int32
	Bool
	// None is a value used only for its effect or control: a guard, a check.
	None
	// Ptr is an object's address, read from the frame slot that holds it.
	// It never reaches a slot or crosses an exit.
	Ptr
	// Source is where a tagged value came from, at run time: the address of
	// a slot's value or of the heap cell it was loaded from, or 0 for a
	// primitive (origin.go).
	Source
	// Int64 is a BigInt in the int64 range, its two's complement: one held
	// in a value (abi.Encoding's ShortBigTag), unboxed (OpBigUnbox).
	Int64
	// Uint64 is a BigInt from 0 to 2^64-1, its bits: a 64-bit hash's or
	// generator's, held in a value (abi.Encoding's ShortBigTag, or
	// ShortBigWideTag past the int64 range), unboxed (OpBigUnboxU64). It is
	// also the word an operator makes of BigInts' low 64 bits where only
	// those are asked for (OpBigLow), BigInt.asUintN(64, ...)'s operand.
	Uint64
)

func (t Type) String() string {
	return [...]string{"tagged", "f64", "i32", "bool", "none", "ptr", "source", "i64", "u64"}[t]
}

// IsBig reports whether t is an unboxed BigInt: Int64 or Uint64.
func (t Type) IsBig() bool { return t == Int64 || t == Uint64 }

// Op is a value's operation.
type Op uint8

const (
	OpInvalid Op = iota

	// Values.
	OpLoadSlot    // Aux: the slot, read from the frame at an entry.
	OpConst       // Const: a tagged constant.
	OpConstF64    // Const.Bits: the number's bits.
	OpConstSource // Aux: a slot's index, or -1: its source, or 0 (origin.go)
	OpPhi         // Args: one per predecessor, in Block.Preds order.

	// Guards and checks: each has a frame state and exits to it when it
	// fails. Aux is the exit kind (ir.GuardExit or ir.HostExit).
	OpUnboxF64  // tagged -> f64, if a number
	OpTruth     // tagged -> bool, if undefined, null, a boolean or a number
	OpCheckInit // tagged -> none, if not uninitialized

	// Arrays, read in place. The guards' semantics are the slot IR's
	// array views' (ir.ArrayView), less writes into holes: an array of class
	// Array, elements that hold numbers, and an index that is an integer
	// below 2**32.
	OpArrayOf   // tagged -> ptr, if an array
	OpElemRead  // ptr, f64 -> f64: the element, if the index's is a number
	OpElemWrite // ptr, f64, f64, source... -> none: stores, if the index's is a number
	// OpIndexedOf is OpArrayOf for an element read or written as a number
	// (OpElemRead, OpElemWrite), which may be a typed array's too: an object
	// of either class, which they tell apart as they run. A typed array's
	// element is in its buffer, below its length; one of a type native
	// code does not make -- Float16, a BigInt -- or a view out of its
	// buffer, is the guard's failure, or the store's call of Go. Their Key,
	// and OpElemStore's, is the element type plus one their site has met
	// alone (TypedKindOf), whose element they make inline, or 0; their
	// Const, an Opaque one, the site's cell (TypedCellOf), or none.
	OpIndexedOf // tagged -> ptr, if an array or a typed array
	// OpBigElemRead is the element of a BigInt64Array (Type Int64) or a
	// BigUint64Array (Type Uint64) at the index Args[1], an integer below
	// its length, the view in its buffer: Args[0], OpIndexedOf's, is a
	// typed array of that type, or the read exits. Its BigInt is the
	// element's 64 bits, which OpBigBox makes a value of, as V8's code
	// loads a BigInt64Array's element as a machine word.
	OpBigElemRead // ptr, f64 -> i64 | u64
	// OpBigElemWrite stores Args[2], a BigInt's low 64 bits, in the
	// element of a BigInt64Array (Index 0) or a BigUint64Array (Index 1)
	// at the index Args[1], as the typed array's [[Set]] stores
	// ToBigInt64's or ToBigUint64's: the view in its buffer, its bytes
	// writable, the index an integer below its length, or it exits. It
	// writes bytes, no cell a value is read from.
	OpBigElemWrite // ptr, f64, u64 -> none
	// OpElemCell is an element read as a reference: the element's cell, if
	// the index is an integer within the dense elements and the element is
	// not a hole, whatever it holds. OpLoadCell reads it, with the cell as
	// its shadow (origin.go).
	OpElemCell // ptr, f64 -> source
	// OpElemStore stores any value -- tagged, as OpPropWrite's -- in an
	// Array's element that is there and not a hole; anything else is Go's
	// (GoElemStore). One whose value is a number is OpElemWrite's
	// (simplify).
	OpElemStore // ptr, f64, tagged, source... -> none
	// OpLength is x.length of an array, as the slot IR's views have it, or
	// of a string, whose length is always at hand, rope or not.
	OpLength // tagged -> f64

	// Properties, read in place. Where the VM's cache for the site knows
	// a shape (Const.Bits, the shape's address, which the VM keeps alive; 0
	// if none), an object of it has the property at Index of its table, a
	// writable one for a write. Any other ordinary object whose table is
	// small is searched for Key, as the VM searches it: the property must be
	// its own plain data, and writable for a write. Values are numbers, as
	// in the slot IR; anything else exits to Go.
	OpObjectOf  // tagged -> ptr, if an object
	OpPropRead  // ptr -> f64: the property, if the shape's and a number
	OpPropWrite // ptr, tagged, source... -> none: stores, if the shape's;
	// or, for a write whose cache adds the property (Add), adds it to an
	// object it may be added to, and stores it into one that has it. A
	// megamorphic site's write typed Bool is true, storing nothing, where
	// it finds no property to store to, which a call of Go on the branch it
	// controls then writes (the builder's splitOn); an exit it has only for
	// a store's checks.
	// A reference read from an object: the property's cell, found as a read
	// finds it, and the value there, whatever it is. The value's Shadow is
	// the cell (origin.go).
	OpPropCell // ptr -> source: the property's value's address
	OpLoadCell // source -> tagged: the value at a cell
	// A global name's cell (abi.Context.Global): the binding at Index of
	// the global object's table, if it is Key's and plain, initialized
	// data, and no script-level lexical binding of the name shadows it.
	OpGlobalCell // -> source
	// A script-level lexical binding's cell (abi.Context.GlobalLex): the
	// binding at Index of their object's table, if it is Key's and
	// initialized. The bindings are never removed, nor their attributes
	// changed.
	OpLexCell // -> source
	// A binding's cell in an object the VM keeps, at Const's address: the
	// binding at Index of its table, if it is Key's and plain, initialized
	// data -- another module's binding a module imported, or a global a
	// module's code reads (ssa.GlobalSite's Holder). The first's object
	// gains and loses no binding, the second's, the global object, may: if
	// Global, no script-level lexical binding of the name shadows it.
	OpBindingCell // -> source
	// charCodeAt, as the slot IR's string kernels call it. OpStringMethod is
	// a string's charCodeAt: the context's cell (abi.Context.CharCodeAt),
	// if the receiver is a string and the cell holds the intrinsic.
	// OpStringCode is a call of it: the code unit at an index of a string,
	// if the callee is the intrinsic -- of a rope, or of a flat string whose
	// code units are not made, read by a plain call of Go (GoCharCode).
	OpStringMethod // tagged -> source
	// A string's property, a method, where String.prototype has it
	// (abi.Context.StringMethods): its cell at Index, if the operand is a
	// string, String.prototype's shape is Const's, the one the code was
	// compiled for, and the entry at Index is Key's. Another primitive's
	// (the IC's Primitive) -- a BigInt's, a number's, a boolean's -- is
	// so where the prototype the realm fixed for it, the first of the IC's
	// Holders, has it, if the operand is one. Where the IC's Holders are
	// more than one -- the kind's prototype, then its prototypes up to the
	// one that has the property, a string's too -- each has the shape it
	// had, and the last's table, of Const's shape, has the property at
	// Index: a number's hasOwnProperty, Object.prototype's.
	OpStringProp // tagged -> source
	OpStringCode // tagged callee, tagged string, f64 index -> f64
	// OpStringChar is s[i], an element read of a string: the cell of the
	// runtime's string (abi.Context.CharStrings) of the code unit at an
	// index of a string, read as OpStringCode reads it, if it is below 256,
	// which no store writes; at an index past its end, the undefined cell,
	// where Go says nothing up String.prototype's chain has the index
	// (GoStringAbsent).
	OpStringChar // tagged string, f64 index -> source
	// OpCodeChar is String.fromCharCode(c) once its function is checked:
	// the cell of the runtime's string of code unit c, if it is an integer
	// below 256 (abi.Context.CharStrings), which no store writes.
	OpCodeChar // f64 code -> source
	// OpSubstringChar is s.substring(i, j) or s.slice(i, j) once the
	// function is checked -- or s.substr(i, j), its Aux SubstrLength, or
	// s.charAt(i), its Aux SubstrAt and no j: the cell of the runtime's
	// string (abi.Context.CharStrings) of the code unit at index i of a
	// string s, read as OpStringCode reads it, if it is below 256 and j is
	// i + 1 (1, a length, for substr); or none, where Go makes the call (a
	// split).
	OpSubstringChar // tagged string, f64 start[, f64 end] -> source
	// OpLoopMark writes Const's bits to the context's Loop word (abi.Context):
	// a forEach made a loop of natively is under way from here, its slots
	// those the bits say; 0 once it is done.
	OpLoopMark // -> none
	// OpFreeze ends appends to its operand, any value: a string whose
	// building flag is set has it cleared, so that nothing appends to it in
	// place after this, where a loop's builder is used outside the loop
	// (stringBuilders) or a binding appends grow has been read (ir's
	// StringFreeze). It writes no cell.
	OpFreeze // tagged -> none
	// OpOddballF64 is OpUnboxF64 that converts undefined, null and the
	// booleans too, as ToNumber does -- NaN, 0, 0 and 1 -- and exits for
	// anything else: an arithmetic, relational, bitwise or unary operator's
	// operand once its guard has failed, as V8's code truncates a number
	// or an oddball. Not equality's, for which undefined == null. With
	// Index 1, which the builder sets where code calls Go -- where a
	// relational operator's operands are compared by Go (GoCompare), not
	// converted here -- anything else is converted by Go (GoNumber),
	// leaving only for what Go refuses.
	OpOddballF64 // tagged -> f64

	// Boxing: a typed value as a slot value.
	OpBoxF64
	OpBoxBool

	// Arithmetic on numbers.
	OpAddF64
	OpSubF64
	OpMulF64
	OpDivF64
	// OpModF64 is JavaScript's % of two numbers, which native code divides
	// where they are integers below 2**63 in magnitude, the divisor not
	// zero; anything else Go computes, as math.Mod does -- a call of Go from
	// native code that can make one (GoMod), an exit (Aux) from code that
	// cannot.
	OpModF64
	OpNegF64 // flips the sign bit, as the slot IR does, NaN included
	OpCmpF64 // Aux: ir.Lt, ir.Le, ir.Gt, ir.Ge, ir.Eq or ir.Ne -> bool
	OpNot    // bool -> bool
	// Equality with null or undefined, whatever the other operand is, as
	// JavaScript defines it. OpStrictNullish is x === null (Aux 0) or
	// x === undefined (Aux 1): its word is that one -- or either (Aux 2),
	// as ?? and ?. test it (ir.Nullish). OpLooseNullish is
	// x == null, as == undefined: the word is either, or an object's with
	// Annex B's [[IsHTMLDDA]] (abi.Encoding.FlagHTMLDDA), which it reads
	// through the object's origin, as OpObjectOf finds it, exiting to Go
	// (Aux) where that cannot name it.
	OpStrictNullish // tagged -> bool
	OpLooseNullish  // tagged -> bool
	// OpEqTagged is x === y (Index 1) or x == y (Index 0) of any two
	// values, natively where it can be told from their words: equal words
	// are equal values -- a number but NaN, null, undefined, a boolean --
	// but for objects, whose word all share, and which are the same only if
	// their pointers, read through their origins, are; two numbers compare
	// as numbers; any other two words are strictly unequal. Two strings are
	// the same if they are one string, and unequal if their lengths differ;
	// two others of one length exit to Go (Aux). Loosely, null and undefined
	// equal each other and an object with [[IsHTMLDDA]] alone, read as
	// OpLooseNullish reads it, with nothing converted; any other two words,
	// which may convert, exit to Go (Aux).
	OpEqTagged // tagged, tagged -> bool

	// Integer conversions and bitwise operations, as JavaScript defines them.
	OpToInt32 // f64 -> i32: ToUint32's bits
	OpAndI32  // i32, i32 -> i32
	OpOrI32   //
	OpXorI32  //
	OpShlI32  // shift counts are masked to five bits
	OpSarI32  //
	OpShrU32  // i32, i32 -> i32 holding the unsigned result's bits
	OpNotI32  //
	// OpMulI32 is the product's low 32 bits, Math.imul's (Intrinsic).
	OpMulI32 // i32, i32 -> i32
	// OpPrimitive guards that a value is a number, a string, a boolean,
	// null or undefined, whose conversion to a string calls nothing
	// (ir.StringPart): an object, a symbol or a BigInt exits.
	OpPrimitive // tagged -> none
	// OpClz32 is the count of the leading zero bits of a number's ToUint32,
	// from 0 to 32, Math.clz32's (Intrinsic).
	OpClz32    // i32 -> i32
	OpI32ToF64 // signed
	OpU32ToF64 // unsigned
	// OpBoolToF64 and OpBoolToI32 are a boolean as a number, 1 or 0, as
	// ToNumber has it: a comparison an arithmetic or bitwise operator
	// takes, (a < b) | (c < d) -- what Emscripten's code does -- which
	// had left native code at the operator, its operand's unbox failing.
	OpBoolToF64 // bool -> f64
	OpBoolToI32 // bool -> i32
	// OpConstI32 is an int32, Const.Bits its bits: a constant's ToInt32
	// -- a shift's count, a mask -- or an integer of truncInts'.
	OpConstI32 // -> i32
	// OpAddI32 and OpSubI32 are a sum's and a difference's low 32 bits:
	// the ToInt32 of integers' sum, exact as a double, which wraps as the
	// int32 one does (truncInts) -- asm.js's (a + b) | 0.
	OpAddI32 // i32, i32 -> i32
	OpSubI32 // i32, i32 -> i32
	// OpCmpI32 compares two int32s as Aux, an ir comparison operator,
	// says, unsigned with CmpUnsigned: a comparison of numbers that are
	// both int32s' conversions, or both uint32s' (truncInts) -- asm.js's
	// (i | 0) < (n | 0).
	OpCmpI32 // i32, i32 -> bool
	// OpCheckI32 guards that a number is an int32, not -0: an entry's
	// number an int32 phi merges (intPhis), which exits to the entry's
	// state otherwise, as an unboxing does.
	OpCheckI32 // f64 -> i32
	// OpAddI32Ov and OpSubI32Ov are an int32 sum and difference the code
	// takes to stay int32s: a loop's counter, its step an arithmetic
	// site whose operands met int32s alone (Builder's specInt32, intPhis).
	// Each exits, to the site's state, where the result overflows, as
	// V8's Int32AddWithOverflow deoptimizes; the site's failure makes it
	// generic, and the code compiled again adds doubles there.
	OpAddI32Ov // i32, i32 -> i32
	OpSubI32Ov // i32, i32 -> i32

	// OpSameObject guards that an object is the one at Const.Bits, an
	// address the VM keeps alive: an inlined call's function (inline). With
	// Index 1, that it is a typed array whose prototype is the one at
	// Const.Bits: a typed array's loop's (forEachCall).
	OpSameObject // ptr -> none
	// OpFrameRoom guards that the VM's stack has Index slots past the
	// operands' first and that Const.Bits contexts follow this one: room
	// for an inlined callee's frame, and its callers' if they are inlined
	// too, which an exit inside it writes there (InlineState). With Key 1,
	// only the slots: room for the homes of objects the code does not make
	// (escape.go), which an exit writes there, and no context; with Key
	// FrameRoomLevels, only the contexts: the one check at register code's
	// start (roomAtStart), whose slots the VM keeps room for (Func's
	// FrameRoom).
	OpFrameRoom // -> none
	// OpTailRoom guards that a call in tail position is made where the
	// stack is shallow (abi.Bounds' TailLevel): deeper, Go makes it,
	// giving up the frame, as the interpreter's tail_call does. Index is
	// how many frames inlined in the level the call is made in, its own
	// included, which count toward its depth as the interpreter's frames.
	// With Key TailGo, the root's call made past it by a call of Go, of
	// the function Args[0]: deep in a native callee's frame, made all the
	// same where that is a built-in, Go giving the frame up (OpTailSelf's
	// TailGo).
	OpTailRoom // [fn] -> none
	// OpTailSelf is OpTailRoom where the call may be the function's own:
	// deep in the stack, a call of the closure the frame runs (abi.Context's
	// Closure), from a frame the interpreter gives up (TailFrame), makes
	// its arguments, Args past the function, the frame's parameters --
	// Index of them, the rest of its locals, to Const's, undefined -- and
	// enters the code again at its start, as V8's code jumps to itself
	// for a call in tail position: a loop, in the frame it had. Any other
	// call there leaves for Go -- but, in a native callee's frame, a call
	// of one of the functions it has (its CallSites), which takes the
	// frame's place, its context the frame's, and goes on in its code,
	// returning where the frame would have. Key's bit 1 says the last of
	// Args is the receiver the call gives, bit 2 that the code reads it.
	// Register code's (TailWindow) has its window in Args past the
	// function -- the function, the receiver, the arguments -- which are
	// its registers from 0, Index of them, undefined in the rest to
	// Const's, and the receiver the VM's frame's too where Go entered the
	// code with it; TailPolled says the code's start polls, which the jump
	// goes to, so that the call does not poll as well.
	OpTailSelf // function, arguments -> none
	// OpPoll is register code's check at its start, as a back edge's: the
	// interpreter's back-edge budget (abi.Context's BackEdges) counted
	// down, and, spent, Go called (GoPoll), which checks for cancellation,
	// the deadline and the memory limit and gives a new budget, or the
	// code exits to State (abi.ExitPoll).
	OpPoll // -> none
	// OpAwaitReady is an async function's await of its operand where the
	// frame goes on past it in place, as the interpreter's await does (the
	// VM's regSuspend): it exits to State unless the frame is one its
	// await's job resumed (abi.Context's AwaitJob) and no job is queued
	// (JobHead, JobCount), read where the await is -- a call before it
	// may queue one, so that two of them are never one (readsMemory) --
	// and is whether the operand is an object, whose settled value Go
	// tells (GoAwait); any other value is its own.
	OpAwaitReady // tagged -> bool
	// OpSameSymbol guards that a value is the symbol whose Ref Const is: a
	// private member's key, which each evaluation of its class mints
	// anew, the one its code was compiled for (ir.Instruction's Private).
	OpSameSymbol // value -> none
	// OpSameBits guards that a value is the one at the address Const.Bits,
	// which does not change, bit for bit: a constant global's, which an
	// assignment of the value it has leaves as it is (GlobalSite's Same).
	// Index is 1 where that value is a number.
	OpSameBits // tagged -> none
	// OpIterClosed guards that a cursor has nothing to close: its loop or
	// destructuring done, or an array's walked in place (the VM's
	// iterCloseNormal) while the cell at the word at Const's address is
	// valid, which says no return method ends it (WalkedCloseFeedback).
	// With Index 1, a cursor that has something to close is closed by a
	// call of Go (GoIterClose), native code going on after it where Go
	// closes it.
	OpIterClosed // cursor -> none
	// OpKeepRef is a tagged value's word (Args[0]), read before the keeps
	// of its group (keep.go).
	OpKeepRef // tagged -> ptr
	// OpKeep copies a tagged value (Args[0]) into the frame's keep cell
	// Index (abi.ExitFrame's KeepBase) and is that cell's address: a value
	// read from a cell a store then overwrites is read from there since
	// (keep.go). Args[1], if there is one, is its OpKeepRef, which stands
	// before the keeps of its group where another of them writes the cell
	// the value came from (fuseKeepRefs).
	OpKeep // tagged[, ptr] -> source
	// OpKept is a tagged value (Args[1]) whose shadow is a keep (Args[0]).
	OpKept // source, tagged -> tagged

	// OpCall calls natively one of the functions Calls are, as V8's code
	// calls another's: the call's operands are its arguments -- the
	// receiver, for a method, the function, then the call's arguments --
	// and its result is the callee's, in a register and in the
	// frame's keep cell Index (OpCallCell). It fails, its state's exit,
	// Go making the call, when it is none of them or cannot be made
	// natively. Code goes on after it: what is used after it is in memory
	// (mir's allocate), and a reference read from a cell is kept before it
	// (keep.go), since the callee may write any cell; if the callee leaves
	// native code, Go makes this frame from the call's state, its records
	// (abi.RecordDirect).
	OpCall // tagged... -> tagged
	// OpCallCell is the keep cell a call's result is in.
	OpCallCell // tagged -> source

	// OpSqrtF64 and OpAbsF64 are Math.sqrt's and Math.abs's of a number
	// (Intrinsic), as V8 computes them in its code: the square root, NaN
	// for a negative; the sign cleared, NaN included.
	OpSqrtF64 // f64 -> f64
	OpAbsF64  // f64 -> f64
	// OpInstanceOf is the instanceof operator's ordinary answer
	// (InstanceOfSite): whether a value (Args[0]) has the object Args[1]
	// is, which a guard has found one, among its prototypes -- false for a
	// value that is not an object -- found
	// natively along the chain. It exits, Go making the operation, at a
	// proxy, whose prototypes are its handler's.
	OpInstanceOf // tagged, tagged -> bool
	// OpTypeIs is typeof x === the type Index says (ir.TypeNumber...),
	// negated when Const.Bits is 1: told by x's word, and an object's
	// class and [[IsHTMLDDA]]; an object of another class, a proxy, exits,
	// Go telling it. ir.TypeReceiver asks whether x is an object at all,
	// told by its word alone.
	OpTypeIs // tagged -> bool
	// OpCheckTrue exits unless its operand is true: strict mode's
	// assert_resolved, after a check_global_ref Go made.
	OpCheckTrue // tagged -> none
	// OpConstCell is the address of a cell the VM keeps a constant in, a
	// string's, at Const.Bits: what OpLoadCell reads it from, its pointer
	// word there (ir.StringConst).
	OpConstCell // -> source
	// OpUpvalueCell is the cell captured binding Index's value is in now
	// -- with Aux 1, captured local Index's of the code's own cells, in
	// their locals' order (ir.Program's Cells, abi.Context's Cells), or,
	// with Aux 2, captured binding Index's of the function whose
	// reference Const.Bits is, an inlined callee's (InlineSite's Upvalues): its
	// frame's slot while the frame runs, its own once closed -- found
	// again each time, as closing moves it (ir.UpvalueRead).
	OpUpvalueCell // -> source
	// OpUpvalueStale marks, while the builder runs, a captured binding's
	// variable where it may no longer be what its cell holds -- at an
	// entry, after a native call -- for a read to load it from its cell
	// there (builder.read). It is never in a block.
	OpUpvalueStale
	// OpLocalCell is the cell local Index, which an inner closure captures
	// (ir.Program's Captured), is in: its slot in the frame, where the
	// closure reads and assigns it too.
	OpLocalCell // -> source
	// OpPowF64 is Math.pow of two numbers (Intrinsic) where its answer is
	// exact, and so the VM's (ExactPow); a guard, which leaves the call
	// to Go otherwise -- a call of Go from native code that can make one
	// (GoPow), an exit from code that cannot.
	OpPowF64 // f64, f64 -> f64
	// OpMaxF64 and OpMinF64 are Math.max's and Math.min's of two numbers
	// (Intrinsic), as V8's Float64Max and Float64Min: NaN if either is,
	// and -0 below +0.
	OpMaxF64 // f64, f64 -> f64
	OpMinF64 // f64, f64 -> f64
	// OpFloorF64, OpCeilF64, OpTruncF64 and OpRoundF64 are Math.floor's,
	// Math.ceil's, Math.trunc's and Math.round's of a number (Intrinsic),
	// as V8's Float64RoundDown, Float64RoundUp, Float64RoundTruncate and
	// its rounding of the ceiling (Round); OpSignF64 is Math.sign's, and
	// OpFroundF64 Math.fround's, to the nearest float32 and back.
	OpFloorF64  // f64 -> f64
	OpCeilF64   // f64 -> f64
	OpTruncF64  // f64 -> f64
	OpRoundF64  // f64 -> f64
	OpSignF64   // f64 -> f64
	OpFroundF64 // f64 -> f64
	// OpMathCall is a Math function of numbers Go computes, called from
	// native code, as V8's code calls its ieee754 functions: the very
	// function the VM's Math has, and so its answer. Index is the call of
	// Go (GoMath, GoAtan2, GoHypot); Aux, for GoMath, which of the VM's
	// functions of one number (Intrinsic's Fn).
	OpMathCall // f64[, f64] -> f64
	// OpRandomF64 is Math.random() (Intrinsic): the next number of the
	// runtime's cache, whose address is Const, as V8's code takes it --
	// the cache's count, less one, and the number there -- and, the cache
	// empty, a call of Go that fills it (GoRandom). Not a guard, but
	// nothing merges it, and one whose result is unused stays
	// (removeDead): it takes a number as the interpreter's call does.
	OpRandomF64 // -> f64
	// OpAccessorIs guards that the accessor in a property's cell (Args[0],
	// OpPropCell's) has as its getter -- or, Index 1, its setter -- the
	// function at Const's address, which the VM keeps alive: the one an
	// accessor's read or write was compiled to call or inline
	// (AccessorSite). The pair is the holder's, which a redefinition
	// changes in place, without a new shape.
	OpAccessorIs // source -> none
	// OpAccessorFn stores in the context, as the function the call right
	// after it calls (its level's CallCallee), the getter of the accessor
	// in a property's cell (Args[0]) -- or, Index 1, its setter -- or none,
	// where the accessor has none (CallSite's FromPair). It never exits.
	OpAccessorFn // source -> none
	// OpCellNone is whether a cell, a megamorphic read's that may find no
	// property (InlineCache's Try), is none.
	OpCellNone // source -> bool
	// OpObjectIs is whether an object is the one at Const.Bits, an address
	// the VM keeps alive: which of a polymorphic call's inlined callees the
	// call calls (inlinePoly), the branch on it to that callee's frame.
	// A tagged operand is the word already checked by the dominating
	// OpObjectOf. Its reference alone decides the comparison.
	OpObjectIs // ptr or guarded tagged -> bool
	// OpTailShallow is whether a call in tail position made in an inlined
	// frame is made where the stack is shallow (abi.Bounds' TailLevel), as
	// OpTailRoom's Index counts it: the branch to the callee inlined at
	// the call, where the interpreter makes the call as any call, or,
	// deeper, to the call made natively with the inlined frame left out,
	// where the interpreter gives the frame up (InlineCache's CallState).
	OpTailShallow // -> bool

	// BigInts in the int64 range, as V8's code makes its BigInt64 values:
	// unboxed, their arithmetic native.
	//
	// OpBigUnbox is the BigInt a tagged value (Args[0]) is: it exits unless
	// the value is one of the int64 range, held in the word itself where
	// it is of 50 bits (abi.Encoding's ShortBigBase), otherwise in an
	// object of the heap.
	OpBigUnbox // tagged -> i64
	// OpBigBox is the BigInt Args[0] as a value, written to the frame's
	// keep cell Index too, as a call's result is (OpBigCell's). It writes
	// that cell alone, which a value read from it before is kept from
	// (keepAcrossStores), as a pool's object's construction writes its
	// result's.
	OpBigBox // i64 -> tagged
	// OpBigCell is the keep cell OpBigBox (Args[0]) wrote its value to.
	OpBigCell // tagged -> source
	// OpNewTarget is the function's new.target as a value (ir.NewTarget):
	// the function object its header holds (abi.LevelNewTarget), undefined
	// for none. It writes the value to the context's keep cell Index
	// (OpBigCell's), as OpBigBox does its own, and that cell alone.
	OpNewTarget // -> tagged
	// OpAddI64, OpSubI64 and OpMulI64 exit where the result is outside the
	// int64 range: a BigInt on the heap, which Go makes.
	OpAddI64 // i64, i64 -> i64
	OpSubI64 // i64, i64 -> i64
	OpMulI64 // i64, i64 -> i64
	// OpCmpI64 compares two BigInts as Aux, an ir comparison operator,
	// says.
	OpCmpI64 // i64, i64 -> bool
	// OpConstI64 is a BigInt constant in the int64 range, Const.Bits: the
	// unboxing of a constant's load from its cell (ir.BigIntConst), whose
	// Aux 1 says it is one, its value in Const -- Aux 2 one from 2^63 to
	// 2^64-1, a Uint64. Its Type is Int64 or Uint64.
	OpConstI64 // -> i64 | u64

	// BigInts from 0 to 2^64-1 (Uint64), and the words of BigInts' low 64
	// bits, as V8's code makes BigInt.asUintN(64, ...) of its operators on
	// machine words.
	//
	// OpBigUnboxU64 is the BigInt a tagged value is, as OpBigUnbox's, of
	// those from 0 to 2^64-1: it exits for any other.
	OpBigUnboxU64 // tagged -> u64
	// OpBigLow is the low 64 bits of the two's complement of a BigInt held
	// in a value, any of them (abi.Encoding's ShortBigTag or
	// ShortBigWideTag): it exits for any other value.
	OpBigLow // tagged -> u64
	// OpBigSign is Args[0], an Int64 or a Uint64, as the other type, its
	// Type: it exits where its top bit is set, a negative Int64 or a Uint64
	// past the int64 range, which the other has not.
	OpBigSign // i64 | u64 -> u64 | i64
	// The words' operators, which exit nowhere, their Type the builder's
	// (Int64 or Uint64): the sum, difference and product modulo 2^64; the
	// bitwise operators, exact for two Int64s or two Uint64s; a shift left,
	// or right, logical or arithmetic, by Index, 0 to 63.
	OpAddW // w, w -> w
	OpSubW // w, w -> w
	OpMulW // w, w -> w
	OpAndW // w, w -> w
	OpOrW  // w, w -> w
	OpXorW // w, w -> w
	OpShlW // w -> w
	OpShrW // w -> w
	OpSarW // w -> w
	// OpZextW and OpSextW are a word's low Index bits, 1 to 64, the bits
	// above them zero or the sign's: BigInt.asUintN's and asIntN's of
	// Index bits. Of 64 bits, the word as it is, as the other type.
	OpZextW // w -> u64
	OpSextW // w -> i64
	// OpAddU64, OpSubU64 and OpMulU64 exit where the result is outside 0 to
	// 2^64-1.
	OpAddU64 // u64, u64 -> u64
	OpSubU64 // u64, u64 -> u64
	OpMulU64 // u64, u64 -> u64
	// OpShlI64 and OpShlU64 are Args[0] shifted left by Index, 0 to 63:
	// they exit where the result is outside their type's range.
	OpShlI64 // i64 -> i64
	OpShlU64 // u64 -> u64
	// OpDivI64 and OpModI64, OpDivU64 and OpModU64, are a BigInt division,
	// toward zero, and its remainder, which takes the dividend's sign: they
	// exit for a zero divisor, which throws, and OpDivI64 for the most
	// negative int64 over -1, whose quotient is outside the range.
	OpDivI64 // i64, i64 -> i64
	OpModI64 // i64, i64 -> i64
	OpDivU64 // u64, u64 -> u64
	OpModU64 // u64, u64 -> u64
	// OpBigOfF64 is BigInt(x) of a number (Intrinsic): it exits unless x
	// is an integer in the int64 range, for Go to make the call.
	OpBigOfF64 // f64 -> i64
	// OpPowI64 is x ** y of two Int64s: it exits for a negative exponent,
	// which throws, and where the power is outside the int64 range.
	OpPowI64 // i64, i64 -> i64

	// What escape analysis leaves of an object it does not make (escape.go):
	// the checks its making and its properties' operations made of the
	// heap's other objects, with the object's own part known.
	//
	// OpHolderCell is the cell of the property at Index of the table of the
	// last of the prototypes IC's Holders are, checked as a property read
	// found on them checks them (PropertySite's Holders), but for the first
	// one's being the receiver's prototype, which the receiver, an object
	// the code does not make, is known to have: each has the shape it had,
	// and each after the first is the prototype of the one before. Key is
	// the property's, as OpPropCell's.
	OpHolderCell // -> source
	// OpChainCheck guards that the prototypes an addition found nothing on
	// that intercepts its write (IC's Add, PropertyAdd's Chain) are as
	// they were: each has the shape it had, each after the first is the
	// prototype of the one before, and the last has none -- the first being
	// the receiver's prototype, as the object the code does not make is
	// known to have.
	OpChainCheck // -> none
	// OpProtoIs guards that a function (Args[0]) has, as its own property
	// at Index of its table, Key's, the prototype whose reference Const's low
	// half is, which the VM keeps alive: what a construction's receiver from a
	// pool checks (CallSite's ProtoIndex and ProtoKey), for one the code does
	// not make. Const's high half is the number of a layout with Key at Index,
	// or 0 (CallSite's ProtoShape).
	OpProtoIs // ptr -> none
	// OpCodeCharOr is OpCodeChar's cell, or none (0) for a code it has no
	// string of -- not an integer below 256 -- where a call of Go makes
	// String.fromCharCode (a split): it never exits.
	OpCodeCharOr // f64 code -> source
	// OpStringCodePointOr is s.codePointAt(i) once its function is checked
	// (LeafCodePointAt): the code point at index i of a flat string s, the
	// code unit there, or the pair a leading surrogate begins with the
	// trailing one after it; or -1 where it says nothing -- s not a flat
	// string, i not a number that is an integer below s's length -- where a
	// call of Go makes the call (a split). OpStringAtOr is s.at(i)
	// (LeafAt): the cell of the runtime's string of the code unit at i, or
	// at i plus s's length for an i below 0, of a flat string s
	// (abi.Context.CharStrings), if it is below 256; or none (0), where a
	// call of Go makes the call. Neither exits.
	OpStringCodePointOr // tagged string, tagged index -> f64
	OpStringAtOr        // tagged string, tagged index -> source
	// OpNumberIs is Number.isNaN(x), isFinite, isInteger or isSafeInteger
	// once its function is checked (Aux NumberIsNaN, NumberIsFinite,
	// NumberIsInteger, NumberIsSafeInteger): false for anything that is no
	// number, which none of them converts, and the predicate of a number.
	OpNumberIs // tagged -> bool
	// OpTypeofCell is typeof x's answer: the cell of the runtime's string
	// of x's type in the table of them at Const's address, eight values
	// in the order TypeofFeedback says, as V8's code loads the name from
	// its roots; or none (0) for what native code cannot tell -- a proxy,
	// a function where its target is -- where a call of Go makes it (a
	// split). It never exits.
	OpTypeofCell // tagged -> source
	// OpCursorCell is a for...of loop's cursor's iterator's cell, Index 0
	// -- the value the step calls next on -- where the cursor is one not
	// done that steps by calling a next, no array's nor a for...in's, and
	// its next is the function object at Const's address, or, Const's bits
	// 0, any function that runs a closure's code; or none (0)
	// otherwise. Index 1 is its next's cell, read where Index 0's is some.
	// It never exits: what is none Go steps (iterStep's split). The cells
	// are the cursor's, which nothing writes once it is made. Index 2
	// (CursorState) is where the state itself of a cursor is that a guard
	// has found one (OpCursorOf): the same for as long as the cursor lives,
	// it is found once, before the loop (entryGuards), and the loop's step
	// takes it as its second operand.
	OpCursorCell // tagged cursor -> source
	// OpHeapLoad and OpHeapStore are typed code's heap accesses (ir's
	// RawLoad, RawStore): the element of type Aux (abi's ElemInt8 ...) at
	// the byte address Args[0] with its low bits cleared to the element's
	// size, in the heap whose abi.HeapCell is at Const's address and whose
	// base and length are their last two operands (OpHeapBase, OpHeapLen)
	// -- an int32 of an integer type's, sign- or zero-extended, a float64
	// of a float's -- where the address is below the heap's length; else
	// 0, or NaN for a float, and a store, of Args[1], does nothing. Neither
	// exits; a store stores no pointer.
	OpHeapLoad  // i32, ptr, ptr -> i32 or f64
	OpHeapStore // i32, i32 or f64, ptr, ptr -> none
	// OpDivI32, OpDivU32, OpRemI32 and OpRemU32 are typed code's integer
	// division and remainder (ir's RawIDivS ...), asm.js's as V8's
	// I32AsmjsDivS and its kin make them: signed or of uint32s, a zero
	// divisor giving 0, MinInt32 / -1 MinInt32 and MinInt32 % -1 0 -- | 0
	// of JavaScript's results -- never a fault. They never exit.
	OpDivI32 // i32, i32 -> i32
	OpDivU32 // i32, i32 -> i32
	OpRemI32 // i32, i32 -> i32
	OpRemU32 // i32, i32 -> i32
	// OpCellNumLoad and OpCellNumStore are a module variable's number in
	// its cell (ir's RawCellGetI ...), the cell Args[0] (OpUpvalueCell): its
	// word as a float64, and a number value's word (Args[1], a box) written
	// to it. The cell holds a number throughout, so neither exits, and the
	// store writes no reference.
	OpCellNumLoad  // source -> f64
	OpCellNumStore // source, tagged -> none
	// OpNumberF64 is the number a value proven to be one holds -- typed
	// code's call of a function of its module, every return of which
	// validation proves of its declared type (ir's RawNumber): its number
	// word as a float64, with no check, as OpUnboxF64 makes it of a number.
	OpNumberF64 // tagged -> f64
	// OpForInDone marks its operand, a for...in's cursor, done, as the
	// iter_close does that a break, a continue or a return runs leaving
	// the loop (ir.IterClose's ForIn, the VM's rhIterClose): the runtime's
	// next loop takes the cursor (the VM's newForInObject) rather than
	// making one. Anything but a cursor it leaves as it is. It writes no
	// cell and never exits.
	OpForInDone // tagged -> none
	// OpKeyIs is whether its operand is a string the VM's table of key
	// strings (Func's KeyAtoms) names atom Const.Bits by: a keyed store's
	// test of its key (KeyedStoreSite), before the store of that key's
	// shapes; with Index KeyIsAny, by any atom but an index's. Anything
	// else -- no string, a string of another atom or of none -- is false.
	// With Index's KeyIsFill, a string the table has no entry for, or one
	// of none, Go looks up and remembers (GoKeyFill) and answers for: what
	// the test answers is what the string names, not what the table
	// holds. Without it, such a string is false, as the tests after a
	// site's first, which its fill has given an entry, answer. It never
	// exits.
	OpKeyIs // tagged -> bool
	// OpHeapBase and OpHeapLen are the base address and the length of the
	// heap whose abi.HeapCell is at Const's address, as its cell holds
	// them: typed code's heap accesses' operands. The cell changes only
	// where script runs (the VM's bufferChanged), so the builder reads it
	// anew only at an entry and after a call (heapOf): a loop that calls
	// nothing reads it once, before the loop. They never exit.
	OpHeapBase // -> ptr
	OpHeapLen  // -> ptr
	// OpTableCallee stores in the context's CallTable the address of the
	// abi.TableEntry its operand indexes among those at Const's address
	// (CallSite's Table): the function of typed code's call through a
	// function table, right after it, whose checks read it. The index is
	// masked to the table's length. It never exits.
	OpTableCallee // i32 -> none
	// OpSameCode guards that a function object's closure's template has the
	// register code, in the environment and the realm, of its site
	// (Calls' first: CallSite's ByCode, Env and Realm): an inlined call's
	// function checked by its code (InlineSite's ByCode), the closure the
	// callee's at run time, as the native call's check (mir's byCode).
	OpSameCode // ptr -> none
	// OpCodeIs is OpObjectIs of a callee checked by its code (InlineSite's
	// ByCode): whether the object is a function whose closure's template has
	// the register code, the environment and the realm of its site (Calls'
	// first), as OpSameCode checks it.
	OpCodeIs // ptr -> bool
	// OpUnbound guards that an object is a function, and not one
	// Function.prototype.bind made: that instanceof asks the object's own
	// prototype property (InstanceOfSite), which its layout does not say.
	OpUnbound // ptr -> none
	// OpJoinCheck is the check of a deep call's path that joins the
	// frame's code where the stack is shallow (deepJoin), past the call
	// (Args[0]): each value read from a cell that is live across the call,
	// which the call may write (keepAcrossStores), was copied into a keep
	// cell before the call, on the path alone (Args' keeps, each followed
	// by its value); the check compares each cell's word with the
	// one the value's origin holds now. All the same, the origins still
	// hold the values, and the path goes on at the join, the values read
	// there as everywhere else, kept nowhere where the stack is shallow.
	// One that differs leaves the code with the call's answer as the lazy
	// exit does (abi.ExitJoinLeft): Go goes on in the interpreter at the
	// state the call is described by. It never exits otherwise.
	OpJoinCheck // tagged, (source, tagged)... -> none
	OpTruthF64  // f64 -> bool: false for either zero and for NaN
	OpBoxObject // source, guarded pointer -> tagged object in a frame state
	OpEqWord    // tagged -> bool: strict equality against the primitive in Const
	// OpCursorOf guards that its operand is a loop's cursor (the VM's
	// ClassCursor): a reference, not 0, to an object of that class. A
	// loop's step (CallSite's Step) whose site's Cursor is set is of an
	// operand such a guard has checked, and asks no more of it. Only the
	// loop's start writes the cursor's register, and an object's class never
	// changes, so the guard of the step of a loop entered once, its operand
	// invariant there, is its peeled copy's (decidePeel), not every turn's.
	OpCursorOf // tagged -> none
)

// CursorState is the Index of an OpCursorCell that is the address of the
// cursor's state.
const CursorState = 2

// OpTailSelf's Key bits for register code's call (OpTailSelf): its Args
// its window (TailWindow), the code's start, which the jump goes to, a
// poll (TailPolled), and the code an arrow's, whose register 1 is the this
// it captured (TailArrow): a call of itself keeps the register, and the
// VM's frame's receiver, as they are, the receiver in Args being the
// call's, which a call of another function gives that function. TailCells
// marks code whose captured registers are in cells of their own
// (ir.Program's Cells, Captured): its frame is given up only where it is a
// native callee's, whose cells are closed and no slot of the frame is
// shared; where Go entered it, Go gives it up (GoTailTo, which closes
// them), or the call leaves. TailGo marks a call the code makes by a call
// of Go where the stack is shallow (CallSite's Go), of a built-in it learned
// (CallSite's TailBuiltin): where the call finds
// nothing to jump to deep in a native callee's frame, a function of no
// closure -- a built-in -- it makes that call of Go too, which Go makes
// with the frame given up (the VM's jitRegBuiltinPutOff), as the
// interpreter's tail_call gives it up, and refuses where it cannot, the
// call leaving; a closure's call leaves at once.
const (
	TailWindow = 4
	TailPolled = 8
	TailArrow  = 16
	TailCells  = 32
	TailGo     = 64
)

// OpKeyIs's Index bits: KeyIsAny for a string the VM's table of key
// strings names any atom by but an index's; KeyIsFill for a test that has
// Go fill the table where it has no entry for the string, or one of none
// (GoKeyFill).
const (
	KeyIsAny  = 1
	KeyIsFill = 2
)

// OpNumberIs's Aux: which of Number's predicates.
const (
	NumberIsNaN = iota
	NumberIsFinite
	NumberIsInteger
	NumberIsSafeInteger
)

var opNames = [...]string{
	OpInvalid: "invalid", OpLoadSlot: "load", OpConst: "const", OpConstF64: "constf", OpConstSource: "consts", OpPhi: "phi",
	OpUnboxF64: "unbox", OpTruth: "truth", OpTruthF64: "truthf", OpBoxObject: "boxobject", OpEqWord: "eqword", OpCursorOf: "cursorof", OpCheckInit: "checkinit", OpBoxF64: "boxf", OpBoxBool: "boxb",
	OpArrayOf: "arrayof", OpIndexedOf: "indexedof", OpElemRead: "elemread", OpBigElemRead: "bigelemread", OpBigElemWrite: "bigelemwrite", OpElemWrite: "elemwrite", OpElemCell: "elemcell", OpElemStore: "elemstore", OpLength: "length",
	OpObjectOf: "objectof", OpPropRead: "propread", OpPropWrite: "propwrite", OpPropCell: "propcell", OpLoadCell: "loadcell", OpGlobalCell: "globalcell", OpLexCell: "lexcell", OpBindingCell: "bindingcell",
	OpStringMethod: "stringmethod", OpStringProp: "stringprop", OpStringCode: "stringcode", OpStringChar: "stringchar", OpCodeChar: "codechar", OpSubstringChar: "substringchar", OpLoopMark: "loopmark", OpFreeze: "freeze", OpOddballF64: "oddball",
	OpAddF64: "addf", OpSubF64: "subf", OpMulF64: "mulf", OpDivF64: "divf", OpModF64: "modf", OpNegF64: "negf", OpCmpF64: "cmpf",
	OpNot: "not", OpStrictNullish: "strictnullish", OpLooseNullish: "loosenullish", OpEqTagged: "eqtagged", OpToInt32: "toi32", OpAndI32: "and", OpOrI32: "or", OpXorI32: "xor", OpShlI32: "shl",
	OpSarI32: "sar", OpShrU32: "shr", OpNotI32: "noti", OpMulI32: "muli", OpPrimitive: "primitive", OpClz32: "clz32", OpI32ToF64: "i2f", OpU32ToF64: "u2f",
	OpBoolToF64: "b2f", OpBoolToI32: "b2i", OpConstI32: "consti", OpAddI32: "addi", OpSubI32: "subi", OpCmpI32: "cmpi", OpCheckI32: "checki", OpAddI32Ov: "addiov", OpSubI32Ov: "subiov",
	OpSameObject: "sameobject", OpFrameRoom: "frameroom", OpTailRoom: "tailroom", OpTailSelf: "tailself", OpPoll: "poll", OpAwaitReady: "awaitready", OpSameSymbol: "samesymbol", OpSameBits: "samebits", OpIterClosed: "iterclosed", OpKeepRef: "keepref", OpKeep: "keep", OpKept: "kept",
	OpCall: "call", OpCallCell: "callcell", OpSqrtF64: "sqrtf", OpAbsF64: "absf", OpInstanceOf: "instanceof", OpTypeIs: "typeis",
	OpCheckTrue: "checktrue", OpConstCell: "constcell", OpUpvalueCell: "upvaluecell", OpUpvalueStale: "upvaluestale", OpLocalCell: "localcell", OpPowF64: "powf",
	OpMaxF64: "maxf", OpMinF64: "minf", OpFloorF64: "floorf", OpCeilF64: "ceilf", OpTruncF64: "truncf", OpRoundF64: "roundf",
	OpSignF64: "signf", OpFroundF64: "froundf", OpMathCall: "mathcall", OpRandomF64: "randomf", OpAccessorIs: "accessoris", OpAccessorFn: "accessorfn",
	OpCellNone: "cellnone", OpObjectIs: "objectis", OpTailShallow: "tailshallow", OpJoinCheck: "joincheck",
	OpBigUnbox: "bigunbox", OpBigBox: "bigbox", OpBigCell: "bigcell", OpNewTarget: "newtarget", OpAddI64: "addi64", OpSubI64: "subi64", OpMulI64: "muli64", OpCmpI64: "cmpi64", OpConstI64: "consti64",
	OpBigUnboxU64: "bigunboxu", OpBigLow: "biglow", OpBigSign: "bigsign", OpAddW: "addw", OpSubW: "subw", OpMulW: "mulw",
	OpAndW: "andw", OpOrW: "orw", OpXorW: "xorw", OpShlW: "shlw", OpShrW: "shrw", OpSarW: "sarw", OpZextW: "zextw", OpSextW: "sextw",
	OpAddU64: "addu64", OpSubU64: "subu64", OpMulU64: "mulu64", OpShlI64: "shli64", OpShlU64: "shlu64",
	OpDivI64: "divi64", OpModI64: "modi64", OpDivU64: "divu64", OpModU64: "modu64", OpBigOfF64: "bigoff", OpPowI64: "powi64",
	OpHolderCell: "holdercell", OpChainCheck: "chaincheck", OpProtoIs: "protois", OpCodeCharOr: "codecharor",
	OpStringCodePointOr: "codepointor", OpStringAtOr: "stringator", OpNumberIs: "numberis", OpTypeofCell: "typeofcell",
	OpCursorCell: "cursorcell", OpHeapLoad: "heapload", OpHeapStore: "heapstore",
	OpDivI32: "divi", OpDivU32: "divu", OpRemI32: "remi", OpRemU32: "remu",
	OpCellNumLoad: "cellnum", OpCellNumStore: "cellnumstore", OpNumberF64: "numberf", OpForInDone: "forindone",
	OpKeyIs: "keyis", OpHeapBase: "heapbase", OpHeapLen: "heaplen", OpTableCallee: "tablecallee", OpSameCode: "samecode", OpCodeIs: "codeis", OpUnbound: "unbound",
}

func (o Op) String() string {
	if int(o) < len(opNames) {
		return opNames[o]
	}
	return fmt.Sprintf("op%d", o)
}

// ElemPresent is OpElemCell's Index for a read that leaves where the array
// has no element there, a hole or one past its end, Go reading nothing in
// its place (ssa.GoElemCell, which finds a hole undefined): a loop's of a
// forEach or a reduce, whose callback a hole skips.
const ElemPresent = 1

// StoreFresh marks OpElemStore and OpElemWrite into an array a loop made
// (forEachCall's map and filter), at its length: an Array of the realm's,
// extensible, dense, its length writable, that no code but the loop's
// has, so that the element is defined at its length as CreateDataProperty
// defines it, whatever the prototypes hold -- natively where the array has
// room, nothing else checked; by Go otherwise, which grows it (GoElemStore
// or GoElemWrite).
const StoreFresh = 1

// StoreOver marks an OpElemStore whose site has stored a number over an
// element that was none -- an object, a string, a boolean -- as its cell
// has it (TypedSite's Over): one whose value is a number stays OpElemStore,
// which writes over any element but a hole. OpElemWrite writes only over a
// number, so that over such an element it is a call of Go.
const StoreOver = 2

// OpSubstringChar's Aux: SubstrLength for String.prototype.substr, whose
// second argument is a length, and SubstrAt for String.prototype.charAt,
// which has none; 0 for substring and SubstrSlice for slice, whose second
// is an end, which OpSubstringChar reads alike.
const (
	SubstrLength = 1
	SubstrAt     = 2
	SubstrSlice  = 3
)

// CmpUnsigned, in an OpCmpI32's Aux beside its operator, compares its
// operands as uint32s.
const CmpUnsigned = 1 << 8

// ToInt32Exact, an OpToInt32's Aux, says its operand is an int32's number
// (typed code's call of a function of its module that returns a signed
// int): its conversion truncates, with no check of a number past the
// int64s'.
const ToInt32Exact = 1

// ObjectOfTry, an OpObjectOf's Index, has it give 0 where its operand is no
// object, rather than exit: a megamorphic read's receiver (InlineCache's
// Try), whose cell is then none, Go reading the property of whatever the
// receiver is -- React's createElement reads a.defaultProps of an element
// type that is a string as often as a function, and had left native code
// at each. Two such guards, of the same operand, are one (repeated), but
// never one and an OpObjectOf that exits.
const ObjectOfTry = 1

// LengthOfObject, LengthOfFunction and LengthOfArguments, bits of an
// OpLength's Index, say what its site has met beside arrays and strings
// (ArgumentsSite): ordinary objects, whose length is their property in the
// shapes of its cases; functions, whose length they answer themselves or
// have as the first property of their table, LengthOfOwn beside it where
// the first the site met had it so, which native code then looks for first;
// and arguments objects, whose length is their property in the shapes of its
// cases too.
const (
	LengthOfObject = 1 << iota
	LengthOfFunction
	LengthOfArguments
	LengthOfOwn
)

// ArrayOfArguments, an OpArrayOf's Index, has it take an unmapped arguments
// object too, whose elements are an array's, for an element read by its
// cell (OpElemCell) or a store (OpElemStore, OpElemWrite) at a site that
// has met one (ArgumentsFeedback): a store into such an object is over an
// element it has, any other leaving, and it is never one with an
// OpArrayOf of an Array alone (repeated compares their Index).
const ArrayOfArguments = 1

// isGuard reports whether an op exits when its operand is not what it needs.
func (o Op) isGuard() bool {
	switch o {
	case OpUnboxF64, OpOddballF64, OpTruth, OpCheckInit, OpModF64, OpArrayOf, OpIndexedOf, OpElemRead, OpBigElemRead, OpBigElemWrite, OpElemWrite, OpElemCell, OpElemStore, OpLength,
		OpObjectOf, OpPropRead, OpPropWrite, OpPropCell, OpGlobalCell, OpLexCell, OpBindingCell, OpStringMethod, OpStringProp, OpStringCode, OpStringChar, OpCodeChar, OpLooseNullish, OpEqTagged,
		OpSameObject, OpSameSymbol, OpSameBits, OpIterClosed, OpFrameRoom, OpTailRoom, OpTailSelf, OpPoll, OpAwaitReady, OpCall, OpInstanceOf, OpTypeIs, OpCheckTrue, OpPowF64, OpAccessorIs, OpPrimitive,
		OpBigUnbox, OpAddI64, OpSubI64, OpMulI64,
		OpBigUnboxU64, OpBigLow, OpBigSign, OpAddU64, OpSubU64, OpMulU64, OpShlI64, OpShlU64, OpDivI64, OpModI64, OpDivU64, OpModU64, OpBigOfF64, OpPowI64,
		OpHolderCell, OpChainCheck, OpProtoIs, OpCheckI32, OpSameCode, OpUnbound, OpAddI32Ov, OpSubI32Ov, OpCursorOf:
		return true
	}
	return false
}

// readsMemory reports whether a guard's result or exit depends on elements
// or properties, which writes change: two of them are not the same guard.
// An array's length is one: an element written at it grows the array
// (OpElemWrite, OpElemStore, by Go or natively), as a push does, and a
// length read after was the one read before it, a.length one short.
// (An object's shape changes only in Go.)
func (o Op) readsMemory() bool {
	return o == OpElemRead || o == OpBigElemRead || o == OpBigElemWrite || o == OpElemWrite || o == OpElemCell || o == OpElemStore || o == OpPropRead || o == OpPropWrite || o == OpPropCell ||
		o == OpGlobalCell || o == OpLexCell || o == OpBindingCell || o == OpStringProp || o == OpKeep || o == OpCall || o == OpLength ||
		o == OpAccessorIs || o == OpHolderCell || o == OpChainCheck || o == OpProtoIs || o == OpAwaitReady
}

// Value is one SSA value.
type Value struct {
	ID    int
	Op    Op
	Type  Type
	Args  []*Value
	Aux   int
	Const ir.Value
	// Index is a property's index in tables of the shape a property
	// operation knows, and Key the property's atom; their Aux is their exit
	// kind, as every guard's is.
	Index int
	Key   uint32
	// Epoch, on an OpGlobalCell, is its site's (GlobalSite's Epoch), Const
	// the global object: the cell is found by the count and the object. On
	// an OpPropWrite that adds its property, it is 1 where the write calls
	// Go to give the object room (RoomCall), 0 otherwise (storeChecks).
	Epoch uint32
	// IC is what a property access's or a call's cache saw beyond Const's
	// shape (InlineCache), or nil: most values are neither, and leave it
	// out of their size.
	IC *InlineCache
	// Upvalue marks an OpPropWrite to a captured binding (ir.UpvalueWrite):
	// its first operand is the binding's cell (OpUpvalueCell).
	Upvalue bool
	// Global marks an OpPropWrite to a global binding (ir.BindingWrite):
	// its first operand is the binding's cell (OpGlobalCell, OpLexCell),
	// not an object.
	Global bool
	// Known marks a guard whose check is known to hold (knownFacts), which
	// makes it checking nothing: a property operation whose object is of
	// the shape it names (Const.Bits), checked by an earlier operation on
	// it since which nothing may have changed that shape; an OpObjectOf,
	// OpArrayOf or OpIndexedOf whose operand is known to be an object of
	// the classes it takes, which finds the object's pointer alone; an
	// element's read or write (OpElemRead, OpElemWrite, OpElemStore) whose
	// receiver is known to be an Array, which tests its class no more.
	Known bool
	// FixedChecked marks the guard that finds a fixed global's binding
	// (GlobalSite's Fixed) at a site whose check has failed before
	// (Feedback's Generic): a deoptimizing guard checkLearned lets stand,
	// for the reason fixedRefails gives.
	FixedChecked bool
	// Binding, on a phi, is the captured binding, or the captured local in
	// a cell of its own, that the phi is: 1 + 2*Index + Aux of the binding's
	// cell (OpUpvalueCell of Aux 0 or 1). The builder sets it on a phi it
	// makes for the binding's own slot, and on no other: 0 says a local's,
	// which may have copied the binding before it was assigned. A phi so
	// marked is at its block's start what the cell holds there, on every
	// edge: each write of the cell has the slot be the value written, and
	// what may write it unseen leaves the slot stale, read from the cell
	// again (builder.reloadUpvalues). checkBindingPhis proves it.
	Binding int32
	// State is the frame to exit to, for guards.
	State *FrameState
	// Shadow is a tagged value's origin at run time, where no compiler can
	// name it: an ambiguous phi's is a Source phi; a value loaded from a cell
	// has the cell (origin.go).
	Shadow *Value
	Block  *Block
	// Uses counts the values, frame states and controls that use this one,
	// once Optimize is done: its recount counts the states' (slotWeights),
	// which the builder and the passes before it leave out.
	Uses int
}

// String is v's name, or "<nil>" for none -- what fmt printed of a nil
// value as it recovered the nil dereference, a hardware fault that
// corrupts memory where it meets a small stack on Windows
// (golang/go#81238).
func (v *Value) String() string {
	if v == nil {
		return "<nil>"
	}
	return fmt.Sprintf("v%d", v.ID)
}

// InlineCache is what a property access's or a call's inline cache saw,
// apart from Value, which most values -- arithmetic, guards, phis -- need
// none of.
type InlineCache struct {
	// Holders, for a property read the receiver's prototypes answered, are
	// those prototypes (PropertySite); for a global's cell read at its
	// position (OpGlobalCell's Epoch), the global object with the shape it
	// had (GlobalSite's ScopeShape); nil otherwise. Cases, for a read or
	// a write that met objects of other shapes, are those (PropertyCase),
	// checked after Const's: a write's are own properties.
	Holders *HolderChain
	Cases   []PropertyCase
	// Add, for a write whose cache adds its property, is how (OpPropWrite);
	// Adds are more, from objects of other shapes, tried after it.
	Add  *PropertyAdd
	Adds []*PropertyAdd
	// Calls, for a call, are the functions it may call natively (OpCall).
	// Consumed, for register code's (CallSite's Window), are the slots of
	// its window, bit k for its k'th, that the interpreter's frame does
	// not read past the call, normally or at a handler (ir.Program's
	// LiveAt), the result's register among them: the operands the call
	// consumes, whose words the call's state leaves out (Consumes).
	Calls    []*CallSite
	Consumed uint64
	// CallState, for a call in tail position made natively from an
	// inlined frame where the stack is deep (OpTailShallow), is the state
	// at the call that inlined the frame: the frame left out, as the
	// interpreter gives it up to the callee, the call's own state the
	// caller's waiting for the frame's answer, which is the callee's. The
	// call describes itself by it (mir's callState) and runs its callee
	// where the frame's level would have been; its exits, every way it is
	// not made natively, are the value's own State's, the frame's at the
	// call, where the interpreter makes it.
	CallState *FrameState
	// LeavesFrame marks such a call from its build on: its CallState is
	// made of its State once the passes are done (Func's Finish), so that
	// it names the values the passes left the call's State.
	LeavesFrame bool
	// LazyReturn marks such a call whose path escape analysis dropped
	// (escaper's leaveDeep): it returns to the code's lazy exit, not past
	// itself.
	LazyReturn bool
	// Mega, for a read, is its site's Megamorphic (PropertySite); Scan its
	// Scan. Try, for a megamorphic read's cell (OpPropCell), makes it none
	// where it finds no property -- the receiver's own table and the
	// megamorphic cache have none -- for a call of Go on a branch of its
	// own to read (OpCellNone), where that had left native code.
	Mega, Scan, Try bool
	// OwnNames, for a megamorphic read, is its site's (PropertySite).
	OwnNames bool
	// Primitive, for a primitive's property (OpStringProp), is the kind of
	// receiver it reads (PropertySite's Primitive).
	Primitive Primitive
	// Str, for a string constant's cell (OpConstCell), is the string, as
	// StringContentFeedback says it: what native code compares a string
	// with by its length and its bytes.
	Str    string
	HasStr bool
	// StrWord is the string's word, for the code to hold (embedStrings).
	StrWord uint64
	// Global says, on a cell with a constant global's value (OpConstCell,
	// GlobalSite's Value), that it is one, Object the object's address, or
	// 0 for none, and Function that it is a function.
	Global, Function bool
	Object           uintptr
}

// SharedElem is one constant element of a shared array literal (RNewArrayK):
// either an immediate value Val or a constant cell address Cell (for strings
// and BigInts).
type SharedElem struct {
	Val  ir.Value
	Cell uint64
}

type sharedElemEntry struct {
	v     *Value
	elems []SharedElem
}

// SetSharedElems records the constant elements of a shared array literal v
// on f (kept off InlineCache so ordinary ICs stay small).
func (f *Func) SetSharedElems(v *Value, elems []SharedElem) {
	for i := range f.sharedElems {
		if f.sharedElems[i].v == v {
			f.sharedElems[i].elems = elems
			return
		}
	}
	f.sharedElems = append(f.sharedElems, sharedElemEntry{v: v, elems: elems})
}

// SharedElems returns the constant elements of a shared array literal v, if any.
func (f *Func) SharedElems(v *Value) []SharedElem {
	for i := range f.sharedElems {
		if f.sharedElems[i].v == v {
			return f.sharedElems[i].elems
		}
	}
	return nil
}

// ConstString is the string v, a string constant's cell (OpConstCell), holds
// (InlineCache's Str), if it is known.
func (v *Value) ConstString() (string, bool) {
	if v.Op != OpConstCell || v.IC == nil || !v.IC.HasStr {
		return "", false
	}
	return v.IC.Str, true
}

// Tries reports whether v, a property's cell, is none where it finds no
// property, rather than exiting (InlineCache's Try).
func (v *Value) Tries() bool { return v.IC != nil && v.IC.Try }

// OwnNames reports whether v, a megamorphic read, looks for the name a
// function answers itself (InlineCache's OwnNames).
func (v *Value) OwnNames() bool { return v.IC != nil && v.IC.OwnNames }

// lazyReturn reports whether v is a call that returns to the code's lazy
// exit (InlineCache's LazyReturn), its path cut: nothing of the code's is
// used past it.
func lazyReturn(v *Value) bool { return v.IC != nil && v.IC.LazyReturn }

// LeavesFrame reports whether v is a call made with its inlined frame
// left out where the stack is deep (InlineCache's LeavesFrame).
func (v *Value) LeavesFrame() bool { return v.IC != nil && v.IC.LeavesFrame }

// LeftOut is v's InlineCache's CallState: the state a call made from an
// inlined frame left out describes itself by, once the function is
// finished (Func's Finish), or nil.
func (v *Value) LeftOut() *FrameState {
	if v.IC == nil {
		return nil
	}
	return v.IC.CallState
}

// Megamorphic reports whether v, a read, looks in the megamorphic cache
// for a property a receiver's own table does not have (InlineCache).
func (v *Value) Megamorphic() bool { return v.IC != nil && v.IC.Mega }

// Scans reports whether v, a read of a site whose cache is empty, searches
// its receiver's own small table (PropertySite's Scan).
func (v *Value) Scans() bool { return v.IC != nil && v.IC.Scan }

// Primitive is the kind of receiver v, a primitive's property
// (OpStringProp), reads (InlineCache): a string's but where its cache says.
func (v *Value) Primitive() Primitive {
	if v.IC == nil {
		return PrimitiveString
	}
	return v.IC.Primitive
}

// Holders are v's cache's prototypes (InlineCache), or nil.
func (v *Value) Holders() *HolderChain {
	if v.IC == nil {
		return nil
	}
	return v.IC.Holders
}

// Cases are v's cache's other shapes (InlineCache), or nil.
func (v *Value) Cases() []PropertyCase {
	if v.IC == nil {
		return nil
	}
	return v.IC.Cases
}

// RoomCall reports whether v, an OpPropWrite that adds its property,
// calls Go where the object has no room for it (GoAddProp): any, but in code
// with a join's check one after which no reference live may have been read
// from a property table's cell, which the call moves (storeChecks).
func (v *Value) RoomCall() bool { return v.Op == OpPropWrite && v.Epoch != 0 }

// RoomAdd reports whether add, one of v's additions, may be given room
// by Go (GoAddProp): an addition by a write's transition, not a literal's
// field (Define), at a write that is no captured binding's or global
// binding's, nor a megamorphic one's whose misses Go makes on a branch of
// their own (OpPropWrite's Bool), which makes this one there.
func (v *Value) RoomAdd(add *PropertyAdd) bool {
	return add != nil && !add.Define && v.Op == OpPropWrite && !v.Upvalue && !v.Global && v.Type != Bool
}

// Add is how v's cache adds its property (InlineCache), or nil.
func (v *Value) Add() *PropertyAdd {
	if v.IC == nil {
		return nil
	}
	return v.IC.Add
}

// Adds are v's cache's other additions (InlineCache), or nil.
func (v *Value) Adds() []*PropertyAdd {
	if v.IC == nil {
		return nil
	}
	return v.IC.Adds
}

// Calls are the functions v, a call, may call natively (InlineCache), or
// nil.
func (v *Value) Calls() []*CallSite {
	if v.IC == nil {
		return nil
	}
	return v.IC.Calls
}

// Consumes reports whether call v, register code's (CallSite's Window),
// consumes the k'th slot of its window (InlineCache's Consumed): a
// callee that leaves native code Go finishes from its own frame, the
// caller going on past the call with its result, so that no frame Go
// makes of the caller reads the slot's value, which the call need not
// record.
func (v *Value) Consumes(k int) bool {
	return v.IC != nil && k >= 0 && k < 64 && v.IC.Consumed&(1<<k) != 0
}

// setProperty sets what v's property cache saw (InlineCache), making v a
// cache only if any of it is there: a nil slice stays nil, an empty one
// empty.
func (f *Func) setProperty(v *Value, holders *HolderChain, cases []PropertyCase, add *PropertyAdd, adds []*PropertyAdd) {
	if len(cases) == 0 {
		cases = nil
	}
	if len(adds) == 0 {
		adds = nil
	}
	if holders == nil && cases == nil && add == nil && adds == nil && v.IC == nil {
		return
	}
	c := f.cache(v)
	c.Holders, c.Cases, c.Add, c.Adds = holders, cases, add, adds
}

// cache is v's inline cache, made, from the workspace if there is one,
// if it has none.
// InitLocals is the end of the locals past Params the code's entry makes
// undefined (InitEnd): FrameLocals, or InitEnd below it.
func (f *Func) InitLocals() int {
	if f.InitEnd != 0 && f.InitEnd < f.FrameLocals {
		return f.InitEnd
	}
	return f.FrameLocals
}

func (f *Func) cache(v *Value) *InlineCache {
	if v.IC == nil {
		if f.ws != nil {
			v.IC = &f.ws.caches.Make(1)[0]
		} else {
			v.IC = new(InlineCache)
		}
	}
	return v.IC
}

// FrameState is the interpreter's state at a bytecode PC: the PC to resume
// and the value of every live slot (locals, then Depth operands).
type FrameState struct {
	// Nothing compares two: comparable, the type had an equality function
	// laid out among the package's code (vm's layouteq.txt).
	_     [0]func()
	PC    uint32
	Depth int
	// slots are the state's values by slot, shared with other states
	// (slots.go), as high as height says; n is how many slots it has
	// (Len), which All, Slot and Count read.
	slots  *slotNode
	height int
	n      int
	// Site is the slot IR PC of the operation whose guards and exits use
	// this state, or -1 for a block's entry or loop header (abi.Context's
	// ExitSite).
	Site int
	// Inline, for a state inside an inlined callee, is the callee's frame,
	// whose slots are Slots' from Inline.Base on; the others are the
	// caller's at the call, which PC, Depth and Site are, and those between
	// are nil.
	Inline *InlineState
	// Args, for a state inside a parameter list's prologue, is how many of
	// Slots, the last, are its frame's call's arguments, past the
	// operands, where the frame has them (ir.Program's PrologueArgs):
	// Slots up to them end with the operands still.
	Args int
	// Virtual, where not 0, is how many of Slots, the last, are past the
	// frame's own: the homes of the objects the code does not make, which
	// an exit writes and Go makes the objects of (escape.go), and the slots
	// between the frame's and them, nil. Args and the operands' top are
	// counted back from the frame's own end (Own).
	Virtual int
	// id numbers the function's states, for tables by state (newState).
	id int
	// learned, in a build that checks it (checkLearned), says the state is
	// of an instruction its feedback answers Generic for, learnedAt its op.
	learned   bool
	learnedAt ir.Op
}

// Own is how many of s's slots are its frame's own -- the caller's and an
// inlined callee's, the operands, a prologue's arguments -- not the homes
// past them (Virtual).
func (s *FrameState) Own() int { return s.n - s.Virtual }

// InlineDepth is how many inlined frames the state's is past the code's own.
func (s *FrameState) InlineDepth() int {
	n := 0
	for in := s.Inline; in != nil; in = in.Parent {
		n++
	}
	return n
}

// InlineState is an inlined callee's frame at an exit inside it, which,
// as V8's deoptimizer does, makes the frame the callee would have had: the
// exit writes the caller's state at the call and the callee's slots past
// it, in the caller's operand stack, and says in the next context where
// they are (abi.Context's Inline fields), for Go to make the VM's frame
// from, as for a native call's callee that left native code. Closure is
// the callee's closure's address (InlineSite); Base its first slot among
// the function's; Locals its program's locals, its receiver among them,
// at ThisSlot, or -1; PC, Depth and Site where in it the exit is. Parent is
// its caller's, at the call, when that is inlined too, and the exit makes
// both frames, each in a context of its own, the outermost first.
//
// Args, for a frame that keeps its call's arguments (InlineSite's
// Arguments), is 1 plus their count, shifted 32 bits, and how far below
// Base the first of them is, among the caller's slots at the call; or 0.
// Go gives the frame them (the VM's f.args), which its apply_arguments
// hands on.
//
// Shown is how many slots past Base's script may read of the frame while a
// call made from it runs, which the frame's own code need not read: its
// receiver, a stack trace's, and, of a sloppy function under
// WithNodeQuirks, its parameters after it, legacy Function.arguments'.
type InlineState struct {
	Parent   *InlineState
	Closure  uintptr
	Callee   uintptr
	Base     int
	Locals   int
	ThisSlot int
	PC       uint32
	Depth    int
	Site     int
	Args     uint64
	Shown    int
}

// Kind is how a block ends.
type Kind uint8

const (
	BlockPlain  Kind = iota // goes to Succs[0]
	BlockIf                 // Control is a bool: Succs[0] if true, Succs[1] if false
	BlockReturn             // Control is the tagged result
	BlockExit               // leaves to State with ExitKind (a host exit, a guard, or a header's poll)
)

// Block is a basic block.
type Block struct {
	ID      int
	Kind    Kind
	Values  []*Value
	Control *Value
	Succs   []*Block
	Preds   []*Block
	// State and ExitKind describe a BlockExit's exit.
	State    *FrameState
	ExitKind ir.ExitKind
	// Header is a loop header's state on entry, where a poll exits to, and
	// an entry block's state, where its guards exit to.
	Header *FrameState
	// PC is the bytecode PC the block starts at, or -1 for an entry block.
	PC int
	// Deferred marks a block seldom run, which the backends lay out after
	// the function's other blocks, as V8 lays out its deferred code: a deep
	// call in tail position made natively from an inlined frame, and where
	// it goes on (the builder's planInlined).
	Deferred bool
	// LoopHeader marks a block a backward branch reaches; Backedge marks the
	// edges into it from inside the loop (by predecessor index).
	LoopHeader bool
	Backedge   []bool
	// Generic marks an entry block whose speculation failed before: the
	// slots it loads are not unboxed there (Feedback's EntryGeneric).
	Generic bool
	// Yield marks a BlockExit that is a generator's yield (ir.Instruction's
	// Suspend): in code a loop's step resumed natively (Func's GenEntry),
	// the yield writes the frame, suspends the generator past it and
	// returns the value to the step, as Go's suspension would (mir's
	// yieldExit); the exit otherwise. YieldSlot is the register its value
	// is in; its handlers are the code's, by register pc, which nothing
	// saves.
	Yield     bool
	YieldSlot int
}

// Entry is a place native code can be entered: an entry block, which loads
// the live slots, for a bytecode PC.
type Entry struct {
	PC    int
	Depth int
	Block *Block
	// Resume marks an entry there only for Go to go on at after an
	// instruction it ran (a host exit's, a call's): not a function's start,
	// a loop's header, a handler, nor a place the lowering asks for (ir's
	// Entries). Without it, Go goes on in the interpreter to the next loop
	// header, as after a guard's exit (the VM's jitRegGoOn): escape analysis
	// drops one where it merges an object the code does not make with the
	// slot it loads (escape.go).
	Resume bool
	// OSR marks a loop header's entry, there for Go to go on at by on-stack
	// replacement: the one entry at a loop of the code for on-stack
	// replacement there (Func's FrameAt), which escape analysis keeps,
	// its objects made. A function's code has none (Func's Unentered).
	OSR bool
}

// GenResume is where a generator's resumption goes on (Func's GenEntry):
// at the entry for PC, its first after its parameters (Started false) or
// one after a yield. Place is the generator's place, its register pc,
// that the resumption is of -- past end_params, or a yield's next
// instruction, where the code goes on at the entry for PC, the jump's
// target after it -- and Sent the register the value sent in goes to,
// the yield's, or -1.
type GenResume struct {
	PC          int
	Started     bool
	Place, Sent int
}

// FrameRoomLevels is OpFrameRoom's Key where it checks the contexts alone
// (roomAtStart).
const FrameRoomLevels = 2

// Func is a function in SSA form. One built in a Workspace (BuildIn) is
// in the workspace's arenas, and so are its Entries, Inlined, InlineWork,
// Unresumed, Peeled and Unentered: none may be used after the workspace's
// Rewind, and what a caller keeps past the compile it copies out first.
type Func struct {
	// Kinds is, for typed code, its slots' kinds (ir.Program's Kinds),
	// which its exits write raw slots by (abi.ExitFrame's Kinds); nil
	// otherwise.
	Kinds []uint8
	// Handlers and HandlerAt are the program's exception handlers and,
	// by the program's instruction, the one in force there (ir.Program's):
	// a call of Go whose throw the handler takes goes on natively at the
	// handler's entry (mir's catchStub).
	Handlers  []ir.Handler
	HandlerAt []int32
	// Blocks are every block an entry reaches, in reverse post-order from
	// the entries -- a block after its dominator, a loop's body after its
	// header -- and numbered so (Build).
	Blocks  []*Block
	Entries []Entry
	// Locals and StackSize are the slot IR program's: the frame's shape.
	Locals, StackSize int
	// Params is how many of the frame's locals are its parameters, and
	// StartOnly says its first instruction is entered only at its start
	// (compile.StartOnly): the code's entry there makes the frame's other
	// locals, up to FrameLocals, undefined, which its native callers leave
	// to it.
	Params    int
	StartOnly bool
	// ParamsOnly says a frame a native call enters reserves the window's
	// parameters alone (mir's callEntry): register code, whose registers
	// past them are undefined at its start and are constants there, not
	// loads (entryLoad), so that only an entry at another place -- Go's,
	// whose frame has every register -- reads one from the frame.
	ParamsOnly bool
	// ParamsHome says the parameters' slots, from 2 to Params, hold their
	// values throughout (ir.Program's ParamsHome): a spilled load of one
	// at an entry is read from its slot again where it is used, stored
	// nowhere (mir's homeSpills).
	ParamsHome bool
	// InitEnd, where not 0, ends the locals past Params the code's entry
	// makes undefined: register code's bindings (bytecode.RegCode's
	// Inits), which the interpreter's call makes undefined, before its
	// temporaries, which the code writes before it reads them. 0 is every
	// local to FrameLocals, a slot program's.
	InitEnd int
	// Cells marks code whose captured locals are in cells of their own
	// (ir.Program's Cells): its native callers' call clears the context's
	// (abi.Context's Cells), which its entries' call of Go makes (GoCells).
	Cells bool
	// assignedCells marks, by its cell's index, each captured local in a
	// cell of its own that a closure assigns (ir.Program's Assigned), or is
	// nil for none: a call may write its cell, and no other such local's.
	assignedCells []bool
	// CallEntry asks for a call entry, where native callers jump, which
	// makes the frame and the context of a call of the function, once for
	// all its callers (mir's Code.CallEntry, abi.Context's ReturnTo).
	CallEntry bool
	// TailEntry asks, of register code with a call entry, for the entry a
	// call in tail position of another function's code jumps to, its frame
	// given up and the callee's window written in its place (mir's
	// windowTailJump, Code.TailEntry): it makes what the code's frame takes
	// past its window -- its operands' address, the VM's stack's top and
	// high water, of its own frame's size -- as the call entry would, and
	// goes on at the start.
	TailEntry bool
	// GenEntry asks, of a synchronous generator's code, for the entry a
	// loop's step that resumes the generator natively jumps to (CallSite's
	// Gens, mir's Code.GenEntry): it makes the generator's frame and
	// context, and goes on at the entry GenResumes has for the generator's
	// place, as V8's code for a generator goes on where it was suspended.
	// The code's yields with no handler in force (Block's Yield) suspend it
	// there natively, and its returns finish it.
	GenEntry   bool
	GenResumes []GenResume
	// Loops says the code makes loops of built-ins' calls (OpLoopMark), whose
	// word it clears at its entries; LoopsEnd is the place past their slots,
	// which the frame holds while they run: their callbacks' frames start
	// past them.
	Loops    bool
	LoopsEnd int
	// Callbacks counts the loops whose callbacks the code inlines in them
	// (ForEachSite's Inline), and Unmade those of them whose closures it
	// does not make (ForEachSite's Made). Virtuals counts the objects it
	// does not make (escape.go), and Called the closures it makes that it
	// only calls, all of whose calls it inlines and which it does not make
	// (calledClosures).
	Callbacks, Unmade, Virtuals, Called int
	// CallbackSeen says a build before this one left a loop's callback
	// unmade that its own SSA then showed is seen, which the feedback had
	// not said (MadeCallback's Seen): this one makes every such callback,
	// and a feedback that says so from now on has the function built once.
	CallbackSeen bool
	// unmade are the cells of the templates of the closures it does not
	// make, Unmade's and Called's.
	unmade []uintptr
	// InlinedAt are the function's own calls the code inlines the callee
	// of that its feedback named (Feedback's Inline), by PC: not those it
	// asked the feedback of and then did not inline -- past inlining's
	// bounds, or a callee whose loop calls nothing the function gives it
	// (InlineCallsGiven) -- and not a closure it makes (calledClosures).
	InlinedAt []int
	// FrameLocals is how many of the Locals are the frame's own; the rest,
	// up to Locals, are captured bindings, which native code reads through
	// their cells (abi.Context.Upvalues) and never writes. Build sets it to
	// Locals; a VM whose program has captured bindings lowers it.
	FrameLocals int
	// Scratch is, for register code's program (ir.Program's Origin), how
	// many of the last Locals are its expansions' scratch slots, past its
	// registers and its captured bindings: live only inside one register
	// instruction, never in a frame state. Where one is in memory -- a run
	// of operands an operation reads in order -- it is past
	// the window, below the context's Stack, as an operand slot is above
	// it.
	Scratch int
	// ThisSlot is the slot the receiver is read from, one of those past
	// FrameLocals, which native code finds in the context
	// (abi.Context.This); -1 if none.
	ThisSlot int
	// This says the code is a derived constructor's (ir.Program's This),
	// whose frame keeps its this binding, its instance, its new.target
	// and its function (abi.LevelThisNum, LevelInstanceNum,
	// LevelNewTarget, LevelFunction).
	This bool
	// NewTarget says the code reads new.target (ir.Program's NewTarget):
	// its header keeps the one its entry found in its context
	// (abi.LevelNewTarget), as a derived constructor's does.
	NewTarget bool
	// FrameArgs says the code keeps its call's arguments (ir.Program's
	// FrameArgs): its call entry lays them in an argument area past its
	// registers, their count in its header (abi.LevelArgc).
	FrameArgs bool
	// Keeps counts the keep cells the code uses (OpKeep): before the
	// backend, each kept value's, or call's result's, a cell of its own;
	// the backend gives cells whose values are dead to others (mir's keep
	// cells), and Keeps is then how many cells of its frame the code uses,
	// as many as its values live at once need.
	Keeps int
	// KeepCopies counts, of Keeps, those the optimizations added
	// (maxKeepCopies).
	KeepCopies int
	// joined says that the code has a join's check (OpJoinCheck), which looks
	// at the cell again that a reference was read from.
	joined bool
	// KeepsFull says keepAcrossStores found no cells left for the values
	// of some store: a call among those has no callee, and leaves for Go to
	// make it.
	KeepsFull bool
	// Inlined are the closures of the callees the code inlines
	// (InlineSite's Closure), at every depth, in the order they were
	// decided.
	Inlined []uintptr
	// FramePrices holds the Inlined charge of each accepted callee in
	// Inlined, for a build entered at a loop alone (FrameAt).
	FramePrices []int
	// InlinedCode is the size of the callees the code inlines, at every
	// depth, the loops' callbacks among them: what inlining's budget
	// (maxInlineTotal) is spent in, in inlineSize's unit, estimated bytes
	// of V8's bytecode.
	InlinedCode int
	// InlineRefusals are the calls the build asked to inline and did not,
	// each once, by why (InlineRefusal), in no order: made only where the
	// workspace asks for them (Workspace's RecordRefusals), as a report
	// does, and in the heap, not the workspace's arenas.
	InlineRefusals []InlineRefusal
	// InlineWork is, for each of the function's own calls inlined, by its
	// program's PC, the instructions of what it inlines there: the
	// callee's program's and those of the callees inlined in it, at every
	// depth; for a call of several functions, their mean. It is the work a
	// run through the call does natively, which the code's profit counts
	// beside the function's own instructions (the VM's workAt).
	InlineWork []InlineWork
	// Peel is what the builder's loop peeling did (peel.go), Hoisted how
	// many values Optimize moved out of loops (licm.go), and LicmSteps the
	// steps licm's walk took: each value it looked at, each loop an exit
	// leaves, each step of an exits' common dominator up the tree.
	Peel      PeelCounts
	Hoisted   int
	LicmSteps int
	// PeelVerdicts are, in a build whose workspace peels every loop it
	// may (PeelAll), what decidePeel found of each of those loops: whether
	// it has a guard of a value defined outside it to take out.
	PeelVerdicts []PeelVerdict
	// HolderSteps are the steps of the holder sets' dataflow
	// (newHolderSets): each cell or phi of cells looked at, each holder
	// added, in each round, for the test that a compile's work is linear.
	HolderSteps int
	// RoomSteps are the values asked, each holder's cell among them, of
	// whether a write may call Go for room (roomChecks), for the test that
	// they do not grow as the writes by the values live across them.
	RoomSteps int
	// BuilderSteps are the steps of the loops' string builders
	// (stringBuilders): each use of a web's value followed, each value and
	// each node of the states' slots read for the places of the webs'
	// values, each block a walk back from a use comes to, for the test that
	// they grow as the function does, not as its strings by its size.
	BuilderSteps int
	// Discarded are the builds made on the way to this one and thrown
	// away (buildChosen: a first build that only finds the closures to
	// inline, or held something back, and one refused after it), and
	// DiscardedValues the values those made, which NumValues does not
	// count: work, for the same reason.
	Discarded, DiscardedValues int
	// EscapeRounds are the walks escape analysis made (scalarReplace's
	// flow), for the test that their count does not grow with the objects
	// a function leaves unmade.
	EscapeRounds int
	// LiveSets is how often the values live across its stores were found
	// as persistent sets because they cost less (liveAcrossSets), for the
	// test that runs code made so.
	LiveSets int
	// InlinePlans are the frames the build planned to inline (inlineFrame),
	// taken or refused, for the test that what a build plans is bounded
	// by what it may inline: a refused one asked again at no fewer slots,
	// no shallower and with no less spent is not planned (inlineRefused).
	InlinePlans int
	// Folded are the branches the build made of a known condition
	// (foldBranch).
	Folded int
	// HostsLeft are the PCs of the function's own host operations (ir.Host)
	// the code leaves to Go -- at an exit, or a call Go makes from native
	// code (GoCall) -- none it makes natively, nor a call it makes or
	// inlines.
	HostsLeft []int
	// Homed are the frame slots of the parameters whose assignments the
	// code writes to the frame as it makes them (ir.Program's HomeParams),
	// in order: no value's reference may be read from one past an
	// assignment.
	Homed []int32
	// UnfedGuards are the PCs of the function's own property sites that
	// knew nothing to make their operation with (unfed), or are reads of
	// no shape that search the receiver's table (PropertySite's Scan),
	// and may deoptimize, and of its own calls of no feedback, which
	// deoptimize at every arrival (CallSite's Unfed): a report of a
	// deoptimization there names the site by this, not by what its cache
	// holds once a miss has filled it.
	UnfedGuards []int
	// Unresumed are the PCs, the interpreter's, after what Go may run --
	// a call the code makes or inlines, an instruction a host exit leaves
	// to it whole -- that the code has no entry after, Go not having gone
	// on there (ResumeFeedback): where Go goes on, the code is compiled
	// again with the entry.
	Unresumed []int
	// Peeled are the headers, the interpreter's PCs, of the function's
	// own loops whose copy the code kept (peel.go): an entry inside one,
	// which Go going on there asks of the next compile (Unresumed),
	// leaves that compile's loop unpeeled (peelGuard).
	Peeled []int
	// Unentered are the loops' headers, the interpreter's PCs, the code has
	// no entry at: every header of a function's code but a generator's,
	// which is entered at its start alone, so that what it knows at a
	// header is what comes round the loop and what it knew before it
	// (plan's loopEntries). A frame that is in such a loop goes on in code
	// of its own, compiled for it (FrameAt).
	Unentered []int
	// FrameAt, where it is not 0, is the header, the interpreter's PC, of
	// the loop a frame waits at for this code: code for on-stack
	// replacement there (BuildInAt), entered at that header alone, the
	// code no path from the header reaches not built. Escape analysis
	// keeps the entry, and has the objects it would have dropped it for
	// made.
	FrameAt int
	// CheckPasses has Optimize check the function (Check) after each of
	// its passes and panic, naming the pass, where one breaks it: set by
	// internal/vm's tests for every compile their runtimes make, and on
	// whatever it says in a build with the quickjs_verify tag. Off, each
	// pass costs a test of it.
	CheckPasses bool
	passes      uint8 // of checkPass's, for checksPass
	// KeepLimit, where not 0, is the function's maxKeepCopies: a test's,
	// which else needs that many values.
	KeepLimit int
	// Self is the word the code names itself by in the context of a native
	// call that runs it (abi.Context's Code), which every entry that makes
	// a native call's frame stores: the VM's id of the code, opaque here
	// but small -- an immediate the store holds -- 0 for none.
	Self uintptr
	// RegCode is the address of the register code the function's frames
	// run, whose instructions' addresses (8 bytes each) a native call's
	// frame record names as its call (abi.RecordSlots): set where Self is,
	// 0 for none.
	RegCode uintptr
	// Unsafe, where not empty, says why the code may not be compiled: a
	// BigInt's box a value read from its cell was not kept from, the keep
	// cells run out (keepAcrossStores).
	Unsafe string
	// ArrayProtos are the realm's Array.prototype and Object.prototype,
	// each with its shape, where a number written at an array's length
	// (OpElemWrite) may be appended natively, as a push is (CallSite's
	// Push): to a dense array of the first, extensible, its length
	// writable, with room, the prototypes with those shapes and no
	// elements. Zero where Go appends (AppendFeedback).
	ArrayProtos [2]Holder
	// NoElements records that an optimization (such as array escape
	// analysis reading or writing a hole) depends on the realm's
	// no-elements protector.
	NoElements  bool
	sharedElems []sharedElemEntry
	// Inside are the shapes the sites named whose every object has its
	// values in its own allocation, at a place the shape and the
	// property's position settle (abi.Encoding's ObjectRoom), so that the
	// code need not load where they are: what V8's map says of its
	// in-object properties. It holds until the VM gives an object of the
	// shape a table of its own, which breaks the code that relied on it
	// (mir's Code.Inside).
	Inside map[uintptr]struct{}
	// shapeIDs are the layouts the compiled code keeps, with their records'
	// numbers, a table by their addresses (SetShapeID).
	shapeIDs []ShapeID
	// Bindings are the cells of the constant global bindings the sites
	// named (GlobalSite's Valid), which the code keeps and depends on
	// (mir's Code.Bindings).
	Bindings []unsafe.Pointer
	// CellsBack says the cells of the code's captured locals, which a
	// native call's frame takes from CellsPool at its entries (GoCells),
	// CellsCount of them, go back to the pool once it returns natively:
	// no closure the code makes takes them, every one it makes being a
	// loop's callback it does not make (ForEachSite's Made), as V8's
	// escape analysis leaves a context only such closures read unmade.
	CellsBack  bool
	CellsPool  uintptr
	CellsCount int
	// CellsKept, of CellsBack code that makes closures of its cells, says
	// whether they go back is decided as it returns, by its context's
	// CellsKept (abi.Context's), which a closure made of them sets, as
	// Go does where it has them: an entry no closure took the cells of
	// gives them back, as V8's context of a function that made no closure
	// dies young. Not a generator's or an async function's code, whose
	// cells live across a suspension.
	CellsKept bool
	// HomesEnd is the place (SlotAt) past the homes of the objects the code
	// does not make (escape.go), which an exit writes past the frame's
	// slots and Go makes the objects of: 0 for none. The frame takes them,
	// as it takes its loops' slots (LoopsEnd), the windows of the functions
	// it calls past them.
	HomesEnd int
	// InlineCallsEnd is the place past the inlined frames native calls of
	// functions are made from (the builder's frameCall), or an operator's
	// routine is called from (operatedFrom): the frame takes
	// them too, so that such a call's callee's window, at the VM's
	// stack's top, is past the slots Go writes their frames to. 0 for
	// none.
	InlineCallsEnd int
	// InlinedSize is how many bytes, in inlining's unit, the build
	// inlined, every callee's own size summed, small ones' too: what a
	// build inlining the function prices it with (InlineSite's Inlined).
	InlinedSize int
	// FrameRoom is the room in slots past the operands' first that the
	// code's exits write the inlined frames and the loops' slots to, and
	// FrameLevels the contexts past its own they make them in, and the
	// frames of the conversions an operator's routine answers with none
	// (CallSite's Operate, Compare), which the code checks once, at its start
	// (roomAtStart): the VM keeps FrameRoom below the end of the stack
	// native calls check their room against, and checks both where it
	// enters the code elsewhere. 0 for code that checks them where they are
	// needed.
	FrameRoom, FrameLevels int
	// slotCount is how many slots the build numbered: the function's, its
	// inlined callees', its loops' (the builder's nslots), past which
	// homes are (escape.go). places are the places in the frame of those
	// from placed on, and unplaced how far below its number the place of
	// one past slotCount is (slotplace.go).
	slotCount        int
	placed, unplaced int
	places           []int32
	// virtual is what the VM says of the objects the code may not make
	// (VirtualFeedback), by pool, asked at the build (askVirtualRoots), or
	// nil: none is left unmade. VirtualAsked are the pools whose answers
	// escape analysis took, as often and in the order it took them, which
	// the VM keeps alive with the code.
	virtual      []virtualRootEntry
	virtualBuf   [4]virtualRootEntry
	VirtualAsked []uintptr
	// HasCache is the address of the VM's pointer to its cache of the in
	// operator's answers (abi.HasCacheBits), never nil, which native code
	// looks a key string in before it calls Go for one (GoHas); 0 for none
	// (HasCacheFeedback).
	HasCache uintptr
	// KeyAtoms is the address of the VM's table of the key strings it has
	// handed out with their atoms (abi.KeyAtomsBits), and IntStrings that
	// of its strings of small integers (abi.IntStrings), which a for...in's
	// step over an array's indices hands out and records in the table, and
	// an element read by a key string looks up before it calls Go (GoIndex);
	// 0 for none (KeyAtomsFeedback).
	KeyAtoms, IntStrings uintptr
	// written marks the slots some instruction writes (Written).
	written []bool
	// assigned marks the captured locals a closure assigns (ir.Program's
	// Assigned): a call may write their cells, and no other.
	assigned []bool
	nextID   int
	// nextState numbers the frame states (FrameState.id).
	nextState int
	// shadowed is whether the phis' shadows and the stores' checks are
	// made (Finish).
	shadowed bool
	// leavesFrame is whether a call leaves its inlined frame out
	// (InlineCache's LeavesFrame), whose state Finish makes (callStates).
	leavesFrame bool
	// rounds is how many rounds Optimize took.
	rounds int
	// FactCounts is what knownFacts did: the checks and loads it found
	// known, the cells found again, the stores whose value it knew after.
	FactCounts FactCounts
	// origins is what Origins returns while originsKept: from the last
	// shadowMerges, kept once Optimize or Finish is done, as what follows
	// it changes no tagged value.
	origins     OriginMap
	originsKept bool
	// values and refs are slabs values, their arguments and frame states'
	// slots come from, a chunk at a time: a compile at run time makes
	// hundreds of each (BenchmarkJITCompile in internal/vm). Chunks double,
	// up to a limit, so a small function takes little.
	values     []Value
	refs       []*Value
	states     []FrameState
	valueChunk int
	refChunk   int
	// nodeSlab, valSlab and kidSlab are the states' slot nodes and their
	// entries (slots.go), a chunk at a time as values are; nextNode numbers
	// the nodes, and slotEdit is the edit open (openEdit). maxSlotHeight
	// bounds every state's slot tree's height from above: only setSlot
	// raises a height, and it raises this with it, a new Func starting at
	// 0. While it is 0 every root is a leaf, which slotWeights and
	// SlotWalk's Walk take without walking trees.
	nodeSlab      []slotNode
	valSlab       []*Value
	kidSlab       []*slotNode
	nodeChunk     int
	valChunk      int
	kidChunk      int
	nextNode      int32
	maxSlotHeight int32
	slotEdit      int32
	// own is the passes' scratch for a Func built without a workspace,
	// made when first wanted (scr).
	own *scratch
	// ws is the workspace the Func was built in, or nil (Workspace).
	ws *Workspace
	// entryFb and entryMaps are the feedback and the states of the
	// program the Func was built from, which entryFailed asks.
	entryFb   Feedback
	entryMaps []ir.StateMap
	// entryFails is entryFailed's answer once asked: 1 no, 2 yes.
	entryFails uint8
}

// entryFailed reports whether any entry of the function failed its
// speculation before (Feedback's EntryGeneric), asked at each state's PC
// an entry could be at, not only those the Func has: a compile entered
// at a loop's header or a resumption alone has not the start, whose
// failure says what its slots may hold there too.
func (f *Func) entryFailed() bool {
	if f.entryFails == 0 {
		f.entryFails = 1
		for i := range f.entryMaps {
			if f.entryFb.EntryGeneric(int(f.entryMaps[i].PC)) {
				f.entryFails = 2
				break
			}
		}
	}
	return f.entryFails == 2
}

// scratch is the optimizer's tables and lists, which it reuses: the
// workspace's, kept from compile to compile, or the Func's own.
type scratch struct {
	shapeIDs                                      []ShapeID // ShapeIDRoom's
	flags                                         []bool
	vals, phis, ordered, front, boxes, rest, work []*Value
	// compact is compactValues' bit of each value ID left and, after
	// them, the count of the IDs left below each word of them.
	compact []uint64
	// intPhis is intPhis' list of phis of doubles; intNo, by value ID, the
	// phis a round's budget dropped (intPhiBudgets), which the rounds after
	// do not take again: cleared at each Optimize.
	intPhis []*Value
	intNo   []bool
	// intCand, intReason, intTrunc, intWants, intAgainst and intCostly are
	// intPhis' and intPhiUses' flags by value ID, intRoot their groups and
	// intOf their aliases: grown as IDs grow, never cleared whole -- each
	// clears what it set, every round of a function of thousands of values
	// had made and zeroed tables of them all. intTouched is intPhiUses'
	// list of the values whose intTrunc, intOf and intStep it set, which
	// it clears at its end, left empty.
	intCand, intReason, intTrunc, intWants, intAgainst, intCostly, intStep []bool
	intRoot                                                                []int
	intOf                                                                  []*Value
	intTouched                                                             []*Value
	// first and last are, by operand ID, Optimize's guards of it: the
	// indexes past their first and last in guards, 0 for none.
	first, last []int32
	guards      []guardSeen
	// liveStores is liveAcrossSets's, what it returns lasting until it runs
	// again; the others its tables: liveBits' bitsets, liveHeld and liveLeft
	// rows of its candidates' (held, row).
	liveStores         liveStores
	liveWords          []uint64
	liveHeld, liveLeft []uint64
	// liveNodeWords and liveNodeAt are liveBits' bitsets of the states'
	// nodes, and where each is, by node ID.
	liveNodeWords []uint64
	liveNodeAt    []int32
	// liveSets' tables: the sets and their builder, by store, by block ID
	// and by node ID; and lists by value ID, by block ID and by node ID.
	liveBuilder                          ir.LiveBuilder
	liveSets, liveLeafSets, liveLeaves   []ir.LiveSet
	liveUseSets, liveInSets, liveOutSets []ir.LiveSet
	liveCand, liveNodeMet                []int32
	liveDefAt, liveDefN, livePhiAt       []int32
	liveDirty                            []bool
	livePhis                             []livePhi
	liveOps                              []ir.LiveOp
	// nesting is plan's loop nesting by PC;
	// cands, order and pend its queue's (inlineQueue): its candidates,
	// their heap and those offered while a callee is planned.
	nesting []inlineNesting
	cands   []inlineCandidate
	order   []int32
	pend    []inlineCandidate
	// phiIdx, phiUsers and phiFill are unboxPhis' list of each
	// candidate's users (candUsers).
	phiIdx, phiFill []int32
	phiUsers        []*Value
	// phiLive are unboxPhis' candidates left.
	phiLive []*Value
	// subst is Optimize's replacements, by value ID.
	subst []*Value
	// upvalueCand is rematerializeUpvalues'.
	upvalueCand []int32
	// keepUsers and keepNext are keepPhis' lists of each value's phis.
	keepUsers []*Value
	keepNext  []int
	// incomplete and frameOf are the builder's, by block ID.
	incomplete [][]slotPhi
	frameOf    []*frame
	// defEntries and defSpare are the builder's definitions' table (defTable);
	// marks, phiArgs, dirtyLists and mergeDiff its lists (builder's).
	defEntries []defEntry
	defSpare   []defEntry
	marks      []*Value
	phiArgs    []*Value
	dirtyLists [][]int32
	mergeDiff  []int32
	// named is the builder's list of the slots a state names (builder's
	// named), and sbUses stringBuilders' uses of each value, cleared at
	// its end.
	named        []int32
	sbUses       []sbUse
	checkAt      []int
	checkDefined []bool
	// inlineAsked, entryPCs, stale and heapKills are the builder's lists
	// of those names; inlinedMap and peeledMap its inlined and peeled
	// (allocInlinedMap, allocPeeledMap), peelMemo decidePeel's memo of
	// a slot's value by block (peekVar) and peels to peelOuter its
	// loops, tables and lists (builder's of those names); frameMapPool and frameCallPool
	// the frames' maps (allocFrameMap, allocFrameCallMap), the first
	// frameMapUsed and frameCallUsed of them taken by the build under
	// way. A build takes them at its start (buildCalls) and scratchUsed
	// gives them back at its end, cleared where they hold pointers, so
	// that nothing of one build outlives it here. The maps never shrink,
	// and scratchBytes does not count them.
	inlineAsked   []inlineAnswer
	inlineFailed  []inlineFailure
	entryPCs      []int
	stale         []*Value
	heapKills     []*Block
	inlinedMap    map[int]*frame
	peeledMap     map[int]*Block
	peelMemo      map[*Block]*Value
	peels         []peeledLoop
	peelIn        []int32
	peelFirst     []int32
	peelPos       []int32
	peelIdom      []int32
	peelStack     []int32
	peelKeys      [][2]uint64
	peelDom       []peelDominator
	peelSeen      []int32
	peelDropped   []bool
	peelOrder     []*Block
	peelWork      []*Block
	peelLatches   []*Block
	peelOuter     []peelOuter
	frameMapPool  []map[int]*frame
	frameMapUsed  int
	frameCallPool []map[int]frameCall
	frameCallUsed int
	// escPlans to escUnentered are escape analysis's lists, by the
	// escaper's fields of their names (planList, uses, nodeObjs,
	// stateObjBuf, snapBuf, keyBuf, addBuf, cur, work, entries,
	// unresumed, unentered): scalarReplace takes them at its start and
	// gives them back at its end, cleared where they hold pointers, so
	// that nothing of one analysis outlives it here.
	escPlans     []escPlan
	escUses      []escState
	escSnaps     []escSnap
	escNodeObjs  []nodeObjSpan
	escStateObjs []*virtual
	escKeys      []uint32
	escAdds      []*PropertyAdd
	escCur       []*vstate
	escWork      []*Block
	escLeft      []*Value
	escEntries   []Entry
	escUnresumed []int
	escUnentered []int
	escMatNodes  []escMatNode
	// frameOfUsed, incompleteUsed, defUsed and phiArgsUsed are how far
	// the compiles since the workspace's last rewind wrote frameOf,
	// incomplete, the definitions' two tables (defEntries, defSpare)
	// and phiArgs (builder's scratchUsed): the most of each builder's
	// slice's length. Each rewind clears that far and no further, which
	// is what the compiles wrote: every entry past a mark is zero.
	frameOfUsed, incompleteUsed, defUsed, phiArgsUsed int
	// originPhis is Origins' list of the phis.
	originPhis []*Value
	// states is recount's list of the states it has met, and
	// calledClosures' of the root's states by PC, given back cleared at
	// its end; slotOrder and slotWalk, slotWeights' order of the states'
	// nodes and its walk's stack.
	states       []*FrameState
	resumeStates []*FrameState
	slotOrder    []slotAt
	slotWalk     []slotAt
	// aliases is the store passes' answers (newAliases).
	aliases aliases
	// facts is knownFacts' tables.
	facts factScratch
	// holderAt, holderIDs, holderVals and holderSets are newHolderSets':
	// by value ID 1 plus a cell's or a phi's index, the IDs written in
	// holderAt, which the next walk clears alone, the cells and phis, and
	// their sets, which last until it runs again. holderWalk marks a walk
	// under way, whose holderIDs are not yet all it wrote; holderUsed is
	// the most cells and phis a walk since the last rewind listed, as far
	// as the rewind clears holderVals and holderSets.
	holderAt   []int32
	holderIDs  []int32
	holderVals []*Value
	holderSets [][]HolderRef
	holderWalk bool
	holderUsed int
}

// guardSeen is a guard Optimize has met, keyed by its op, and the index
// past the next one of the same operand, 0 for none.
type guardSeen struct {
	v    *Value
	op   Op
	next int32
}

// scr is the scratch the Func's passes use.
func (f *Func) scr() *scratch {
	if f.ws != nil {
		return &f.ws.scratch
	}
	if f.own == nil {
		f.own = new(scratch)
	}
	return f.own
}

// A ShapeID is a layout, by its address, and its record's number, which the
// objects of the layout have in their headers.
type ShapeID struct {
	Shape uintptr
	ID    uint32
}

// ShapeIDRoom makes f's table of the layouts that the compiled code keeps, for n
// calls of SetShapeID.
func (f *Func) ShapeIDRoom(n int) {
	size := 8
	for size < 2*n {
		size *= 2
	}
	sc := f.scr()
	if cap(sc.shapeIDs) < size {
		sc.shapeIDs = make([]ShapeID, size)
	}
	sc.shapeIDs = sc.shapeIDs[:size]
	clear(sc.shapeIDs)
	f.shapeIDs = sc.shapeIDs
}

// SetShapeID gives f a layout that the compiled code keeps, which may be given
// more than once, so that a check of it compares its number, a constant, and
// need not load it through the layout's address.
func (f *Func) SetShapeID(shape uintptr, id uint32) {
	*f.shapeIDAt(shape) = ShapeID{Shape: shape, ID: id}
}

// ShapeID is the number of shape's record, or 0 where f was not given it.
func (f *Func) ShapeID(shape uintptr) uint32 {
	if len(f.shapeIDs) == 0 {
		return 0
	}
	return f.shapeIDAt(shape).ID
}

// shapeIDAt is shape's entry in the table, or the empty one it goes in.
func (f *Func) shapeIDAt(shape uintptr) *ShapeID {
	mask := uint64(len(f.shapeIDs) - 1)
	h := uint64(shape) * 0x9e3779b97f4a7c15
	for i := (h >> 32) & mask; ; i = (i + 1) & mask {
		if e := &f.shapeIDs[i]; e.Shape == shape || e.Shape == 0 {
			return e
		}
	}
}

// newState returns a new frame state like s, from a slab.
func (f *Func) newState(s FrameState) *FrameState {
	s.id = f.nextState
	f.nextState++
	if f.ws != nil {
		p := &f.ws.states.Make(1)[0]
		*p = s
		return p
	}
	if len(f.states) == 0 {
		f.states = make([]FrameState, 32)
	}
	p := &f.states[0]
	f.states = f.states[1:]
	*p = s
	return p
}

// alloc returns a new value like v, numbered next.
func (f *Func) alloc(v Value) *Value {
	p := f.slot()
	id := p.ID
	*p = v
	p.ID = id
	return p
}

// slot is a new value, zero but for its ID: alloc without a Value to
// copy, for newValue, which most values are made by.
func (f *Func) slot() *Value {
	var p *Value
	if f.ws != nil {
		p = &f.ws.values.Make(1)[0]
	} else {
		if len(f.values) == 0 {
			f.valueChunk = min(max(2*f.valueChunk, 16), 256)
			f.values = make([]Value, f.valueChunk)
		}
		p = &f.values[0]
		f.values = f.values[1:]
	}
	p.ID = f.nextID
	f.nextID++
	return p
}

// refsOf returns a slice of n values, nil for none. Its capacity is its
// length, so an append copies it rather than write over a neighbour's.
func (f *Func) refsOf(n int) []*Value {
	if n == 0 {
		return nil
	}
	if f.ws != nil {
		return f.ws.refs.Make(n)
	}
	if len(f.refs) < n {
		f.refChunk = min(max(2*f.refChunk, 64), 1024)
		f.refs = make([]*Value, max(f.refChunk, n))
	}
	s := f.refs[:n:n]
	f.refs = f.refs[n:]
	return s
}

func (f *Func) newBlock(pc int) *Block {
	var b *Block
	if f.ws != nil {
		b = &f.ws.blocks.Make(1)[0]
		*b = Block{ID: len(f.Blocks), PC: pc}
	} else {
		b = &Block{ID: len(f.Blocks), PC: pc}
	}
	f.Blocks = f.appendBlock(f.Blocks, b)
	return b
}

func (f *Func) newValue(b *Block, op Op, t Type, args ...*Value) *Value {
	v := f.slot()
	v.Op, v.Type, v.Args, v.Block = op, t, f.refsOf(len(args)), b
	copy(v.Args, args)
	for _, a := range args {
		a.Uses++
	}
	b.Values = f.appendValue(b.Values, v)
	return v
}

// NumValues bounds the function's value IDs, for tables indexed by them.
func (f *Func) NumValues() int { return f.nextID }

// named reports whether v has a name's number, which NameKey gives: the operations
// that read, write or look up a property or a binding by its name, but a captured
// binding's (Upvalue), and a keyed store's test of its key against one name. The Key
// of any other operation is something else: a typed array's kind, or flags.
func (v *Value) named() bool {
	switch v.Op {
	case OpPropCell, OpPropRead, OpPropWrite, OpHolderCell, OpStringProp, OpGlobalCell, OpLexCell, OpBindingCell, OpProtoIs:
		return !v.Upvalue
	case OpKeyIs:
		return v.Index&KeyIsAny == 0
	}
	return false
}

// NameKey is the number of the name v reads, writes or compares a key with. What
// makes the code takes a number from here alone, so that the code has none that
// Names does not give: it panics for an operation that is not named.
func (v *Value) NameKey() uint32 {
	if !v.named() {
		panic(fmt.Sprintf("ssa: the code is given a name's number by %v, which Names does not look at", v.Op))
	}
	if v.Op == OpKeyIs {
		return uint32(v.Const.Bits)
	}
	return v.Key
}

// named is Value's for a call: an accessor's, which Go makes, or native code where the
// function is the one it knows and Go otherwise, a literal's field's, and a keyed
// store's.
func (s *CallSite) named() bool {
	return s.Accessor != AccessorNone || s.DefineNext || s.Go == GoKeyedWrite
}

// NameKey is Value's for a call, of which Go is given the number: 0 is no name, of a
// keyed store whose key the code does not know.
func (s *CallSite) NameKey() uint32 {
	if !s.named() {
		panic(fmt.Sprintf("ssa: a call (of Go, %d) is given a name's number, which Names does not look at", s.Go))
	}
	return s.Key
}

// Names gives add the number of each name f's code has in it: those it compares
// keys with, asks the megamorphic cache for, or gives Go.
func (f *Func) Names(add func(key uint32)) {
	for _, b := range f.Blocks {
		for _, v := range b.Values {
			if v.named() && v.NameKey() != 0 {
				add(v.NameKey())
			}
			for _, site := range v.Calls() {
				if site.named() && site.Key != 0 {
					add(site.Key)
				}
			}
		}
	}
}

// NumStates bounds its frame states' IDs (FrameState.ID).
func (f *Func) NumStates() int { return f.nextState }

// ID numbers s among its function's frame states, for tables by state.
func (s *FrameState) ID() int { return s.id }

// Written reports whether any instruction writes a slot: a slot no
// instruction writes holds its value from entry in every frame state.
func (f *Func) Written(slot int) bool { return f.written[slot] }

// HoldsEntry reports whether slot, a slot of the frame, holds its value
// from entry wherever the code runs: no instruction writes it (Written).
// A slot out of the frame's range is not known to.
func (f *Func) HoldsEntry(slot int) bool {
	return slot >= 0 && slot < len(f.written) && !f.written[slot]
}

// Assigned reports whether local i is one a closure assigns (ir.Program's
// Assigned): a call may change it.
func (f *Func) Assigned(i int) bool { return i >= 0 && i < len(f.assigned) && f.assigned[i] }

// EntryFor returns the entry for a bytecode PC.
func (f *Func) EntryFor(pc int) (Entry, bool) {
	for _, e := range f.Entries {
		if e.PC == pc {
			return e, true
		}
	}
	return Entry{}, false
}

// String prints the function, for tests and debugging.
func (f *Func) String() string {
	var b strings.Builder
	for _, e := range f.Entries {
		fmt.Fprintf(&b, "entry pc %d depth %d: b%d\n", e.PC, e.Depth, e.Block.ID)
	}
	for _, blk := range f.Blocks {
		fmt.Fprintf(&b, "b%d (pc %d)", blk.ID, blk.PC)
		if len(blk.Preds) > 0 {
			b.WriteString(" <-")
			for _, p := range blk.Preds {
				fmt.Fprintf(&b, " b%d", p.ID)
			}
		}
		if blk.LoopHeader {
			b.WriteString(" loop")
		}
		if blk.Header != nil {
			fmt.Fprintf(&b, " state %v", blk.Header.Dense())
		}
		b.WriteString("\n")
		for _, v := range blk.Values {
			fmt.Fprintf(&b, "  %v = %v %v", v, v.Op, v.Type)
			for _, a := range v.Args {
				fmt.Fprintf(&b, " %v", a)
			}
			if v.Op == OpConst || v.Op == OpConstF64 || v.Op == OpConstI32 || v.Op == OpEqWord {
				fmt.Fprintf(&b, " [%d:%#x]", v.Const.Kind, v.Const.Bits)
			}
			if v.Op == OpLoadSlot || v.Op == OpCmpF64 || v.Op == OpCmpI32 {
				fmt.Fprintf(&b, " aux=%d", v.Aux)
			}
			if (v.Op == OpElemRead || v.Op == OpElemWrite || v.Op == OpElemStore) && v.Const.Kind == ir.Opaque && v.Const.Bits != 0 {
				// The typed arrays' element type the site is compiled for
				// (typedSite), learned as native code runs, which a compile
				// again for it changes: none, or several, is "any".
				if v.Key != 0 {
					fmt.Fprintf(&b, " typed=%d", v.Key-1)
				} else {
					b.WriteString(" typed=any")
				}
			}
			if v.State != nil {
				fmt.Fprintf(&b, " @pc%d", v.State.PC)
			}
			b.WriteString("\n")
		}
		switch blk.Kind {
		case BlockPlain:
			fmt.Fprintf(&b, "  goto b%d\n", blk.Succs[0].ID)
		case BlockIf:
			fmt.Fprintf(&b, "  if %v b%d b%d\n", blk.Control, blk.Succs[0].ID, blk.Succs[1].ID)
		case BlockReturn:
			fmt.Fprintf(&b, "  return %v\n", blk.Control)
		case BlockExit:
			fmt.Fprintf(&b, "  exit %d @pc%d\n", blk.ExitKind, blk.State.PC)
		}
	}
	return b.String()
}

// maxKeepCopies bounds the keeps the optimizations add to a function's code
// (Func.KeepCopies): copies of values live across the stores that may write
// their cells, each store's its own, which grow with the stores times the
// values, unlike the build's keeps, one an instruction. What would go past
// it is left as it was before: a store checks its cell against the values'
// (storeChecks), a call in tail position leaves its path (joinChecks), a
// BigInt stays boxed (unboxBigPhis), an object is made where the program
// makes it (escape.go).
const maxKeepCopies = 1 << 16

// keepLimit is f's maxKeepCopies.
func (f *Func) keepLimit() int {
	if f.KeepLimit != 0 {
		return f.KeepLimit
	}
	return maxKeepCopies
}

// InlineWork is a call the function inlines, at its program's PC, and the
// instructions of what it inlines there (Func's InlineWork).
type InlineWork struct {
	PC, Instrs int
}

// InlineRefusal is a call the build asked to inline and did not (Func's
// InlineRefusals): its PC in the program of the frame it is made in, how
// many frames that is inlined in (Nest, 0 for the function's own), the
// callee's closure where the feedback named one (Callee, 0 if not), and
// why: one of the inliner's reasons, a constant string.
type InlineRefusal struct {
	PC     int
	Nest   int
	Callee uintptr
	Why    string
}
