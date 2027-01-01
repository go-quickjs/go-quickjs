// Package compile lowers VM bytecode into the JIT's slot IR. It is separate
// from executable-memory support and does not modify shared function templates.
package compile

import (
	"fmt"
	"slices"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
	"github.com/go-quickjs/go-quickjs/internal/jit/abi"
	"github.com/go-quickjs/go-quickjs/internal/jit/ir"
)

// maxSlots bounds a program's slots -- its locals, the receiver's and the
// globals' cells among them, and its operands -- by what names a slot in
// native code's records and exits (abi.MaxSlot). It is no budget: a
// compile's work grows with the slots and the instructions together, which
// the VM bounds before it asks for one (its jitCompiles).
const maxSlots = abi.MaxSlot

// Refusal identifies the first unsupported construct or invalid state map.
// PC is -1 for a function-wide refusal.
type Refusal struct {
	PC     int
	Reason string
}

func (e *Refusal) Error() string {
	if e.PC < 0 {
		return "jit: " + e.Reason
	}
	return fmt.Sprintf("jit: pc %d: %s", e.PC, e.Reason)
}

func refuse(pc int, why string) error { return &Refusal{PC: pc, Reason: why} }

// hostOnly is the reason LowerReg refuses a function that does nothing
// native code saves time on (HostOnly).
const hostOnly = "host operations without native loop or array work"

// GeneratorResumable reports whether a loop's step may resume a generator
// of fn by a native call of its code (the VM's jitRegGenCallable, ssa.Func's
// GenEntry): a synchronous generator whose body has no yield*
// (bytecode.Function's HasYieldStar, which the compiler records) and so
// no await, which only an async function's has, whose locals no closure
// captures -- its frame's locals are then the generator's alone, which no
// cell holds -- and no call in tail position, which a generator's frame
// does not give up.
func GeneratorResumable(fn *bytecode.Function) bool {
	if fn == nil || !fn.Generator || fn.Async || fn.HasTailCall || fn.HasDirectEval || fn.HasYieldStar {
		return false
	}
	for _, l := range fn.Locals {
		if l.Captured {
			return false
		}
	}
	return true
}

// HostOnly reports whether err is LowerReg's refusal of a function for
// having no loop and no array work, which LowerRegHot may lower.
func HostOnly(err error) bool {
	r, ok := err.(*Refusal)
	return ok && r.Reason == hostOnly
}

// Hints are what the VM has seen its function's code do that its bytecode
// does not say, which a lowering for the new pipeline takes (LowerReg*With).
// StringAdds are the PCs of additions that have met a string: each is Go's
// (ir.StringAdd), its operands read as they are, not as numbers -- as V8's
// code follows an addition's feedback. A loop's `token += c`, whose token
// is a string, had each character read as a number and leave native code.
// ElementReads are the PCs of element reads that have met a receiver whose
// elements are no numbers, a string, or an object read by a name: each is
// read as it is (ir's
// Reference), whatever its uses take it for -- its first use that takes a
// number then exits, and is a hint of its own -- and its key is; and of
// element writes that stored a property by a name or an object's by an
// index, whose key is read as it is too: a property only a key, map[T.x],
// had been read as a number, and each such site's function compiled again
// once it had failed. StringReads are those whose
// element was a string -- a string's, or an array's of strings -- read as
// they are too, the additions their results reach Go's, as StringAdds'
// (stringConcats): learned one at a time, a read and then each addition of
// it, a function's compiles for what failed had run out before its last,
// btoa's, of a table of characters, which then left native code at every
// call. WholeOps are the PCs of arithmetic operators -- +, -, *, /, %, **,
// the bitwise ones, ++, -- and the unary ones that convert -- that have met
// an object, and of loose equalities' branches, == and !=, that have compared
// one with a primitive neither null nor undefined, whose conversion
// (ToPrimitive, valueOf) may run script: each is a call of the comparison's
// routine (ir's Operate, or Whole on a Branch), native code going on after
// it -- an equality's at the branch's target or after it, as it found. Go had made each at an exit: s += o, d - o of a Date, o * 2,
// x == EOF of a token and a sentinel object, their loops left native code
// at every turn until the code was entered no more. BigInts are those of the
// operators that have met BigInts (the VM's regBigOf): none of their operands
// is read for a number (selectNumericProperties), which the first compile had
// failed at.
//
// Each list is sorted, ascending, with no PC twice: a lowering finds a PC
// in it by a binary search (regHinted), and the VM keeps them so.
type Hints struct {
	StringAdds, ElementReads, StringReads, WholeOps, BigInts []int32
	// LoopCalls are the method calls (call_method_w) whose call caches
	// have held a built-in the build makes a loop of (ssa.ForEachSite):
	// Array.prototype's forEach, reduce, map, filter, some, every, find,
	// findIndex or sort, or a typed array's of those names. The host-only
	// rule (regHostOnly) counts each as a loop: a function whose work is
	// such a call's callbacks is compiled, its calls of Go learning the
	// loop (the VM's jitRegForEachSeen) for its next compile.
	LoopCalls []int32
	// KeepParams keeps parameter values in frame states for legacy
	// Function.arguments, which can observe them without a local read.
	KeepParams bool
}

// lowering is how a function is lowered: for which entry points, and for
// which pipeline; cold, with a scratch of its own (LowerRegCold).
type lowering struct {
	callee, ssa, forward, hot, cold bool
	hints                           Hints
}

// argumentsOwn reports whether fn's own code may read its arguments and
// make its arguments object by Go, at host exits, on the frame of the
// VM's it was entered with. An unmapped object is a copy of the
// arguments. A mapped one -- a sloppy function's of simple parameters --
// aliases the parameters, which native code holds as values, written to
// the frame only at its exits: so only where it has none, or where the
// function never lets the object out, its arguments read by index and
// counted alone (arguments_index, arguments_length) -- which read what the
// parameters were given, or, where the code or a closure assigns them,
// the parameters as they are (ir.Program's ArgumentParams). The object Go
// makes at an exit there -- for a key past the arguments -- the
// interpreter reads at the exits after it, its frame written; a getter up
// the object's chain is given it, and may keep it: the VM enters the code
// no more with such a frame (jitArgumentsAliased).
func argumentsOwn(fn *bytecode.Function) bool {
	if rc := fn.RegCompiled(); rc != nil && rc.Leaf == bytecode.LeafForward || fn.ForwardsArguments && fn.MakesArguments {
		// A forwarding function's -- f.apply(x, arguments), its object
		// made for nothing else (bytecode.Function's ForwardsArguments),
		// which hands the arguments on (apply_arguments, which
		// MakesArguments says) -- whose apply_arguments native code makes
		// itself, a native call of f with the arguments its context holds
		// (ir.Program's Forwards), as V8's CallForwardVarargs copies its
		// caller's arguments: where it may (forwardsNatively). Any other
		// apply is the interpreter's, given the object; one that aliases
		// parameters may be kept and written through, so the VM enters the
		// code no more with its frame (jitArgumentsAliased). Its callers
		// inline it where they know what it forwards to
		// (LowerRegForwardWith). One that only reads its arguments by
		// index, which the compiler marks so too, is its own.
		return forwardsNatively(fn)
	}
	if !fn.MappedArguments || fn.ParamCount == 0 {
		return true
	}
	if fn.LetsArgumentsOut() {
		// The object made and let out -- to a call, to a store through
		// it, which writes the parameter it aliases -- while native code
		// holds the parameters as values. The compiler records it of the
		// code.
		return false
	}
	// A store to a parameter, by any instruction that stores to a local
	// (bytecode.WrittenLocals) -- a[++i]'s update is to its key's slot,
	// in B, not to A, its object's -- or a closure's of a parameter it
	// captured: arguments[k], which reads the parameter k aliases as it is
	// now, is given the parameters (ir.Program's ArgumentParams), up to
	// what a call of Go takes past its two operands.
	return fn.ParamCount+2 <= abi.MaxGoArgs
}

// forwardsNatively reports whether fn's apply_arguments may hand on its
// call's arguments as they were given (ir.Program's Forwards): not where a
// mapped arguments object would alias a parameter the code, or a closure,
// assigns, whose value it then hands on (the VM's regApplyArgs), and not
// a generator's or an async function's, whose frame a resumption makes of
// its own, no native call's.
func forwardsNatively(fn *bytecode.Function) bool {
	if fn.Generator || fn.Async {
		return false
	}
	return !fn.MappedArguments || fn.ParamCount == 0 || !fn.AssignsParams && !paramCaptured(fn)
}

// ForwardsNatively reports whether fn's apply_arguments, where its code
// has one, hands on its call's arguments natively (ir.Program's Forwards):
// for the VM, whose feedback makes such a call a native call or Go's
// (ssa.CallSite's Forward) only in code that does.
func ForwardsNatively(fn *bytecode.Function) bool { return forwardsNatively(fn) }

// paramCaptured reports whether a closure fn makes captures one of its
// parameters.
func paramCaptured(fn *bytecode.Function) bool {
	for i := 0; i < fn.ParamCount && i < len(fn.Locals); i++ {
		if fn.Locals[i].Captured {
			return true
		}
	}
	return false
}

// This bounded backward scan chooses field reads whose results feed numeric
// operations or reference receivers. It is a profitability hint; every native
// read still checks its live type and permissions before committing. With
// cells, the new pipeline carries any value a read finds by where it found
// it, so a read no native operation consumes -- a call's callee or argument,
// which Go takes from the frame -- stays native there, as a global's cell or
// a reference, rather than add an exit. What an operator takes that has met
// BigInts, at one of bigs (Hints' BigInts), is read as a value: read for a
// number, o.k of o.k + 1n had left native code at the first, and the function
// was compiled twice.
func selectNumericProperties(p *ir.Program, cells bool, bigs []int32) {
	// What a slot's value is read for after: a number, a receiver, or
	// only to be stored as an element.
	const number, reference, stored uint8 = 1, 2, 4
	// On the stack for a function of up to 256 slots, as nearly all are.
	var room [256]uint8
	needed := room[:]
	if n := p.Locals + p.StackSize; n > len(room) {
		needed = make([]uint8, n)
	}
	read := func(o ir.Operand, kind uint8) {
		if o.Slot >= 0 {
			needed[o.Slot] |= kind
		}
	}
	take := func(slot int) uint8 { k := needed[slot]; needed[slot] = 0; return k }
	for pc := len(p.Code) - 1; pc >= 0; pc-- {
		if p.Maps[pc].Depth < 0 {
			continue
		}
		in := p.Code[pc]
		// An element's key: a number, unless the access met others
		// (regHints).
		key := number
		if in.Reference {
			key = reference
		}
		// An operator's operand.
		operand := number
		switch in.Op {
		case ir.Binary, ir.Unary, ir.Update, ir.Branch:
			if len(bigs) != 0 && regHinted(bigs, p.Origin[pc], &p.HintSteps) {
				operand = reference
			}
		}
		switch in.Op {
		case ir.PropertyRead, ir.BindingRead:
			kind := take(in.Dest)
			if kind&number == 0 && !(cells && in.Op == ir.BindingRead) {
				if in.Op == ir.PropertyRead && (kind&reference != 0 || cells) {
					in.Op = ir.ReferenceRead
					p.Code[pc] = in
				} else {
					p.Code[pc] = ir.Instruction{Op: ir.Host}
				}
			}
			if in.Op != ir.BindingRead {
				read(in.Left, reference)
			}
		case ir.Copy:
			read(in.Left, take(in.Dest))
		case ir.Resolved:
			read(in.Right, take(in.Dest))
		case ir.BindingCheck, ir.ObjectLiteral, ir.StringConst, ir.BigIntConst, ir.TemplateObject, ir.UpvalueRead, ir.Closure, ir.NewTarget:
			take(in.Dest)
		case ir.FieldDefine, ir.Coercible, ir.StringFreeze:
			read(in.Left, reference)
		case ir.ArgumentRead:
			// Go takes the key as it is.
			take(in.Dest)
			read(in.Left, reference)
		case ir.HasProperty, ir.DeleteProperty:
			// Go takes the key and the object as they are.
			take(in.Dest)
			read(in.Left, reference)
			read(in.Right, reference)
		case ir.CopyPair:
			left, right := take(in.Dest), take(in.Extra)
			read(in.Left, left)
			read(in.Right, right)
		case ir.StoreLoad:
			read(in.Right, take(in.Extra))
			read(in.Left, take(in.Dest))
		case ir.Swap:
			needed[in.Dest], needed[in.Extra] = needed[in.Extra], needed[in.Dest]
		case ir.Binary:
			take(in.Dest)
			if !(cells && (in.Operator == ir.Eq || in.Operator == ir.Ne)) {
				// The new pipeline compares any value: equality takes a read
				// as it finds it, as a reference if it is one.
				read(in.Left, operand)
				read(in.Right, operand)
			}
		case ir.Unary, ir.Update:
			take(in.Dest)
			if in.Op == ir.Update && in.Extra >= 0 {
				take(in.Extra)
			}
			if in.Operator != ir.Not {
				read(in.Left, operand)
			}
		case ir.ArrayRead, ir.ArrayUpdate, ir.ArrayLength:
			if kind := take(in.Dest); cells && in.Op != ir.ArrayLength && kind&(number|stored) == 0 {
				in.Reference = true
				p.Code[pc] = in
			}
			if in.Op == ir.ArrayUpdate {
				take(in.Extra)
			}
			read(in.Left, reference)
			if in.Op != ir.ArrayLength {
				read(in.Right, key)
			}
		case ir.ArrayWrite, ir.ArrayKey:
			read(in.Left, reference)
			read(in.Right, key)
			if in.Op == ir.ArrayWrite {
				if cells {
					// The new pipeline stores any value, as a property's
					// store does: a property read only stored is read as a
					// reference, not for a number it need not be, and an
					// element read only stored keeps its numeric read, which
					// its feedback makes a reference once its guard has
					// failed (ssa's referenceReads).
					read(in.Third, stored)
				} else {
					read(in.Third, number)
				}
			}
		case ir.PropertyWrite:
			read(in.Left, reference)
			if !cells {
				// The new pipeline stores any value.
				read(in.Right, number)
			}
		case ir.Branch:
			if in.Operator != ir.Truth && in.Operator != ir.Nullish && !(cells && (in.Operator == ir.Eq || in.Operator == ir.Ne)) {
				read(in.Left, operand)
				read(in.Right, operand)
			}
		case ir.Host:
			if (in.Window || in.Frame || in.Whole) && in.Dest >= 0 && in.Dest < p.Locals {
				// Register code's call, or an instruction Go runs whole,
				// writes its result to a register, below the scratch slots
				// cleared next: what reads it after reads the result, not
				// what the register held before -- a function table's
				// element, called and its result ORed with 0, had been read
				// as a number, which it is not, and deoptimized at.
				take(in.Dest)
			}
			clear(needed[p.Locals:])
		case ir.Insert2, ir.Insert3:
			n, last := in.Dest, 2
			if in.Op == ir.Insert2 {
				last = 1
			}
			kind := needed[n] | needed[n+last+1]
			for i := 0; i < last; i++ {
				needed[n+i] = needed[n+i+1]
			}
			needed[n+last], needed[n+last+1] = kind, 0
		}
	}
}

// joined marks the instructions of p that are not reached from the one
// before them alone, where a pass that goes forward over the code forgets
// what it knows: a jump's, a branch's and a loop step's target -- a
// destructuring's step has none -- a handler's first, reached from anywhere
// in what it covers, every entry (Program's Entries), and the one after a
// jump or a return, which does not go on to it.
func joined(p *ir.Program) []bool {
	joins := make([]bool, len(p.Code)+1)
	joins[0] = true
	mark := func(pc int) {
		if pc >= 0 && pc < len(joins) {
			joins[pc] = true
		}
	}
	for _, e := range p.Entries {
		mark(e)
	}
	for _, h := range p.Handlers {
		mark(int(h.PC))
	}
	for pc, in := range p.Code {
		switch in.Op {
		case ir.Jump:
			mark(in.Target)
			mark(pc + 1)
		case ir.Branch:
			mark(in.Target)
		case ir.IterStep:
			if !in.When {
				mark(in.Target)
			}
		case ir.Return:
			mark(pc + 1)
		}
	}
	return joins
}

// stringConcats has Go make an addition an operand of which is a string
// constant, such an addition's result -- 'key ' + tag + ' in leaf' -- or
// the result of an element read at one of reads, which have read strings
// (Hints' StringReads), rather than speculate it adds numbers: a string
// constant read natively
// (ir.StringConst) made the code take every such operand for a number, at
// the entry too, and leave there at every call. What a slot holds is
// followed forward through straight code: what is reached from elsewhere
// too (joined), a host operation's results and anything else written forget
// it. So does what is reached where typeof has found the slot to hold a
// number (numberPast): of an array of numbers and strings, the numbers are
// added as such. A register other code may assign, one a closure captures or a
// parameter the arguments object shares (Program's Captured and
// ArgumentParams), is sure to hold a string only until an instruction that
// may run code.
func stringConcats(p *ir.Program, reads []int32) {
	// str is what is taken for a string, which decides who makes an addition
	// and is right if it is wrong; sure what cannot be anything else, which
	// is what a conversion may be dropped for: an addition that has met a
	// string once (Hints' StringAdds) may be given two numbers now.
	str := make([]bool, p.Locals+p.StackSize)
	sure := make([]bool, p.Locals+p.StackSize)
	joins := joined(p)
	slot := func(o ir.Operand) bool { return o.Slot >= 0 && o.Slot < len(str) && str[o.Slot] }
	// Of a register other code may assign, shared, sure holds until ran, how
	// many instructions that may run code there have been, is no longer
	// what it was as the register was written, at.
	var shared []bool
	var at []int
	ran := 0
	if p.Captured != nil || p.ArgumentParams > 0 {
		shared, at = make([]bool, len(str)), make([]int, len(str))
		copy(shared, p.Captured)
		for k := range p.ArgumentParams {
			shared[p.ParamBase+k] = true
		}
	}
	proven := func(o ir.Operand) bool {
		return o.Slot >= 0 && o.Slot < len(sure) && sure[o.Slot] && (shared == nil || !shared[o.Slot] || at[o.Slot] == ran)
	}
	put := func(i int, taken, known bool) {
		if i >= 0 && i < len(str) {
			str[i], sure[i] = taken, known
			if at != nil {
				at[i] = ran
			}
		}
	}
	set := func(i int, v bool) { put(i, v, v) }
	// madeBy is set for the result at i of an addition of l and r.
	madeBy := func(i int, l, r ir.Operand) {
		// Before the write: i is the left operand's slot, as often as not.
		put(i, true, proven(l) || proven(r))
	}
	for pc, in := range p.Code {
		if joins[pc] {
			clear(str)
			clear(sure)
		}
		if p.Maps[pc].Depth < 0 {
			continue
		}
		if in.MayRunCode() {
			ran++
		}
		switch in.Op {
		case ir.StringConst:
			set(in.Dest, true)
		case ir.Copy:
			put(in.Dest, slot(in.Left), proven(in.Left))
		case ir.Binary:
			if in.Operator == ir.Add && (slot(in.Left) || slot(in.Right)) {
				// A register instruction's component keeps its Generic
				// (ir.Program's Origin).
				p.Code[pc] = ir.Instruction{Op: ir.StringAdd, Left: in.Left, Right: in.Right, Dest: in.Dest, Generic: in.Generic}
				madeBy(in.Dest, in.Left, in.Right)
				continue
			}
			set(in.Dest, false)
		case ir.StringConcat:
			if in.Extra == 1 && proven(ir.Slot(in.Dest)) {
				// A string's conversion, which leaves it as it is.
				p.Code[pc] = ir.Instruction{Op: ir.Nop}
				continue
			}
			set(in.Dest, true)
		case ir.StringAdd:
			madeBy(in.Dest, in.Left, in.Right)
		case ir.ParamInit, ir.ParamDefault:
			set(in.Dest, false)
		case ir.ParamsDead:
			for i := 0; i < int(in.Key); i++ {
				set(i, false)
			}
		case ir.ArrayRead:
			// A read that has read strings is taken for one, its additions
			// Go's, but it proves nothing: it reads whatever the element
			// is -- a number, or undefined past a string's end -- so a
			// conversion of what it read stays.
			put(in.Dest, in.Reference && slices.Contains(reads, int32(pc)), false)
		case ir.Host, ir.Call:
			if in.Op == ir.Host {
				if in.Window || in.Frame || in.Whole || in.Await {
					// Register code's call, a value of the frame, an
					// instruction Go runs whole or an await writes its
					// result to the register at Dest, which holds what
					// Go made from then on: s = h(), s a string before,
					// had kept its fact, and `${s}`'s conversion was
					// dropped for a number.
					set(in.Dest, false)
				} else {
					// One that names no register it writes may write any.
					clear(str[:min(len(str), p.Locals)])
					clear(sure[:min(len(sure), p.Locals)])
				}
			}
			// Its results, past what it leaves below them.
			if pc+1 < len(p.Maps) && p.Maps[pc+1].Depth > 0 {
				clear(str[min(len(str), p.Locals+p.Maps[pc+1].Depth-1):])
				clear(sure[min(len(sure), p.Locals+p.Maps[pc+1].Depth-1):])
			} else {
				clear(str[p.Locals:])
				clear(sure[p.Locals:])
			}
		case ir.Swap, ir.CopyPair, ir.StoreLoad, ir.Insert2, ir.Insert3, ir.Update, ir.ArrayUpdate:
			set(in.Dest, false)
			set(in.Extra, false)
			for i := in.Dest; i >= 0 && i <= in.Dest+3; i++ {
				set(i, false)
			}
		case ir.Branch:
			if x := numberPast(p, pc); x >= 0 && !joins[pc] {
				set(x, false)
			}
		case ir.Jump, ir.Return, ir.Nop, ir.ArrayWrite, ir.PropertyWrite, ir.BindingWrite, ir.FieldDefine, ir.UpvalueWrite, ir.Rethrow, ir.CloseUpvalues:
		default:
			set(in.Dest, false)
		}
	}
}

// numberPast is the slot that holds a number where the branch at pc of p is
// not taken, as the test of its type before it says (ir.TypeTest), or -1.
func numberPast(p *ir.Program, pc int) int {
	if pc == 0 {
		return -1
	}
	in, test := p.Code[pc], p.Code[pc-1]
	if test.Op != ir.TypeTest || test.Key != ir.TypeNumber || in.Operator != ir.Truth || in.Left.Slot != test.Dest || in.When == test.When {
		return -1
	}
	return test.Left.Slot
}

// typeNames are the strings typeof answers, each type's name, which a
// comparison with typeof tells natively; it is false for any other string
// (ir.TypeNone).
var typeNames = map[string]int{"number": ir.TypeNumber, "string": ir.TypeString, "boolean": ir.TypeBoolean,
	"undefined": ir.TypeUndefined, "function": ir.TypeFunction, "object": ir.TypeObject, "symbol": ir.TypeSymbol,
	"bigint": ir.TypeBigInt}

// GoOperands is how many operands an operation the pipeline has Go make
// takes, op and its operand a, whose one result replaces them, or 0 for
// any other op. Go makes it called from native code: the VM's GoCall of
// an operation (abi.GoCallOp), which makes it without a frame where that
// runs no script -- an object's own data properties copied, a dense
// array's elements spread, a key that is a primitive converted -- and with
// the code's frame where it may run some, a getter, a proxy's trap, an
// iterator's next, a key's toString, a call: object spread and rest, array
// spread and spread calls, an element appended to an array literal, a
// literal's __proto__, its computed keys and its fields where native code
// does not define them along the shapes' transitions (ir.FieldDefine).
func GoOperands(op bytecode.Op, a uint32) int {
	switch op {
	case bytecode.OpCopyDataProps, bytecode.OpArraySpread, bytecode.OpSpreadIter, bytecode.OpArrayPush, bytecode.OpSetProtoOf,
		bytecode.OpNewSpread, bytecode.OpDefineField:
		return 2
	case bytecode.OpObjectRest:
		return int(a) + 1
	case bytecode.OpCallSpread, bytecode.OpDefineIndex:
		return 3
	case bytecode.OpToPropertyKey:
		return 1
	}
	return 0
}

// strictOp reports whether a raw comparison opcode is === or !==.
func strictOp(raw uint32) bool {
	return raw == uint32(bytecode.OpStrictEq) || raw == uint32(bytecode.OpStrictNe)
}

func operator(raw uint32) (ir.Operator, bool) {
	switch raw {
	case uint32(bytecode.OpBitAnd):
		return ir.BitAnd, true
	case uint32(bytecode.OpBitOr):
		return ir.BitOr, true
	case uint32(bytecode.OpBitXor):
		return ir.BitXor, true
	case uint32(bytecode.OpShl):
		return ir.Shl, true
	case uint32(bytecode.OpShr):
		return ir.Shr, true
	case uint32(bytecode.OpUShr):
		return ir.UShr, true
	case uint32(bytecode.OpAdd):
		return ir.Add, true
	case uint32(bytecode.OpSub):
		return ir.Sub, true
	case uint32(bytecode.OpMul):
		return ir.Mul, true
	case uint32(bytecode.OpDiv):
		return ir.Div, true
	case uint32(bytecode.OpLt):
		return ir.Lt, true
	case uint32(bytecode.OpLe):
		return ir.Le, true
	case uint32(bytecode.OpGt):
		return ir.Gt, true
	case uint32(bytecode.OpGe):
		return ir.Ge, true
	case uint32(bytecode.OpEq), uint32(bytecode.OpStrictEq):
		return ir.Eq, true
	case uint32(bytecode.OpNe), uint32(bytecode.OpStrictNe):
		return ir.Ne, true
	}
	return 0, false
}

// markBools sets the Bools of p's instructions (ir.Instruction's): the
// operands a comparison or a Not wrote in the same block, through
// instructions between that write slots alone, and through copies. It
// goes forward over each block, knowing of each slot whether what it holds
// is such a result, a copy of one, or neither -- what walking back from
// each operand found, a walk as long as its block, which had made a block
// of n instructions take n² steps.
func markBools(p *ir.Program) {
	starts := joined(p)
	for pc, in := range p.Code {
		if in.Op == ir.Branch {
			starts[pc+1] = true
		}
	}
	boolean := func(in *ir.Instruction) bool {
		return in.Op == ir.Binary && in.Operator >= ir.Lt && in.Operator <= ir.Ne || in.Op == ir.Unary && in.Operator == ir.Not
	}
	// Whether slot s holds a comparison's or a Not's result, written in
	// the block since its start or since an instruction that does more
	// than write slots: s's entry, where its stamp is the epoch.
	var stamp []uint32
	var is []bool
	epoch := uint32(1)
	held := func(s int) bool { return s >= 0 && s < len(stamp) && stamp[s] == epoch && is[s] }
	hold := func(s int, b bool) {
		if s < 0 {
			return
		}
		if s >= len(stamp) {
			n := max(2*len(stamp), s+1, p.Locals+p.StackSize)
			stamp, is = append(stamp, make([]uint32, n-len(stamp))...), append(is, make([]bool, n-len(is))...)
		}
		stamp[s], is[s] = epoch, b
	}
	for pc := range p.Code {
		if starts[pc] {
			epoch++
		}
		in := &p.Code[pc]
		switch {
		case in.Op == ir.Binary && in.Operator != ir.Eq && in.Operator != ir.Ne:
			if held(in.Left.Slot) {
				in.Bools |= 1
			}
			if held(in.Right.Slot) {
				in.Bools |= 2
			}
		case in.Op == ir.Unary && in.Operator != ir.Not:
			if held(in.Left.Slot) {
				in.Bools |= 1
			}
		}
		switch in.Op {
		case ir.Nop:
		case ir.Copy:
			hold(in.Dest, held(in.Left.Slot))
		case ir.CopyPair, ir.StoreLoad:
			d := held(in.Left.Slot)
			r := in.Right.Slot
			if in.Op == ir.StoreLoad && r == in.Dest {
				// Read after Dest is written: set_local_get's.
				r = in.Left.Slot
			}
			e := held(r)
			if in.Extra != in.Dest {
				hold(in.Extra, e)
			}
			hold(in.Dest, d)
		case ir.Binary, ir.Unary:
			hold(in.Dest, boolean(in))
		default:
			epoch++
		}
	}
}
