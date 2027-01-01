package ssa

import (
	"errors"
	"fmt"
	"math"
	"math/bits"
	"slices"
	"strconv"
	"strings"
	"unsafe"

	"github.com/go-quickjs/go-quickjs/internal/jit/abi"
	"github.com/go-quickjs/go-quickjs/internal/jit/crash"
	"github.com/go-quickjs/go-quickjs/internal/jit/ir"
)

// ErrUnsupported reports a program with an operation the SSA builder does
// not yet translate. The function stays in the existing tiers.
var ErrUnsupported = errors.New("ssa: unsupported operation")

// Build translates a validated slot IR program into SSA. Its entries are
// PC 0, each loop header, and each PC a host exit resumes at.
func Build(p *ir.Program) (*Func, error) { return BuildWith(p, nil) }

// Feedback is what the VM knows of a function's sites, which Build would
// otherwise leave to Go.
type Feedback interface {
	// Property is the property a PropertyRead or PropertyWrite at pc names,
	// or false to leave the site to Go.
	Property(pc int) (PropertySite, bool)
	// Global is where the global a BindingRead at pc names was last found,
	// or false to leave the site to Go.
	Global(pc int) (GlobalSite, bool)
	// Generic reports an operation at pc whose speculation failed before,
	// which is built so that what it did not expect goes to Go, which
	// resumes after it, rather than deoptimizing: an element read by its
	// cell, an arithmetic operation or a comparison of what are not numbers
	// by Go, a property read for a number (ir.PropertyRead) that met
	// another value by its cell. EntryGeneric reports an entry whose speculation failed,
	// by its PC in the function's own code (FrameState.PC): the slots it
	// loads are not taken for numbers there.
	Generic(pc int) bool
	EntryGeneric(pc int) bool
	// Inline is the call at pc to inline, if the VM has seen it call one
	// function it may be: see InlineSite.
	Inline(pc int) (InlineSite, bool)
	// NativeCalls are the functions the call at pc may call natively, if
	// any: those the VM has seen it call, at most a few (see CallSite).
	// The answer is read-only and may be shared by repeated builds.
	NativeCalls(pc int) []CallSite
}

// Intrinsic is a call of a built-in the VM knows, which native code makes
// itself, as V8 reduces Math.sqrt(x) to a square root in its code: the
// function object, which the call checks it calls (the VM keeps it
// alive), and what it computes of its argument, a number, or of its two
// for Math.pow (OpPowF64), Math.imul (OpMulI32) and Math.atan2 and
// Math.hypot, or of any number from one for Math.max and Math.min --
// another leaves the call to Go, which makes it. Math.clz32 is an
// instruction of its own (OpClz32), as Math.imul is.
type Intrinsic struct {
	Callee uintptr
	Op     Op
	// Args is how many arguments the call passes, Math.max's or
	// Math.min's (OpMaxF64, OpMinF64); 0 for the op's own count.
	Args int
	// Go and Fn, for OpMathCall, are the call of Go that computes it and,
	// for GoMath, which of the VM's functions of one number.
	Go GoOp
	Fn int
	// Random, for OpRandomF64, is the runtime's Math.random cache, which
	// the code takes its numbers from (Encoding's RandomCount and
	// RandomNumbers).
	Random uintptr
	// Valid, for OpRandomF64, is the VM's cell of the cache's validity,
	// which a host's random source ends: the code depends on it (Func's
	// Bindings), compiled again once the numbers are no longer the
	// cache's alone to draw.
	Valid unsafe.Pointer
	// Plain marks a call that is no method's, of no receiver: BigInt(x)'s
	// (OpBigOfF64), or one of Math's functions kept in a binding, P(x) of
	// P = Math.clz32. BigInt.asUintN(n, x) and asIntN's are OpZextW's and
	// OpSextW's, of the width n, Fn, from 0 to 64, a constant the call
	// is made with, and x (bigint.go).
	Plain bool
}

// maxIntrinsicArgs is the most arguments an intrinsic call is made with.
const maxIntrinsicArgs = 8

// InstanceOfSite is an instanceof operator's constructor, as the VM knows
// it, which native code answers for itself, as V8 lowers the operator to
// a walk along the prototypes: the function object, which the operator
// checks it has (the VM keeps it alive); where its Symbol.hasInstance is,
// on Function.prototype, and the realm's function there, which it checks
// is still what that read finds; and where its own prototype property is.
//
// Ctor is 0 where the VM knows the constructors by their layouts alone, as
// a parameter's: the operator then checks the constructor is a function
// not bound (OpUnbound) of one of the layouts HasInstance and Prototype
// have, the same ones in the same order, the first's and their Cases'.
type InstanceOfSite struct {
	Ctor          uintptr
	HasInstance   PropertySite
	HasInstanceFn uintptr
	Prototype     PropertySite
}

// AccessorSite is a property read or write (ir.PropertyRead,
// PropertyWrite) whose site found an accessor, as V8's code calls a getter
// or setter its feedback knows: Property is where -- the receiver's shape,
// the prototypes up to the holder with theirs, and the accessor's index in
// the holder's table, as a read found on a prototype has them -- and
// Function the getter, or, Setter, the setter, its function object, which
// the VM keeps alive. The read is a call of the getter with the receiver
// as its this and no arguments; the write a call of the setter with the
// value, its result dropped. Inline is the callee to inline, if it may be
// (InlineSite: its program and feedback, Argc 0 or 1, Method), else Call
// the native call to make, through its link (CallSite, with Accessor),
// else Go makes the read or the write, called from native code (GoCall).
// Any other receiver, or an accessor whose function is no longer
// Function, Go reads or writes at an exit.
type AccessorSite struct {
	Property PropertySite
	// Function is the one function the site calls, which the code checks the
	// accessor for; nothing is read of it where Calls has the site's.
	Function uintptr
	Setter   bool
	Inline   *InlineSite
	Call     *CallSite
	// Leaf says that Function, a getter, is a leaf (GoLeaf), a built-in that
	// runs no script and throws nothing: the read is its call, Function
	// checked, where the code may call Go. LeafWrites is what it
	// writes, as LeafKindFeedback says of a leaf among the operands.
	Leaf       bool
	LeafWrites Writes
	// Calls are, at a site that has met accessors of more than one function
	// -- the classes' of a hierarchy, each its own, or an object literal's,
	// whose getter each object is given a closure of -- the native calls of
	// those it has met, Inline and Call nil: the function is read from the
	// accessor the property has (OpAccessorFn) and called as a call's
	// function is, by its object, by its code (CallSite's ByCode) or, past
	// them, through its link (the first's Generic); one none of them calls,
	// Go's.
	Calls []CallSite
}

// AccessorFeedback is Feedback that knows the property reads and writes
// whose sites found accessors (AccessorSite).
type AccessorFeedback interface {
	Accessor(pc int) (AccessorSite, bool)
}

// InstanceOfFeedback is Feedback that knows instanceof's constructors.
type InstanceOfFeedback interface {
	InstanceOf(pc int) (InstanceOfSite, bool)
}

// ForEachSite is a call of Array.prototype.forEach, the realm's, at Fn,
// that the VM has seen make on an array (ForEachFeedback) -- or of reduce,
// map, filter, some, every, find or findIndex, its Kind (abi.LoopForEach
// and those after it) -- and Callback the native call of the callback it
// met: a method call of three arguments, the element, its index and the
// array, its receiver the call's second argument or undefined; reduce's,
// of four, the accumulator first, its receiver undefined. One of
// %TypedArray%.prototype's methods of those names has abi.LoopTyped in
// Kind, with its element type, and Proto the prototype of the typed arrays
// it was seen on, which the loop checks.
//
// Inline, if the VM gives one, is the callback to inline in the loop, as
// V8's JSCallReducer inlines a forEach's callback into the loop it makes:
// the closure the site's callback has been (InlineSite's Callee, which the
// loop checks it is given), or, where Made says the caller makes the
// callback just before the call, a closure of its function -- Callee 0,
// since each call is given a new one -- which, its call inlined, is never
// made: Made says where, and what it would capture.
type ForEachSite struct {
	Fn       uintptr
	Kind     int
	Proto    uintptr
	Callback CallSite
	Inline   *InlineSite
	Made     *MadeCallback
}

// MadeCallback is a callback a forEach, or another loop ForEachSite names,
// is given that the caller's own code makes just before the call (an
// ir.Closure at PC), a closure of the function ForEachSite's Inline is:
// Template is the address of the function's template, a VM value, which a
// frame state holds in the closure's place, as a cell (OpConstCell), for
// Go to make the closure from at an exit, as V8's deoptimizer materializes
// an object escape analysis removed; Closure is the template's own address,
// the inlined frame's closure an exit names (InlineState's Closure); and
// Captures are what the closure would capture, in order: index<<1|1 the
// maker's local, index<<1 the maker's own captured binding. Seen says the
// function's code reads its own function object -- a named function
// expression's name -- so that the closure is made though every call of it
// is inlined.
type MadeCallback struct {
	PC       int
	Template uintptr
	Closure  uintptr
	Captures []int32
	Seen     bool
}

// ForEachFeedback is Feedback that knows the forEach, or another of the
// methods ForEachSite names, a method call at a PC makes: native code makes
// it a loop of its own.
type ForEachFeedback interface {
	ForEach(pc int) (ForEachSite, bool)
}

// loopLocals is how many of a loop's slots (forEachCall) are its own, which
// Go goes on from at an exit (abi.LoopForEach's): the array, the callback,
// this -- reduce's accumulator -- the index, the length, the array map or
// filter makes, the element filter or find gave the callback, and the
// callback's result. The callback's call's operands follow them:
// loopSlots in all.
const loopLocals = 8

// The loop's slots, past its first.
const (
	loopArray = iota
	loopCallback
	loopThis
	loopIndex
	loopLength
	loopOut
	loopElem
	loopResult
)

// loopSlots is how many slots past the function's a loop of kind takes:
// its locals and its callback's call's operands -- this, the callback and
// its arguments, three, or four, reduce's.
func loopSlots(kind int) int {
	switch kind & abi.LoopKindMask {
	case abi.LoopReduce:
		return loopLocals + 6
	case abi.LoopSort:
		// sortCall's locals, and the comparator's call's operands: this,
		// the comparator and its two arguments.
		return sortLocals + 4
	}
	return loopLocals + 5
}

// loopLocalsOf is how many of a loop of kind's slots are its own, past
// which its callback's call's operands are.
func loopLocalsOf(kind int) int {
	if kind&abi.LoopKindMask == abi.LoopSort {
		return sortLocals
	}
	return loopLocals
}

// loopKeeps is how many keep cells a loop of kind takes: its callback's
// result's, and map's and filter's array's.
func loopKeeps(kind int) int {
	if makesArray(kind) || kind&abi.LoopKindMask == abi.LoopSort {
		return 2
	}
	return 1
}

// makesArray reports whether a loop of kind makes an array, its result:
// map's and filter's.
func makesArray(kind int) bool {
	kind &= abi.LoopKindMask
	return kind == abi.LoopMap || kind == abi.LoopFilter
}

// forEachPlan is the forEach, or another loop, at a PC that planning made a
// loop of: its site, its slots' first, and the keep cell its callback's
// result is in, the array it makes in the next.
type forEachPlan struct {
	site ForEachSite
	// base is the first of the loop's slots by the builder's numbers, and
	// at its place in the frame (Func's PlaceSlots).
	base, at, keep int
	// inline is the callback inlined in the loop (ForEachSite's Inline),
	// if planning inlined it, made says it is the closure the caller's code
	// makes just before the call (ForEachSite's Made), and unmade that the
	// code never makes it.
	inline       *frame
	made, unmade bool
}

// end is the place past the loop's slots, where its callback's frame lies.
func (fp *forEachPlan) end() int { return fp.at + loopSlots(fp.site.Kind) }

// forEachAt is the forEach, or another loop, the method call at pc of the
// root, one Go makes (a GoCall site), makes on an array, if its feedback
// has one (ForEachFeedback): one argument, the callback, or two -- its
// this, reduce's initial value -- too. One that makes an array needs Go
// to make it (GoNewArray).
func (b *builder) forEachAt(pc int) (ForEachSite, bool) {
	calls := b.callsAt(pc)
	if b.fb == nil || b.cur != b.root || b.p.Code[pc].Op != ir.Host || len(calls) != 1 || calls[0].Go != GoCall || !calls[0].Method ||
		calls[0].Argc != 1 && calls[0].Argc != 2 || b.fb.Generic(pc) || pc+1 >= len(b.p.Code) || !reachable(b.p, pc+1) {
		return ForEachSite{}, false
	}
	if cs, ok := b.callSlotsOf(pc, calls[0].Argc, true); !ok || b.p.Code[pc].Tail || b.p.IsCaptured(cs.dest) {
		// Register code's result in a register a closure captures, which
		// the loop's many writes of it would store through its cell: Go's.
		return ForEachSite{}, false
	}
	f, ok := b.fb.(ForEachFeedback)
	if !ok {
		return ForEachSite{}, false
	}
	site, ok := f.ForEach(pc)
	typed := site.Kind&abi.LoopTyped != 0
	if base := site.Kind & abi.LoopKindMask; !ok || base <= 0 || base >= abi.LoopKinds || (makesArray(base) || base == abi.LoopSort) && !b.goCalls() ||
		base == abi.LoopSort && site.Inline == nil || typed && site.Proto == 0 {
		return ForEachSite{}, false
	}
	return site, true
}

// planCallback plans the callback of fp, the loop at pc, inlined in the
// loop's body, if its feedback has one to (ForEachSite's Inline) and
// inlining's rules and bounds allow it, as any callee's: a method call of
// three arguments, or reduce's four, whose this, if it reads one, is the
// call's as it is -- not a sloppy function's, which would coerce it --
// and one that returns natively, the loop going on after it. Where the
// root's code makes the callback just before the call (ForEachSite's
// Made, madeAt), the inlined code reads and assigns what it captured as
// the root's own slots (InlineSite's Captured), and the closure is not
// made: an exit's frame names its template where it would be, for Go to
// make it there. One whose code reads its own function object is made
// where it was (MadeCallback's Seen), the object its frames, its name and
// an exit all have; so is every one in a build made again because its SSA
// showed one seen (callbackSeen). It reports whether it planned the
// callback inlined.
func (b *builder) planCallback(pc int, fp *forEachPlan, total *inlineBudget) bool {
	if fp.site.Inline == nil || fp.site.Inline.Program == nil || b.cur.nest >= b.depth {
		return false
	}
	if f, ok := b.siteFrequency(pc); TooSeldom(f, ok) {
		// Its call made too seldom, as V8's call reducer gives the
		// callback's call the frequency of the call of the built-in,
		// whatever the callback's size.
		return false
	}
	s := *fp.site.Inline
	made := fp.site.Made
	if made != nil && !b.madeAt(pc, made) {
		made = nil
	}
	argc := 3
	switch fp.site.Kind & abi.LoopKindMask {
	case abi.LoopReduce:
		argc = 4
	case abi.LoopSort:
		argc = 2
	}
	if made == nil && s.Callee == 0 || s.Construct || s.Restart || s.Forward || s.Arguments || !s.Method || s.Argc != argc || s.Params < 0 ||
		s.Coerce && s.ThisSlot >= 0 {
		return false
	}
	if made != nil {
		// Its captured bindings, the root's slots: a local of its own,
		// which a closure captures, or a binding it captured itself.
		p := b.root.p
		s.Callee, s.Closure = 0, made.Closure
		s.Captured = make([]int, len(made.Captures))
		for i, c := range made.Captures {
			k := int(c >> 1)
			switch {
			case c&1 != 0 && k < p.UpvalueBase && p.IsCaptured(k):
				s.Captured[i] = k
			case c&1 == 0 && k < p.Upvalues:
				s.Captured[i] = p.UpvalueBase + k
			default:
				return false
			}
		}
	}
	calls, ok := b.inlineCallsOf(s.Program)
	if !ok || !total.fits(inlineSize(s.Program), s.Inlined, false) || !b.typedInline(s) {
		return false
	}
	nslots, before, keeps, inlined, pend := b.nslots, *total, b.f.Keeps, len(b.f.Inlined), len(b.queue.pend)
	noCalls := b.noFrameCalls
	b.noFrameCalls = true
	fr, ok := b.inlineFrame(s, calls, nil, total, fp.base+loopLocalsOf(fp.site.Kind), pc, fp.end(), false)
	b.noFrameCalls = noCalls
	if ok && !b.returnsNatively(fr) {
		b.nslots, *total, b.f.Keeps = nslots, before, keeps
		b.f.Inlined = b.f.Inlined[:inlined]
		b.queue.drop(pend)
		ok = false
	}
	if !ok {
		return false
	}
	fp.inline, fp.made = fr, made != nil
	fp.unmade = made != nil && !made.Seen && !b.makeCallbacks
	b.f.Callbacks++
	if fp.unmade {
		b.f.Unmade++
		if b.made == nil {
			b.made = map[int]uintptr{}
		}
		b.made[made.PC] = made.Template
		b.callbacks = append(b.callbacks, made.Template)
		b.f.unmade = append(b.f.unmade, made.Template)
	}
	return true
}

// madeAt reports whether made, the callback of the loop at pc, is a closure
// the root's code makes just before the call and gives only to it: its
// instruction at made.PC, made natively (host), writes the callback's
// operand, and the instructions between -- the loop's this, if it has
// one -- are copies that neither read nor write that slot, which nothing
// jumps into, nor a handler catches at, nor an entry enters: what the
// slot holds there is the closure, never read but by the call, and dead
// after it. Only an exit's frame state names it then, and the closure's
// own code (MadeCallback's Seen).
func (b *builder) madeAt(pc int, made *MadeCallback) bool {
	p := b.p
	pc0 := made.PC
	if b.cur != b.root || pc0 < 0 || pc0 >= pc || !reachable(p, pc0) || p.Code[pc0].Op != ir.Closure || b.host(pc0) || made.Template == 0 || made.Closure == 0 {
		return false
	}
	// The call's first argument, where its form has it (callSlotsOf).
	cs, ok := b.callSlotsOf(pc, b.callsAt(pc)[0].Argc, true)
	slot := cs.arg
	if !ok || p.Code[pc0].Dest != slot {
		return false
	}
	for q := pc0 + 1; q < pc; q++ {
		if in := p.Code[q]; in.Op != ir.Copy || in.Dest == slot || in.Left.Slot == slot {
			return false
		}
	}
	into := func(target int) bool { return target > pc0 && target <= pc }
	for q, in := range p.Code {
		if (in.Op == ir.Jump || in.Op == ir.Branch || in.Op == ir.IterStep && !in.When) && into(in.Target) && reachable(p, q) {
			return false
		}
	}
	for _, h := range p.Handlers {
		if into(int(h.PC)) {
			return false
		}
	}
	return !slices.ContainsFunc(p.Entries, into)
}

// forEachCall makes the forEach, or another loop, at pc a loop of the
// code's own, as V8's JSCallReducer reduces each (forEachPlan): its
// function, its callback being a function and its array checked and its
// length read once -- anything else Go's call -- then, for each index
// below the length, the element, where the array has it -- find's and
// findIndex's wherever, a hole undefined -- given to the callback, called
// natively (ForEachSite's Callback) with its index and the array, its
// this the call's second argument; reduce's with the accumulator first --
// its second argument, or else the first element, the loop then starting
// at the next -- its result the next accumulator, and the reduce's the
// last. map's result is an array Go makes (GoNewArray) where the array's
// species is Array, room for the length in it, each callback's result
// appended to it (OpElemStore); filter's one Go makes of no length, each
// element whose callback's result is true appended. some, every, find and
// findIndex leave the loop at the first callback's result that is true --
// every's, false -- their result true, false, the element or its index,
// or, the loop done, false, true, undefined or -1.
//
// A hole or an index past the array's end now leaves, and so does
// anything the loop's checks find: Go goes on from that index (abi.Context's
// Loop, which the loop sets as it starts and clears as it ends), as V8's
// builtin continuation frames go on in the builtin, then the code after
// the call -- after the callback's result, where the loop has it, from
// what that result is to do. Its slots (loopSlots) are the frame's past
// its operands -- its locals (loopLocals), then the call's operands -- in
// every state inside the loop, the call's below them.
func (b *builder) forEachCall(blk *Block, pc int, fp forEachPlan) {
	f := b.f
	mark, kind := fp.site.Kind, fp.site.Kind&abi.LoopKindMask
	typed := mark&abi.LoopTyped != 0
	reduce := kind == abi.LoopReduce
	argc := b.callsAt(pc)[0].Argc
	// Its operands where the call's form has them: register code's in its
	// window, a slot program's on its operand stack (callSlots).
	cs, _ := b.callSlotsOf(pc, argc, true)
	dest := cs.dest
	recv, fn, cb := b.read(cs.recv, blk), b.read(cs.fn, blk), b.read(cs.arg, blk)
	// Constants, made where they are used: constIn puts its constant first
	// in its block, before the phis an operand's read makes there.
	constant := func(blk *Block, c ir.Value) *Value {
		v := f.newValue(blk, OpConst, Tagged)
		v.Const = c
		return v
	}
	undefined := func(blk *Block) *Value { return constant(blk, ir.Value{Kind: ir.Undefined}) }
	none := func(blk *Block) *Value { return constant(blk, ir.Value{Kind: ir.Uninitialized}) }
	call := b.rootState()
	at := func(blk *Block, st *FrameState, op Op, t Type, args ...*Value) *Value {
		v := f.newValue(blk, op, t, args...)
		v.Aux, v.State = int(ir.HostExit), st
		st.addUse()
		return v
	}
	object := at(blk, call, OpObjectOf, Ptr, fn)
	same := at(blk, call, OpSameObject, None, object)
	same.Const = ir.Value{Bits: uint64(fp.site.Fn)}
	switch fr := fp.inline; {
	case fr != nil && fp.made:
		// The closure of the instruction just before (ForEachSite's Made),
		// made or not: a function, and the one inlined.
	case fr != nil:
		// The closure inlined, which a function is: any other, Go's call.
		is := at(blk, call, OpSameObject, None, at(blk, call, OpObjectOf, Ptr, cb))
		is.Const = ir.Value{Bits: uint64(fr.site.Callee)}
	default:
		// The callback a function, which each method checks before it
		// reads an element: Go's call throws its TypeError otherwise.
		callable := at(blk, call, OpTypeIs, Bool, cb)
		callable.Index = int(ir.TypeFunction)
		at(blk, call, OpCheckTrue, None, f.newValue(blk, OpBoxBool, Tagged, callable))
	}
	var array *Value
	if typed {
		// A typed array of the prototype the loop was seen with, its
		// elements read as numbers (OpElemRead): one whose view is out of
		// its buffer, Go's call, which throws.
		is := at(blk, call, OpSameObject, None, at(blk, call, OpObjectOf, Ptr, recv))
		is.Const, is.Index = ir.Value{Bits: uint64(fp.site.Proto)}, 1
		array = at(blk, call, OpIndexedOf, Ptr, recv)
	} else {
		array = at(blk, call, OpArrayOf, Ptr, recv)
	}
	n := at(blk, call, OpLength, Float64, recv)
	// Room past the operands for the loop's slots, which an exit inside it
	// writes there.
	room := at(blk, call, OpFrameRoom, None)
	room.Index = fp.end() - b.root.p.Locals
	if fr := fp.inline; fr != nil {
		// And past them for the callback's frame, which an exit inside it
		// writes there, and a context for Go to make it from.
		room := at(blk, call, OpFrameRoom, None)
		room.Index = fr.end() - b.root.p.Locals
		room.Const = ir.Value{Bits: uint64(fr.depth)}
	}
	boxF := func(blk *Block, x *Value) *Value { return f.newValue(blk, OpBoxF64, Tagged, x) }
	// The element at k: a typed array's a number, an array's from its cell
	// -- where it has one, but find's and findIndex's -- whatever it is.
	finds := kind == abi.LoopFind || kind == abi.LoopFindIndex
	// A BigInt typed array's element is a BigInt held in its value, read
	// as its type's word (OpBigElemRead) and boxed.
	typedKind := uint32(mark >> abi.LoopTypedShift)
	big := None
	switch typedKind {
	case abi.ElemBigInt64:
		big = Int64
	case abi.ElemBigUint64:
		big = Uint64
	}
	element := func(blk *Block, st *FrameState, k *Value, present bool) *Value {
		if typed && big != None {
			return b.bigBoxed(blk, at(blk, st, OpBigElemRead, big, array, k))
		}
		if typed {
			r := at(blk, st, OpElemRead, Float64, array, k)
			if nativeTyped(typedKind) {
				r.Key = typedKind + 1
			}
			return boxF(blk, r)
		}
		cell := at(blk, st, OpElemCell, Source, array, k)
		if present {
			cell.Index = ElemPresent
		}
		elem := f.newValue(blk, OpLoadCell, Tagged, cell)
		elem.Shadow = cell
		return elem
	}
	// map's and filter's array, as their ArraySpeciesCreate makes it, of
	// the length's room, map's: Go makes it where the array's species is
	// Array's, its constructor as it was made, and refuses otherwise,
	// leaving the call to Go. A typed array's map's is a typed array of
	// the length, as its TypedArraySpeciesCreate makes it, where the
	// species is the type's own constructor as it was made; a typed
	// array's filter's an Array its kept elements are appended to, of
	// which Go makes the typed array after the loop (GoNewArray's
	// NewArrayFill), when the specification makes it, of the count kept.
	out := undefined(blk)
	if makesArray(kind) {
		mk := at(blk, call, OpCall, Tagged, recv, boxF(blk, n))
		site := CallSite{Go: GoNewArray, ThisSlot: -1}
		if kind == abi.LoopMap {
			site.Argc = NewArrayRoom
		}
		if typed {
			site.Argc |= NewArrayTyped
		}
		f.cache(mk).Calls, mk.Index = f.oneSite(site), fp.keep+1
		cell := f.newValue(blk, OpCallCell, Source, mk)
		out = f.newValue(blk, OpKept, Tagged, cell, mk)
		out.Shadow = cell
	}
	from := f.newValue(blk, OpConstF64, Float64)
	from.Const = ir.Float(0)
	// this, or reduce's first accumulator: its initial value, or else the
	// first element -- an empty array's, or a hole's there, Go's call,
	// which throws or finds the first.
	third := undefined(blk)
	switch {
	case argc == 2:
		third = b.read(cs.arg+1, blk)
	case reduce:
		third = element(blk, call, from, true)
		from = f.newValue(blk, OpConstF64, Float64)
		from.Const = ir.Float(1)
	}
	base := fp.base
	for i, v := range []*Value{recv, cb, third, boxF(blk, from), boxF(blk, n), out, undefined(blk), none(blk)} {
		b.write(base+i, blk, v)
	}
	// The result if the loop runs to its end, but reduce's, its last
	// accumulator: the frame's after the call is its, Go's at an exit.
	var whole *Value
	switch kind {
	case abi.LoopMap, abi.LoopFilter:
		whole = out
	case abi.LoopSome:
		whole = constant(blk, ir.Bool(false))
	case abi.LoopEvery:
		whole = constant(blk, ir.Bool(true))
	case abi.LoopFindIndex:
		whole = constant(blk, ir.Float(-1))
	case abi.LoopForEach, abi.LoopFind:
		whole = undefined(blk)
	}
	if whole != nil {
		b.assign(dest, blk, whole)
	}
	loop := f.newValue(blk, OpLoopMark, None)
	loop.Const = ir.Value{Bits: uint64(mark)<<32 | uint64(fp.at-b.root.p.Locals+1)}
	// The state inside the loop: the call's, and the loop's slots, depth of
	// its operands.
	state := func(blk *Block, depth int) *FrameState {
		s := f.newState(FrameState{PC: call.PC, Depth: call.Depth, Site: call.Site})
		s.shareSlots(call)
		s.n = base + loopLocals + depth
		f.openEdit()
		for i := base; i < s.n; i++ {
			f.setSlot(s, i, b.read(i, blk))
		}
		return s
	}
	keepsElem := kind == abi.LoopFilter || kind == abi.LoopFind
	head, body, cont := b.loop(blk)
	// turn fills body, the loop's turn at index k, the callback inlined
	// in fr's frame (nil: called natively), and returns the block it ends
	// in, past the index's step.
	turn := func(body *Block, k *Value, fr *frame) *Block {
		elem := element(body, state(body, 0), k, !finds)
		// The element, for what the callback's result does with it.
		if keepsElem {
			b.write(base+loopElem, body, elem)
		}
		ops := []*Value{b.read(base+loopThis, body), cb, elem, boxF(body, k), recv}
		if reduce {
			ops = []*Value{undefined(body), cb, b.read(base+loopThis, body), elem, boxF(body, k), recv}
		}
		for i, v := range ops {
			b.write(base+loopLocals+i, body, v)
		}
		var v *Value
		if fr != nil {
			// The callback inlined: its result the value its returns give,
			// and the body goes on after it. Its assignments of captured
			// bindings are its own.
			v, body = b.inlineCallback(body, fr, ops, base+loopLocals+2, state(body, len(ops)))
		} else {
			site := fp.site.Callback
			c := at(body, state(body, len(ops)), OpCall, Tagged, ops...)
			f.cache(c).Calls, c.Index = f.oneSite(site), fp.keep
			// The callback may have assigned a captured binding, as a callee
			// may.
			if b.hasCells() {
				b.reloadAfterCall(body)
			}
			if kind != abi.LoopForEach {
				// Its result, kept where the call left it.
				kept := f.newValue(body, OpCallCell, Source, c)
				v = f.newValue(body, OpKept, Tagged, kept, c)
				v.Shadow = kept
			}
		}
		step := body
		if kind != abi.LoopForEach {
			// Its result: the loop's, which an exit before the next index
			// gives Go to finish the index with.
			b.write(base+loopResult, body, v)
			switch kind {
			case abi.LoopReduce:
				b.write(base+loopThis, body, v)
			case abi.LoopMap:
				st := state(body, 0)
				if typed && big != None {
					// A BigInt typed array's: the result's low 64 bits, a
					// BigInt held in its value (OpBigLow), stored at the
					// index as its type's word; anything else leaves for Go.
					w := at(body, st, OpBigElemWrite, None, at(body, st, OpIndexedOf, Ptr, out), k, at(body, st, OpBigLow, Uint64, v))
					if big == Uint64 {
						w.Index = 1
					}
					break
				}
				if typed {
					// Stored at the index of the typed array of the length,
					// as a number, converted to its type as a store converts
					// one (OpElemWrite); anything else -- a BigInt, an object
					// whose valueOf runs -- leaves for Go to store, and go on.
					w := at(body, st, OpElemWrite, None, at(body, st, OpIndexedOf, Ptr, out), k, at(body, st, OpUnboxF64, Float64, v))
					if nativeTyped(typedKind) {
						w.Key = typedKind + 1
					}
					break
				}
				// Appended at the index, which is the array's length: the
				// elements before it all appended.
				at(body, st, OpElemStore, None, at(body, st, OpArrayOf, Ptr, out), k, v).Index = StoreFresh
			default:
				test := at(body, state(body, 0), OpTruth, Bool, v)
				if kind == abi.LoopEvery {
					test = f.newValue(body, OpNot, Bool, test)
				}
				var yes *Block
				yes, step = b.loopTest(body, cont, test, kind != abi.LoopFilter)
				switch kind {
				case abi.LoopFilter:
					// The element appended at the array's length.
					st := state(yes, 0)
					to := at(yes, st, OpLength, Float64, out)
					at(yes, st, OpElemStore, None, at(yes, st, OpArrayOf, Ptr, out), to, b.read(base+loopElem, yes)).Index = StoreFresh
				case abi.LoopSome:
					b.assign(dest, yes, constant(yes, ir.Bool(true)))
				case abi.LoopEvery:
					b.assign(dest, yes, constant(yes, ir.Bool(false)))
				case abi.LoopFind:
					b.assign(dest, yes, b.read(base+loopElem, yes))
				case abi.LoopFindIndex:
					b.assign(dest, yes, boxF(yes, k))
				}
			}
		}
		one := f.newValue(step, OpConstF64, Float64)
		one.Const = ir.Float(1)
		next := f.newValue(step, OpAddF64, Float64, k, one)
		b.write(base+loopIndex, step, boxF(step, next))
		if kind != abi.LoopForEach {
			b.write(base+loopResult, step, none(step))
		}
		if keepsElem {
			b.write(base+loopElem, step, undefined(step))
		}
		return step
	}
	if fr := fp.inline; fr != nil {
		b.peelForEach(blk, cont, fr, from, n, turn)
	}
	head.Header = state(head, 0)
	head.Header.Site = -1
	k := at(head, state(head, 0), OpUnboxF64, Float64, b.read(base+loopIndex, head))
	more := f.newValue(head, OpCmpF64, Bool, k, n)
	more.Aux = int(ir.Lt)
	head.Control = more
	more.Uses++
	turn(body, k, fp.inline)
	b.seal(head)
	if typed && kind == abi.LoopFilter {
		// The typed array of the elements kept, which Go makes of them as
		// %TypedArray%.prototype.filter does after its loop, where the
		// species is the type's own constructor as it was made; an exit
		// at its refusal has Go make it from the loop's end, as the
		// method would.
		st := state(cont, 0)
		mk := at(cont, st, OpCall, Tagged, recv, out)
		f.cache(mk).Calls, mk.Index = f.oneSite(CallSite{Go: GoNewArray, Argc: NewArrayTyped | NewArrayFill, ThisSlot: -1}), fp.keep
		cell := f.newValue(cont, OpCallCell, Source, mk)
		made := f.newValue(cont, OpKept, Tagged, cell, mk)
		made.Shadow = cell
		b.assign(dest, cont, made)
	}
	done := f.newValue(cont, OpLoopMark, None)
	done.Const = ir.Value{}
	if reduce {
		b.assign(dest, cont, b.read(base+loopThis, cont))
	}
}

// sortLocals is how many of a sort's slots (sortCall) are its own: the
// array and the comparator, which Go sorts again from at an exit, and the
// merge sort's run width, the half it reads from, a pass's run, the next
// index of each of the two runs a merge reads, the next index it writes,
// and the value it writes there.
const sortLocals = 9

// A sort's slots, past its first.
const (
	sortArray = iota
	sortComparator
	sortWidth
	sortFrom
	sortRun
	sortLeft
	sortRight
	sortTo
	sortValue
)

// sortCall makes x.sort(cmp), the realm's %TypedArray%.prototype.sort on
// a typed array of a number type or Array.prototype.sort on an Array (a
// ForEachSite of abi.LoopSort), a sort of the code's own: the comparator
// inlined in it, as V8's code inlines a builtin's callback, and no call of
// Go for any comparison. Go makes a Float64Array of twice the array's
// length whose first half holds its elements, as numbers -- for an Array
// only where each is a number it has, no hole, nothing undefined, nothing
// a getter answers (GoNewArray's NewArraySort) -- and refuses anything
// else, which leaves the call to Go before anything has run. The code
// sorts that copy, bottom-up, by merges of runs of one, two, four
// elements and on between its two halves, taking the right run's element
// first only where the comparator's result for it and the left's, as
// ToNumber makes it, is below zero: an equal one, NaN, -0, keeps the
// left's first, which makes the sort stable, as the specification asks,
// and no answer the comparator gives can take an index past its run's
// end. So a comparator that is not consistent sorts in some order and
// nothing more -- one the specification leaves to the implementation,
// which need not be the order Go's sort, of other merges, would give.
// Go then writes the copy's sorted half back to the array
// (NewArrayFill), the call's result the array.
//
// Any exit inside -- the comparator's result neither a number nor an
// oddball, which ToNumber would have Go convert; anything else the code
// does not make -- has Go sort the array again from its first element, as
// the built-in sorts it (jitRegLoopFinish). Nothing shows that it did: the
// comparator is a function the VM has found free of effects (its body
// reads its parameters and constants, which are numbers, and computes,
// compares and branches on them, jitRegSortComparator), given the array's
// numbers, so that the calls made of it before the exit did nothing the
// calls made again could tell apart, and the array is the same until the
// copy is written back, in one call of Go after the last comparison.
func (b *builder) sortCall(blk *Block, pc int, fp forEachPlan) {
	f := b.f
	mark := fp.site.Kind
	typed := mark&abi.LoopTyped != 0
	argc := b.callsAt(pc)[0].Argc
	// Its operands where the call's form has them, as forEachCall's.
	cs, _ := b.callSlotsOf(pc, argc, true)
	dest := cs.dest
	recv, fn, cb := b.read(cs.recv, blk), b.read(cs.fn, blk), b.read(cs.arg, blk)
	fr := fp.inline
	call := b.rootState()
	at := func(blk *Block, st *FrameState, op Op, t Type, args ...*Value) *Value {
		v := f.newValue(blk, op, t, args...)
		v.Aux, v.State = int(ir.HostExit), st
		st.addUse()
		return v
	}
	num := func(blk *Block, x float64) *Value {
		v := f.newValue(blk, OpConstF64, Float64)
		v.Const = ir.Float(x)
		return v
	}
	boxF := func(blk *Block, x *Value) *Value { return f.newValue(blk, OpBoxF64, Tagged, x) }
	add := func(blk *Block, x, y *Value) *Value { return f.newValue(blk, OpAddF64, Float64, x, y) }
	less := func(blk *Block, x, y *Value) *Value {
		c := f.newValue(blk, OpCmpF64, Bool, x, y)
		c.Aux = int(ir.Lt)
		return c
	}
	object := at(blk, call, OpObjectOf, Ptr, fn)
	same := at(blk, call, OpSameObject, None, object)
	same.Const = ir.Value{Bits: uint64(fp.site.Fn)}
	if !fp.made {
		// The closure inlined, which a function is.
		is := at(blk, call, OpSameObject, None, at(blk, call, OpObjectOf, Ptr, cb))
		is.Const = ir.Value{Bits: uint64(fr.site.Callee)}
	}
	if typed {
		is := at(blk, call, OpSameObject, None, at(blk, call, OpObjectOf, Ptr, recv))
		is.Const, is.Index = ir.Value{Bits: uint64(fp.site.Proto)}, 1
		at(blk, call, OpIndexedOf, Ptr, recv)
	} else {
		at(blk, call, OpArrayOf, Ptr, recv)
	}
	n := at(blk, call, OpLength, Float64, recv)
	room := at(blk, call, OpFrameRoom, None)
	room.Index = fp.end() - b.root.p.Locals
	{
		// And past them for the comparator's frame, which an exit inside it
		// writes there, and a context for Go to make it from.
		room := at(blk, call, OpFrameRoom, None)
		room.Index = fr.end() - b.root.p.Locals
		room.Const = ir.Value{Bits: uint64(fr.depth)}
	}
	// The copy of the elements, its first half, the second the merges'.
	mk := at(blk, call, OpCall, Tagged, recv, boxF(blk, n))
	form := NewArraySort
	if typed {
		form |= NewArrayTyped
	}
	f.cache(mk).Calls, mk.Index = f.oneSite(CallSite{Go: GoNewArray, Argc: form, ThisSlot: -1}), fp.keep+1
	cell := f.newValue(blk, OpCallCell, Source, mk)
	scratch := f.newValue(blk, OpKept, Tagged, cell, mk)
	scratch.Shadow = cell
	base := fp.base
	zero := boxF(blk, num(blk, 0))
	for i, v := range []*Value{recv, cb, boxF(blk, num(blk, 1)), zero, zero, zero, zero, zero, zero} {
		b.write(base+i, blk, v)
	}
	// The call's result, the array.
	b.assign(dest, blk, recv)
	loop := f.newValue(blk, OpLoopMark, None)
	loop.Const = ir.Value{Bits: uint64(mark)<<32 | uint64(fp.at-b.root.p.Locals+1)}
	state := func(blk *Block, depth int) *FrameState {
		s := f.newState(FrameState{PC: call.PC, Depth: call.Depth, Site: call.Site})
		s.shareSlots(call)
		s.n = base + sortLocals + depth
		f.openEdit()
		for i := base; i < s.n; i++ {
			f.setSlot(s, i, b.read(i, blk))
		}
		return s
	}
	get := func(blk *Block, slot int) *Value {
		return at(blk, state(blk, 0), OpUnboxF64, Float64, b.read(base+slot, blk))
	}
	set := func(blk *Block, slot int, x *Value) { b.write(base+slot, blk, boxF(blk, x)) }
	read := func(blk *Block, k *Value) *Value {
		st := state(blk, 0)
		r := at(blk, st, OpElemRead, Float64, at(blk, st, OpIndexedOf, Ptr, scratch), k)
		r.Key = abi.ElemFloat64 + 1
		return r
	}
	write := func(blk *Block, k, x *Value) *Value {
		st := state(blk, 0)
		w := at(blk, st, OpElemWrite, None, at(blk, st, OpIndexedOf, Ptr, scratch), k, x)
		w.Key = abi.ElemFloat64 + 1
		return w
	}
	// while is a loop from blk, of cond's test at its head, of the blocks
	// body makes from the loop's first, given the loop's end: it returns
	// the block the code goes on in after the loop.
	while := func(blk *Block, cond func(*Block) *Value, body func(*Block, *Block) *Block) *Block {
		head, first, cont := b.loop(blk)
		head.Header = state(head, 0)
		head.Header.Site = -1
		c := cond(head)
		head.Control = c
		c.Uses++
		body(first, cont)
		b.seal(head)
		return cont
	}
	// copyRun copies the elements from the slot's index up to end from the
	// half at from to the one at to, from the slot sortTo's index on.
	copyRun := func(blk *Block, slot int, end, from, to *Value) *Block {
		return while(blk, func(h *Block) *Value { return less(h, get(h, slot), end) }, func(body, _ *Block) *Block {
			k, t := get(body, slot), get(body, sortTo)
			write(body, add(body, to, t), read(body, add(body, from, k)))
			set(body, slot, add(body, k, num(body, 1)))
			set(body, sortTo, add(body, t, num(body, 1)))
			return body
		})
	}
	end := while(blk, func(h *Block) *Value { return less(h, get(h, sortWidth), n) }, func(pass, _ *Block) *Block {
		w, from := get(pass, sortWidth), get(pass, sortFrom)
		to := f.newValue(pass, OpSubF64, Float64, n, from)
		w2 := add(pass, w, w)
		set(pass, sortRun, num(pass, 0))
		runs := while(pass, func(h *Block) *Value { return less(h, get(h, sortRun), n) }, func(run, _ *Block) *Block {
			lo := get(run, sortRun)
			mid := f.newValue(run, OpMinF64, Float64, add(run, lo, w), n)
			hi := f.newValue(run, OpMinF64, Float64, add(run, lo, w2), n)
			set(run, sortLeft, lo)
			set(run, sortRight, mid)
			set(run, sortTo, lo)
			merged := while(run, func(h *Block) *Value { return less(h, get(h, sortLeft), mid) }, func(body, cont *Block) *Block {
				j := get(body, sortRight)
				// The right run used up: the left's rest is copyRun's.
				_, step := b.loopTest(body, cont, f.newValue(body, OpNot, Bool, less(body, j, hi)), true)
				i := get(step, sortLeft)
				x, y := read(step, add(step, from, j)), read(step, add(step, from, i))
				ops := []*Value{f.newValue(step, OpConst, Tagged), cb, boxF(step, x), boxF(step, y)}
				ops[0].Const = ir.Value{Kind: ir.Undefined}
				for k, v := range ops {
					b.write(base+sortLocals+k, step, v)
				}
				res, after := b.inlineCallback(step, fr, ops, base+sortLocals+2, state(step, len(ops)))
				// The result as ToNumber makes it, of a number, a boolean,
				// undefined or null (OpOddballF64): NaN is no answer below
				// zero. Anything else is Go's to convert.
				r := at(after, state(after, 0), OpOddballF64, Float64, res)
				// The left's element, unless the right's sorts before it.
				set(after, sortValue, y)
				set(after, sortLeft, add(after, i, num(after, 1)))
				yes, next := b.loopTest(after, cont, less(after, r, num(after, 0)), false)
				set(yes, sortValue, x)
				set(yes, sortLeft, i)
				set(yes, sortRight, add(yes, j, num(yes, 1)))
				t := get(next, sortTo)
				write(next, add(next, to, t), get(next, sortValue))
				set(next, sortTo, add(next, t, num(next, 1)))
				return next
			})
			left := copyRun(merged, sortLeft, mid, from, to)
			right := copyRun(left, sortRight, hi, from, to)
			set(right, sortRun, add(right, lo, w2))
			return right
		})
		// The next pass reads what this one wrote.
		set(runs, sortFrom, to)
		set(runs, sortWidth, w2)
		return runs
	})
	// The sorted elements in the first half, where Go reads them.
	from := get(end, sortFrom)
	set(end, sortTo, num(end, 0))
	copied := while(end, func(h *Block) *Value { return less(h, get(h, sortTo), from) }, func(body, _ *Block) *Block {
		t := get(body, sortTo)
		write(body, t, read(body, add(body, from, t)))
		set(body, sortTo, add(body, t, num(body, 1)))
		return body
	})
	st := state(copied, 0)
	back := at(copied, st, OpCall, Tagged, recv, scratch)
	f.cache(back).Calls, back.Index = f.oneSite(CallSite{Go: GoNewArray, Argc: form | NewArrayFill, ThisSlot: -1}), fp.keep
	done := f.newValue(copied, OpLoopMark, None)
	done.Const = ir.Value{}
	b.next = copied
}

// IndexOfFeedback is Feedback that knows a method call at a PC calls one
// of the realm's searches, String.prototype's or Array.prototype's indexOf,
// lastIndexOf or includes, at the address it gives -- which, its kind --
// on a string or an array: native code makes it a call of Go of its own
// (indexOfCall).
type IndexOfFeedback interface {
	IndexOf(pc int) (fn uintptr, kind int, ok bool)
}

// indexOfAt is the search the method call at pc of the root, one Go makes
// (a GoCall site) of one argument or two, calls (IndexOfFeedback).
func (b *builder) indexOfAt(pc int) (fn uintptr, kind int, ok bool) {
	if b.fb == nil || b.cur != b.root || b.p.Code[pc].Op != ir.Host || pc+1 >= len(b.p.Code) || !reachable(b.p, pc+1) || b.fb.Generic(pc) || !b.goCalls() {
		return 0, 0, false
	}
	calls := b.callsAt(pc)
	if len(calls) != 1 || calls[0].Go != GoCall || !calls[0].Method || calls[0].Argc != 1 && calls[0].Argc != 2 {
		return 0, 0, false
	}
	if _, ok := b.callSlotsOf(pc, calls[0].Argc, true); !ok {
		return 0, 0, false
	}
	f, ok := b.fb.(IndexOfFeedback)
	if !ok {
		return 0, 0, false
	}
	return f.IndexOf(pc)
}

// indexOfCall makes x.indexOf(t), or x.indexOf(t, i), or another search,
// the call at pc of the function at fn, of the VM's kind: checked to call
// it, a call of Go (GoIndexOf) whose result is the call's, kept where the
// call's would be. Go refuses a receiver or an argument the built-in would
// run anything for; those leave for Go to make the call after an exit.
func (b *builder) indexOfCall(blk *Block, pc int, fn uintptr, kind int, gd *guarder) {
	f := b.f
	argc := b.callsAt(pc)[0].Argc
	cs, _ := b.callSlotsOf(pc, argc, true)
	recv, callee := b.read(cs.recv, blk), b.read(cs.fn, blk)
	object := gd.guard(OpObjectOf, Ptr, ir.HostExit, callee)
	same := gd.guard(OpSameObject, None, ir.HostExit, object)
	same.Const = ir.Value{Bits: uint64(fn)}
	args := []*Value{recv}
	for k := range argc {
		args = append(args, b.read(cs.arg+k, blk))
	}
	site := CallSite{Go: GoIndexOf, Argc: kind << 1, ThisSlot: -1}
	if argc == 2 {
		site.Argc |= IndexOfFrom
	}
	call := gd.guard(OpCall, Tagged, ir.HostExit, args...)
	f.cache(call).Calls, call.Index = f.oneSite(site), b.callKeepAt(pc)
	kept := f.newValue(blk, OpCallCell, Source, call)
	r := f.newValue(blk, OpKept, Tagged, kept, call)
	r.Shadow = kept
	b.assign(cs.dest, blk, r)
}

// LeafFeedback is Feedback that knows the call at a PC, a method call or a
// plain one, calls a leaf, a built-in the VM calls without a frame where
// it runs no script, at the address it gives: native code makes it a call
// of Go of its own (leafCall).
type LeafFeedback interface {
	Leaf(pc int) (fn uintptr, ok bool)
}

// ViaLeafFeedback is Feedback that knows the method call at a PC, register
// code's, is G.call(x, ...) through the realm's Function.prototype.call, at
// call, of a leaf G at fn, as V8's call reducer reduces a call of
// Function.prototype.call whose target it knows: native code checks the
// method is call and its receiver G, and makes G's call of x and the rest
// as a leaf's call of Go (windowViaLeaf) -- hasOwnProperty.call(o, k).
type ViaLeafFeedback interface {
	ViaLeaf(pc int) (call, fn uintptr, ok bool)
}

// LeafKindFeedback is LeafFeedback that knows which of the leaves native
// code makes itself where it can (LeafKind) the function at fn is, as V8's
// call reducer knows a builtin by its id: leafCall makes those natively
// first, the leaf's call made where native code says nothing. It says too
// what the leaf's call writes (LeafWrites).
type LeafKindFeedback interface {
	LeafKind(fn uintptr) (LeafKind, Writes)
}

// LeafKind is a leaf native code makes itself where it can: the
// realm's String.prototype.codePointAt (LeafCodePointAt) and
// String.prototype.at (LeafAt), each of one argument, made of a flat
// string's code units (OpStringCodePointOr, OpStringAtOr); Number.isNaN,
// isFinite, isInteger and isSafeInteger (LeafNumberIsNaN...), of any value,
// which convert nothing (OpNumberIs); String of one argument
// (LeafStringOf) and Number.prototype.toString of none
// (LeafNumberToString), a number's string (CallSite's Numbers). LeafOther
// is any other. LeafRegExpExec and LeafRegExpTest are RegExp.prototype's
// exec and test, LeafRegExpReplace, LeafRegExpReplaceAll, LeafRegExpMatch,
// LeafRegExpSplit and LeafRegExpSearch String.prototype's methods of a
// RegExp, LeafArrayJoin Array.prototype.join, and LeafSlice,
// LeafSubstring and LeafSubstr String.prototype's slice, substring and
// substr: leaves whose calls go to native routines of their own
// (CallSite's LeafKind).
type LeafKind uint8

const (
	LeafOther LeafKind = iota
	LeafCodePointAt
	LeafAt
	LeafNumberIsNaN
	LeafNumberIsFinite
	LeafNumberIsInteger
	LeafNumberIsSafeInteger
	LeafStringOf
	LeafNumberToString
	LeafRegExpExec
	LeafRegExpTest
	LeafRegExpReplace
	LeafRegExpMatch
	LeafRegExpSplit
	LeafRegExpSearch
	LeafRegExpReplaceAll
	LeafArrayJoin
	LeafSlice
	LeafSubstring
	LeafSubstr
)

// reads reports whether the leaf's answer is of its receiver's: a method
// it makes only of a method call.
func (k LeafKind) reads() bool { return k == LeafCodePointAt || k == LeafAt }

// made reports whether native code makes the leaf itself, of one argument
// (leafNative, OpNumberIs): String and Number.prototype.toString are
// calls whose operand native code converts where it is a number
// (CallSite's Numbers).
func (k LeafKind) made() bool { return k != LeafOther && k < LeafStringOf }

// callSlots are where the operands of a call are, as the form of its code
// has them: register code's in its window (ir.Instruction's Window), the
// function first, the receiver after it, the arguments from the third
// register on, its result to the instruction's register (Dest); a slot
// program's (ir.Program's Origin nil) on the operand stack, the receiver
// below the function, the arguments above it, its result where the first
// of them was.
type callSlots struct {
	fn, recv, arg, dest int
}

// callSlotsOf is where the operands of the call at pc of the frame being
// translated are, of argc arguments, a method's where method says (recv is
// -1 otherwise), or false where its instruction does not have them so.
func (b *builder) callSlotsOf(pc, argc int, method bool) (callSlots, bool) {
	p, in := b.p, &b.p.Code[pc]
	if in.Window {
		// In the frame being translated, an inlined callee's too: its
		// registers past its base, as its instructions are read (shifted).
		if in.Extra != argc {
			return callSlots{}, false
		}
		a := b.cur.base + in.Left.Slot
		s := callSlots{fn: a, recv: -1, arg: a + 2, dest: b.cur.base + in.Dest}
		if method {
			s.recv = a + 1
		}
		return s, true
	}
	n := argc + 1
	if method {
		n++
	}
	if pc+1 >= len(p.Maps) || p.Maps[pc].Depth < n || p.Maps[pc+1].Depth != p.Maps[pc].Depth-n+1 {
		return callSlots{}, false
	}
	base := b.cur.base + p.Locals + p.Maps[pc].Depth - n
	s := callSlots{fn: base, recv: -1, arg: base + 1, dest: base}
	if method {
		s.recv, s.fn, s.arg = base, base+1, base+2
	}
	return s, true
}

// leafAt is the leaf the call at pc of the root, one Go makes (a GoCall
// site) of at most abi.MaxGoArgs-2 arguments, calls (LeafFeedback).
func (b *builder) leafAt(pc int) (uintptr, bool) {
	if b.fb == nil || b.cur != b.root || b.p.Code[pc].Op != ir.Host || pc+1 >= len(b.p.Code) || !reachable(b.p, pc+1) || b.fb.Generic(pc) || !b.goCalls() {
		return 0, false
	}
	calls := b.callsAt(pc)
	if len(calls) != 1 || calls[0].Go != GoCall || calls[0].New || calls[0].Argc > abi.MaxGoArgs-2 {
		return 0, false
	}
	n := calls[0].Argc + 1
	if calls[0].Method {
		n++
	}
	if b.p.Maps[pc].Depth < n || b.p.Maps[pc+1].Depth != b.p.Maps[pc].Depth-n+1 {
		return 0, false
	}
	f, ok := b.fb.(LeafFeedback)
	if !ok {
		return 0, false
	}
	return f.Leaf(pc)
}

// leafCall makes the call at pc of the leaf at fn: checked to call it, a
// call of Go (GoLeaf) of the function, the receiver of a method call and
// the arguments, whose result is the call's, kept where the call's would
// be.
func (b *builder) leafCall(blk *Block, pc int, fn uintptr, gd *guarder) {
	c := b.callsAt(pc)[0]
	sp := b.p.Locals + b.p.Maps[pc].Depth
	base := sp - c.Argc - 1
	if c.Method {
		base--
	}
	at := base
	var recv *Value
	if c.Method {
		recv, at = b.read(base, blk), base+1
	}
	callee := b.read(at, blk)
	object := gd.guard(OpObjectOf, Ptr, ir.HostExit, callee)
	same := gd.guard(OpSameObject, None, ir.HostExit, object)
	same.Const = ir.Value{Bits: uint64(fn)}
	var argsBuf [8]*Value
	args := append(argsBuf[:0], callee)
	if c.Method {
		args = append(args, recv)
	}
	for k := range c.Argc {
		args = append(args, b.read(at+1+k, blk))
	}
	site := b.f.callSite(CallSite{Go: GoLeaf, Argc: c.Argc, Method: c.Method, ThisSlot: -1, Leaf: fn, Unused: b.resultUnused(pc, base)})
	b.createPool(pc, fn, site)
	b.leafMade(blk, pc, fn, c, args, site, gd, base, false)
}

// ExecReuseFeedback is Feedback that knows, for register code's call at a
// PC of the leaf at fn, the realm's exec, whether its array may be made
// again in the memory of the call's last (the VM's regexpreuse.go): the
// VM's description of the call's site, its low bit set where the array's
// pieces may be made again too, nothing reading the local that holds one
// past the call before it is written; 0 for no such call (CallSite's
// Reuse).
type ExecReuseFeedback interface {
	ExecReuse(pc int, fn uintptr) uint32
}

// CreatePoolFeedback is Feedback that knows, for a call at a PC of the
// leaf at fn, the abi.ObjectPool of the objects native code makes the
// call's of where the leaf is the realm's Object.create, called with a
// receiver and one argument: an object of the pool's prototype (its
// Proto), the pool's next, as the leaf would make it, Go's leaf making any
// other and filling the pool again (CallSite's Pool and Give, mir's
// createMake), as V8's code allocates the object CreateObjectWithoutProperties
// would. 0 for any other.
type CreatePoolFeedback interface {
	CreatePool(pc int, fn uintptr) uintptr
}

// createPool gives site, the call at pc of the leaf at fn, its pool of
// objects where the feedback has one (CreatePoolFeedback).
func (b *builder) createPool(pc int, fn uintptr, site *CallSite) {
	f, ok := b.fb.(CreatePoolFeedback)
	if !ok || !site.Method || site.Argc != 1 {
		return
	}
	if pool := f.CreatePool(pc, fn); pool != 0 {
		site.Pool, site.Give = pool, pool
	}
}

// leafMade makes the call at pc of the leaf at fn, c its call's site, args
// its operands -- the function, the receiver of a method call, the
// arguments -- the function checked to be the leaf: natively where native
// code makes the leaf itself (leafKind), a call of Go (GoLeaf, site)
// otherwise, its result written to slot dest in the block it is made in:
// as the instruction's write (assign) where assign says, the call's own
// result slot's (write) otherwise.
func (b *builder) leafMade(blk *Block, pc int, fn uintptr, c *CallSite, args []*Value, site *CallSite, gd *guarder, dest int, assign bool) {
	f := b.f
	kind, writes := b.leafKind(fn)
	site.LeafKind, site.LeafWrites = kind, writes
	if kind == LeafStringOf && c.Argc == 1 && !c.Method || kind == LeafNumberToString && c.Argc == 0 && c.Method {
		// String(x), x.toString(): x's string natively where it is a
		// number, the leaf's call otherwise.
		site.Numbers = 1 << 1
	}
	if kind.made() && c.Argc == 1 && (c.Method || !kind.reads()) {
		if kind >= LeafNumberIsNaN {
			// Of the one argument alone, whatever it is: no call.
			is := f.newValue(blk, OpNumberIs, Bool, args[len(args)-1])
			is.Aux = int(kind - LeafNumberIsNaN)
			v := f.newValue(blk, OpBoxBool, Tagged, is)
			if assign {
				b.assign(dest, blk, v)
			} else {
				b.write(dest, blk, v)
			}
			return
		}
		b.leafNative(blk, pc, kind, args, site, dest, assign)
		return
	}
	call := gd.guard(OpCall, Tagged, ir.HostExit, args...)
	f.cache(call).Calls, call.Index = f.siteOf(site), b.callKeepAt(pc)
	kept := f.newValue(blk, OpCallCell, Source, call)
	r := f.newValue(blk, OpKept, Tagged, kept, call)
	r.Shadow = kept
	if assign {
		b.assign(dest, blk, r)
	} else {
		b.write(dest, blk, r)
	}
}

// windowLeaf makes register code's call at pc, in, of the leaf at fn, c
// its call's site, as leafCall makes a slot program's: its operands the
// call's window's registers from in.Left -- the function, the receiver,
// the arguments -- the function checked to be the leaf (a host exit, where
// it is not, has Go run the instruction whole), its result to the call's
// register.
func (b *builder) windowLeaf(blk *Block, pc int, in ir.Instruction, c *CallSite, fn uintptr, gd *guarder) {
	a := in.Left.Slot
	callee := b.read(a, blk)
	object := gd.guard(OpObjectOf, Ptr, ir.HostExit, callee)
	same := gd.guard(OpSameObject, None, ir.HostExit, object)
	same.Const = ir.Value{Bits: uint64(fn)}
	var argsBuf [8]*Value
	args := append(argsBuf[:0], callee)
	if c.Method {
		args = append(args, b.read(a+1, blk))
	}
	for k := range c.Argc {
		args = append(args, b.read(a+2+k, blk))
	}
	site := b.f.callSite(CallSite{Go: GoLeaf, Argc: c.Argc, Method: c.Method, ThisSlot: -1, Leaf: fn})
	// Nothing reads the result but its truth: exec makes no array, replace
	// no string (abi.GoCallState's Unused).
	site.Unused = b.windowResultUnused(pc)
	if f, ok := b.fb.(ExecReuseFeedback); ok && !site.Unused && c.Method {
		site.Reuse = f.ExecReuse(pc, fn)
	}
	if c.Method {
		// regexp_lit's: its RegExp, the pool's, given back to it.
		site.Give = c.Give
	}
	b.createPool(pc, fn, site)
	b.leafMade(blk, pc, fn, c, args, site, gd, in.Dest, true)
}

// windowViaLeaf makes register code's method call at pc, in, c its call's
// site, G.call(x, ...) of the leaf at fn through the realm's
// Function.prototype.call at call (ViaLeafFeedback): the method, its
// window's register 0, checked to be call, and its receiver, register 1,
// G -- where either is not, a host exit has Go run the instruction whole --
// then G's call, its receiver x, register 2, and the arguments from
// register 3, made as windowLeaf makes a method call of the leaf: a call of
// Go of its own (GoLeaf), or natively where native code makes the leaf
// itself (leafMade), its result to the call's register.
func (b *builder) windowViaLeaf(blk *Block, pc int, in ir.Instruction, c *CallSite, call, fn uintptr, gd *guarder) {
	a := in.Left.Slot
	method := gd.guard(OpObjectOf, Ptr, ir.HostExit, b.read(a, blk))
	isCall := gd.guard(OpSameObject, None, ir.HostExit, method)
	isCall.Const = ir.Value{Bits: uint64(call)}
	g := b.read(a+1, blk)
	object := gd.guard(OpObjectOf, Ptr, ir.HostExit, g)
	same := gd.guard(OpSameObject, None, ir.HostExit, object)
	same.Const = ir.Value{Bits: uint64(fn)}
	var argsBuf [8]*Value
	args := append(argsBuf[:0], g, b.read(a+2, blk))
	for k := 1; k < c.Argc; k++ {
		args = append(args, b.read(a+2+k, blk))
	}
	leaf := CallSite{Argc: c.Argc - 1, Method: true}
	site := b.f.callSite(CallSite{Go: GoLeaf, Argc: c.Argc - 1, Method: true, ThisSlot: -1, Leaf: fn})
	site.Unused = b.windowResultUnused(pc)
	b.leafMade(blk, pc, fn, &leaf, args, site, gd, in.Dest, true)
}

// windowResultUnused is resultUnused of register code's call at pc, whose
// result is its register (Dest), which no instruction pops: by the
// program's liveness (Live), nothing reads the register after the call --
// a statement's call -- or the instruction after it tests its truth or
// negates it and nothing reads it after that, but where a branch jumps
// where it is falsy, which keeps it, as && keeps it. Not a register a
// closure captures, whose cell its closures read.
func (b *builder) windowResultUnused(pc int) bool {
	p := b.p
	d := p.Code[pc].Dest
	if d < 0 || p.IsCaptured(d) || pc+2 >= len(p.Code) {
		return false
	}
	dead := func(at int) bool { return at >= 0 && at < len(p.Code) && !p.LiveAt(at, d) }
	if dead(pc + 1) {
		return true
	}
	switch in := p.Code[pc+1]; in.Op {
	case ir.Branch:
		return in.Operator == ir.Truth && in.Left == ir.Slot(d) && dead(pc+2) && (!in.When || dead(in.Target))
	case ir.Unary:
		return in.Operator == ir.Not && in.Left == ir.Slot(d) && (in.Dest == d || dead(pc+2))
	}
	return false
}

// resultUnused reports whether nothing reads the result of the call at pc,
// in slot at, but, at most, whether it is truthy (CallSite's Unused): the
// next instruction pops it (a drop, a Nop the depth falls by one at),
// branches on its truth and pops it -- or keeps it where it is falsy
// alone, as && keeps it -- or negates it in its slot.
func (b *builder) resultUnused(pc, at int) bool {
	p := b.p
	if pc+2 >= len(p.Code) || pc+2 >= len(p.Maps) {
		return false
	}
	d := p.Maps[pc+1].Depth
	if d < 1 || p.Locals+d-1 != at {
		return false
	}
	top := ir.Slot(at)
	switch in := p.Code[pc+1]; in.Op {
	case ir.Nop:
		return p.Maps[pc+2].Depth == d-1
	case ir.Branch:
		if in.Operator != ir.Truth || in.Left != top || p.Maps[pc+2].Depth != d-1 {
			return false
		}
		// Where it jumps: popped, or, jumping where it is falsy, kept.
		return !in.When || in.Target >= 0 && in.Target < len(p.Maps) && p.Maps[in.Target].Depth == d-1
	case ir.Unary:
		return in.Operator == ir.Not && in.Left == top && in.Dest == at
	}
	return false
}

// leafKind is which of the leaves native code makes itself the function at
// fn is, or LeafOther, and what its call writes (LeafKindFeedback).
func (b *builder) leafKind(fn uintptr) (LeafKind, Writes) {
	if f, ok := b.fb.(LeafKindFeedback); ok {
		return f.LeafKind(fn)
	}
	return LeafOther, WritesUnsaid
}

// leafNative makes the call at pc of a leaf native code makes itself where
// it can (kind), its function checked, args the leaf's call's operands --
// the function, the receiver, the one argument -- as V8 reduces a call of
// a builtin it knows: the result made of the receiver's code units where
// native code says what it is (OpStringCodePointOr, OpStringAtOr), and
// the leaf's call of Go (GoLeaf, site) made on a branch of its own where
// it does not (split), native code going on after either, the result
// where the call's would be: slot dest, written as leafMade writes it.
func (b *builder) leafNative(blk *Block, pc int, kind LeafKind, args []*Value, site *CallSite, dest int, assign bool) {
	f := b.f
	recv, key := args[1], args[2]
	var made *Value
	var miss, hit *Block
	st := b.state(blk, pc)
	switch kind {
	case LeafCodePointAt:
		code := f.newValue(blk, OpStringCodePointOr, Float64, recv, key)
		zero := f.newValue(blk, OpConstF64, Float64)
		zero.Const = ir.Float(0)
		none := f.newValue(blk, OpCmpF64, Bool, code, zero)
		none.Aux = int(ir.Lt)
		miss, hit, _ = b.split(blk, none, true)
		made = f.newValue(hit, OpBoxF64, Tagged, code)
	default:
		cell := f.newValue(blk, OpStringAtOr, Source, recv, key)
		none := f.newValue(blk, OpCellNone, Bool, cell)
		miss, hit, _ = b.split(blk, none, true)
		made = f.newValue(hit, OpLoadCell, Tagged, cell)
		made.Shadow = cell
	}
	if assign {
		b.assign(dest, hit, made)
	} else {
		b.write(dest, hit, made)
	}
	call := f.newValue(miss, OpCall, Tagged, args...)
	f.cache(call).Calls = f.siteOf(site)
	call.Aux, call.State, call.Index = int(ir.HostExit), st, b.callKeepAt(pc)
	st.addUse()
	kept := f.newValue(miss, OpCallCell, Source, call)
	r := f.newValue(miss, OpKept, Tagged, kept, call)
	r.Shadow = kept
	if assign {
		b.assign(dest, miss, r)
	} else {
		b.write(dest, miss, r)
	}
}

// BigStringFeedback is Feedback that knows a method call at a PC, of no
// argument or one, calls the realm's BigInt.prototype.toString, at the
// address it gives, on a BigInt: native code makes it a call of Go of its
// own (bigStringCall), as V8's code calls its BigInt-to-string builtin.
type BigStringFeedback interface {
	BigString(pc int) (fn uintptr, ok bool)
}

// bigStringAt is BigInt.prototype.toString if the method call at pc of the
// root, one Go makes (a GoCall site) of no argument or one, calls it
// (BigStringFeedback).
func (b *builder) bigStringAt(pc int) (uintptr, bool) {
	if b.fb == nil || b.cur != b.root || b.p.Code[pc].Op != ir.Host || pc+1 >= len(b.p.Code) || !reachable(b.p, pc+1) || b.fb.Generic(pc) || !b.goCalls() {
		return 0, false
	}
	calls := b.callsAt(pc)
	if len(calls) != 1 || calls[0].Go != GoCall || !calls[0].Method || calls[0].Argc > 1 {
		return 0, false
	}
	if _, ok := b.callSlotsOf(pc, calls[0].Argc, true); !ok {
		return 0, false
	}
	f, ok := b.fb.(BigStringFeedback)
	if !ok {
		return 0, false
	}
	return f.BigString(pc)
}

// bigStringCall makes x.toString() or x.toString(radix), the call at pc of
// the function at fn: checked to call it, a call of Go (GoBigString) whose
// result is the call's, kept where the call's would be.
func (b *builder) bigStringCall(blk *Block, pc int, fn uintptr, gd *guarder) {
	f := b.f
	argc := b.callsAt(pc)[0].Argc
	cs, _ := b.callSlotsOf(pc, argc, true)
	recv, callee := b.read(cs.recv, blk), b.read(cs.fn, blk)
	object := gd.guard(OpObjectOf, Ptr, ir.HostExit, callee)
	same := gd.guard(OpSameObject, None, ir.HostExit, object)
	same.Const = ir.Value{Bits: uint64(fn)}
	args := []*Value{recv}
	for k := range argc {
		args = append(args, b.read(cs.arg+k, blk))
	}
	call := gd.guard(OpCall, Tagged, ir.HostExit, args...)
	f.cache(call).Calls, call.Index = f.oneSite(CallSite{Go: GoBigString, Argc: argc, ThisSlot: -1}), b.callKeepAt(pc)
	kept := f.newValue(blk, OpCallCell, Source, call)
	r := f.newValue(blk, OpKept, Tagged, kept, call)
	r.Shadow = kept
	b.assign(cs.dest, blk, r)
}

// ParseIntFeedback is Feedback that knows a plain call at a PC of one
// argument calls the realm's parseInt, at the address it gives, with a
// number: native code makes it parseInt of a number, as V8's JSCallReducer
// reduces it (parseIntCall).
type ParseIntFeedback interface {
	ParseInt(pc int) (fn uintptr, ok bool)
}

// parseIntAt is the realm's parseInt the call at pc of the root, one Go
// makes (a GoCall site) of one argument, calls (ParseIntFeedback).
func (b *builder) parseIntAt(pc int) (uintptr, bool) {
	if b.fb == nil || b.cur != b.root || b.p.Code[pc].Op != ir.Host || pc+1 >= len(b.p.Code) || !reachable(b.p, pc+1) || b.fb.Generic(pc) {
		return 0, false
	}
	calls := b.callsAt(pc)
	if len(calls) != 1 || calls[0].Go != GoCall || calls[0].Method || calls[0].New || calls[0].Argc != 1 {
		return 0, false
	}
	if _, ok := b.callSlotsOf(pc, 1, false); !ok {
		return 0, false
	}
	f, ok := b.fb.(ParseIntFeedback)
	if !ok {
		return 0, false
	}
	return f.ParseInt(pc)
}

// parseIntCall makes parseInt(x), the call at pc of the realm's parseInt at
// fn: of a number, natively, its integer part, where ToString writes the
// number in decimal with no exponent -- its magnitude below 1e21, and 1 or
// more, or 0, or at least 1e-6 where it is positive -- the integer part of
// a zero or of a fraction +0, as the string "0.5" or "0" parses. Anything
// else -- a string, NaN, an infinity, a number of an exponent, one in (-1,
// 0), which parses as -0 -- is the site's call of Go (a GoCall), on a
// branch of its own (split), native code going on after either: told by
// x's word and the number's tests, not guarded, so that a site whose
// argument is a string, a scanner's digits, calls Go at each call rather
// than leaving native code there. Another function is Go's call after an
// exit.
func (b *builder) parseIntCall(blk *Block, pc int, fn uintptr, gd *guarder) {
	f := b.f
	cs, _ := b.callSlotsOf(pc, 1, false)
	callee := b.read(cs.fn, blk)
	object := gd.guard(OpObjectOf, Ptr, ir.HostExit, callee)
	same := gd.guard(OpSameObject, None, ir.HostExit, object)
	same.Const = ir.Value{Bits: uint64(fn)}
	arg := b.read(cs.arg, blk)
	st := b.state(blk, pc)
	// What no fast path takes: the site's call of Go, of the function and
	// its argument, its result to the call's register.
	goCall := func(at *Block) {
		call := f.newValue(at, OpCall, Tagged, callee, arg)
		f.cache(call).Calls = b.callsAt(pc)
		call.Aux, call.State, call.Index = int(ir.HostExit), st, b.callKeepAt(pc)
		st.addUse()
		if in := &b.p.Code[pc]; in.Window {
			call.IC.Consumed = b.windowConsumed(pc, *in)
		}
		kept := f.newValue(at, OpCallCell, Source, call)
		r := f.newValue(at, OpKept, Tagged, kept, call)
		r.Shadow = kept
		b.assign(cs.dest, at, r)
		// Its argument's conversion may run script, which may assign a
		// captured binding, as a callee may.
		if b.hasCells() {
			b.reloadAfterCall(at)
		}
	}
	f.HostsLeft = append(f.HostsLeft, pc)
	is := f.newValue(blk, OpTypeIs, Bool, arg)
	is.Index, is.Aux, is.State = int(ir.TypeNumber), int(ir.HostExit), st
	st.addUse()
	num, other, cont := b.split(blk, is, true)
	goCall(other)
	gd.blk = num
	x := gd.guard(OpUnboxF64, Float64, ir.HostExit, arg)
	constant := func(c float64) *Value {
		v := f.newValue(num, OpConstF64, Float64)
		v.Const = ir.Float(c)
		return v
	}
	cmp := func(op ir.Operator, l, r *Value) *Value {
		v := f.newValue(num, OpCmpF64, Bool, l, r)
		v.Aux = int(op)
		return v
	}
	number := func(test *Value) *Value { return f.newValue(num, OpBoolToF64, Float64, test) }
	a := f.newValue(num, OpAbsF64, Float64, x)
	some := f.newValue(num, OpMaxF64, Float64, number(cmp(ir.Ge, a, constant(1))),
		f.newValue(num, OpMaxF64, Float64, number(cmp(ir.Eq, x, constant(0))), number(cmp(ir.Ge, x, constant(1e-6)))))
	// Both: below 1e21, and some of the three.
	fits := cmp(ir.Gt, f.newValue(num, OpMulF64, Float64, number(cmp(ir.Lt, a, constant(1e21))), some), constant(0))
	fast, slow, _ := b.split(num, fits, true)
	// The integer part, a zero's +0: the only number left whose integer
	// part is -0 is -0 itself.
	r := f.newValue(fast, OpAddF64, Float64, f.newValue(fast, OpTruncF64, Float64, x), constant(0))
	b.assign(cs.dest, fast, f.newValue(fast, OpBoxF64, Tagged, r))
	goCall(slow)
	// The instruction's code goes on where both branches of the test of x's
	// word meet.
	gd.blk, b.next = cont, cont
}

// SubstringFeedback is Feedback that knows a method call at a PC calls
// String.prototype.substring, slice, substr or charAt, the realm's, at the
// address it gives, and which (OpSubstringChar's Aux): s.substring(i, j),
// by its target, whatever read it.
type SubstringFeedback interface {
	Substring(pc int) (fn uintptr, kind int, ok bool)
}

// CharCodeFeedback is Feedback that knows a method call of one argument at
// a PC calls String.prototype.charCodeAt, the realm's (abi.Context's
// CharCodeAt): s.charCodeAt(i), by its target, whatever read it.
type CharCodeFeedback interface {
	CharCode(pc int) bool
}

// FromCharCodeFeedback is Feedback that knows a method call of one argument
// at a PC calls String.fromCharCode, the realm's, at the address it
// returns.
type FromCharCodeFeedback interface {
	FromCharCode(pc int) (uintptr, bool)
}

// IntrinsicFeedback is Feedback that knows the calls at a PC of an
// intrinsic (Intrinsic): a method call of one argument, Math.sqrt(x), or
// two, Math.pow(x, y).
type IntrinsicFeedback interface {
	Intrinsic(pc int) (Intrinsic, bool)
}

// ConstantFeedback is Feedback that keeps string constants in cells: the
// address of the cell the constant pushed at pc is in, which the VM keeps
// alive and unchanged (ir.StringConst), or a tagged template's strings
// (ir.TemplateObject), and the word it holds, which code may hold in the
// cell's place for as long.
type ConstantFeedback interface {
	StringCell(pc int) (cell uintptr, word uint64, ok bool)
}

// StringContentFeedback is ConstantFeedback that says what the string
// constant pushed at pc is, too: its WTF-8, which the cell's string holds
// flat. Native code compares a string with it by its length and its bytes
// (OpConstCell's ConstString).
type StringContentFeedback interface {
	StringContent(pc int) (string, bool)
}

// TypeofFeedback is Feedback that keeps the runtime's strings typeof
// answers in a table of cells, eight values in the order of TypeofUndefined
// and the rest, which the VM keeps alive and unchanged: its address
// (OpTypeofCell), or false where it keeps none.
type TypeofFeedback interface {
	TypeofCells() (uintptr, bool)
}

// The types' places in TypeofFeedback's table.
const (
	TypeofUndefined = iota
	TypeofObject
	TypeofBoolean
	TypeofNumber
	TypeofString
	TypeofSymbol
	TypeofBigInt
	TypeofFunction
)

// BigIntConstFeedback is Feedback that keeps BigInt constants in cells, as
// ConstantFeedback keeps strings: the address of the cell the constant
// pushed at pc is in, and, for one held in its value (kind
// BigConstInt64 or BigConstUint64, not BigConstHeap), its bits, which
// the code's arithmetic takes as a constant (OpConstI64).
type BigIntConstFeedback interface {
	BigIntCell(pc int) (cell uintptr, bits uint64, kind int, ok bool)
}

// LiteralSite is an object literal's site: the address of the
// abi.ObjectPool its objects come from, made as the VM makes the literal's,
// which the VM keeps alive.
type LiteralSite struct {
	Pool uintptr
	// Shared marks an array literal whose arrays the pool holds whole, its
	// elements constants they share (the VM's objSharedElems): the take
	// writes no element, and the literal's operands are not the code's.
	Shared bool
	// Reused says the pool keeps its objects through a collection, and is
	// given them back, a regular expression literal's: one taken may be old.
	Reused bool
}

// StringFeedback is Feedback that knows the property reads whose receivers
// have been strings (StringProperty): a method's, which String.prototype
// has as its own data property, by the shape it has (PropertySite's Shape)
// and the property's index in its table. A read whose receivers have been
// another primitive (PropertySite's Primitive) -- BigInts, numbers,
// booleans -- is known so where the prototype the realm fixed for that
// kind, the site's first holder, has the method.
type StringFeedback interface {
	StringProperty(pc int) (PropertySite, bool)
}

// Primitive is a kind of primitive a property read's receivers have been
// (StringFeedback), whose properties are the prototype's the realm fixed
// for the kind: String.prototype, BigInt.prototype, Number.prototype,
// Boolean.prototype.
type Primitive uint8

// The kinds of Primitive.
const (
	PrimitiveString Primitive = iota
	PrimitiveBigInt
	PrimitiveNumber
	PrimitiveBoolean
)

// primitiveType is the type typeof answers for a primitive of kind k
// (OpTypeIs's Index).
func primitiveType(k Primitive) int {
	switch k {
	case PrimitiveBigInt:
		return ir.TypeBigInt
	case PrimitiveNumber:
		return ir.TypeNumber
	case PrimitiveBoolean:
		return ir.TypeBoolean
	}
	return ir.TypeString
}

// ElementFeedback is Feedback that knows the element reads whose receivers
// have been typed arrays (TypedRead): a read whose result no native
// operation takes as a number (ir.Instruction's Reference) is made there
// as a typed array's, its number boxed, rather than by an element's cell,
// which a typed array has none of -- as V8's keyed loads follow their
// feedback's elements kind. Any other receiver Go reads. known says what
// the receivers have been is known: where typed is not, they have been
// Arrays and nothing else (elementsOf).
type ElementFeedback interface {
	TypedRead(pc int) (typed, known bool)
}

// ArgumentsFeedback is Feedback that knows the element reads, read as they
// are, and the element writes, whose receivers have been unmapped
// arguments objects, and the lengths read of arguments objects
// (ir.ArrayLength), as V8's keyed loads and stores and its loads of length
// follow what their feedback met: native code reads such an element by
// its cell, as an Array's (ArrayOfArguments), and stores over one that is
// there, and reads a length of what ArgumentsSite names, leaving to Go for
// any other.
type ArgumentsFeedback interface {
	ArgumentsRead(pc int) (ArgumentsSite, bool)
}

// ArgumentsSite is an ArgumentsFeedback's answer for a length's read: what
// it has met beside arrays and strings, each kind by itself.
type ArgumentsSite struct {
	// Shapes are those of the realm's arguments objects, unmapped and
	// mapped, whose own length, a data property, is their first, 0 where
	// the site has met no arguments object or the realm has none so.
	Shapes [2]uintptr
	// Objects are the shapes of the plain objects the site has met whose
	// own length is a data property, at Indices, 0 past them.
	Objects [4]uintptr
	Indices [4]int32
	// Function says the site has met functions, whose length native code
	// reads too (LengthOfFunction); FunctionOwn, that the first of them had
	// a length property of its own (LengthOfOwn).
	Function, FunctionOwn bool
}

// argumentsRead is ArgumentsFeedback's answer at pc.
func (b *builder) argumentsRead(pc int) (ArgumentsSite, bool) {
	f := b.argumentsFB()
	if f == nil {
		return ArgumentsSite{}, false
	}
	return f.ArgumentsRead(pc)
}

// BigElementFeedback is Feedback that knows the element reads, read as
// they are, that have met BigInt64Arrays, or BigUint64Arrays (unsigned),
// whose elements native code reads as BigInts (OpBigElemRead), boxed
// where a use needs a value, as V8's code reads a BigInt64Array's element
// as a word.
type BigElementFeedback interface {
	TypedBigRead(pc int) (unsigned, ok bool)
}

// typedBigRead is BigElementFeedback's TypedBigRead, the Type the element
// is read as: Int64, or Uint64 for a BigUint64Array's.
func (b *builder) typedBigRead(pc int) (Type, bool) {
	f := b.bigElemFB()
	if f == nil {
		return None, false
	}
	unsigned, ok := f.TypedBigRead(pc)
	if unsigned {
		return Uint64, ok
	}
	return Int64, ok
}

// KeyedFeedback is Feedback that knows the element reads, read as they
// are (ir.Instruction's Reference), whose receivers have been objects
// read by a key native code does not find -- obj[name], a property by its
// name's string -- which Go makes from native code (GoIndex).
type KeyedFeedback interface {
	KeyedRead(pc int) bool
}

// elementsOf is the guard of an element's receiver recv, read or written as
// a number or stored to at pc, exiting as kind: an Array's where the site
// has met nothing else (ElementFeedback, KeyedWriteFeedback) and recv is not
// known to be a typed array, and else an Array's or a typed array's
// (OpIndexedOf). An Array's guard is one a loop's turns and the accesses
// after it share, and an access of its receiver tests no class (Value's
// Known), where one that may meet a typed array tells the two apart at each.
func (b *builder) elementsOf(pc int, gd *guarder, kind ir.ExitKind, recv *Value) *Value {
	arrays := false
	if write := b.p.Code[pc].Op == ir.ArrayWrite; b.typedArrays[recv] != 0 {
	} else if f := b.elemFB(); !write && f != nil {
		typed, known := f.TypedRead(pc)
		arrays = known && !typed
	} else if f := b.keyedWriteFB(); write && f != nil {
		keyed, known := f.KeyedWrite(pc)
		if arrays = known && !keyed; arrays && b.typedKindFB() != nil {
			// Unless native code has met a typed array there since.
			s, _ := b.typedKindFB().TypedKind(pc)
			arrays = s.Kinds == 0
		}
	}
	if arrays {
		return gd.guard(OpArrayOf, Ptr, kind, recv)
	}
	return gd.guard(OpIndexedOf, Ptr, kind, recv)
}

// KeyedWriteFeedback is Feedback that knows the element writes whose
// receivers have been objects native code does not store to -- an
// ordinary object's property by an index or a name, obj[i] = v -- which
// Go makes from native code (GoKeyedWrite); known is TypedRead's, but of a
// typed array native code met (TypedKindFeedback).
type KeyedWriteFeedback interface {
	KeyedWrite(pc int) (keyed, known bool)
}

// keyedWrite reports whether the element write at pc is made by Go from
// native code (KeyedWriteFeedback, GoKeyedWrite).
func (b *builder) keyedWrite(pc int) bool {
	if b.p.Code[pc].Op != ir.ArrayWrite || !b.goCalls() {
		return false
	}
	f := b.keyedWriteFB()
	if f == nil {
		return false
	}
	keyed, _ := f.KeyedWrite(pc)
	return keyed
}

// KeyedStoreFeedback is Feedback that knows the keyed stores' sites: an
// element's write (ir.ArrayWrite), o[k] = v, or a computed key's define,
// { [k]: v } or a class's field (a whole ir.Host of three operands: the
// object, the key, the value), whose cache remembers the keys it stored
// and, for each, the shapes it stored to (the VM's keyed store cache), as
// V8's keyed store inline caches remember the names and maps they met.
type KeyedStoreFeedback interface {
	KeyedStore(pc int) (KeyedStoreSite, bool)
}

// KeyedStoreSite is a keyed store's site: for each key it met, a string
// the VM's table of key strings names by its atom (Func's KeyAtoms), the
// write of that key as a named write's site has it -- Key its atom, the
// properties objects of Shape and of Cases' shapes have, the additions
// Add and Adds make, a define's marked so (PropertyAdd's Define, whose
// Key is the key's) where Define says the site is one.
//
// Names, where the VM gives it, is each key's string, as Keys has them, ""
// for an index's or a symbol's: a store of a string constant the builder
// knows is one of them is that key's store, at compile time
// (keyedStores).
type KeyedStoreSite struct {
	Keys   []PropertySite
	Names  []string
	Define bool
}

// keyedStore is the site of the keyed store at pc where native code can
// tell its keys -- the VM's table of key strings is the code's to read --
// and the store is the root frame's, whose block it splits (keyedStores).
func (b *builder) keyedStore(pc int) (KeyedStoreSite, bool) {
	if b.cur != b.root || b.f.KeyAtoms == 0 {
		return KeyedStoreSite{}, false
	}
	kf := b.keyedStoreFB()
	if kf == nil {
		return KeyedStoreSite{}, false
	}
	s, ok := kf.KeyedStore(pc)
	return s, ok && len(s.Keys) != 0
}

// keyedStores makes the stores of value to obj by key that site knows,
// ahead of the store the instruction makes otherwise: a branch for each of
// its keys on whether key is a string naming the key's atom (OpKeyIs), to
// the key's write of the shapes the site met (OpPropWrite, as a named
// write's site makes it), as V8's keyed store inline caches check the
// name, then the map. An object none of the key's shapes deoptimizes, as
// a named write's map check does, and so does a string none of the keys
// is that the VM's table of key strings names an atom by, the
// interpreter's store teaching the site's cache the pair for the code
// compiled next. Once the site has deoptimized (Generic), what the store of
// one of its keys does not find a shape for Go stores, on a branch of its
// own (keyedStoreGo), and such a key is stored as any other key is -- a
// string the table does not know, made anew for each store, no string at
// all: in the block keyedStores returns, where the instruction makes its
// store as it would have. The instructions after go on where all meet.
//
// A key that is a string constant one of the site's keys is (Names) is
// that key's store with no test of it, and stored reports true: the
// instruction's own store is not made. Its test would ask the VM's table
// of key strings, whose entries a string's address slots, so that where
// another string had evicted the constant's, the store went the way of a
// key the site never met and left native code, and the code was compiled
// again for what that taught, as run by run the table's evictions fell.
//
// A key that is no constant is tested so, the first test having Go look
// its string up and fill the table where it has no entry for it, or one
// that it names none (KeyIsFill): what the store does is what the key
// names. An entry evicted had made a key the site met one it never met,
// its store left native code, which the code learned from and was
// compiled again for; and a key it never met one stored as any key is,
// where it deoptimizes.
func (b *builder) keyedStores(blk *Block, site KeyedStoreSite, pc int, in ir.Instruction, obj, key, value *Value, gd *guarder, state func() *FrameState) (_ *Block, stored bool) {
	f := b.f
	var cont *Block
	generic := b.fb.Generic(pc)
	kind := ir.GuardExit
	if generic {
		kind = ir.HostExit
	}
	at := func(blk *Block, op Op, t Type, args ...*Value) *Value {
		v := f.newValue(blk, op, t, args...)
		v.Aux, v.State = int(kind), state()
		v.State.addUse()
		return v
	}
	store := func(blk *Block, ks PropertySite) *Block {
		object := at(blk, OpObjectOf, Ptr, obj)
		w := at(blk, OpPropWrite, None, object, value)
		w.Const, w.Index, w.Key = ir.Value{Bits: uint64(ks.Shape)}, int(ks.Index), ks.Key
		f.setProperty(w, nil, ks.Cases, ks.Add, ks.Adds)
		if generic && b.goCalls() && (!site.Define || b.wholeAt(pc)) {
			return b.keyedStoreGo(blk, site.Define, pc, in, obj, key, w, gd)
		}
		return blk
	}
	if text, ok := constKeyText(key); ok {
		for i, ks := range site.Keys {
			if i < len(site.Names) && site.Names[i] != "" && site.Names[i] == text {
				return store(blk, ks), true
			}
		}
	}
	for i, ks := range site.Keys {
		is := f.newValue(blk, OpKeyIs, Bool, key)
		is.Const = ir.Value{Bits: uint64(ks.Key)}
		if i == 0 {
			is.Index = KeyIsFill
		}
		yes, no, c := b.split(blk, is, true)
		if cont == nil {
			cont = c
		}
		store(yes, ks)
		blk = no
	}
	if !generic {
		// A key the site did not know, by its atom.
		known := f.newValue(blk, OpKeyIs, Bool, key)
		known.Index = KeyIsAny
		at(blk, OpCheckTrue, None, f.newValue(blk, OpBoxBool, Tagged, f.newValue(blk, OpNot, Bool, known)))
	}
	b.next = cont
	return blk, false
}

// keyedStoreGo has Go make what w, the store of one of a keyed store's keys
// to obj at pc, the last value of blk, does not: w says whether it left the
// store to Go, which a branch of its own makes (splitOn), as a megamorphic
// named write's does, native code going on in the block returned. An
// assignment is that megamorphic write, the key's name known where the
// key's test told it: the receiver's own table searched, and what the
// megamorphic cache has of any shape, which Go's store fills (GoKeyedWrite,
// the site's Key). A define's is the instruction run whole. Each object of a shape the site met after its
// guard failed had left native code at its store; and had the function
// been compiled again for each, as it was for a while, a parsed table's
// names, stored once each, would each have cost a compile.
func (b *builder) keyedStoreGo(blk *Block, define bool, pc int, in ir.Instruction, obj, key, w *Value, gd *guarder) *Block {
	f := b.f
	object, st := w.Args[0], w.State
	object.Index, w.Type = ObjectOfTry, Bool
	if !define {
		f.cache(w).Mega = true
	}
	miss, on := b.splitOn(blk, w)
	if define {
		was := gd.blk
		gd.blk = miss
		b.whole(miss, pc, in, gd)
		gd.blk = was
		return on
	}
	call := f.newValue(miss, OpCall, Tagged, obj, key, w.Args[1])
	call.Aux, call.State = int(ir.HostExit), st
	st.addUse()
	f.cache(call).Calls, call.Index = f.oneSite(CallSite{Go: GoKeyedWrite, Key: w.Key, ThisSlot: -1}), f.Keeps
	f.Keeps++
	return on
}

// constKeyText is the text of key where it is a string constant's, loaded
// from its cell (ir.StringConst), whose content the builder knows.
func constKeyText(key *Value) (string, bool) {
	if key.Op != OpLoadCell || len(key.Args) != 1 {
		return "", false
	}
	return key.Args[0].ConstString()
}

// StringElementFeedback is Feedback that knows the element reads whose
// receivers have been strings (OpStringChar): such a read is compiled for
// a string, which native code makes the element of, and any other
// receiver exits.
type StringElementFeedback interface {
	StringRead(pc int) bool
}

// stringReceiver reports whether the element read at pc is compiled for a
// string's (StringElementFeedback).
func (b *builder) stringReceiver(pc int) bool {
	f := b.stringElemFB()
	return f != nil && f.StringRead(pc)
}

// typedReceiver reports whether the element read at pc, of recv, is
// compiled to read a typed array's number: one that has met typed arrays
// (typedRead), or one of what a global read found holding a typed array
// (GlobalSite's Typed).
func (b *builder) typedReceiver(pc int, recv *Value) bool {
	return b.typedArrays[recv] != 0 || b.typedRead(pc)
}

// typedRead reports whether the element read at pc has met typed arrays
// (ElementFeedback).
func (b *builder) typedRead(pc int) bool {
	f := b.elemFB()
	if f == nil {
		return false
	}
	typed, _ := f.TypedRead(pc)
	return typed
}

// TypedKindFeedback is Feedback that knows, for an element read or write
// of a number at a PC, the element types of the typed arrays it has met
// (TypedSite): one that met a single type native code reads and writes
// is compiled for it, inline, the type checked, an Array's element out of
// line -- as V8's keyed loads and stores follow their feedback's elements
// kind -- and one that met none, or several, tells them apart as it runs.
type TypedKindFeedback interface {
	TypedKind(pc int) (TypedSite, bool)
}

// TypedSite is what an element read or write of a number has met of typed
// arrays: Kinds has bit 1<<k for each element type k (abi's Elem
// constants) it met. Cell is the address of a word, the VM's, that native
// code reads Kinds from as it runs and that Go sets another bit of
// (GoTypedRead, GoElemWrite, GoElemStore), which the code is compiled
// again for: a site's kinds are learned as its code runs, native code being
// the first to see most of them.
type TypedSite struct {
	// Nothing compares two sites: the compiler makes no equality function
	// of the struct, which has a hole.
	_     [0]func()
	Kinds uint16
	Cell  uintptr
	// Over says that a number the site stored has gone over an element
	// that was no number and no hole (abi.TypedCellOver, which GoElemWrite
	// sets): the site's store writes both words (StoreOver).
	Over bool
}

// typedSite gives v, an element read or write of a number at pc (OpElemRead,
// OpElemWrite, OpElemStore), what its site has met of typed arrays
// (TypedKindFeedback): its Const the site's cell, as an Opaque constant,
// and its Key the element types native code has inline for it (typedKey).
func (b *builder) typedSite(pc int, v *Value) {
	f := b.typedKindFB()
	if f == nil {
		return
	}
	s, ok := f.TypedKind(pc)
	if !ok || s.Cell == 0 {
		return
	}
	v.Const = ir.Value{Kind: ir.Opaque, Bits: uint64(s.Cell)}
	if s.Over && v.Op == OpElemStore {
		v.Index = StoreOver
	}
	if s.Kinds == 0 {
		// A site that has learned nothing, of what a global read, or a
		// captured binding's, found holding a typed array: compiled for
		// its type, which is the one to learn if the site meets another.
		if g := b.typedArrays[v.Args[0].Args[0]]; g != 0 && g != typedAny {
			s.Kinds = 1 << (g - 1)
		}
	}
	v.Key = typedKey(s.Kinds)
}

// typedKey is the Key of an element read or write of a number whose site has met
// typed arrays of kinds (TypedSite's Kinds): what TypedKindOf and
// TypedKindsOf read.
func typedKey(kinds uint16) uint32 {
	k := kinds & nativeKinds
	var half uint32
	if kinds>>abi.ElemFloat16&1 != 0 {
		half = typedHalf
	}
	switch {
	case k == 0:
		return half
	case kinds&(kinds-1) == 0:
		return uint32(bits.TrailingZeros16(k)) + 1
	case bits.OnesCount16(k) <= maxTypedInline:
		return uint32(k)<<typedKindsShift | half
	}
	return typedMany | half
}

// maxTypedInline is how many element types a site has cases of in line at the
// most: one that has met more goes to the routine of every type
// (abi.Encoding's TypedRead) at once.
const maxTypedInline = 4

// typedKindsShift is where in its Key an element read or write that has met
// several element types has them (TypedKindsOf), past one's (TypedKindOf).
const typedKindsShift = 8

// typedMany is the Key's bit of one that has met more than it has cases of
// (TypedMany), and typedHalf of one that has met Float16Arrays (TypedHalf).
const (
	typedMany = 1 << 31
	typedHalf = 1 << 30
)

// typedBigWrite reports whether the element write at pc is compiled to
// store a BigInt's low 64 bits (OpBigElemWrite): its site has met typed
// arrays of one element type, BigInt64Array's, or BigUint64Array's
// (unsigned), as native code learned them (TypedKindFeedback). Native
// code's store of any value (OpElemStore) stores none of their elements:
// Go stored each, at a call from native code, which made a BigInt64Array
// filled in a loop five times as slow with the JIT as without.
func (b *builder) typedBigWrite(pc int) (unsigned, ok bool) {
	f := b.typedKindFB()
	if f == nil {
		return false, false
	}
	s, ok := f.TypedKind(pc)
	switch {
	case !ok:
		return false, false
	case s.Kinds == 1<<abi.ElemBigInt64:
		return false, true
	case s.Kinds == 1<<abi.ElemBigUint64:
		return true, true
	}
	return false, false
}

// storesOver reports whether the element write at pc has stored a number
// over an element that was none (TypedSite's Over).
func (b *builder) storesOver(pc int) bool {
	f := b.typedKindFB()
	if f == nil {
		return false
	}
	s, ok := f.TypedKind(pc)
	return ok && s.Over
}

// typedAny is a builder's typedArrays' mark of a typed array whose element
// type the global read's site did not say.
const typedAny = 0xFF

// UpvalueTypedFeedback is Feedback that knows, for a read of a captured
// binding at a PC (ir.UpvalueRead), whether the binding holds a typed
// array as the code is compiled, and its element type plus one, or 0 where
// it is not one native code makes: an element read or write of what the
// read found is compiled as one of what a global read found holding a
// typed array is (GlobalSite's Typed and TypedKind). Emscripten's asm.js
// modules hold their heap's views in bindings their functions capture,
// which they read at every branch: learned as native code ran, site by
// site (TypedKindFeedback), each such function was compiled once more for
// it, and some more than once.
type UpvalueTypedFeedback interface {
	UpvalueTyped(pc int) (kind uint8, typed bool)
}

// typedUpvalue marks v, what the read of a captured binding at pc found,
// as a typed array where the binding holds one (UpvalueTypedFeedback), as
// what a global read found is marked.
func (b *builder) typedUpvalue(pc int, v *Value) {
	f := b.upvalueTypedFB()
	if f == nil {
		return
	}
	kind, typed := f.UpvalueTyped(pc)
	if !typed {
		return
	}
	if kind == 0 {
		kind = typedAny
	}
	if b.typedArrays == nil {
		b.typedArrays = map[*Value]uint8{}
	}
	b.typedArrays[v] = kind
}

// nativeKinds is the element types native code makes (nativeTyped), bit 1<<k for
// type k.
const nativeKinds = 1<<(abi.ElemFloat64+1) - 1 - 1<<abi.ElemFloat16

// nativeTyped reports whether native code reads and writes elements of
// type kind (abi's Elem constants) as numbers: every type but Float16's
// and the BigInt ones.
func nativeTyped(kind uint32) bool {
	return kind <= abi.ElemFloat64 && kind != abi.ElemFloat16
}

// TypedKindOf is the element type an element read or write of a number
// (OpElemRead, OpElemWrite, OpElemStore) is compiled for (typedSite), or
// -1 for any: the type its site has met alone.
func TypedKindOf(v *Value) int32 {
	if v.Key >= 1<<typedKindsShift {
		return -1
	}
	return int32(v.Key) - 1
}

// TypedKindsOf is the element types an element read or write of a number has
// cases of where it is compiled for no single one (TypedKindOf): bit 1<<k for
// type k, those native code makes of the ones its site has met, 2 to
// maxTypedInline of them or 1 beside ones it does not make, or 0.
func TypedKindsOf(v *Value) uint16 {
	return uint16(v.Key >> typedKindsShift)
}

// TypedMany reports whether an element read or write of a number has met more
// element types native code makes than it would have cases of (maxTypedInline).
func TypedMany(v *Value) bool {
	return v.Key&typedMany != 0
}

// TypedHalf reports whether an element read or write of a number compiled for no
// single type (TypedKindOf) has met Float16Arrays, whose elements Go makes.
func TypedHalf(v *Value) bool {
	return v.Key&typedHalf != 0
}

// TypedCellOf is the address of the cell an element read or write of a
// number learns the element types of its typed arrays in (TypedSite's
// Cell), or 0 for one that learns none.
func TypedCellOf(v *Value) uintptr {
	if v.Const.Kind != ir.Opaque {
		return 0
	}
	return uintptr(v.Const.Bits)
}

// keyedRead reports whether the element read at pc is made by Go from
// native code (KeyedFeedback, GoIndex).
func (b *builder) keyedRead(pc int) bool {
	in := b.p.Code[pc]
	if in.Op != ir.ArrayRead || !in.Reference || !b.goCalls() {
		return false
	}
	f := b.keyedFB()
	return f != nil && f.KeyedRead(pc)
}

// stringProperty is the feedback for a method read at pc whose receivers
// have been strings, or another primitive (PropertySite's Primitive), if
// any.
func (b *builder) stringProperty(pc int) (PropertySite, bool) {
	s, ok := b.stringPropertyAt(pc)
	if s == nil {
		return PropertySite{}, false
	}
	return *s, ok
}

// stringPropertyAt is stringProperty's answer where the frame keeps it,
// nil if pc is no reference read, as propertyAt is property's.
func (b *builder) stringPropertyAt(pc int) (*PropertySite, bool) {
	if b.p.Code[pc].Op != ir.ReferenceRead {
		return nil, false
	}
	f := b.stringFB()
	if f == nil {
		return nil, false
	}
	a := b.answer(pc)
	if a.asked&askedString == 0 {
		s, ok := f.StringProperty(pc)
		a.str, a.strOK, a.asked = s, ok && s.Shape != 0, a.asked|askedString
	}
	return &a.str, a.strOK
}

// LiteralFeedback is Feedback that knows object literals' sites (Literal)
// and what each of their fields adds (Define): the shape the literal's
// object has before it and the one after, a PropertyAdd with Define.
type LiteralFeedback interface {
	Literal(pc int) (LiteralSite, bool)
	Define(pc int) (*PropertyAdd, bool)
}

// CallSite is a function the VM has seen a call call whose native code a
// caller's may call (mir's native calls): the function object's address,
// which the call checks it calls; its closure's, for Go to make its frame
// from; the address of the cell its code's entry is in, 0 while it has
// none, and of the count of the calls made to it natively, if any, which
// the VM keeps alive; the call's argument count and whether it
// passes a receiver; the callee's parameters, locals and operand slots;
// its receiver's slot, or -1 if it reads none; and whether a receiver that
// is not an object needs coercing, which only Go does. A construction,
// `new`, has Pool, the address of the abi.ObjectPool its receiver comes
// from, and ProtoIndex and ProtoKey, where in the function's table its
// own prototype property is and its name, which the call checks holds the
// pool's prototype, and ProtoShape, the number of the layout the function has,
// which says that it is there, or 0; its result, if not an object, is the receiver. A
// leaf's call of Object.create (GoLeaf) may have Pool too, the objects
// native code makes it of (CreatePoolFeedback). One with
// Alloc is a built-in's with nothing to run, `new Array()`: its result is
// the pool's object, whose prototype the realm fixed. One with Receiver is a
// construction's receiver alone, taken from the pool once its function's
// prototype is checked as for a construction, the constructor then inlined
// (InlineSite's Construct). One with Via calls
// Function.prototype.call, at Via, of the function at Callee, its receiver:
// that function is called, with the first argument as its receiver and
// the others as its arguments. One with Push calls Array.prototype.push,
// the realm's, at Callee, with Argc arguments: on a dense array of its own,
// extensible, its length writable, with room for them all, whose
// prototypes are Protos with their shapes and no elements -- none with an
// indexed property a setter could be asked about -- the arguments are its
// new last elements, in their order, and the result its length. One with Pop calls Array.prototype.pop, the
// realm's, at Callee: on a dense array of the realm's prototype, Protos[0],
// its length writable, whose last element is not a hole, that element is
// the result, its cell undefined and the length one less.
type CallSite struct {
	Callee, Closure, Entry, Count uintptr
	Argc                          int
	Method                        bool
	// New marks a construction Go makes (GoCall at a new), Step a
	// for...of or for...in loop's step (GoCall at an ir.IterStep): its
	// cursor the one operand, the result the next value or, done, the
	// uninitialized value. Cursor marks a loop's step whose operand a
	// guard before it found a cursor (OpCursorOf), which the step's native
	// code then asks no more of; where that guard is before the loop, the
	// step has a second operand, the address of the cursor's state
	// (CursorState), which only native code reads.
	New, Step, Cursor bool
	// StepResult marks register code's loop's step's answer, of its
	// cursor and the result of its iterator's next, which native code
	// called (iterStep's userStep): Go's iterator protocol on it -- an
	// object, its done, then its value -- but where native code reads it,
	// a result of one of the layouts Results whose done is false or true;
	// the next value, or, done, the uninitialized value -- undefined for a
	// destructuring's step (Fill) -- the cursor marked done.
	StepResult bool
	Results    []ResultLayout
	// Iter, not 0, is the part of a for...of's start or of a cursor's
	// close this call of Go makes (abi.IterMethod and its kind), native
	// code calling the method between two (iterStart, iterClose).
	Iter uint8
	// FromPair marks an accessor's native call (Accessor) whose function
	// the accessor's pair has at run time (AccessorSite's Calls), found
	// right before it (OpAccessorFn), rather than Callee's.
	FromPair                     bool
	Params, LocalCount, MaxStack int
	ThisSlot                     int
	Coerce                       bool
	Pool                         uintptr
	ProtoIndex                   int
	ProtoKey                     uint32
	ProtoShape                   uint32
	Alloc                        bool
	Array                        bool
	PoolRoom                     uint8
	Receiver                     bool
	Via                          uintptr
	Push                         bool
	Protos                       [2]Holder
	Pop                          bool
	// Closes, for a scope's end (GoClose) in register code, is how many
	// registers from Argc it closes (close_regs's B), those alone; 0
	// closes every one from Argc on, as close_upvalues does.
	Closes int
	// StartOnly says the callee's code makes its locals past its
	// parameters undefined as it starts (Func's StartOnly): the call leaves
	// them to it.
	StartOnly bool
	// Forward marks apply_arguments, f.apply(x, arguments), in code that
	// hands on the arguments its frame was given (ir.Program's Forwards):
	// its operands f, apply and x -- Argc 2 -- the call checks apply is
	// Apply, the realm's Function.prototype.apply, and calls f, Callee's,
	// with x as its receiver and the frame's arguments, as many as its
	// context's Argc says, read from its Args (abi.Context), as V8's
	// CallForwardVarargs copies its caller's arguments to its callee's
	// frame. With Go (GoCall), Go makes it from those, as apply would. A
	// call none of its sites makes -- another function, a receiver Coerce
	// says Go coerces, more arguments than the context holds -- Go makes
	// where the sites are Generic, and leaves for the interpreter
	// otherwise, learning there what to call.
	Forward bool
	Apply   uintptr
	// Spread marks, of a Forward call, register code's call_spread,
	// f(...a): its operands f, the receiver and the array a -- Argc 2 --
	// it checks a is an array native code reads the elements of as its
	// iteration would (ArrayIter), of no more than the context has room
	// for, and calls f with them. Go makes the call of any other, whole.
	// Apply is 0, no apply being called; ArrayIter is 0 where a is an array
	// the code made for the call. Protos, where the realm's protector holds,
	// are the prototypes with no element an array with holes reads through
	// them; without, Go calls with such an array's elements.
	Spread bool
	// FrameArgs says the callee's code reads its call's arguments past its
	// parameters (ir.Program's FrameArgs): the call writes all Argc of
	// them, and their count, to its callee's context (abi.Context's Args
	// and Argc), as V8's call pushes them all, where Go finds them for the
	// frames it makes of the callee's level. Of a read of the function's
	// own arguments (GoArgument), it says its code reads them so: where it
	// runs as a native callee, its call wrote them to its context, which
	// native code reads them from (mir's argRead), as V8's code reads an
	// arguments object it never made from its frame.
	FrameArgs bool
	// Made, of a GoHost at a rest parameter or the arguments object
	// (FrameMadeFeedback), is what native code makes itself, from the
	// pool at Pool, where the code runs as a native callee, of the
	// arguments its call wrote to its context: a rest parameter's array of
	// those from MadeFrom, or an unmapped arguments object of all of them.
	Made     FrameMade
	MadeFrom int
	// Function says the callee's code reads its function object -- it
	// pushes it (push_callee), reads its home object (a super reference)
	// or names it (a mapped arguments object's callee): the call writes it
	// to its callee's context (abi.Context's Function), as a derived
	// construction's does, where Go finds it for the frames it makes of
	// the callee's level, as V8's frame has its function.
	Function bool
	// ReadsFunction, on register code's native call (Window), says the
	// callee's code reads its function object -- as Function's, or by its
	// register 0, a named function expression's own name: the call writes
	// it to the window's register 0, the register frame's place for it. A
	// call none of whose functions reads it writes it nowhere, and Go
	// gives a frame it makes of the callee's level the one its checks
	// found (abi.CallState's Callees).
	ReadsFunction bool
	// Parent, for a construction with a class whose constructor is the
	// one a class without one has, is the class it extends, whose
	// function Closure is: the call checks the callee's prototype is still
	// it, as super() reads it, and constructs as a construction with it
	// does, its receiver from Pool, made as the callee makes one.
	Parent uintptr
	// ByCode, where not 0, has the call check the register code the
	// callee's closure's template has, its address, one a function, and
	// that the closure's environment and realm are Env and Realm, rather
	// than that the callee is the object Callee: the closure, and its
	// captured bindings, are the callee's at run time. A template that has
	// no register code yet is none's: the call is Go's. A closure an
	// enclosing function makes at each of its calls is a new object each
	// time, the same function, as V8's calls check the function's code, not
	// the closure.
	//
	// A construction's (Pool) takes its object from the pool that Rooms, the
	// address of the runtime's pools of blank objects by the room each has
	// for properties, holds at the index the function's own layout says
	// (abi.Encoding's ShapePoolRoom), and Pool only marks it.
	ByCode, Env, Realm uintptr
	Rooms              uintptr
	// NewTarget, of a construction (Pool) or a super() (Super), says the
	// callee's code keeps its new.target in its header (abi's
	// LevelNewTarget): a derived constructor's, and one that reads
	// new.target or makes an arrow that does. The call writes it to its
	// callee's context (abi.Context's NewTarget), which the callee's entry
	// takes it from and leaves with none, so that a call, which writes
	// nothing, gives its callee undefined.
	NewTarget bool
	// MakersNewTarget, with ByCode, says the function is an arrow that
	// reads new.target, its maker's: undefined for one made in a call,
	// which is what native code gives it, and for one made in a
	// construction, a closure of the same code, what it captured, with
	// which Go calls it. The check of the code checks that the closure
	// captured none (abi.Encoding's ExtraRare).
	MakersNewTarget bool
	// Literal marks an object literal's object (ir.ObjectLiteral), the
	// pool's, with Alloc: no function, no operands; or an array literal's
	// (ir.ArrayLiteral), whose Argc operands are its elements -- none for
	// Shared's, whose array the pool holds whole (LiteralSite's Shared):
	// never left unmade (escape.go), which would make it empty.
	Literal, Shared bool
	// Reused, with Literal, is LiteralSite's: the object may be old.
	Reused bool
	// Fill, with Step, marks a destructuring's step (ir.IterStep's When),
	// whose result is undefined once the iterator is done, not the
	// uninitialized value a loop's step branches on.
	Fill bool
	// MapNexts, with Step, are the realm's Map and Set iterators' next
	// functions (MapStepFeedback): a cursor over an iterator whose next is
	// one of them native code steps itself, as V8 inlines a Map
	// iterator's next. Zero for none.
	MapNexts [2]uintptr
	// Gens, with Step, are the generators' functions the step has met
	// (GenStepFeedback), and GenNext the realm's %GeneratorPrototype%.next:
	// a cursor over a generator of one of them, whose next is GenNext,
	// suspended and not in a yield*, native code resumes by a native call
	// of the generator's code (Func's GenEntry), as V8's code calls a
	// generator's resumption -- the generator's value, or, once it
	// finishes, the step's done. On a method call Go makes (GoCall,
	// Method) of no argument or one, they are the generators the call has
	// met calling GenNext (GenStepFeedback at the call's PC), and Pool the
	// abi.ObjectPool of the result objects, { value, done }, the call
	// makes: a call of GenNext on a generator of one of them native code
	// makes by the same native call, its argument the value sent in, its
	// result the pool's next object, the value and the done written to it
	// (the VM's iterResult's layout) -- the realm's next's result,
	// which nothing could tell from it.
	Gens    []GenStep
	GenNext uintptr
	// GenIter, on a for...of's cursor's making Go makes (ForOf), is the
	// address of the VM's cache of how generators iterate, and GenIterFn
	// the realm's %IteratorPrototype%[Symbol.iterator], with GenNext the
	// realm's generators' next: of a generator with room for its loop's
	// cursor, which iterates as the intrinsics do -- no property of its
	// own, its prototype an ordinary object with none, the chain up from
	// that the cache's, valid, its next and Symbol.iterator the two --
	// native code makes the cursor the one in the generator's allocation.
	// Go makes any other.
	GenIter, GenIterFn uintptr
	// GenMake, on a call Go makes (GoCall), plain or a method's, is the
	// object of a synchronous generator function the call has met, whose
	// generators native code makes: a call of it takes its generator from
	// Pool, made as a call of it with no arguments makes one -- the
	// function's prototype, which the call checks its own property at
	// ProtoIndex, of the key ProtoKey, holds still, the pool's -- and
	// writes the call's receiver, or undefined, and its arguments, up to
	// the function's Params and LocalCount, to it. Go makes any other
	// call. GenArgAt is the place
	// of the first argument among the generator's values -- its window's
	// register 2 less the registers it does not keep -- and GenThisAt, where
	// not 0, one past the value the receiver is written to besides the
	// generator's this: a register generator's register 1.
	GenMake             uintptr
	GenArgAt, GenThisAt int
	// ForOf marks a for...of's or a destructuring's cursor made of the
	// iterable, its one operand; ForIn a for...in's, of the object.
	ForOf, ForIn bool
	// Rest marks a destructuring's rest element made of its cursor, the
	// one operand: the array of what the cursor has left (ir's IterStep,
	// Rest).
	Rest bool
	// Tail marks a callee whose function makes calls in tail position
	// (OpTailSelf), for which the call sets the callee's context's
	// TailFrame to TailFrame: false for a construction, or an arrow that
	// shares a derived constructor's this.
	Tail, TailFrame bool
	// Go marks a call of Go, not of a function, as V8's code calls a
	// runtime function: what Go does with the call's operands, which
	// native code passes as their words (abi.Context's GoOp).
	Go GoOp
	// Unfed, on a call of Go of a function or a construction (GoCall), says
	// the call has fed nothing the code may be compiled from: neither the
	// interpreter nor native code has made it. In the function's own frame the code
	// deoptimizes there (unfedCall), as V8's code does at a call of
	// insufficient feedback, the interpreter making the call and learning
	// its target; an inlined callee's copy makes the call of Go.
	Unfed bool
	// Release, for a BigInt's operator Go makes (GoArith, GoAdd), is what
	// of its operands' blocks Go may give back once it has made its result
	// (ReleaseLeft, bigRelease in bigint.go).
	Release uint8
	// Owned, for an addition (GoAdd), says its result may be grown in place
	// (ir's Instruction.Owned).
	Owned bool
	// Prefix places the unowned operand before the binding.
	Prefix bool
	// Big marks a BigInt's addition, subtraction, product, division or
	// remainder Go makes (GoArith; GoAdd at a site that met BigInts), which
	// the VM's leaf makes without Go's call where it can (abi.Encoding's
	// BigFast).
	Big bool
	// Generic, on a call's first site, has a function none of its sites
	// is called natively all the same, through its link, found from its
	// closure's hint (abi.HintTable), where its closure's environment and
	// realm are GenericEnv and GenericRealm, the caller's -- as V8's code
	// makes a call its feedback saw too many functions at, through the
	// code the function object points to.
	Generic bool
	// GenericMet, on a call's first site, says the call's feedback met a
	// function native callers never call, or more than the call holds --
	// not only as many as it holds, which Generic says too: a call of
	// several whose functions are all inlined makes its miss a call
	// through the link then (polyThrough), and leaves it to its guard's
	// exit otherwise, where a function past them is learned.
	GenericMet bool
	// Numbers marks the operands of a call of Go that native code converts
	// to strings where they are numbers (bit i the i'th operand's), as V8's
	// NumberToString converts them, all with the routine the code's sites
	// share (mir's numberStringCall). The one operand of an addition of
	// the empty string's constant (GoAdd), of a call of String or of
	// Number.prototype.toString (GoLeaf), of a template of one part
	// (GoConcat): its string is the call's result, the call Go's where it
	// is no number or one native code does not convert. Of an append to a
	// string (GoAppend, a binding's GoAdd): the appended operand's string
	// takes its place among the operands Go is given. Both operands of any
	// other addition (GoAdd): native code makes their sum where it is a
	// short string, of two strings or of a string and an int32, as V8's
	// StringAdd_CheckNone does (mir's stringAddCall).
	Numbers                  uint16
	GenericEnv, GenericRealm uintptr
	// Table, on a Generic call of typed code through a function table, is
	// the address of the table's TableLen abi.TableEntry: the function
	// none of its sites is is found there by the call's index into the
	// table (OpTableCallee), not by its hint. A call whose index the
	// build does not know is built without it.
	Table    uintptr
	TableLen int
	// ArrowThis marks a callee that is an arrow reading this: the call
	// gives it the this it captured, read from its function object
	// (abi.Encoding's FuncExtra), in place of its receiver, as the
	// interpreter's call does; one that shares a derived constructor's
	// binding the call leaves to Go.
	ArrowThis bool
	// PlainThis marks a plain call, no method's, of a callee that reads its
	// receiver: the call gives it undefined, or, Global not 0, that object,
	// the realm's global object a sloppy callee's this is coerced to, as
	// the interpreter's call gives it (callFunction).
	PlainThis bool
	Global    uintptr
	// Window, where not 0, marks a native call register code makes (its
	// ir.Instruction's Window) of a function that runs register code: one
	// past the caller's register the call's window starts at, the function
	// there, the receiver after it and the arguments from the third. The
	// callee's window is made at the VM's stack's top, past the caller's
	// window and the slots past it: the function in its register 0, the
	// receiver in 1 -- a method call's, or a plain call's undefined, global
	// object (PlainThis, Global) or captured this (ArrowThis) -- and the
	// arguments from 2, undefined in its parameters past them; its code's
	// call entry makes the rest of its registers undefined. Params is then
	// the callee's ParamBase and parameters, LocalCount its Regs, ThisSlot
	// -1: the frame is its window. The room the call checks is its link's
	// (abi.Encoding's LinkFrame), which its code's frame sets.
	Window int
	// Accessor marks a property's read (AccessorGet) or write (AccessorSet)
	// whose site found an accessor (AccessorSite), at its PC: a call of the
	// getter, or of the setter with the value, its result dropped. Its
	// operands are the receiver and, for a write, the value: no function,
	// which the guards before the call found is Callee's. With Go (GoCall),
	// Go makes the read or the write of Key, the property's atom, as the
	// interpreter would, whatever it finds.
	Accessor AccessorKind
	Key      uint32
	// TypeOf and InstanceOf mark a call of Go (GoCall) that is a typeof of
	// its one operand, or an instanceof of its two, the object and the
	// constructor, as V8's code calls its Typeof and InstanceOf builtins:
	// Go makes it, as the interpreter does -- an instanceof may run code,
	// a Symbol.hasInstance method or a proxy's trap.
	TypeOf, InstanceOf bool
	// Instr, where not 0, marks a call of Go (GoCall) that is an operation
	// Go makes, the VM's instruction at the call's PC (compile's
	// GoOperands) -- its opcode in Instr's low byte, its A operand in the
	// 24 bits above -- of its Argc operands, the top of the stack, its
	// result in their place: object spread and rest, array spread, a spread call,
	// a literal's computed key or __proto__ -- as V8's code calls its
	// CloneObject, CopyDataProperties and CallWithSpread builtins. Go makes
	// it without a frame where that runs no script, and with the code's
	// frame where it may.
	Instr int
	// Whole, of a call of Go (GoCall), is register code's instruction at
	// the call's PC that Go runs whole on the register frame (ir's Whole):
	// its operands the registers the instruction reads, in order, its
	// result the one it writes, the code going on after it, as V8's code
	// calls a runtime function for what it has no code of.
	Whole bool
	// Operate, of a Whole call of Go, is an arithmetic, bitwise or shift
	// operator (Operator) of whose operands one was an object
	// (ir.Instruction's Operate): of its two operands' values, an immediate
	// among them, as a comparison's (Compare), whose routine makes it too.
	// V8-like: V8's code calls its Add, Subtract and other builtins,
	// native code that calls an object's valueOf itself; ours is one
	// routine for all of them, which calls Go for what it does not make.
	Operate bool
	// Compare, of a call of Go (GoCall), is a branch's comparison Go makes
	// whole (ir's Whole on a Branch) -- a relational one, or a loose
	// equality (Operator) -- of its two operands, the left and the right,
	// as values, not registers: its result the comparison's, a boolean.
	// Go compares them without a frame where neither converts by running
	// script, and with the code's frame where one may (the VM's
	// jitRegCompareMade). V8-like: V8's code calls its LessThan builtin,
	// native code that calls an object's valueOf itself. The call goes
	// to its routine (abi.GoStubCompare), not through the dispatch of
	// every kind of call of Go, nor the register instruction's decoding.
	Compare  bool
	Operator ir.Operator
	// Form is what an Operate makes beside its Operator, or in its place
	// (ir.Form).
	Form ir.Form
	// StringSelf, of an operation Go makes (Instr) of one operand, says its
	// result is the operand itself where that is a string -- a computed
	// key's conversion, to_property_key -- which native code tests,
	// calling Go for any other.
	StringSelf bool
	// Copies, of an object spread Go makes (Instr, copy_data_props), is
	// the address of the VM's table of spreads by layout (abi's CopyBits),
	// by which native code makes one it finds there, as V8's CloneObjectIC
	// copies a fast object by its map, calling Go for any other.
	Copies uintptr
	// ObjectRest, of an object pattern's rest Go makes (object_rest), is the
	// address of the realm's Object.prototype, its prototype: native code
	// makes one of the source's layout and the keys left out as Go made one
	// before (abi's RestKeys), calling Go for any other.
	ObjectRest uintptr
	// DefineNext, of a literal's field Go defines (Instr, define_field),
	// has native code define it where the object's shape's first
	// transition is by the field's key, Key, with the default attributes,
	// as the VM's appendTransition does -- the object of a layout no plan
	// knows, past a spread or a computed key -- calling Go otherwise.
	DefineNext bool
	// ArrayIter, of an array's spread Go makes (Instr, array_spread or
	// spread_iter), is the address of where the VM's arrays find their
	// iteration's methods (abi's IterCellArray): native code copies the
	// elements of an array that iterates as Array.prototype's intrinsics
	// do, no hole among them, into room the array spread into has, as V8's
	// code spreads a fast array under its ArrayIteratorProtector, calling
	// Go for any other. Append, of an element's (array_push), has native
	// code append it where the array has room.
	ArrayIter uintptr
	Append    bool
	// Super marks a call of Go (GoCall) that is a derived constructor's
	// super(...) of its Argc operands, the arguments -- no function among
	// them -- as V8's code calls the parent constructor: Go makes it on
	// the code's own frame, binding its this, which is the result and
	// which the this slot takes. Its first operand is the this slot, the
	// uninitialized value unless an earlier super() bound it. Register
	// code's (Window) has the same operands, the arguments from its
	// instruction's Left, the result its Dest's, register 1's and the this
	// slot's (superCall); natively, the parent's window is made with the
	// function whose code runs in register 0 and the instance in 1.
	//
	// One native code makes (Go 0) has a site for each parent it met, up to
	// as many as a call's functions: the parent is the prototype of the
	// function running (abi.Context's Function), whichever closure of the
	// code's that is, read at every super(), and is the site's Callee, whose
	// own prototype is Parent past a class with no constructor of its own;
	// or it runs the site's code (ByCode). Its code is called as a
	// construction's, its this the instance (abi.Context's Instance), or, a
	// derived parent's, unbound with that instance; the result, an object
	// or else the instance, is the this it binds. A parent none of the sites
	// is, and a second super(), Go's (GoCall), from native code.
	Super bool
	// Derived marks a construction (Pool) whose callee's code is a derived
	// constructor's (ir.Program's DerivedConstructor): the pool's object is
	// the callee's instance, not its receiver -- its this is unbound until
	// its super() binds it (abi.Context's Instance) -- and its result is
	// always an object. Unmade marks one with no object: the constructors
	// its super() comes to end in a built-in, which makes it. Its instance
	// is undefined, nothing is taken from Pool, which only marks a
	// construction, nor the callee's prototype property read.
	Derived, Unmade bool
	// Captures, of a closure Go makes (GoClosure) that has a Pool, says
	// natively: the closure is the pool's next object, made as the VM
	// makes the function, its captured bindings' cells unwritten, and
	// native code writes each in order -- index<<1|1 the code's own cell
	// of a captured local's (abi.Context's Cells), index<<1 a captured
	// binding's of its own (Upvalues) -- as V8's code allocates a closure
	// in its context (FastNewClosure). LexThis marks an arrow, whose this
	// native code writes: the code's receiver, its context's (abi.Context's
	// This), which a native call writes and Go's entry does for such code.
	// Go makes it where the pool is empty -- and
	// fills the pool again. Of an entry's cells (GoCells) that have a
	// Pool, it is the cells' locals (CellsFeedback): native code takes a
	// block of them from the pool, its cells linked, and writes each
	// cell's value -- the argument, |1, or undefined -- as V8's code
	// allocates a function's context, where its context is a native
	// call's; Go makes them otherwise, and fills the pool again. Of a
	// scope's end (GoClose) in such code, they are the same, the function's
	// pool and its cells' locals: native code gives each local from Argc
	// on a fresh cell, its block's, holding what the old one held, which it
	// closes, as V8's code allocates a block's context at each iteration.
	Captures []int32
	LexThis  bool
	// LexThisReg, with LexThis, says the arrow's this is the frame's
	// register 1, where register code has its this -- as the VM's
	// closure_w takes it -- not the context's This.
	LexThisReg bool
	// LexThisAt, with LexThis, is where in the arrow, past its captured
	// bindings, native code writes the this.
	LexThisAt int32
	// Leaf, of a leaf's call (GoLeaf), is the address of the function the
	// call checked it calls (OpSameObject's), which the VM keeps alive with
	// the code: Go takes the leaf from there (abi.GoCallState's Leaf), and
	// the call writes no operand for it.
	Leaf uintptr
	// TailBuiltin, of a call of Go in tail position (Go's GoCall), says
	// the call learned a built-in it calls directly -- not through
	// Function.prototype.call, nor a function of script's: deep in the
	// stack, the call of Go is made there too (OpTailSelf's TailGo), Go
	// giving the frame up.
	TailBuiltin bool
	// Deep, of a closure Go makes (GoClosure), marks the root's closure
	// planning left unmade (calledClosures), made where a call made
	// natively with its inlined frame left out takes it (leftOutMakes):
	// natively from its pool, or else the call leaves at its state --
	// never by Go's call, which makes a closure on the root's frame, at
	// the root's instruction, where the make is in a callee's.
	Deep bool
	// GoWindow, of a call of Go of a function, plain or a method's (Go's
	// GoCall), says the call learned a built-in it calls directly: its
	// operands go to the callee's window past the VM's stack's top, in
	// memory a collection visits, where Go calls the built-in on them in
	// place (abi.GoOpWindow), not to the context's GoArgs, which Go would
	// copy there.
	GoWindow bool
	// Builtin, of such a call (GoWindow), is the address of the built-in
	// the site learned, which the VM keeps alive with the code and found
	// fit for the call to make it so -- of the code's realm, with a native
	// body, none of Math's, not bound, at a register call of no marks --
	// as V8's code calls a C++ builtin its feedback settled on through its
	// entry fixed at compile time, guarded by the target's compare
	// (js-call-reducer.cc's CheckIf kWrongCallTarget): the code compares
	// the call's function with it and, the same, calls Go's routine that
	// asks nothing of the site (abi.GoStubBuiltin); any other function, the
	// way a call of Go of a function goes. 0 for none.
	Builtin uintptr
	// Unused, of a leaf's call (GoLeaf), says that nothing reads its result
	// but, at most, whether it is truthy (resultUnused): the instruction
	// after the call drops it, branches on it -- keeping it only where it
	// is falsy -- or negates it. Go may then give back, for an object the
	// leaf would make, another object that nothing else can reach
	// (abi.GoCallState's Unused).
	Unused bool
	// LeafKind, of a leaf's call (Go GoLeaf), is its built-in's kind
	// (Feedback's LeafKind): the backend calls a RegExp's or a join's of
	// their own native routines (abi.GoStubs) rather than LeafFast.
	LeafKind LeafKind
	// LeafWrites, of a leaf's call, is what it writes (allocOnly,
	// movesElements).
	LeafWrites Writes
	// Reuse, of a leaf's call of exec, is what ExecReuseFeedback says of
	// the call (abi.GoCallState's Reuse): its array made again in the
	// memory of the call's last, by the frame that made the last. It takes
	// the word Unused leaves.
	Reuse uint32
	// Give, of register code's method call of Go at regexp_lit's
	// expansion (Window), is the address of the abi.ObjectPool of the
	// literal whose RegExp, the pool's next object, is its receiver, which
	// nothing but the call reaches: a leaf's call of it (GoLeaf) has Go
	// give the receiver back to the pool once the leaf has returned, as
	// its call of Go of the same call gives the literal its RegExp back
	// (abi.GoCallState's Give). Of a leaf's call of Object.create with
	// Pool (CreatePoolFeedback), it is that pool, which Go fills again as
	// its leaf makes an object of the pool's prototype.
	Give uintptr
}

// ClosureSite is a closure's site that native code makes the closure at
// (ClosureFeedback): the address of the abi.ObjectPool its closures come
// from, which the VM keeps alive, and CallSite's Captures, LexThis,
// LexThisReg and LexThisAt.
type ClosureSite struct {
	Pool       uintptr
	Captures   []int32
	LexThis    bool
	LexThisReg bool
	LexThisAt  int32
}

// FrameMade is what native code makes of a frame's arguments itself
// (CallSite's Made): none, a rest parameter's array, an unmapped arguments
// object.
type FrameMade uint8

const (
	MadeNone FrameMade = iota
	MadeRest
	MadeArguments
)

// FrameMadeSite is FrameMadeFeedback's answer: what native code makes at
// a rest parameter or the arguments object, from the pool at Pool, an
// abi.ObjectPool the VM keeps alive -- `new Array(n)`'s arrays of its
// Room, or arguments objects of their Room's elements -- and, of a rest
// parameter, the first argument its array holds.
type FrameMadeSite struct {
	Pool uintptr
	Made FrameMade
	From int
}

// FrameMadeFeedback is Feedback that knows where native code may make a
// rest parameter's array or an arguments object itself (CallSite's Made):
// the one at pc, of code that keeps its arguments (ir.Program's
// FrameArgs), as V8's code allocates them inline from its frame.
type FrameMadeFeedback interface {
	FrameMade(pc int) (FrameMadeSite, bool)
}

// ClosureFeedback is Feedback that knows the closures native code may make
// from a pool (CallSite's Captures): the one at pc, of code whose captured
// locals are in cells of their own (ir.Program's Cells).
type ClosureFeedback interface {
	Closure(pc int) (ClosureSite, bool)
}

// CellsFeedback is Feedback that knows where native code takes the cells
// of code whose captured locals are in cells of their own (ir.Program's
// Cells) from, at its entries' GoCells: the address of the abi.ObjectPool
// of the function's cells, which the VM keeps alive, and the cells' locals
// in order, each slot<<1, |1 a parameter's, whose cell starts with the
// argument (CallSite's Captures).
type CellsFeedback interface {
	CellsPool() (pool uintptr, cells []int32, ok bool)
}

// AccessorKind is the kind of a call an accessor's read or write makes
// (CallSite's Accessor): none, a getter's or a setter's.
type AccessorKind uint8

const (
	AccessorNone AccessorKind = iota
	AccessorGet
	AccessorSet
)

// GoOp is what a call of Go does (CallSite's Go).
type GoOp uint8

// GoAdd is +, an operand possibly a string (ir.StringAdd): Go makes it of
// primitives; an object, whose conversion may run anything, or a symbol,
// which throws, it leaves to an exit, after which Go makes it. GoRefill
// fills an object pool that ran out again (abi.ObjectPool's Source), its
// address the first operand's Ref (abi.GoArg): a call that takes from one
// makes it, and is made again from its start.
//
// GoCall is a call, a method call or a construction -- the call at the
// state's PC -- that Go makes with the operands, from the function or the
// receiver on, as V8's code calls a function it has no code of its own
// for: Go runs it, the callee's own native code or the interpreter, and
// native code goes on with its result. Go refuses one native code does
// not make at its function's own level (a native call's callee); one that
// threw, or after which the code is to be compiled again, it makes and
// leaves for Go to finish at the call's exit.
//
// GoPow is Math.pow of the two operands, float64s, where its answer is
// not exact (OpPowF64), as V8's code calls its ieee754 pow: Go writes it
// over the first. GoMath, GoAtan2 and GoHypot are a Math
// function too (OpMathCall): GoMath's of one number, which of the VM's
// the second operand says.
//
// GoMod is JavaScript's % of the two operands, float64s, where they are
// not integers native code divides (OpModF64), as V8's code calls its
// fmod: Go writes it over the first.
//
// GoPoll is a loop's back edge whose budget ran out: Go gives it another
// and checks for an interrupt, as V8's code calls its StackGuard, and native
// code goes on at the loop's header; Go refuses it, for the code to leave
// there, if one is due.
//
// GoTailTo is a call in tail position, deep in the stack, of another
// function's register code in a frame Go entered the code with (its
// context's ReturnTo 0): Go gives the frame to the callee, whose function
// object the context's CallCallee holds and whose receiver its GoArgs[1]
// does -- undefined where the index's bit 0 says so -- as the
// interpreter's regTailTo gives it, the run's frame and code the callee's
// from then on, and native code then jumps to the callee's code in place;
// Go refuses it, for the code to leave at the call, where the interpreter
// would make it.
//
// GoElemWrite is a store of a number to an element native code does not
// make (OpElemWrite): to a hole, or at the array's length, which grows it,
// as V8's code calls its grow stub; or to a typed array's element where
// native code does not find the view in its buffer -- before Go has looked
// at it -- or does not convert to the element's type. The operands are the
// array, the key and the value, float64s, and, in the fourth's Ref, the
// site's cell (TypedCellOf), or 0, in which Go sets the bit of a typed array's
// element type it had none of, for the code to be compiled again for it, and
// abi.TypedCellOver where the number went over an element that was none, for
// the code to be compiled again to store it natively (StoreOver); Go refuses
// a store that could run a script or throw. Not a write with checks
// (storeChecks): Go's store writes over any element and grows the array,
// moving its elements, under a reference live after it that was read from
// one; such a write exits instead.
//
// GoElemStore is GoElemWrite for any value (OpElemStore): its third
// operand is the value, and its fourth's Ref the
// site's cell (TypedCellOf), or 0, in which Go sets the bit of the
// element type of a typed array it stores in, as GoElemWrite does, a BigInt's too,
// for the code to be compiled again to store it natively
// (OpBigElemWrite). Either store into an array a loop made (StoreFresh, the
// operation's index 1) Go appends at the array's length as
// CreateDataProperty defines it, whatever the prototypes hold.
//
// GoTypedRead is a typed array's element native code does not read
// (OpElemRead): before Go has looked at the view, of a type the site has not
// met yet, whose bit Go sets in the site's cell, the third operand's Ref
// (TypedCellOf), or 0, for the code to be compiled again for it, or of one native
// code does not convert. Go writes it over the first operand, the typed array,
// the key the second, a float64; it refuses an element that is not a
// number -- a BigInt, an index the view does not have.
//
// GoElemCell is an element read as a reference that native code does not
// find -- past the array's length, or a hole: Go says whether it is
// undefined with nothing to ask, the array's chain holding no element and
// no index, the first operand the array, the second the key, a float64;
// the read is then from Encoding's UndefinedCell.
//
// GoStringAbsent is a string's element read (OpStringChar) at an index
// past the string's end: Go says whether it is undefined with nothing to
// ask, String.prototype and its chain holding no element and no index,
// the first operand the string, the second the key, a float64;
// the read is then from Encoding's UndefinedCell, as GoElemCell's is.
//
// GoConcat is concat (ir.StringConcat): Go converts its Argc operands to
// strings and joins them, as GoAdd adds; what could run code or throw it
// leaves to an exit, after which Go makes it.
//
// GoIndex is an element read as it is (ir.Instruction's Reference) of
// any receiver and key, the first operand and the second, as V8's code
// calls its generic keyed load: Go reads an object's property by a string
// key, or its element by an integer, where that runs nothing -- a data
// property, found by the realm's shared property cache, or a dense
// array's or a typed array's element -- and refuses any other, which
// leaves for Go to read after an exit, native code going on after it.
//
// GoAppend is GoAdd of a loop's string builder (stringBuilders): its
// first operand is the string the loop builds, which nothing but its
// appends uses in the loop. Go appends the second operand, a primitive, to
// it in place where it is a building string -- one an append made, which
// nothing has frozen (OpFreeze) or seen since, Go freezing every one
// native code leaves for it with -- and otherwise makes it a building
// string of the two, the first its left side, copied nowhere. Its result
// is the string, the same one each time. What GoAdd refuses it refuses.
//
// GoCompare is a relational comparison, <, <=, > or >= -- ir's Operator
// in Argc -- of two primitives, whose answer is a boolean, as V8's code
// calls its StringLessThan builtin: one whose guard has failed, an operand
// not a number -- a lexer's c >= 'a' of a string's character, which had
// left native code at every turn for Go to compare -- and what Go refuses,
// an operand converted by calling something, leaves for Go after an exit.
//
// GoRandom fills Math.random's cache again (OpRandomF64), which native
// code found empty, as V8's code calls its runtime to: Go writes the next
// number over the first operand.
//
// GoNumber is ToNumber of an arithmetic operation's operand that is no
// number nor an oddball (OpOddballF64 at a site whose guard has failed),
// as V8's code calls its NonNumberToNumber builtin: Go writes the
// first operand's number over it -- a string's, parsed -- and
// refuses one whose conversion could run code or throws, an object, a
// symbol, a BigInt, which leaves for Go to make the operation after an
// exit.
//
// GoEqual is == or ===, strictly if the operation's index is 1, of the
// first and second operands where native code does not compare them
// (OpEqTagged): strings it does not compare inline, a number and a string,
// a BigInt and a string -- what equality converts runs nothing -- as V8's
// code calls its Equal builtin. Go writes 1 or 0 over the first operand,
// and refuses an object compared loosely with a primitive
// that is not null or undefined, whose conversion may run code.
//
// GoCells makes the cells of code whose captured locals are in cells of
// their own (ir.Program's Cells), at each of its entries, as V8's code
// allocates a function's context: abi.Context's Cells. It writes no keep
// cell.
//
// GoHas is in (ir.HasProperty), the key the first operand and the object
// the second, as V8's code calls its HasProperty builtin: Go searches the
// object and its chain, as the interpreter does, where that runs nothing
// and throws nothing -- an object none of whose chain is a proxy or a
// module namespace, by a key that is no object -- and writes the boolean
// to the call's keep cell. It refuses the rest: a proxy's has trap, a
// namespace's deferred evaluation, a key whose conversion calls its
// toString or Symbol.toPrimitive, a right operand that is no object,
// which throws; those leave for Go to make after an exit, native code
// going on after it. With HasPrivate, its CallSite's Argc, it is #x in o,
// the key a private name's symbol: Go searches the object's own table, a
// proxy's own included, which runs nothing, and refuses only a right
// operand that is no object. Where it finds the member the site learns
// the object's shape, for the code compiled next -- with HasPrivateTold,
// nothing: a site that has given up, or that has met keys of several
// evaluations.
//
// GoDelete is delete (ir.DeleteProperty), the object the first operand and
// the key the second, as V8's code calls its DeleteProperty builtin, and
// GoDeleteStrict is the same in strict code: Go deletes the object's own
// property as the interpreter does, where that runs nothing and throws
// nothing -- an ordinary object's or an array's, by a key that is no
// object -- and writes whether it is gone to the call's keep cell. It
// refuses the rest: a proxy's deleteProperty trap, a module namespace's
// deferred evaluation, a typed array's, a string wrapper's or a mapped
// arguments object's, a key whose conversion calls its toString or
// Symbol.toPrimitive, a base that is no object, and, in strict code, a
// property that cannot be deleted, which throws; those leave for Go to
// make after an exit, native code going on after it. A refused deletion
// has changed nothing. What it deletes changes the object's shape, as a
// call of any function may, which every property operation after it
// checks again, and clears the property's cell, which a value used after
// it may have been read from: it is a store of any key to the analyses
// (allocOnly, keepAcrossStores), which keep such a value first.
//
// GoClosure makes the function of constant Argc on the code's own frame
// (ir.Closure), capturing its locals there, and GoClose closes what
// closures captured of locals Argc on (ir.CloseUpvalues): both Go's, on
// the frame Go entered the code with, and refused on any other -- a native
// callee's -- which leaves for Go to make them after an exit.
//
// GoIndexOf is a search, String.prototype's or Array.prototype's indexOf,
// lastIndexOf or includes -- which, the VM's kind of it in Argc's bits past
// IndexOfFrom -- of the first operand, for the second, from the third's
// position if the call gives one (IndexOfFrom), as V8's code calls its
// StringIndexOf and ArrayIndexOf builtins: Go answers it as the built-in
// does where that runs nothing -- a string searched for a primitive that
// is no symbol, an array of the realm's, dense, whose prototypes hold no
// index, a position such a primitive -- and writes the index, or the
// boolean, to the call's keep cell. It refuses the rest, which leaves for
// Go to make the call after an exit.
//
// GoNewArray makes the array a loop of map or filter fills (forEachCall),
// as their ArraySpeciesCreate makes it, the array they are called on the
// first operand and its length the second: an Array of no length, with
// room for that many elements if Argc has NewArrayRoom, map's, where the
// array's species is Array's -- no constructor of its own,
// Array.prototype's and Array[Symbol.species] as they were made -- as
// V8's code checks its ArraySpeciesProtector. It refuses any other, which
// leaves the call for Go to make after an exit. With NewArrayTyped the
// first operand is a typed array: map's is a typed array of its type and
// the length, filter's an Array of no length; with NewArrayFill too, the
// second operand is that Array, and filter's result is made of its
// elements, as %TypedArray%.prototype.filter makes it after its loop --
// each where the typed array's species is its type's own constructor, its
// prototype's constructor and %TypedArray%[Symbol.species] as they were
// made.
//
// GoArith is an arithmetic, bitwise or shift operator -- ir's Operator in
// Argc -- of two BigInts, at a site that met BigInts and whose speculation
// failed (BigIntFeedback), as V8's code calls its BigInt builtins: Go writes
// the result to the call's keep cell where the operation throws nothing --
// no result past BigInt's size limit, no division by zero -- and refuses
// the rest, an operand no BigInt among them, which leave for Go to make the
// operation after an exit.
//
// GoKeyedWrite is an element's write (ir.ArrayWrite) of the third operand
// to any receiver, the first, by any key, the second, as V8's code calls
// its generic keyed store: Go stores where that runs nothing and throws
// nothing -- an ordinary object's own writable data property, or a new
// one where nothing up its chain intercepts it, by an index or a name; an
// array's element as GoElemStore stores one -- and refuses the rest, which
// leaves for Go to store after an exit, native code going on after it.
//
// GoBigString is x.toString() or x.toString(radix) of a BigInt, the realm's
// BigInt.prototype.toString called (BigStringFeedback): Go writes the
// string to the call's keep cell -- of a radix undefined, or an integer
// from 2 to 36 -- and refuses any other receiver or radix, which leave the
// call for Go to make after an exit. Argc is the call's arguments.
//
// GoLeaf is a call of a leaf, a built-in that runs no script where its
// check passes (LeafFeedback): the function the first operand, which the
// call has checked it calls, the receiver the second of a method call
// (Method), the Argc arguments past them. Go applies it as the interpreter
// does, without a frame -- the built-in's own function where its check passes,
// or the leaf's own -- with nothing to find out of the call first, as V8's
// code calls a fast API function with no frame of JavaScript's, and
// writes its result to the call's keep cell; what it refuses leaves for Go
// to make the call after an exit.
//
// GoTypedView is a typed array, the first operand, whose
// copy of where its elements are and how many (abi.Encoding's TypedElems
// and TypedLength) is of an epoch before the context's TypedEpoch: a
// buffer's bytes have moved or changed length, or been detached, since.
// Go copies them anew, as of the epoch now, for native code to read them
// again; it refuses only what is no typed array.
//
// GoIterClose closes a cursor OpIterClosed finds open, its one operand,
// where closing it runs no script: a generator's of register code,
// suspended at a yield no handler of its holds -- no finally clause, no
// loop's iterator to close, no disposal -- whose return path returns at
// once, its iterator's return the realm's own. Go finishes the generator
// as the return would, and the cursor is done; it refuses any other, which
// leaves for Go to close after an exit.
//
// GoKeyFill is a keyed store's test of its key (OpKeyIs's KeyIsFill)
// whose string the VM's table of key strings has no entry for, or one of
// none: Go looks the string's atom up -- making none -- and remembers it
// in the table, or that it names none, as a property read's conversion of
// the key does, the string the first operand; and writes 1
// over it where the string names the atom the second operand is
// -- with the call's index KeyIsAny, any atom but an index's
// -- and 0 otherwise. It runs nothing and never refuses.
//
// GoCharCode is the code unit at an index of a string native code does
// not read a unit of in place -- a rope, or a flat string whose code
// units are not made -- for OpStringCode, OpStringChar and
// OpSubstringChar: Go flattens the string or makes its units, as the
// interpreter's charCodeAt does, the string the first operand and the
// index, below its length, the second, an integer, and writes the unit
// over the first. It runs nothing, learns nothing and never refuses.
//
// GoAwait is what an async function's await of an object, its one
// operand, goes on with in place (OpAwaitReady): a fulfilled promise of
// the realm's own constructor's value, as the interpreter's await finds it
// (the VM's regSettled), which Go writes to the call's keep cell. It runs
// no script, and refuses anything else, which leaves for Go to suspend the
// frame at the await after an exit.
//
// GoAddProp is a write's addition of its property along its transition
// (OpPropWrite's PropertyAdd) to an object whose table has no room for
// it, the code having checked all else the addition asks -- the object of
// the shape it adds to, extensible, its prototypes those of the
// transition: Go gives the object room and adds the property as the
// interpreter's write does, the object the first operand, the value the
// second, the next shape's address the third
// and the key's atom the operation's index. It refuses, changing
// nothing, where the object is no ordinary one, where its shape's
// transition by the key is not to that shape, where code depends on the
// object's layout, or where the room would take values out of an object at
// a layout code relies on keeping them there (the VM's jitBreaksCode and
// jitApartBreaks); the code then leaves at the write, for Go to make it
// after the exit. It looks for the key nowhere, the code having compared
// the shapes that say it is not there. It runs nothing and throws nothing.
const (
	GoAdd GoOp = 1 + iota
	GoRefill
	GoPow
	GoMath
	GoAtan2
	GoHypot
	GoCall
	GoMod
	GoPoll
	GoElemWrite
	GoElemCell
	GoConcat
	GoClosure
	GoClose
	GoTypedRead
	GoElemStore
	GoIndex
	GoAppend
	GoCompare
	GoRandom
	GoNumber
	GoEqual
	GoCells
	GoHas
	GoDelete
	GoDeleteStrict
	GoNewArray
	GoIndexOf
	GoArith
	GoKeyedWrite
	GoBigString
	GoLeaf
	GoArgument
	GoHost
	GoStringAbsent
	GoIterResult
	GoTypedView
	GoIterClose
	GoAwait
	GoKeyFill
	GoCharCode
	GoTailTo
	GoAddProp
	// GoBigBox materializes a 64-bit unboxed BigInt (GoArgs[0].Num, unsigned
	// when index != 0) as a HeapBigInt in the call's keep cell when it overflows
	// EngineHeap's 50-bit ShortBigInt and the inline nursery bump path is full.
	GoBigBox
	// goOps is past the last.
	goOps
)

// TailToOp is GoTailTo's operation for a call at register pc of the code
// the frame runs, this saying the receiver is undefined: the pc in the
// index's bits past the first, which is this's -- not the call's PC, which
// a call of Go that sets it leaves in the context's ExitPC for exits after
// it, of the code the frame is given to then.
func TailToOp(this bool, pc uint32) uint64 {
	op := uint64(GoTailTo) | uint64(pc)<<(abi.GoOpIndexShift+1)
	if this {
		op |= 1 << abi.GoOpIndexShift
	}
	return op
}

// GoNewArray's flags, in its CallSite's Argc. With NewArraySort, the
// first operand is what a sort is called on, a typed array of a number
// type (NewArrayTyped) or an Array: Go makes the Float64Array of twice
// its length whose first half holds its elements, as numbers, where every
// one is a number the array has, and refuses anything else; with
// NewArrayFill too, the second operand is that Float64Array, whose first
// half Go writes back to the array, in order, its result the array.
const (
	NewArrayRoom = 1 << iota
	NewArrayTyped
	NewArrayFill
	NewArraySort
)

// GoIterResult is the result object of a call of a generator's next
// native code made (CallSite's Gens on a call), { value, done }, of its
// first operand, the value, and its second, the done, a boolean's word:
// Go makes it as the realm's next makes it, and fills the call's pool of
// them, its third operand's Ref, if it ran out. Go refuses nothing.

// GoArgument is arguments[k] in a function's own code (ir.ArgumentRead
// at the root), of two operands, the key and the local the arguments
// object is kept in once made: Go reads the frame's argument k, where the
// object is not made and k is an index of the arguments; with Argc 1, its
// one operand that local, arguments.length, their count. Go refuses the
// rest, and the code leaves for Go to make it there: the object
// made, an index past the arguments, any other key. Where the code runs
// as a native callee and keeps its arguments (CallSite's FrameArgs),
// native code reads them itself from its context, as its call wrote
// them, and calls Go only for what it does not read: a parameter a mapped
// object would alias, a key that is no index of them, the object made.

// GoHost is an instruction of a function's own code that reads only its
// Argc operands and the frame Go entered the code with (ir.Instruction's
// Frame) -- new.target, a rest parameter's array, the arguments object --
// which Go makes there, as the interpreter does, from native code, running
// nothing, and refuses for any other instruction. What was read before it is
// kept as across a call that writes anything (allocOnly), out of caution.
// Its result, where the instruction pushes one.

// HasPrivate and HasPrivateTold are GoHas's Argc for a private member's
// presence (#x in o), at a site that learns from it and at one that has
// nothing left to learn.
const (
	HasPrivate = 1 + iota
	HasPrivateTold
)

// IndexOfFrom is GoIndexOf's Argc's low bit, where the call gives a
// position, its second argument; the bits above it are the VM's kind of
// search (IndexOfFeedback's).
const IndexOfFrom = 1

// operandUse is until when a call of Go (GoOp) reads its operands: the
// words native code gives it (abi.Context's GoArgs), which a collection
// visits only of a call or an instruction Go makes whole (GoCall). Until
// then what the operands were read from -- a cell, a slot, a keep -- must
// hold their objects.
type operandUse uint8

const (
	// operandsUnsaid is a call nobody has said it of, taken for
	// operandsAfterScript; TestGoOpOperands fails for one.
	operandsUnsaid operandUse = iota
	// operandsFirst: Go has made values of them, which its stack holds,
	// before it runs any script, or the call runs none: nothing writes
	// where they came from before.
	operandsFirst
	// operandsAfterScript: they are read again after script the call ran,
	// which may have dropped the property, the element or the binding they
	// were read from.
	operandsAfterScript
)

// goOperands is each call of Go's use of its operands. GoCall's is
// callOperands'.
var goOperands = [GoTailTo + 1]operandUse{
	GoAdd: operandsFirst, GoRefill: operandsFirst, GoPow: operandsFirst, GoMath: operandsFirst, GoAtan2: operandsFirst,
	GoHypot: operandsFirst, GoCall: operandsFirst, GoMod: operandsFirst, GoPoll: operandsFirst, GoElemWrite: operandsFirst,
	GoElemCell: operandsFirst, GoConcat: operandsFirst, GoClosure: operandsFirst, GoClose: operandsFirst,
	GoTypedRead: operandsFirst, GoElemStore: operandsFirst, GoIndex: operandsFirst, GoAppend: operandsFirst,
	GoCompare: operandsFirst, GoRandom: operandsFirst, GoNumber: operandsFirst, GoEqual: operandsFirst, GoCells: operandsFirst,
	GoHas: operandsFirst, GoDelete: operandsFirst, GoDeleteStrict: operandsFirst, GoNewArray: operandsFirst,
	GoIndexOf: operandsFirst, GoArith: operandsFirst, GoKeyedWrite: operandsFirst, GoBigString: operandsFirst,
	GoLeaf: operandsFirst, GoArgument: operandsFirst, GoHost: operandsFirst, GoStringAbsent: operandsFirst,
	GoIterResult: operandsFirst, GoTypedView: operandsFirst, GoIterClose: operandsFirst,
	GoAwait: operandsFirst, GoKeyFill: operandsFirst, GoCharCode: operandsFirst, GoTailTo: operandsFirst,
}

// callOperands is until when a call of s reads its operands. A native
// call's (Go 0) are in its callee's frame or argument area, which the
// collector scans, before the callee runs. An operator's or a comparison's
// routine (Operate, Compare) has the second operand still to convert, or
// both to work with, once the first one's valueOf has returned.
func callOperands(s *CallSite) operandUse {
	switch {
	case s.Go == 0:
		return operandsFirst
	case s.Operate, s.Compare:
		return operandsAfterScript
	case int(s.Go) < len(goOperands):
		return goOperands[s.Go]
	}
	return operandsUnsaid
}

// ReadsAfterScript reports whether a call may read its operands after
// script it runs (operandsAfterScript). They are live across it then:
// kept, where the script may write the cell one was read from (keep.go),
// and saved in the frame (mir's allocate). The build tagged quickjs_verify
// checks that they are (checkOperands).
func ReadsAfterScript(v *Value) bool {
	if v.Op != OpCall {
		return false
	}
	for _, c := range v.Calls() {
		if callOperands(c) != operandsFirst {
			return true
		}
	}
	return false
}

// RefillsPools reports whether a call takes an object from a pool, which
// a call of Go fills again when it runs out (GoRefill), the call made
// again from its start after it: a construction's or a literal's, or a
// number's string or a short string's sum native code makes in a blank
// string of the runtime's pool (CallSite's Numbers).
func RefillsPools(v *Value) bool {
	for _, c := range v.Calls() {
		if c.Pool != 0 || c.Numbers != 0 {
			return true
		}
	}
	return false
}

// InlineSite is a call the VM has seen call one function, whose program,
// lowered for inlining, InlineCalls accepts: that program and its own
// feedback; the function object's address, which the VM keeps alive and
// the call checks it still calls, and its closure's, for Go to make its
// frame from at an exit inside it (InlineState); the call's argument
// count, and whether it passes a receiver, as a method call does; and the
// callee's parameter count, its receiver's slot, or -1 if it reads none,
// and whether a receiver that is not an object needs coercing, which only
// Go does. A construction, `new`, has Construct, and its receiver comes
// from Pool, as a native construction's does (CallSite's Pool, ProtoIndex,
// ProtoKey and ProtoShape), and is the result unless the callee returns an object
// (constructed), as V8 inlines a constructor. Restart marks a callee whose frame
// Go cannot make: an exit in its own code has Go make the call over again,
// from the caller's state at it, as one before it changed nothing (a
// forwarding constructor's, bytecode.LeafForward, whose frame would have no
// arguments). Forward is the call of f.apply(this, arguments) in such a
// callee, apply_arguments: f, the function at Callee, is called with the
// callee's receiver, after the check that apply is the realm's own, at
// Apply, with the arguments the callee was given, as V8 eliminates the
// arguments object. Arguments marks a callee that keeps the arguments its
// call gave it for its frame at an exit (InlineState's Args), a forwarding
// constructor whose code does more than forward them once
// (bytecode's ForwardsArguments): Go makes its frame, not the construction
// over again. Upvalues is the reference of the callee, whose captured
// bindings' cells its reads of them read, the function the call's check
// fixes; or 0 for none, Go's. ReadsArguments marks a callee
// that reads its arguments by index (ir.ArgumentRead) -- none of them a
// parameter its arguments object aliases: the reads are the call's
// arguments, and its frame keeps them at an exit, as Arguments' does.
// Captured, for a callback its caller makes and never does (ForEachSite's
// Made), are the caller's slots its captured bindings are, by index: its
// reads and assignments of them are the caller's own, in place, as V8's
// inlined code reads a context escape analysis removed. LexThis marks an
// arrow the root makes that reads its this (CalledClosureFeedback), which
// is the root's own: its receiver's slot, LexThisSlot of the root's frame,
// is the callee's this, whoever calls it -- as V8 inlines an arrow, whose
// this is a context slot of its maker's.
type InlineSite struct {
	Program         *ir.Program
	Feedback        Feedback
	Callee, Closure uintptr
	Argc            int
	Method          bool
	Params          int
	ThisSlot        int
	Coerce          bool
	Construct       bool
	Pool            uintptr
	ProtoIndex      int
	ProtoKey        uint32
	ProtoShape      uint32
	Restart         bool
	Forward         bool
	Apply           uintptr
	Arguments       bool
	Upvalues        uintptr
	ReadsArguments  bool
	Captured        []int
	LexThis         bool
	LexThisSlot     int
	// ThisCell, where not 0, is the address of a cell holding the
	// receiver of a plain call of a callee that reads one: the global
	// object a sloppy callee's this is coerced to, or undefined, a strict
	// one's, as the interpreter's call gives it (callFunction).
	ThisCell uintptr
	// Window marks a callee that runs register code, inlined at register
	// code's call (ir.Instruction's Window): its program's slots are its
	// window's registers -- its function in 0, its receiver in 1 (a method
	// call's, ThisCell's, or undefined), its arguments from 2, undefined in
	// the rest -- then its captured bindings, read in their cells
	// (Upvalues), and its scratch slots. Params is 2 plus its parameters,
	// ThisSlot -1, and its result goes to the call's register (Dest).
	Window bool
	// FunctionCell, for such a callee inlined at a property's read or
	// write whose accessor it is (AccessorSite's Inline), is the address
	// of a cell holding its function object, its window's register 0: no
	// operand of the read's is the function.
	FunctionCell uintptr
	// Size, where not 0, is the callee's size in the unit inlining's
	// bounds count (inlineSize of its Program), which the build orders
	// and admits the callee by before it resolves the rest (Late).
	Size int
	// Inlined is how many bytes the callee's own code inlines, where it
	// has code -- the build's that made it (Func's InlinedSize) -- which
	// the callee is priced with besides its own size, as V8 prices a
	// candidate with its optimized code's inlined bytecode; 0 for none.
	Inlined int
	// Late, where not nil, gives the callee's Feedback, unset until the
	// build has admitted the callee by its size and is about to inline it
	// (resolve): a callee the budget turns away has none made.
	Late LateSite
	// TailDeep, of a call in tail position, says a run made the call
	// where the stack was deep, where the interpreter gives the caller's
	// frame up: only such a call, inlined in an inlined frame, is planned
	// with that frame left out deeper (frame's tailDeep); one no run made
	// deep deoptimizes there (frame's tailUnmarked), as V8's code does
	// at what its feedback never saw.
	TailDeep bool
	// Inlineability is what the callee's register code alone decides of
	// its inlining (the compile package's InlineabilityOf), which the
	// build checks first, before its size is admitted and its feedback
	// made (inlineSiteAt), and the VM's snapshot for a compile in the
	// background before it gathers the callee's: a callee its code
	// refuses has neither made. Inlineable, the zero value, where it was
	// not decided: the program decides then, as it does what the code
	// cannot.
	Inlineability ir.Inlineability
	// ByCode, where not 0, has the call check the callee's function by its
	// code, its template's environment and its realm (CallSite's ByCode,
	// Env and Realm; OpSameCode), not by its object: a closure made anew
	// -- by its maker at each call, by a kept program at each run -- is
	// the callee's at run time, as V8 inlines a target its feedback cell
	// names with the context taken from the call's target. Callee is 0,
	// Upvalues 0, and Closure names the template alone (the VM's
	// stand-in): the inlined code reads its captured bindings from the
	// function the call calls (OpUpvalueCell's Aux 3), which its frame's
	// register 0 holds in every state of it, where Go finds the closure
	// whose frame it makes.
	ByCode, Env, Realm uintptr
}

// LateSite is what an InlineSite leaves to the build to resolve once it
// inlines the callee: its Feedback, the same whenever it is asked for.
type LateSite interface {
	// Resolve is the callee's feedback; false where it cannot be had, the
	// callee not inlined.
	Resolve() (Feedback, bool)
}

// size is s's callee's size in inlining's unit (inlineSize).
func (s *InlineSite) size() int {
	if s.Size != 0 {
		return s.Size
	}
	return inlineSize(s.Program)
}

// resolve gives s its Feedback where it was left to the build (Late),
// once the build inlines its callee; false where none can be had.
func (s *InlineSite) resolve() bool {
	if s.Late == nil {
		return true
	}
	fb, ok := s.Late.Resolve()
	if !ok {
		return false
	}
	s.Feedback, s.Late = fb, nil
	return true
}

// Inlining's bounds, by size alone, as V8's JSInliningHeuristic has them,
// in its unit, the bytes of V8's bytecode for a callee, which register
// code's program estimates (inlineSize): a callee's size (maxInline, V8's
// max_inlined_bytecode_size), what a function inlines in all
// (maxInlineTotal, max_inlined_bytecode_size_cumulative, and
// maxInlineAbsolute, max_inlined_bytecode_size_absolute), and how deep a
// callee's calls are inlined in it (maxInlineDepth). A small callee --
// maxInlineSmall or smaller, the callees inlined in it counted in, V8's
// max_inlined_bytecode_size_small -- is inlined whatever the function has
// inlined, its size counted apart, up to maxInlineSmallTotal
// (max_inlined_bytecode_size_small_total): its code is about the call's
// it replaces. Any other is inlined only where the function's budget holds
// its size with a fifth to spare (inlineReserve, V8's
// reserve_inline_budget_scale_factor), so that the small callees it
// exposes are inlined too (inlineBudget). No count of the calls a
// function inlines bounds it, as none bounds V8's: one of eight had,
// which AWFY's CD's findIntersection spent six of on this.delta() twice,
// three frames each -- delta, Vector3D's minus, its constructor -- its
// minus() calls after them made natively and their objects made, which,
// inlined, escape analysis does not make.
const (
	maxInline           = 460
	maxInlineTotal      = 920
	maxInlineSmall      = 30
	maxInlineSmallTotal = 30000
	// maxInlineAbsolute is V8's max_inlined_bytecode_size_absolute: once
	// a function has inlined this much, not counting its small callees,
	// it takes no callee that is not small, nor any more of a call's
	// several functions (js-inlining-heuristic.cc 326-328, 844-845). It
	// never binds where maxInlineTotal holds every callee with
	// inlineReserve to spare, as here and in V8's Finalize; it is the
	// bound past which nothing else is asked.
	maxInlineAbsolute = 4600
	// maxInlineDepth is V8's kMaxDepthForInlining (js-inlining.cc): a
	// callee is inlined in a frame inlined fewer than 50 deep.
	maxInlineDepth = 50
)

// InlineDepthLimit, where above 0 and below MaxInlineDepth, is how deep a
// build inlines in its place: a process default a tool sets for a
// measure of the depth's cost (v8bench's V8BENCH_JITDEPTH), which no test
// sets.
var InlineDepthLimit int

// InlineDepth is how deep a build inlines: MaxInlineDepth, or the tool's
// InlineDepthLimit.
func InlineDepth() int {
	if InlineDepthLimit > 0 && InlineDepthLimit < maxInlineDepth {
		return InlineDepthLimit
	}
	return maxInlineDepth
}

// maxInlineSmallNumbers is the largest a callee may be, by its own size,
// and be small where its call is given or gives a number that is no small
// integer (heapNumberCall): V8's
// max_inlined_bytecode_size_small_with_heapnum_in_out (flag-definitions.h,
// 1523-1525), which JSInliningHeuristic applies to such a call
// (js-inlining-heuristic.cc, IsSmallWithHeapNumberParam, 31-33, and
// HasHeapNumberInputOrOutput, 35-73, at 278-284 and 360-366), as inlined
// the number need not be boxed.
const maxInlineSmallNumbers = 75

// inlineReserve is how much of the function's budget a callee that is not
// small must find, over its size, in tenths: V8's
// reserve_inline_budget_scale_factor, 1.2.
const inlineReserve = 12

// inlineBudget is what a function has inlined so far, as V8's
// JSInliningHeuristic counts it: the sizes of the callees that were not
// small, which maxInlineTotal bounds (total_inlined_bytecode_size_), of
// the small ones apart (total_ignored_bytecode_size_), and of all of them,
// which the code reports (Func's InlinedCode). A callee's size is
// inlineSize; with the callees inlined in it, its whole is what decides
// whether it is small, and what the budget must hold of it, as V8's
// candidate is judged with the bytecode its code inlines.
type inlineBudget struct {
	inlined, smalls, all int
}

// small reports whether a callee of size own, whose own code inlines
// inlined bytes, is small: of maxInlineSmall or less with them, or, at a
// call that passes a number no small integer is (numbers), of
// maxInlineSmallNumbers or less by its own size, while the small ones'
// budget lasts -- as V8's JSInliningHeuristic judges a candidate small
// by its bytecode and its optimized code's inlined bytecode
// (IsSmall, IsSmallWithHeapNumberParam).
func (t *inlineBudget) small(own, inlined int, numbers bool) bool {
	return (own+inlined <= maxInlineSmall || numbers && own <= maxInlineSmallNumbers) && t.smalls < maxInlineSmallTotal
}

// fits reports whether a callee of size own, whose own code inlines
// inlined bytes (InlineSite's Inlined), may be inlined: small, or, while
// the function has inlined less than maxInlineAbsolute, within its budget
// with inlineReserve to spare of what it costs with them, as V8's
// candidate's total_size is priced (Finalize) -- what its code inlined when
// it was compiled, not what the build would inline in it now. The priced
// size is rounded down, as V8 casts it to an int (inlineReserved).
func (t *inlineBudget) fits(own, inlined int, numbers bool) bool {
	return t.small(own, inlined, numbers) ||
		t.inlined < maxInlineAbsolute && t.inlined+inlineReserved(own+inlined) <= maxInlineTotal
}

// inlineReserved is a candidate of size bytes priced with inlineReserve to
// spare, rounded down: Finalize's static_cast<int> of total_size times
// reserve_inline_budget_scale_factor (js-inlining-heuristic.cc 364-367).
// The tenths had rounded nothing: a callee of 767 bytes, 920.4 so priced,
// did not fit an empty budget of 920 where V8's does.
func inlineReserved(size int) int {
	return size * inlineReserve / 10
}

// charge counts a callee of size own inlined, whose own code inlines
// inlined bytes: its own size alone, as V8's InlineCandidate counts the
// candidate's bytecode, apart from the function's budget where it is
// small. The callees inlined in it are counted as each is.
func (t *inlineBudget) charge(own, inlined int, numbers bool) {
	if t.small(own, inlined, numbers) {
		t.smalls += own
	} else {
		t.inlined += own
	}
	t.all += own
}

// inlineSize is p's size in the unit inlining's bounds count, bytes of V8's
// bytecode: register code's program's estimate of them (ir.Program's
// Size, the compile package's InlineSize, an estimate operation by
// operation fitted to V8's lengths); a slot program's, which tests build,
// 2.6 an instruction of it, as the stack bytecode's instruction the bounds
// were first set in.
func inlineSize(p *ir.Program) int {
	if p.Origin != nil {
		return p.Size
	}
	return (len(p.Code)*13 + 2) / 5
}

// MayInlineSize reports whether a register program of size n (the
// compile package's InlineSize of its register code) may be inlined, as
// far as its size says: whether it is within the bound every inlining of
// a callee checks (InlineCalls, InlineCallsGiven, NeverInlined). The VM's
// snapshot for a compile in the background copies the caches of a callee
// only where its register code's size passes: its program's is the same.
func MayInlineSize(n int) bool {
	return n <= maxInline
}

// MaxInline is the largest size (the compile package's InlineSize) a
// callee inlined may have, MaxInlineTotal the most a function inlines in
// all, and MaxInlineDepth how deep in callees it inlines: no callee of a
// callee that deep is.
const (
	MaxInline      = maxInline
	MaxInlineTotal = maxInlineTotal
	MaxInlineDepth = maxInlineDepth
	// MaxInlineLoop is maxInlineLoop, the largest a callee with a loop
	// may be where its own calls decide it (InlineCalls), which the VM
	// decides of its register code (InlineSite's Inlineability).
	MaxInlineLoop = maxInlineLoop
	// MaxInlineSmall, MaxInlineSmallNumbers, MaxInlineSmallTotal,
	// MaxInlineAbsolute and InlineReserve are the inliner's remaining
	// budget bounds, exported so background snapshot preparation bounds
	// its callee walk by the inliner's own budget.
	MaxInlineSmall        = maxInlineSmall
	MaxInlineSmallNumbers = maxInlineSmallNumbers
	MaxInlineSmallTotal   = maxInlineSmallTotal
	MaxInlineAbsolute     = maxInlineAbsolute
	InlineReserve         = inlineReserve
)

// maxInlineLoop is the largest size (inlineSize) a callee with a loop may
// have and be inlined, and then only if it leaves nothing to Go
// (smallLoop): 24 of the stack bytecode's instructions, 62 bytes of V8's.
// Such a callee is a search of a short list, EarleyBoyer's sc_assq, V8's
// 39 bytes -- three
// property reads and a compare a turn, a few turns a call, two million
// calls in forty runs -- whose call, some 75 instructions of native call
// sequence and entry, costs about what its loop does, and which adds
// little code where it is inlined. A larger loop runs more turns a call,
// over which the call's cost is spread, and inlining it saves that one
// call against the code it adds: inlining Crypto's am3, a loop of a few
// dozen turns a call and V8's 174 bytes, made its callers' code 60%
// larger and Crypto 25% slower.
const maxInlineLoop = 62

// smallLoop reports whether p, a callee with a loop that leaves n
// operations to Go, may be inlined: it is small (maxInlineLoop) and n is
// 0. A call it leaves to Go in its loop would be made, or its callee
// inlined, at each turn; one outside the loop is refused too, the rule
// kept to what was measured.
func smallLoop(p *ir.Program, n int) bool {
	return n == 0 && inlineSize(p) <= maxInlineLoop
}

// NeverInlined reports whether no site inlines p, whatever any feedback
// says: what InlineCalls and InlineCallsGiven refuse before either reads
// anything of the callee's feedback -- too long, or of globals, captured
// locals, a derived constructor's super() or exception handlers. The VM's
// snapshot for a compile in the background asks nothing ahead of such a
// callee's feedback, which the build never asks.
func NeverInlined(p *ir.Program) bool {
	return p == nil || inlineSize(p) > maxInline || len(p.Globals) != 0 || p.Captured != nil || p.DerivedConstructor || len(p.Handlers) != 0
}

// InlineCalls reports whether a callee may be inlined if the operations it
// leaves to Go, which it returns by PC, are calls inlined in it too: a
// small program that reads and writes properties and elements, computes,
// branches forward -- or back, in a loop smaller still (maxInlineLoop) --
// and returns, which native code can do all of but for those calls. An
// exit inside it makes its frame (InlineState), so that what it did before
// is not done again. A callee with a loop is taken only if it is small and
// leaves nothing to Go (smallLoop).
func InlineCalls(p *ir.Program) ([]int, bool) {
	return inlineCallsWith(p, nil)
}

func inlineCallsWith(p *ir.Program, f *Func) ([]int, bool) {
	if p == nil || !p.Checked && p.Validate() != nil || inlineSize(p) > maxInline || len(p.Globals) != 0 || p.Captured != nil || p.DerivedConstructor || len(p.Handlers) != 0 || p.Forwards {
		// A callee whose locals closures capture: an inlined frame's
		// slots have no cells, and Go makes no closure on one. A derived
		// constructor's super() is Go's, on a frame of its own. A callee
		// with exception handlers registers none in an inlined frame,
		// which a throw would unwind past them. One that hands on its
		// arguments from its context (ir.Program's Forwards), which an
		// inlined frame has none of: inlined from its forwarding lowering.
		return nil, false
	}
	var calls []int
	loops := false
	for pc, in := range p.Code {
		if !reachable(p, pc) {
			continue
		}
		switch in.Op {
		case ir.Call, ir.Closure, ir.CloseUpvalues, ir.IterStep, ir.IterClose:
			// A loop's cursor's step or its closing is Go's, which would
			// leave the inlined frame at each.
			return nil, false
		case ir.Host:
			if f != nil {
				calls = f.appendInt(calls, pc)
			} else {
				calls = append(calls, pc)
			}
		case ir.Jump, ir.Branch:
			if in.Whole {
				// A comparison Go compares whole, by its routine where the
				// inlined frame may call it (the builder's nativeHost).
				if f != nil {
					calls = f.appendInt(calls, pc)
				} else {
					calls = append(calls, pc)
				}
			}
			if in.Target <= pc {
				loops = true
			}
		}
	}
	if loops && !smallLoop(p, len(calls)) {
		return nil, false
	}
	return calls, true
}

// InlineCallsGiven is InlineCalls for a callee that calls what it is
// given: of the calls it leaves to Go, those whose callee is one of its
// parameters, read just before the call (given; argc is a call's argument
// count, ok false for a method's or one it does not know), apart from the
// others (calls). A loop does not keep it from being inlined where one of
// those calls is in the loop: inlining the callee where its caller gives
// it a closure the caller makes fixes what the loop calls, which is then
// inlined in its turn and the closure not made (calledClosures), as V8
// inlines Array.prototype.forEach's loop and its callback. Elsewhere a
// call of a callee with a loop is made once for all the loop's turns,
// and inlining it saves only that call's cost, spread over them, against
// the code it adds to its caller: inlining Crypto's am3, a loop of a few
// dozen turns a call, made its callers' code 60% larger and Crypto 25%
// slower. A callee whose loops call none of what it is given is refused,
// but for one InlineCalls takes, small and leaving nothing to Go
// (smallLoop).
func InlineCallsGiven(p *ir.Program, argc func(pc int) (int, bool)) (calls, given []int, ok bool) {
	if p == nil || !p.Checked && p.Validate() != nil || inlineSize(p) > maxInline || len(p.Globals) != 0 || p.Captured != nil || p.DerivedConstructor || len(p.Handlers) != 0 || p.Forwards {
		// As inlineCallsWith's. One that hands on its context's arguments
		// (Forwards) had passed here: nothing gives such a program, but its
		// call would read the arguments of the frame it is inlined in.
		return nil, nil, false
	}
	// Each loop, by its back edge: from its header to the branch.
	type span struct{ from, to int }
	var loopsBuf [8]span
	loops := loopsBuf[:0]
	var targetsBuf [256]bool
	var targets []bool
	if len(p.Code)+1 <= len(targetsBuf) {
		targets = targetsBuf[:len(p.Code)+1]
	} else {
		targets = make([]bool, len(p.Code)+1)
	}
	for pc, in := range p.Code {
		if !reachable(p, pc) {
			continue
		}
		switch in.Op {
		case ir.Call, ir.Closure, ir.CloseUpvalues, ir.IterStep, ir.IterClose:
			return nil, nil, false
		case ir.Jump, ir.Branch:
			targets[in.Target] = true
			if in.Target <= pc {
				loops = append(loops, span{in.Target, pc})
			}
		}
	}
	var callsBuf, givenBuf [8]int
	callsN, givenN := 0, 0
	looped := len(loops) == 0
	for pc, in := range p.Code {
		if !reachable(p, pc) || in.Op != ir.Host && !(in.Op == ir.Branch && in.Whole) {
			continue
		}
		if in.Op == ir.Branch || !givenCall(p, pc, targets, argc) {
			if calls == nil {
				if callsN < len(callsBuf) {
					callsBuf[callsN] = pc
					callsN++
					continue
				}
				calls = make([]int, len(callsBuf)+1, 16)
				copy(calls, callsBuf[:])
				calls[len(callsBuf)] = pc
			} else {
				calls = append(calls, pc)
			}
			continue
		}
		if given == nil {
			if givenN < len(givenBuf) {
				givenBuf[givenN] = pc
				givenN++
			} else {
				given = make([]int, len(givenBuf)+1, 16)
				copy(given, givenBuf[:])
				given[len(givenBuf)] = pc
			}
		} else {
			given = append(given, pc)
		}
		for _, l := range loops {
			looped = looped || l.from <= pc && pc <= l.to
		}
	}
	nCalls := callsN
	if calls != nil {
		nCalls = len(calls)
	}
	nGiven := givenN
	if given != nil {
		nGiven = len(given)
	}
	if !looped && !smallLoop(p, nCalls+nGiven) {
		return nil, nil, false
	}
	if calls == nil && callsN > 0 {
		calls = make([]int, callsN)
		copy(calls, callsBuf[:callsN])
	}
	if given == nil && givenN > 0 {
		given = make([]int, givenN)
		copy(given, givenBuf[:givenN])
	}
	return calls, given, true
}

// looping reports whether p has a loop: a backward branch.
func looping(p *ir.Program) bool {
	for pc, in := range p.Code {
		if (in.Op == ir.Jump || in.Op == ir.Branch) && in.Target <= pc && reachable(p, pc) {
			return true
		}
	}
	return false
}

// inLoop reports whether one of fr's loops holds pc: a reachable backward
// branch at or after it to a header at or before it. The answers, by PC,
// are made the first time fr is asked, in one backward pass over its code
// carrying the lowest header of the branches met, and kept in the frame
// (frame's inLoop).
func (b *builder) inLoop(fr *frame, pc int) bool {
	in := fr.inLoop
	if in == nil {
		p := fr.p
		n := len(p.Code)
		in = b.f.bytes(n)
		minT := n
		for q := n - 1; q >= 0; q-- {
			ins := p.Code[q]
			if (ins.Op == ir.Jump || ins.Op == ir.Branch) && ins.Target <= q && reachable(p, q) {
				if ins.Target < minT {
					minT = ins.Target
				}
			}
			if minT <= q {
				in[q] = 1
			}
		}
		fr.inLoop = in
	}
	return uint(pc) < uint(len(in)) && in[pc] != 0
}

// givenCall reports whether p's call at pc calls one of p's parameters: its
// callee the slot a copy of a parameter wrote, at the depth below the
// call's arguments, in the same block (targets marks the PCs a branch goes
// to) -- a copy of one, or the second of a pair's (get_local2 s f, as
// s = s + f(x) compiles). Which value the call calls the SSA says
// (calledClosures); this only picks the calls that may call a closure the
// caller gives.
func givenCall(p *ir.Program, pc int, targets []bool, argc func(pc int) (int, bool)) bool {
	n, ok := argc(pc)
	if !ok || pc >= len(p.Maps) {
		return false
	}
	if in := p.Code[pc]; in.Window {
		// Register code's: its window's function copied from a parameter's
		// register, the last write of that register before the call.
		a := in.Left.Slot
		for q := pc - 1; q >= 0 && !targets[q+1]; q-- {
			c := p.Code[q]
			if c.Op == ir.CopyPair && (c.Dest == a || c.Extra == a) {
				return false
			}
			if c.Dest == a {
				return c.Op == ir.Copy && c.Left.Slot >= p.ParamBase && c.Left.Slot < p.ParamBase+p.Params
			}
		}
		return false
	}
	depth := p.Maps[pc].Depth - n - 1
	if depth < 0 {
		return false
	}
	slot := p.Locals + depth
	param := func(o ir.Operand) bool { return o.Slot >= 0 && o.Slot < p.Params }
	for q := pc - 1; q >= 0 && !targets[q+1]; q-- {
		in := p.Code[q]
		switch d := p.Maps[q].Depth; {
		case d > depth:
			continue
		case d == depth:
			return (in.Op == ir.Copy || in.Op == ir.CopyPair) && in.Dest == slot && param(in.Left)
		case d == depth-1:
			return in.Op == ir.CopyPair && in.Extra == slot && param(in.Right)
		}
		return false
	}
	return false
}

// InlineExitFeedback is Feedback that keeps a callee inlined with an
// operation it leaves to Go that native code neither makes itself nor
// inlines (InlineCalls): InlineExit reports, of an inlined callee's
// feedback, whether its operation at pc is one seldom run -- a throw, or
// a call the callee has never been seen to make -- at which native code
// may leave the inlined frame, Go making its frame (InlineState) and the
// interpreter the operation, as V8's code inlines a function whose cold
// paths deoptimize or call the runtime to throw. AWFY Towers' pushDisk
// and popDiskFrom, each guarding with throw new Error(...), had been
// called natively at every move, and their caller with them.
type InlineExitFeedback interface {
	InlineExit(pc int) bool
}

// inlineExit reports whether the frame being translated, an inlined
// callee, may leave its operation at pc to an exit (InlineExitFeedback).
func (b *builder) inlineExit(pc int) bool {
	f, ok := b.fb.(InlineExitFeedback)
	return ok && b.cur != b.root && f.InlineExit(pc)
}

// GlobalSite is a global read's site: its name, the VM's atom, and the
// index in the global object's table where the binding was found -- or,
// Lexical, in the table of the script-level lexical bindings', a let's,
// a const's or a class's. Fixed says the binding can never change -- a
// data property neither writable nor configurable, as undefined, NaN and
// Infinity are, or a const that holds its value -- and Constant is its
// value then: the read checks the binding is still where it was, and uses
// the constant.
//
// Holder, for a read, is the address of the object that has the binding,
// where it is not the scope's (abi.Context's Global): the module an import
// names its binding in, or the global object, for a global a module's code
// reads, which its environment, whose bindings are fixed, does not have.
// The VM keeps the object as long as the code. Shadowable says a
// script-level lexical binding of the name would shadow it, as for the
// global object's.
//
// Typed, for a read, says the binding held a typed array when the code was
// compiled: an element read of what the read found, whatever native code
// does with the element, reads a typed array's number (TypedRead's), and
// Go reads any other's, as V8 compiles for a global cell's constant type.
// Emscripten's code reads its heap through such globals, at every branch:
// learned at each read's exit instead, in turn, a function was compiled
// again for each, a dozen times, as each invocation of it came to one
// more. TypedKind is that typed array's element type plus one: an element
// read or write of a number of what the read found, at a site that has
// learned no type of its own (TypedKindFeedback), is compiled for it.
//
// Epoch, for a read or a write of the global object's own binding, is one more than
// the VM's count of changes to the global object's bindings other than
// appends, and of the script-level lexical bindings declared of a name it
// has, when the code was compiled (abi.Context's GlobalEpoch), and Scope
// that object:
// while the count is unchanged the binding is where it was, plain data,
// unshadowed, a write's writable, and the code checks the count and the object rather than
// each of those. 0 for none. ScopeShape, with an Epoch, is that object's
// shape then, its own (a unique layout): a property write of an object of
// that shape is a write of the global object's binding at its index.
//
// Valid, not nil, is the VM's cell of a constant binding, as V8 has of
// a global's property cell: the code keeps it and depends on it (Func's
// Bindings), and checks nothing. A read then answers Constant, if Fixed, or
// the value at the address Value, in the cell, which is never written: an
// object at the address Object, if that is not 0, and a function if
// Function. A write of one is Same: the value is compared with the binding's,
// at the address Value -- a number where Number says so -- and nothing is
// stored; another value leaves for Go (OpSameBits), whose write ends the
// constancy. The code depends on the binding too, so that it is compiled
// again then, with the store its own.
type GlobalSite struct {
	Key        uint32
	Index      int32
	Lexical    bool
	Fixed      bool
	Constant   ir.Value
	Holder     uintptr
	Shadowable bool
	Typed      bool
	TypedKind  uint8
	Epoch      uint32
	Scope      uintptr
	ScopeShape uintptr
	Valid      unsafe.Pointer
	Value      uintptr
	Object     uintptr
	Function   bool
	Same       bool
	Number     bool
	_          [0]func() // never compared: no equality function
}

// PropertySite is a property site: its key, the VM's atom; and, if the
// site has met objects of one shape, that shape's address, which the VM
// keeps alive and unchanged, with the index of the property -- a writable
// data property, for a write -- in their tables. Shape is 0 otherwise.
//
// A read may have found the property on a prototype, a method most often:
// Holders then name the objects from the receiver's prototype on, one or
// two, each with the shape it had, and Index is the property's in the last
// one's table. The receiver's shape says it has no such property of its
// own; each holder's, that the one before it has none, and the last's
// where it is.
//
// A read may have met objects of other shapes too, as V8's polymorphic
// inline caches keep up to four: Cases are those, each with its own
// holders and index, which the read checks after Shape's.
type PropertySite struct {
	Key        uint32
	Method     uint32  // a protected method of the last holder (HolderChain.Method)
	MethodCell uintptr // its copy (HolderChain.MethodCell)
	Shape      uintptr
	Index      int32
	Table      uint32 // last holder's property table (HolderChain.Table)
	Holders    [2]Holder
	// More are the holders past Holders', for a chain deeper than the
	// VM's caches hold: a method a class two levels below the one that
	// has it inherits, as DeltaBlue's constraints' addConstraint.
	More  []Holder
	Cases []PropertyCase
	// Private, for a private member's read, write or presence (#x in o),
	// whose shapes are those that have it, is the Ref of its
	// key, the symbol the code checks the binding holds
	// (OpSameSymbol), the VM keeping it.
	Private uintptr
	// Add, for a write whose cache adds the property, says how; Shape is
	// then 0. Adds are the adds a write met objects of other shapes take,
	// as V8's polymorphic stores keep a transition for each map; a write's
	// Cases are the own properties others have.
	Add  *PropertyAdd
	Adds []*PropertyAdd
	// Megamorphic says the site's cache is megamorphic: it has met more
	// than its cases hold, or what no case can hold. A receiver of another
	// shape has its own table searched and is looked for in the
	// megamorphic cache (abi.MegaCache), and leaves for Go only if neither
	// has the property, as V8's megamorphic loads and stores look further
	// rather than deoptimize. At any other site such a receiver, and any
	// receiver at a site that knows no shape, deoptimizes (ir.GuardExit),
	// as V8's map checks do: the interpreter makes the operation, its cache
	// learning the shape, and the code is compiled again for it.
	Megamorphic bool
	// Primitives, for a megamorphic site's read or write, says it has met
	// receivers that are primitives -- strings, numbers, booleans -- whose
	// reads and writes Go makes on the operation's branch of its own
	// (ObjectOfTry), rather than at an exit; a read of undefined or null,
	// which throws, exits still.
	Primitives bool
	// Scan, for a read whose cache is empty though it may have run, has a
	// receiver's own small table searched for
	// the key, plain data, and deoptimizes where it does not have it,
	// rather than at every receiver.
	Scan bool
	// OwnNames, for a megamorphic site's read of a name, says it has met
	// functions that answer theirs themselves, no properties of their
	// tables: a function's is looked for there first, whatever its layout,
	// and Go makes one not made yet, as the cache's other misses.
	OwnNames bool
	// Primitive, for a read StringFeedback knows, is the kind of its
	// receivers: a string's, whose method String.prototype has, or
	// another's, whose method the prototype at Holders[0] has; or, for
	// either, one a prototype of the kind's has, Holders and More the
	// prototypes from the kind's up to that one, which Shape and Index
	// are of (OpStringProp).
	// PrimitiveCases are the other kinds it has met, each a site as this
	// one is, of a kind of its own: the read tells them apart by the
	// receiver's word, as it tells them from the objects' cases.
	Primitive      Primitive
	PrimitiveCases []PropertySite
	// Inside are those of Shape's and Cases' shapes, of objects that have
	// the property themselves, whose every object has its values in its own
	// allocation (Func's Inside).
	Inside []uintptr
}

// unfed reports whether the property operation at pc has a site that
// knows nothing to make it natively with -- no shape, no case, no
// addition, its cache not megamorphic -- and so always deoptimizes, as
// V8's code deoptimizes for insufficient feedback: its block ends there,
// with no entry after it.
func (b *builder) unfed(pc int) bool {
	switch b.p.Code[pc].Op {
	case ir.PropertyRead, ir.PropertyWrite, ir.ReferenceRead:
	case ir.Binary, ir.Branch, ir.Unary, ir.Update:
		// An operator whose operands met nothing (unseen): left to Go at
		// a host exit, with no entry after it.
		return b.unseen(pc)
	default:
		return false
	}
	if b.p.Code[pc].Private || b.host(pc) {
		return false
	}
	if _, ok := b.stringPropertyAt(pc); ok {
		return false
	}
	site, ok := b.propertyAt(pc)
	return ok && unfedSite(site)
}

// unfedSite reports whether site knows nothing to make its operation with.
func unfedSite(site *PropertySite) bool {
	return site.Shape == 0 && len(site.Cases) == 0 && site.Add == nil && len(site.Adds) == 0 && site.Holders[0].Object == 0 && !site.Megamorphic && !site.Scan
}

// PropertyAdd is a write that adds its property, as the VM's cache has it
// (its propCache.adds): to an object of shape From that is extensible, whose prototypes are Protos -- each object, with its shape,
// the first's prototype the second, the last's none; an Object of 0 ends
// the chain -- the property goes at the end of its table, if the table
// has room, with Flags, and the object takes the shape Next. Nothing up
// the chain intercepts the write: the cache found so for those shapes.
type PropertyAdd struct {
	From   uintptr
	Next   uintptr
	Flags  uint8
	Slot   int32 // 1-based slot index of the added property in Next (next.n), 0 if unknown
	Protos [2]Holder
	// Define marks a literal's or a class's field (ir.FieldDefine, a
	// PropertyWrite's Define), which its prototypes do not intercept: none
	// is looked at. Key is then the field's, the VM's atom.
	Define bool
	Key    uint32
	// More are the prototypes past Protos', for a chain deeper than the
	// VM's caches hold, as the VM found it at an exit (DeltaBlue's
	// constraints: their class's prototype, its superclass's,
	// Constraint's, Object's).
	More []Holder
	// Inside says that every object of From has its values in its own
	// allocation (Func's Inside), which one given a property in the room
	// it has keeps.
	Inside bool
}

// Chain is the add's prototype chain, object by object, its end after the
// last: Protos' up to the first of none, then More. Without More it is a
// slice of a's own Protos, not a copy: callers read it and never write
// to its elements.
func (a *PropertyAdd) Chain() []Holder {
	return a.ChainInto(nil)
}

// ChainInto appends a's prototype chain into buf (if len(a.More) != 0) so
// callers with a stack buffer avoid heap allocation. Without More it returns
// a slice of a's own Protos without copying.
func (a *PropertyAdd) ChainInto(buf []Holder) []Holder {
	if len(a.More) == 0 {
		if a.Protos[0].Object == 0 {
			return nil
		}
		if a.Protos[1].Object == 0 {
			return a.Protos[:1:1]
		}
		return a.Protos[:2:2]
	}
	chain := buf[:0]
	for _, h := range a.Protos {
		if h.Object == 0 {
			return chain
		}
		chain = append(chain, h)
	}
	return append(chain, a.More...)
}

// PropertyCase is one more shape a read's site met (PropertySite.Cases):
// the receiver's shape, the prototypes the property was found on, none if
// it is the receiver's own, and its index in the last one's table.
type PropertyCase struct {
	Shape   uintptr
	Index   int32
	Table   uint32 // last holder's property table (HolderChain.Table)
	Method  uint32 // its protected method (HolderChain.Method)
	Holders [2]Holder
	// More are the holders past Holders' (PropertySite's More).
	More []Holder
}

// HolderChain is the prototypes a read's site found its property on
// (PropertySite's Holders and More), which the read checks.
type HolderChain struct {
	Holders [2]Holder
	More    []Holder
	// Table is the Ref of the last holder's values, or zero. It is
	// usable only with a dependency on the first holder's Cell.
	Table uint32
	// Method is the object the last holder's slot contains while the
	// first holder's Cell is valid, or zero where only the layout is known.
	Method uint32
	// MethodCell is the address of a copy the code holds even after
	// an overwrite breaks the dependency, or zero for no copy.
	MethodCell uintptr
}

// MethodCell is the immutable source of a protected method read. A
// receiver with other cases can select a different source at run time.
func (v *Value) MethodCell() uintptr {
	if v.Op == OpPropCell && v.IC != nil && v.IC.Holders != nil && v.IC.Holders.MethodCell != 0 &&
		v.IC.Holders.Holders[0].Cell != 0 && readsHolders(v) {
		return v.IC.Holders.MethodCell
	}
	return 0
}

// List is the chain, object by object: Holders' up to the first of none,
// then More. Without More it is a slice of h's own Holders, not a copy:
// callers read it and never write to its elements.
func (h *HolderChain) List() []Holder {
	if len(h.More) == 0 {
		if h.Holders[0].Object == 0 {
			return nil
		}
		if h.Holders[1].Object == 0 {
			return h.Holders[:1:1]
		}
		return h.Holders[:2:2]
	}
	chain := make([]Holder, 0, 2+len(h.More))
	for _, x := range h.Holders {
		if x.Object == 0 {
			return chain
		}
		chain = append(chain, x)
	}
	return append(chain, h.More...)
}

// Holder is a prototype a property read was answered by, or passed through,
// at its address, which the VM keeps alive, with the shape it had: 0 for
// none. Cell, on a chain's first holder, is the validity cell of the
// prototype chain from it up (the VM's protoCell), which the VM keeps
// alive and invalidates before any object on the chain changes its layout
// or its prototype: the code depends on it (mir's Code.Cells) in place of
// comparing the chain's layouts, as V8's code depends on stable prototype
// chains. 0 where the code compares them.
type Holder struct{ Object, Shape, Cell uintptr }

// BuildWith is Build with what the VM knows of the sites.
func BuildWith(p *ir.Program, fb Feedback) (*Func, error) { return build(nil, p, fb, 0) }

// build builds p, and, where the build finds closures the function makes
// that nothing uses but its calls of them (calledClosures), builds it again
// with those calls inlined and the closures not made, as V8 inlines a
// call whose target its graph knows and its escape analysis then removes
// the closure. The first build stands where the second fails.
//
// Where the root makes a closure, the first build also inlines callees that
// call what they are given (InlineCallsGiven), leaving those calls to
// exits, whose states say whether what a callee calls is a closure the
// root gave it: the second build inlines those, the callees around them
// and their loops, and leaves the closures unmade too (a closure given to
// SOM's Vector.forEach, called in its loop). Such a first build is never
// the code: where nothing was found, or the second build is refused
// (unmadeAlone), the function is built again without them. So is one whose
// first build found nothing and left no call to an exit, but held back
// what a build that may be followed by such a second one does without
// (builder's heldBack): it had been the code all the same, and uglify-js's
// _clone, which hands a closure it makes to a transformer and calls
// self.transform in tail position, left native code at that call wherever
// the stack was deep, 64,000 times in ten runs.
//
// The build that stands is asked escape analysis's questions
// (askVirtualRoots): what the optimization needs of the VM is asked here.
func build(w *Workspace, p *ir.Program, fb Feedback, at int) (f *Func, err error) {
	if p.Kinds != nil {
		// Typed code's raw instructions refuse what the feedback does not
		// answer (raw.go).
		defer func() {
			if v := recover(); v != nil {
				e, ok := v.(rawRefusal)
				if !ok {
					// A crash (jit/crash), its stack taken here, where the
					// frames it was raised on are still the goroutine's,
					// for the recovery further out to report.
					panic(crash.Of(v))
				}
				f, err = nil, e
			}
		}()
	}
	var n buildTally
	f, err = buildChosen(w, p, fb, at, &n)
	if err == errCallbackSeen {
		n.makeCallbacks = true
		f, err = buildChosen(w, p, fb, at, &n)
	}
	if err == nil {
		f.CallbackSeen = n.makeCallbacks
		f.Discarded, f.DiscardedValues = n.builds-1, n.values-f.NumValues()
		askVirtualRoots(f, fb)
	}
	return f, err
}

// buildChosen is build's choice of builds (above), each counted by n.
func buildChosen(w *Workspace, p *ir.Program, fb Feedback, at int, n *buildTally) (*Func, error) {
	// Checked once for all its builds (buildCalls), which do not change
	// it, where its maker has not (ir.Program's Checked).
	if !p.Checked {
		if err := p.Validate(); err != nil {
			return nil, err
		}
	}
	f, plan, provisional, err := buildCalls(w, p, fb, nil, at, n)
	if err == errFindsNothing {
		// Its plan held something back and it could find nothing: the
		// build that is the code, made at once.
		f, _, _, err = buildCalls(w, p, fb, &calledPlan{}, at, n)
		return f, err
	}
	if err != nil {
		return f, err
	}
	if len(plan.calls) != 0 || len(plan.given) != 0 {
		if g, _, _, err := buildCalls(w, p, fb, &plan, at, n); err == nil {
			return g, nil
		}
		if !provisional {
			return f, nil
		}
		if len(plan.given) != 0 && len(plan.calls) != 0 {
			// The root's own calls of its closures, without the callees'.
			if g, _, _, err := buildCalls(w, p, fb, &calledPlan{calls: plan.calls}, at, n); err == nil {
				return g, nil
			}
		}
	}
	if !provisional {
		return f, nil
	}
	f, _, _, err = buildCalls(w, p, fb, &calledPlan{}, at, n)
	return f, err
}

// buildTally counts the builds a compile asked for (buildCalls), one
// refused among them, and the values they made.
//
// makeCallbacks has them make every closure given to a loop, once one left
// unmade was seen (errCallbackSeen).
type buildTally struct {
	builds, values int
	makeCallbacks  bool
}

// calledPlan is what a first build found to inline of the closures the
// root makes and only calls (calledClosures): calls, by the PC of each of
// the root's calls of one, the PC of the closure; given, by the path of a
// callee's call of what it is given (frame's path), the PC of the closure
// the root gave it.
type calledPlan struct {
	calls map[int]int
	given map[string]int
}

// buildCalls is a build of p, the calls plan names inlined, the closures not
// made where all their calls are; and, with plan nil, the closures it finds
// so (calledClosures), and whether it inlined callees whose calls of what
// they are given it left to exits, or held back what another build does
// (provisional), which makes it no code to run. n counts it. p is checked
// (ir.Program's Validate) by its caller.
func buildCalls(w *Workspace, p *ir.Program, fb Feedback, plan *calledPlan, at int, n *buildTally) (*Func, calledPlan, bool, error) {
	p = referenceReads(p, fb)
	var f *Func
	if w != nil {
		f = &w.funcs.Make(1)[0]
	} else {
		f = new(Func)
	}
	*f = Func{Locals: p.Locals, StackSize: p.StackSize, FrameLocals: p.Locals, ThisSlot: -1, ws: w, Kinds: p.Kinds,
		Handlers: p.Handlers, HandlerAt: p.HandlerAt, FrameAt: at, This: p.This, FrameArgs: p.FrameArgs, NewTarget: p.NewTarget}
	if af, ok := fb.(AppendFeedback); ok {
		f.ArrayProtos, _ = af.ArrayProtos()
	}
	if hf, ok := fb.(HasCacheFeedback); ok {
		f.HasCache = hf.HasCache()
	}
	if kf, ok := fb.(KeyAtomsFeedback); ok {
		f.KeyAtoms, f.IntStrings = kf.KeyAtoms()
	}
	f.written = f.bools(p.Locals + p.StackSize)
	for k, homed := range p.HomeParams {
		if homed {
			f.Homed = f.appendInt32(f.Homed, int32(p.ParamBase+k))
		}
	}
	if p.Cells && p.Assigned != nil {
		f.assignedCells = f.bools(cellIndex(p, p.UpvalueBase))
		k := 0
		for i, c := range p.Captured {
			if c && i < p.UpvalueBase {
				f.assignedCells[k] = p.IsAssigned(i)
				k++
			}
		}
	}
	f.assigned = p.Assigned
	var b *builder
	if w != nil {
		b = &w.builder
	} else {
		b = new(builder)
	}
	sc := f.scr()
	*b = builder{p: p, fb: fb, f: f, makeCallbacks: n.makeCallbacks, nslots: p.Locals + p.StackSize, depth: InlineDepth(),
		named: sc.named[:0], inlineAsked: sc.inlineAsked[:0], inlineFailed: sc.inlineFailed[:0], entryPCs: sc.entryPCs[:0], heapKills: sc.heapKills[:0]}
	stopped := false
	defer func() {
		if !stopped {
			n.builds++
			n.values += f.NumValues()
		}
		b.scratchUsed()
		if w != nil {
			*b = builder{}
		}
	}()
	if w != nil && w.RecordRefusals {
		b.refusals = map[refusalAt]InlineRefusal{}
	}
	b.root = f.newFrame()
	*b.root = frame{p: p, fb: fb, at: -1, givenPC0: -1, hosts: f.bytes(len(p.Code))}
	f.ParamsOnly = p.Regs > 0
	b.cur = b.root
	if plan != nil {
		b.called, b.given = plan.calls, plan.given
	} else if _, ok := fb.(CalledClosureFeedback); ok {
		b.provisional = makesClosure(p)
	}
	if err := b.plan(); err != nil {
		return nil, calledPlan{}, false, err
	}
	if b.heldBack && !b.pendingAny && !b.callsPlainly() {
		// A first build whose plan holds something back (polySites) is
		// never the code, and it finds nothing to inline: no callee it
		// inlines calls what it is given (pendingAny), and no call of the
		// root's own can call a closure it makes (calledClosures). It is
		// not made.
		stopped = true
		return nil, calledPlan{}, false, errFindsNothing
	}
	b.cellsBack()
	b.translate()
	if b.atomicErr != nil {
		return nil, calledPlan{}, false, b.atomicErr
	}
	if b.callbackSeen() {
		if verifyLiveness {
			panic("ssa: a loop's callback not made is seen, which its code does not say")
		}
		return nil, calledPlan{}, false, errCallbackSeen
	}
	b.roomAtStart()
	f.EndSlots(b.nslots)
	if len(b.inlined) != 0 {
		for _, pc := range sortedKeysInto(b.inlined, f.ints(len(b.inlined))[:0]) {
			if fr := b.inlined[pc]; !fr.given && p.Code[pc].Op == ir.Host {
				f.InlinedAt = f.appendInt(f.InlinedAt, pc)
			}
		}
	}
	provisional, found := false, calledPlan{}
	if plan == nil {
		found.calls, found.given = b.calledClosures()
		provisional = b.pendingAny || b.heldBack
	} else if err := b.unmadeAlone(); err != nil {
		return nil, calledPlan{}, false, err
	}
	if len(b.refusals) != 0 {
		b.f.InlineRefusals = make([]InlineRefusal, 0, len(b.refusals))
		for _, x := range b.refusals {
			b.f.InlineRefusals = append(b.f.InlineRefusals, x)
		}
	}
	// The shadows and the stores' checks are Optimize's to make, which
	// would remake them, or the first to run or compile f's (Finish).
	return b.f, found, provisional, nil
}

// roomAtStart checks the room the code's exits need past its frame once,
// at register code's start, where a call enters it, instead of before
// each inlined callee and loop that needs it: the room past the
// operands' first slot for the inlined frames and the loops' slots,
// which an exit writes there (OpFrameRoom's Index), becomes the Func's
// FrameRoom, which the VM keeps below the end of the stack every call
// checks against and checks at every entry it makes; and the contexts
// past the frame's own an exit inside the inlined frames makes them in
// (OpFrameRoom's Const) become its FrameLevels, checked by one
// OpFrameRoom of contexts alone after the start's poll, which leaves to
// Go there, nothing done yet, and checked by the VM at every other entry
// -- a loop's header Go enters by on-stack replacement among them. A start
// that is a loop's header, which has no such poll, has the check at the
// end of its entry's block, where a call enters, before the loop: kept at
// each inlined call, it had been made at every turn of the loop. Code
// compiled for a frame at a loop's header (Func's FrameAt) has no start:
// Go makes its every entry -- the header's, a resume's -- and checks both
// there, so the code checks neither; kept at each inlined call, the
// contexts' check had been made at every turn of the loop, and with no
// FrameLevels Go had made no contexts at the entry: the first turn to take
// the deepest inlined path left there. The frame of an operand's
// conversion that an operator's or a comparison's routine answers with no
// frame (CallSite's Operate, Compare) is among the levels too: a level's
// depth is one while it lives, so that the routine need not ask at each
// conversion whether that frame is within the frame limit
// (abi.GoCallState's Room). Code that suspends, a generator's or an async
// function's, whose resumptions native code enters past its start (Func's
// GenEntry), keeps the checks where they are.
func (b *builder) roomAtStart() {
	poll := b.startPoll
	var entry *Block
	if poll == nil && b.f.FrameAt == 0 {
		for _, e := range b.f.Entries {
			if e.PC == 0 && !e.Resume && !e.OSR && e.Block != nil && e.Block.Header != nil {
				entry = e.Block
			}
		}
		if entry == nil {
			return
		}
	}
	for _, in := range b.root.p.Code {
		if in.Op == ir.Host && (in.Suspend || in.Await) {
			return
		}
	}
	f := b.f
	room, levels, converts := 0, 0, 0
	var hasLoop, hasCall bool
	for _, blk := range f.Blocks {
		if blk.LoopHeader {
			hasLoop = true
		}
		w := 0
		removed := false
		for _, v := range blk.Values {
			if v.Op != OpFrameRoom {
				if v.Op == OpCall {
					if sites := v.Calls(); len(sites) > 0 {
						hasCall = hasCall || sites[0].Go == 0
						if sites[0].Operate || sites[0].Compare {
							converts = max(converts, 1+v.State.InlineDepth())
						}
					}
				}
				if removed {
					blk.Values[w] = v
				}
				w++
				continue
			}
			removed = true
			room = max(room, v.Index)
			if v.Key != 1 {
				levels = max(levels, int(max(v.Const.Bits, 1)))
			}
		}
		if removed {
			clear(blk.Values[w:])
			blk.Values = blk.Values[:w]
		}
	}
	if hasLoop && hasCall && (levels == 0 || len(f.Inlined) != 0) {
		// Hoist frame-depth checks for native OpCalls inside loops to entry
		// so the call sites skip repeating depthPast on every iteration.
		// From the workspace, as the build's other tables: a warm compile
		// allocates none of it.
		inLoop := f.bools(len(f.Blocks))
		work := f.blockList(0)
		for _, h := range f.Blocks {
			if !h.LoopHeader {
				continue
			}
			inLoop[h.ID] = true
			for i, p := range h.Preds {
				if i < len(h.Backedge) && h.Backedge[i] && !inLoop[p.ID] {
					inLoop[p.ID] = true
					work = f.appendBlock(work, p)
				}
			}
			for len(work) > 0 {
				cur := work[len(work)-1]
				work = work[:len(work)-1]
				for _, p := range cur.Preds {
					if !inLoop[p.ID] {
						inLoop[p.ID] = true
						work = f.appendBlock(work, p)
					}
				}
			}
		}
		for _, blk := range f.Blocks {
			if !inLoop[blk.ID] {
				continue
			}
			for _, v := range blk.Values {
				if v.Op != OpCall {
					continue
				}
				if sites := v.Calls(); len(sites) == 0 || sites[0].Go != 0 {
					continue
				}
				d := 1
				if v.State != nil {
					d += v.State.InlineDepth()
				}
				levels = max(levels, d)
			}
		}
	}
	levels = max(levels, converts)
	f.FrameRoom, f.FrameLevels = room, levels
	if levels == 0 || poll == nil && entry == nil {
		return
	}
	if poll == nil {
		// At the end of the start's entry, its state the entry's.
		v := f.newValue(entry, OpFrameRoom, None)
		v.Key, v.Const = FrameRoomLevels, ir.Value{Bits: uint64(levels)}
		v.Aux, v.State = int(ir.HostExit), entry.Header
		v.State.addUse()
		return
	}
	blk := poll.Block
	at := slices.Index(blk.Values, poll)
	v := f.newValue(blk, OpFrameRoom, None)
	// newValue appended it: after the poll instead.
	blk.Values = slices.Insert(blk.Values[:len(blk.Values)-1], at+1, v)
	v.Key, v.Const = FrameRoomLevels, ir.Value{Bits: uint64(levels)}
	v.Aux, v.State = int(ir.HostExit), poll.State
	v.State.addUse()
}

// scratchUsed notes in the scratch how far b wrote the tables of it that
// hold pointers (scratch's frameOfUsed and the rest), however b's build
// ends -- a refusal's panic too -- for the workspace's rewind to clear.
// Each of b's slices of them is only appended to and written below its
// length, from a table its build took from the scratch, cleared as far
// as it takes it (idTable, defTable's reset and grow), so the most of
// its length is as far as it wrote that table; where an append moved
// the slice to a table of its own, the scratch's was full, and its mark
// is past its room, which the rewind clears whole. The definitions'
// tables change places at a growth (defTable's grow), so their one mark
// is the most of either's length, and a build's last table is its
// longest.
//
// It also gives back to the scratch the lists and maps the build took
// from it -- named, inlineAsked, entryPCs, stale, heapKills, the inlined
// and peeled maps and the frames' maps (allocFrameMap,
// allocFrameCallMap) -- cleared where they hold pointers, so that none
// keeps what the build made, or the programs it read, alive past it.
func (b *builder) scratchUsed() {
	sc := b.f.scr()
	if cap(b.frameOf) > cap(sc.frameOf) {
		sc.frameOf = b.frameOf
	}
	if cap(b.incomplete) > cap(sc.incomplete) {
		sc.incomplete = b.incomplete
	}
	if cap(b.named) > cap(sc.named) {
		sc.named = b.named[:0]
	}
	clear(b.inlineAsked)
	sc.inlineAsked = b.inlineAsked[:0]
	clear(b.inlineFailed)
	sc.inlineFailed = b.inlineFailed[:0]
	sc.entryPCs = b.entryPCs[:0]
	if b.stale != nil {
		clear(b.stale)
		if cap(b.stale) > cap(sc.stale) {
			sc.stale = b.stale[:0]
		}
	}
	clear(b.heapKills)
	sc.heapKills = b.heapKills[:0]
	if b.inlined != nil {
		clear(b.inlined)
		sc.inlinedMap = b.inlined
	}
	if b.peeled != nil {
		clear(b.peeled)
		sc.peeledMap = b.peeled
	}
	clear(sc.peelMemo)
	if b.peels != nil {
		clear(b.peels[:cap(b.peels)])
		sc.peels = b.peels[:0]
	}
	if cap(b.dropped) != 0 {
		sc.peelDropped = b.dropped[:0]
	}
	if len(b.peels) != 0 {
		sc.peelIn, sc.peelFirst, sc.peelPos, sc.peelIdom = b.peelIn[:0], b.peelFirst[:0], b.peelPos[:0], b.peelIdom[:0]
		sc.peelStack, sc.peelKeys = b.peelStack[:0], b.peelKeys[:0]
		clear(b.peelDom[:cap(b.peelDom)])
		sc.peelDom, sc.peelSeen = b.peelDom[:0], b.peelSeen[:0]
		clear(b.peelOuter[:cap(b.peelOuter)])
		sc.peelOuter = b.peelOuter[:0]
		clear(b.peelOrder[:cap(b.peelOrder)])
		clear(b.peelWork[:cap(b.peelWork)])
		clear(b.peelLatches[:cap(b.peelLatches)])
		sc.peelOrder, sc.peelWork, sc.peelLatches = b.peelOrder[:0], b.peelWork[:0], b.peelLatches[:0]
	}
	for i := range sc.frameMapUsed {
		clear(sc.frameMapPool[i])
	}
	sc.frameMapUsed = 0
	for i := range sc.frameCallUsed {
		clear(sc.frameCallPool[i])
	}
	sc.frameCallUsed = 0
	sc.frameOfUsed = max(sc.frameOfUsed, len(b.frameOf))
	sc.incompleteUsed = max(sc.incompleteUsed, len(b.incomplete))
	sc.defUsed = max(sc.defUsed, len(b.defs.entries), len(b.defs.spare))
	sc.phiArgsUsed = max(sc.phiArgsUsed, b.phiArgsTop)
}

// allocFrameMap is an empty map for a frame's inlined callees by PC
// (frame's inlined, copyInlined): the next of the scratch's pool
// (frameMapPool) the build has not taken yet, or a new one added to it.
// scratchUsed clears every one the build took and gives them back for the
// next build; the pool's maps never shrink, and scratchBytes does not
// count them.
func (b *builder) allocFrameMap() map[int]*frame {
	sc := b.f.scr()
	if sc.frameMapUsed < len(sc.frameMapPool) {
		m := sc.frameMapPool[sc.frameMapUsed]
		sc.frameMapUsed++
		return m
	}
	m := map[int]*frame{}
	sc.frameMapPool = append(sc.frameMapPool, m)
	sc.frameMapUsed++
	return m
}

// allocFrameCallMap is allocFrameMap for a frame's calls made natively
// from it (frame's calls), from the scratch's frameCallPool.
func (b *builder) allocFrameCallMap() map[int]frameCall {
	sc := b.f.scr()
	if sc.frameCallUsed < len(sc.frameCallPool) {
		m := sc.frameCallPool[sc.frameCallUsed]
		sc.frameCallUsed++
		return m
	}
	m := map[int]frameCall{}
	sc.frameCallPool = append(sc.frameCallPool, m)
	sc.frameCallUsed++
	return m
}

// allocInlinedMap is the root's map of the callees inlined by PC
// (builder's inlined): the scratch's one, which scratchUsed clears at the
// build's end, made the first time a build asks.
func (b *builder) allocInlinedMap() map[int]*frame {
	sc := b.f.scr()
	if sc.inlinedMap != nil {
		return sc.inlinedMap
	}
	sc.inlinedMap = map[int]*frame{}
	return sc.inlinedMap
}

// allocPeeledMap is allocInlinedMap for the root's peeled loops' first
// blocks by header PC (builder's peeled).
func (b *builder) allocPeeledMap() map[int]*Block {
	sc := b.f.scr()
	if sc.peeledMap != nil {
		return sc.peeledMap
	}
	sc.peeledMap = map[int]*Block{}
	return sc.peeledMap
}

// errFindsNothing is a first build's (buildCalls) that is not made: its
// plan held something back, so that it is not the code, and it can find
// no closure to inline.
var errFindsNothing = errors.New("ssa: a first build that finds nothing")

// callsPlainly reports whether the root has a call that is no method's
// (CalledClosureFeedback's CallShape, of a call to Go, ir.Host): the only
// calls calledClosures takes for those of a closure the function makes,
// as their callee.
func (b *builder) callsPlainly() bool {
	cf, ok := b.fb.(CalledClosureFeedback)
	if !ok {
		return false
	}
	p := b.root.p
	for pc, in := range p.Code {
		if in.Op != ir.Host || !reachable(p, pc) {
			continue
		}
		if _, method, ok := cf.CallShape(pc); ok && !method {
			return true
		}
	}
	return false
}

// makesClosure reports whether p makes a closure (ir.Closure) where it
// runs.
func makesClosure(p *ir.Program) bool {
	for pc, in := range p.Code {
		if in.Op == ir.Closure && reachable(p, pc) {
			return true
		}
	}
	return false
}

type builder struct {
	// callbacks are the cells of the templates of the loops' callbacks
	// planning left unmade (planCallback), and makeCallbacks has it leave
	// none (buildTally).
	callbacks     []uintptr
	makeCallbacks bool
	// peels are the loops planned peeled (peel), and peelIn, peelFirst and
	// dropped, by block ID, their own blocks, their copies' first blocks
	// and the blocks of copies dropped (decidePeel); peelPos,
	// peelOrder and peelIdom decidePeel's lists, kept for the next.
	peels                      []peeledLoop
	peelIn, peelFirst, peelPos []int32
	peelIdom                   []int32
	dropped                    []bool
	// literals are knownBool's operands that are literals; foldWork is
	// reached's list, kept for the next, and reorder says the blocks'
	// order is no longer one (reached).
	literals  [2]Value
	foldWork  []*Block
	reorder   bool
	peelOrder []*Block
	// askFirst is the loop of Workspace's AskFirst, once its own blocks are
	// filled (asksFirst).
	askFirst *peeledLoop
	// peelWork, peelStack and peelLatches are the walks' lists
	// (peelRegions, peelGuard), peelKeys the classes a loop's writes
	// kill (loopKills), and peelOuter what unwrittenIn found of the loops
	// around them; all of these the compile's scratch's.
	peelWork, peelLatches []*Block
	peelStack             []int32
	peelKeys              [][2]uint64
	// peelDom and peelSeen are, by block ID, the walks back from a loop's:
	// each block's immediate dominator once found (dominatorOf) and the
	// walk that came to it last, by its number, peelStamp (eachBefore).
	peelDom   []peelDominator
	peelSeen  []int32
	peelStamp int32
	peelOuter []peelOuter
	// refusals, where the workspace records them (Workspace's
	// RecordRefusals), is the calls asked to be inlined and not, by the
	// frame and PC they are made at, with why: an answer given later at the
	// same call replaces it, and an inlining removes it (inlineSiteAt).
	// why and whyCallee are what the last refusal said (refuse).
	refusals  map[refusalAt]InlineRefusal
	why       string
	whyCallee uintptr
	// depth is how deep the build inlines (InlineDepth).
	depth int
	// noFrameCalls is set while a loop's callback, or a closure the root
	// gives a callee, is planned: no frame inlined there makes a call of
	// a function natively (frame's noCalls).
	noFrameCalls bool
	// tailFrameCall is set while frameCallTail plans a call in tail
	// position, which frameCall otherwise refuses.
	tailFrameCall bool
	// inlineAsked are InlineCalls' answers, each program's once a build
	// (inlineCallsOf).
	inlineAsked []inlineAnswer
	// inlineFailed are the callees whose inlining in a frame was refused,
	// with what the build had then spent (inlineFailure): one asked again
	// with as many slots, as deep and as much of the budget spent is
	// refused at once (inlineRefused).
	inlineFailed []inlineFailure
	// queue is the plan's calls that may be inlined, the root's and its
	// inlined callees', taken best first (inlineQueue).
	queue inlineQueue
	// startPoll is register code's start's poll, where a call enters it
	// (OpPoll), which the frame room is checked after (roomAtStart).
	startPoll *Value
	// dispatched are the blocks that check a call of several functions
	// inlined at once calls one of them (planInlined), each that callee's
	// frame (fillDispatch).
	dispatched    []dispatchedEntry
	dispatchedBuf [8]dispatchedEntry
	// curDef is a flat per-block cache of b.defs for curDefBlk, valid for
	// slot s when curDefMark[s] == curDefGen, avoiding hash probes on
	// repeated reads and writes in the block being filled.
	curDefBlk  *Block
	curDef     []*Value
	curDefMark []int32
	curDefGen  int32
	// stepOn is the register a register loop's step writes, by the block
	// where its loop goes on, which assigns it there (iterStep).
	stepOn map[*Block]stepDef
	// atomic says the root's instruction being built follows one of its
	// register instruction's that committed (atomicInstruction);
	// atomicErr is the exit such a build made.
	atomic    bool
	atomicErr error
	// kindsOwn says the Func's Kinds are its own, not its root program's,
	// which inlined typed callees' kinds extend (frameKinds).
	kindsOwn bool
	// p and fb are the program the block being translated is in, and its
	// feedback: the function's own (root), or an inlined callee's.
	p      *ir.Program
	fb     Feedback
	fbc    fbCache
	f      *Func
	nslots int
	// named is where stateSlots lists a state's slots; stating says a
	// state is being made (stateSlots).
	named   []int32
	stating bool

	// root is the function's own frame, cur the one translated now;
	// inlined are the callees, by the PC of their call; frameOf is each
	// block's frame, by block ID, nil for the function's own.
	root, cur *frame
	inlined   map[int]*frame
	// calls are the calls made natively (OpCall), by PC: their blocks go
	// on to the next instruction's.
	calls [][]*CallSite
	// callKeeps are, by PC, the keep cells of the calls' results (calls),
	// plus one: 0 for a PC with none.
	callKeeps []int
	// closureKeeps are, by PC, the keep cells of the closures the root's
	// code makes, or -1 for one Go makes (closureKeep).
	closureKeeps map[int]int
	// forEaches are the forEach calls the root makes a loop of, by PC
	// (forEachAt), decided in planning.
	forEaches map[int]forEachPlan
	// made are the closures the root's code does not make, by PC: the
	// callbacks of loops their calls are inlined in (forEachPlan's made),
	// each its template's address (MadeCallback's Template).
	made map[int]uintptr
	// called are the calls to inline of closures the function makes that
	// nothing else uses (calledClosures), by PC, each the PC of its
	// closure; madeCalls the closures their inlining leaves unmade.
	called    map[int]int
	madeCalls map[int]*MadeCallback
	// leftOutMade are the closures of madeCalls made where a call made
	// natively with its inlined frame left out takes one (leftOutMakes):
	// each the make's value and the closure's PC, which unmadeAlone takes
	// for the closure's own.
	leftOutMade []leftOutMake
	// typedArrays are the global reads whose bindings held typed arrays,
	// each the element type plus one (GlobalSite's TypedKind), or typedAny
	// (GlobalSite's Typed), and the reads of captured bindings that did
	// (UpvalueTypedFeedback), which element reads of them read as such.
	typedArrays map[*Value]uint8
	frameOf     []*frame
	// stale are the captured bindings' and captured locals' markers
	// (OpUpvalueStale), by slot; here is the block of the instruction
	// being built, at herePC, whose state a read there loads a binding
	// from its cell with (read); rootSt is the state of the root frame's
	// instruction being built, at rootPC in rootBlk, which an inlined
	// callee's leaves as it is, made once, as its guards share it
	// (rootState).
	stale   []*Value
	here    *Block
	herePC  int
	rootSt  *FrameState
	rootBlk *Block
	rootPC  int

	// heaps are the cells of the heaps typed code read (heapOf), each a
	// variable of the slots heapSlot gives; heapMarks their slots' stale
	// markers; heapKills the blocks a call made them stale in.
	heaps     []uintptr
	heapMarks []*Value
	heapKills []*Block
	// tableIdx is, for each function typed code read from a function
	// table, the index it read it at (tableRead).
	tableIdx map[*Value]*Value

	entryPCs []int
	blockAt  []*Block // by the PC a block starts at
	// osr is, in code compiled for a loop (Func's FrameAt), the PC of its
	// header, never 0; 0 otherwise (loopEntries).
	osr int
	// role is, by block ID, the role of a block planning made besides
	// those of a frame's instructions (roleOf); nil where it made none.
	role []uint8
	// peeled are the first blocks of the root's peeled iterations, by the
	// PC of their loops' headers (peeledAt).
	peeled map[int]*Block
	// endOf is the last PC of each block, by block ID.
	endOf []int

	// By block ID, which is unique while the builder runs: each block's
	// definitions by slot (defTable), whether it is sealed and filled, and
	// the phis it made before it was sealed. translating says the blocks
	// are being filled.
	defs        defTable
	translating bool
	// marks mark a sealed block's slot whose predecessors' values are
	// being read (mergeVar), each of the block markBlock, markDepth of
	// them in use; and phiArgs holds those values, each read's after the
	// reads it is inside of.
	marks     []*Value
	markDepth int
	phiArgs   []*Value
	// phiArgsTop is the most phiArgs has held, how far it wrote its table
	// (scratch's phiArgsUsed), noted at each append, so that a build a
	// refusal ends midway notes what it wrote.
	phiArgsTop int
	// dirtyLists and mergeDiff are stateSlots' lists of the slots to read
	// again (mergeFrom).
	dirtyLists [][]int32
	mergeDiff  []int32
	last       []lastState
	sealed     []bool
	filled     []bool
	incomplete [][]slotPhi
	// nextBlock is the ID a block an instruction splits off is given
	// (splitOn); next, the block the instructions after the one being
	// built go on in, if it split its own; splits, the blocks the
	// instructions of the block being filled split off.
	nextBlock int
	next      *Block
	splits    []*Block
	splitsBuf [16]*Block

	// BigInts' low bits (wraps): wrapped holds, by PC, whether the
	// operator there is made on its operands' low 64 bits, 1 if so and 2
	// if not, once asked; words, the words such operators made, by the
	// placeholder each one's slot holds until its operator or call takes
	// it; region, the state their guards exit to, the first one's.
	wrapped []uint8
	words   map[*Value]*Value
	region  *FrameState
	// sole is the locals that hold their values alone, and soleOK whether
	// the code may give BigInts' blocks back (BigIntRecycleFeedback), once
	// asked (soleAsked).
	sole              uint64
	soleOK, soleAsked bool

	// provisional says a first build inlines callees whose calls of what
	// they are given (InlineCallsGiven) it leaves to exits, for its
	// analysis to find the closures the root gives them (calledClosures);
	// givenStates are those exits' states. given are, in a second build,
	// the calls of what a callee is given to inline, by their paths (frame's
	// path), each the PC of the closure the root makes that it calls.
	provisional bool
	pendingAny  bool
	// heldBack says a first build did without what a build that inlines no
	// calls of what callees are given does: a call of several functions
	// inlined behind checks (polySites), an inlined frame left out at its
	// call in tail position deep in the stack (leavesOut), or the root's
	// own frame given up there to a callee it inlines (OpTailSelf).
	heldBack    bool
	givenStates []givenState
	given       map[string]int
}

// givenState is a first build's exit at a call of what an inlined callee
// is given (frame's pending): the frame, the call's PC and the state.
type givenState struct {
	fr    *frame
	pc    int
	state *FrameState
}

// property is the feedback for a property operation at pc, if any.
func (b *builder) property(pc int) (PropertySite, bool) {
	s, ok := b.propertyAt(pc)
	if s == nil {
		return PropertySite{}, false
	}
	for _, sh := range s.Inside {
		if b.f.Inside == nil {
			b.f.Inside = map[uintptr]struct{}{}
		}
		b.f.Inside[sh] = struct{}{}
	}
	return *s, ok
}

// propertyOp reports whether in is a property site (propertyAt): a
// property's read or write, or a private member's presence.
func propertyOp(in *ir.Instruction) bool {
	switch in.Op {
	case ir.PropertyRead, ir.PropertyWrite, ir.ReferenceRead:
		return true
	case ir.HasProperty:
		return in.Private
	}
	return false
}

// propertyAt is property's answer where the frame keeps it, nil if pc is
// no property site, for what only reads it: an entry of the frame's
// answers, which have room for each property site from the first ask
// (answer), so that it stays where it is for the compile. Translation,
// which may change the site's shape, takes property's copy.
func (b *builder) propertyAt(pc int) (*PropertySite, bool) {
	if b.fb == nil || !propertyOp(&b.p.Code[pc]) {
		return nil, false
	}
	a := b.answer(pc)
	if a.asked&askedSite == 0 {
		site, ok := b.fb.Property(pc)
		a = b.answer(pc)
		a.site, a.ok, a.asked = site, ok, a.asked|askedSite
	}
	return &a.site, a.ok
}

// host reports whether the instruction at pc is left to Go whole: it ends
// its block, and the next PC is an entry. The plan asks it of each
// instruction at each leader, block's end and entry, and each answer is
// a search of the VM's caches, so the frame keeps its answers (hosts),
// which nothing the plan does changes.
func (b *builder) host(pc int) bool {
	if k := b.cur.hosts[pc]; k != 0 {
		return k == 2
	}
	return b.hostSlow(pc)
}

// hostSlow is host where the frame has no answer for pc yet: found
// (hostOf), and kept in the frame's hosts.
func (b *builder) hostSlow(pc int) bool {
	h := b.hostOf(pc)
	if h {
		b.cur.hosts[pc] = 2
		return true
	}
	b.cur.hosts[pc] = 1
	return false
}

// hostOf is host's answer, found.
func (b *builder) hostOf(pc int) bool {
	switch b.p.Code[pc].Op {
	case ir.Host:
		return !b.nativeHost(pc)
	case ir.Call:
		return true
	case ir.PropertyRead, ir.PropertyWrite, ir.ReferenceRead:
		if _, ok := b.stringPropertyAt(pc); ok {
			return false
		}
		if _, ok := b.accessor(pc); ok {
			// A call of its getter or setter (AccessorSite), as a call is
			// left to Go but where it is made natively.
			return true
		}
		_, ok := b.propertyAt(pc)
		// Register code's private member Go reads or writes from native
		// code where native code does not (whole), which goes on after it.
		return !ok && !(b.p.Code[pc].Private && b.wholeAt(pc))
	case ir.BindingRead:
		_, ok := b.global(pc)
		return !ok
	case ir.BindingWrite:
		site, ok := b.global(pc)
		return !ok || site.Fixed
	case ir.BindingCheck:
		_, ok := b.global(pc)
		return !ok
	case ir.ObjectLiteral, ir.ArrayLiteral:
		_, _, ok := b.literal(pc)
		return !ok
	case ir.StringConst, ir.TemplateObject:
		_, _, ok := b.stringCell(pc)
		return !ok
	case ir.BigIntConst:
		f, ok := b.fb.(BigIntConstFeedback)
		if !ok {
			return true
		}
		_, _, _, ok = f.BigIntCell(pc)
		return !ok
	case ir.UpvalueRead, ir.UpvalueWrite:
		// The function's own captured bindings, which its context has;
		// an inlined callee's where its closure's cells are known
		// (InlineSite's Upvalues), are the function's the call calls
		// (ByCode), or are the root's own (Captured); the rest Go's.
		return b.cur != b.root && b.cur.site.Upvalues == 0 && b.cur.site.ByCode == 0 && b.cur.site.Captured == nil
	case ir.StringAdd, ir.StringConcat, ir.HasProperty, ir.DeleteProperty:
		// A call of Go (GoAdd, GoConcat, GoHas, GoDelete), where the VM
		// answers it.
		return !b.goCalls()
	case ir.StringPart:
		// Checked natively; where the check failed before, Go's as a concat
		// of one part.
		return b.fb != nil && b.fb.Generic(pc) && !b.goCalls()
	case ir.FieldDefine:
		// One whose definition is not planned Go makes from native code
		// (whole), which goes on after it: no exit, whose block would have
		// no state.
		_, ok := b.define(pc)
		return !ok && !b.wholeAt(pc)
	case ir.Rethrow:
		return b.generic(pc)
	case ir.ArgumentRead:
		// The call's arguments, an inlined callee's (InlineSite's
		// ReadsArguments), but where a read of them failed before; the
		// function's own, a call of Go (GoArgument), where the VM answers
		// it.
		if b.cur == b.root {
			return !b.goCalls()
		}
		return !b.cur.site.ReadsArguments && !(b.cur.site.Window && b.cur.site.Arguments) || b.generic(pc)
	case ir.NewTarget:
		// The function's own, a value with a keep cell of its own; an
		// inlined callee's what its call makes it, the function its
		// window's register 0 holds, or undefined.
		if b.cur == b.root {
			return !b.p.NewTarget || b.f.Keeps >= b.f.keepLimit()
		}
		return !b.cur.site.Window
	case ir.IterStep:
		// A call of Go (GoCall, Step), where the VM answers it. Register
		// code's loop step writes its register only where the loop goes
		// on: the root's assigns it in the block after the step (stepOn),
		// which the step alone may reach; an inlined callee's, and one
		// whose next instruction something else jumps to, is Go's.
		if !b.goCalls() {
			return true
		}
		if b.p.Origin != nil && !b.p.Code[pc].When {
			return b.cur != b.root || b.stepJoined(pc)
		}
		return false
	case ir.Closure, ir.CloseUpvalues:
		// A call of Go (GoClosure, GoClose), on the function's own frame --
		// a closure's with a keep cell for it (closureKeep).
		if b.cur != b.root || !b.goCalls() {
			return true
		}
		if b.p.Code[pc].Op == ir.Closure {
			b.closureKeep(pc)
		}
	case ir.ArrayRead:
		// An element read of one key's getter (keyedAccessor): a call of
		// it, as a property's accessor is.
		_, ok := b.keyedAccessor(pc)
		return ok
	}
	return false
}

// stepDef is a register loop step's result and its register (stepOn).
type stepDef struct {
	slot int
	v    *Value
}

// stepJoined reports whether anything but the loop step at pc goes to the
// instruction after it: a jump, a branch, another step, a handler.
func (b *builder) stepJoined(pc int) bool {
	next := pc + 1
	for q, in := range b.p.Code {
		if q != pc && (in.Op == ir.Jump || in.Op == ir.Branch || in.Op == ir.IterStep) && in.Target == next {
			return true
		}
	}
	for _, h := range b.p.Handlers {
		if int(h.PC) == next {
			return true
		}
	}
	return false
}

// closureKeep is the keep cell the closure the root's code makes at pc is
// kept in, taken the first time planning asks (host), as a literal's is
// (literal).
func (b *builder) closureKeep(pc int) int {
	if k, ok := b.closureKeeps[pc]; ok {
		return k
	}
	k := b.f.Keeps
	b.f.Keeps++
	if b.closureKeeps == nil {
		b.closureKeeps = map[int]int{}
	}
	b.closureKeeps[pc] = k
	return k
}

// initExit is how the check at pc that a binding is initialized leaves
// where it is not: a guard's exit, and once that has failed (Generic) to
// Go, which throws, as V8's code calls its runtime to. A read that goes on
// meeting the dead zone, its error caught, had deoptimized at each run.
func (b *builder) initExit(pc int) ir.ExitKind {
	if b.fb != nil && b.fb.Generic(pc) {
		return ir.HostExit
	}
	return ir.GuardExit
}

// thisCheckKind is how a check at pc of slot that it is initialized leaves where
// it is not (ir.Instruction's Check): a register code's derived
// constructor's this slot (ir.Program's This), unbound, to Go, which
// throws the ReferenceError, or as any binding's does (initExit).
func (b *builder) thisCheckKind(pc, slot int) ir.ExitKind {
	if p := b.p; p.Origin != nil && p.This && slot == p.UpvalueBase+p.Upvalues {
		return ir.HostExit
	}
	return b.initExit(pc)
}

// literalKeep is a literal's site and the keep cell its object is kept in,
// or -1 for a literal Go makes.
type literalKeep struct {
	_    [0]func() // nothing compares two: no equality function
	site LiteralSite
	keep int
}

type literalEntry struct {
	_    [0]func()
	pc   int
	keep literalKeep
}

// literal is the site of the object literal at pc of the frame being
// translated (LiteralFeedback), if its code may make it natively, and the
// keep cell its object is kept in.
// The cell is taken the first time planning asks (host), and the answer
// kept: planning and building must agree, and a cell taken only when the
// literal was built -- after the calls before it had taken theirs -- could
// be one too many, the literal then left to Go where planning had made no
// exit for it, and the literal not made at all.
func (b *builder) literal(pc int) (LiteralSite, int, bool) {
	fr := b.cur
	if fr.literalOwner != nil {
		fr = fr.literalOwner
	}
	for i := range fr.literals {
		if fr.literals[i].pc == pc {
			k := fr.literals[i].keep
			return k.site, k.keep, k.keep >= 0
		}
	}
	k := literalKeep{keep: -1}
	if f := b.literalFB(); f != nil {
		if site, ok := f.Literal(pc); ok && site.Pool != 0 {
			k = literalKeep{site: site, keep: b.f.Keeps}
			b.f.Keeps++
		}
	}
	fr.literals = b.f.appendLiteralEntry(fr.literals, literalEntry{pc: pc, keep: k})
	return k.site, k.keep, k.keep >= 0
}

// reloadUpvalues has each of the function's captured bindings be its cell's
// value now: at an entry, and after a native call, whose callee may assign
// one. Between, a binding is the value last read or assigned, as a local
// is; unused, the loads are dead. After a call, the loads carry the state
// there, st, which a guard that unboxes one exits to (unboxPhis), as an
// entry's header is for its loads.
//
// A local an inner closure captures (ir.Program's Captured) is so too: the
// closure reads and assigns it where the frame has it, which is its cell.
func (b *builder) reloadUpvalues(blk *Block) { b.reloadCells(blk, b.root.p.Captured) }

// reloadCells is reloadUpvalues of the captured bindings and of locals,
// those of the root's that locals marks.
func (b *builder) reloadCells(blk *Block, locals []bool) {
	p := b.root.p
	if b.stale == nil {
		n := p.UpvalueBase + p.Upvalues
		sc := b.f.scr()
		if cap(sc.stale) >= n {
			b.stale = sc.stale[:n]
			clear(b.stale)
		} else {
			b.stale = make([]*Value, n)
			sc.stale = b.stale[:0]
		}
	}
	mark := func(slot int) {
		if b.stale[slot] == nil {
			b.stale[slot] = b.f.alloc(Value{Op: OpUpvalueStale, Type: Tagged, Index: slot})
		}
		b.write(slot, blk, b.stale[slot])
	}
	for i := range p.Upvalues {
		mark(p.UpvalueBase + i)
	}
	for i, c := range locals {
		if c {
			mark(i)
		}
	}
}

// reloadAfterCall is reloadUpvalues after a call, which may assign a
// captured binding, or a local a closure assigns -- not one no closure
// assigns (ir.Program's Assigned), which the call leaves as it is. The
// heaps typed code reads are stale after it too, the call able to
// detach or move their buffers (heapOf).
func (b *builder) reloadAfterCall(blk *Block) {
	b.staleHeaps(blk)
	if p := b.root.p; p.Upvalues != 0 || p.Assigned != nil {
		b.reloadCells(blk, p.Assigned)
	}
}

// hasCells reports whether the function has captured bindings, or locals
// closures capture: what a call may assign (reloadUpvalues) -- or is
// typed code, whose heaps a call may change (heapOf).
func (b *builder) hasCells() bool {
	return b.root.p.Upvalues > 0 || b.root.p.Captured != nil || b.root.p.Kinds != nil
}

// cellOf is the cell of slot, a captured binding's or a captured local's,
// in blk: where its value is now.
func (b *builder) cellOf(blk *Block, slot int) *Value {
	p := b.root.p
	if p.Cells && slot < p.UpvalueBase {
		// A captured local in a cell of its own (ir.Program's Cells).
		cell := b.f.newValue(blk, OpUpvalueCell, Source)
		cell.Index, cell.Aux = cellIndex(p, slot), 1
		return cell
	}
	if slot >= p.UpvalueBase {
		cell := b.f.newValue(blk, OpUpvalueCell, Source)
		cell.Index = slot - p.UpvalueBase
		return cell
	}
	cell := b.f.newValue(blk, OpLocalCell, Source)
	cell.Index = slot
	return cell
}

// loadUpvalue is slot, a captured binding or a captured local, loaded from
// its cell at the end of blk, with st the state a guard that unboxes it
// exits to (unboxPhis), if any: a read's, which the binding's variable met
// marked stale.
// reloadStale is slot's value as blk leaves it where its value there is
// stale, the marker: a captured binding's or a heap's, loaded from its
// cell at blk's end.
func (b *builder) reloadStale(blk *Block, slot int, stale *Value) *Value {
	if slot < 0 {
		v := b.heapLoad(blk, slot)
		b.found(slot, blk, v)
		return v
	}
	v := b.loadUpvalue(blk, stale.Index, nil)
	b.write(slot, blk, v)
	return v
}

func (b *builder) loadUpvalue(blk *Block, slot int, st *FrameState) *Value {
	cell := b.cellOf(blk, slot)
	v := b.f.newValue(blk, OpLoadCell, Tagged, cell)
	v.Shadow, v.State = cell, st
	return v
}

// rootState is the state of the root frame's instruction being built,
// made the first time it is asked for.
func (b *builder) rootState() *FrameState {
	if b.rootSt == nil {
		cur := b.cur
		b.cur = b.root
		b.rootSt = b.state(b.rootBlk, b.rootPC)
		b.cur = cur
	}
	return b.rootSt
}

// storeCaptured assigns v to captured local slot in its cell, where an
// inner closure reads it, as an assignment to a captured binding does
// (ir.UpvalueWrite): exiting, if it must, to the state of the root frame's
// instruction that assigns it, which Go makes again -- the state its
// guards share, not one of its own: a state names every live slot, and a
// function of many captured locals made one at each assignment.
func (b *builder) storeCaptured(blk *Block, slot int, v *Value) {
	b.storeCapturedAt(blk, slot, v, b.rootState())
}

// storeCapturedAt is storeCaptured exiting, if it must, to st.
func (b *builder) storeCapturedAt(blk *Block, slot int, v *Value, st *FrameState) {
	w := b.f.newValue(blk, OpPropWrite, None, b.cellOf(blk, slot), v)
	w.Aux, w.State = int(ir.HostExit), st
	st.addUse()
	w.Key, w.Upvalue = localKey(slot), true
	if b.root.p.Cells {
		// A cell of its own, as a captured binding's is.
		w.Key = upvalueKey
	}
}

// cellIndex is captured local slot's index among the cells of a program
// whose captured locals are in cells of their own (ir.Program's Cells):
// how many captured locals come before it, as the VM's GoCells makes them.
func cellIndex(p *ir.Program, slot int) int {
	n := 0
	for i := range slot {
		if p.IsCaptured(i) {
			n++
		}
	}
	return n
}

// stringCell is the cell of the string constant at pc (ConstantFeedback).
func (b *builder) stringCell(pc int) (cell uintptr, word uint64, ok bool) {
	f := b.constFB()
	if f == nil {
		return 0, 0, false
	}
	cell, word, ok = f.StringCell(pc)
	return cell, word, ok && cell != 0
}

// define is what the literal's field at pc adds (LiteralFeedback), an
// inlined callee's as the root's: the feedback is the frame's own, as its
// literal's pool is (literal). Asked of the root alone, a callee's object
// literal inlined left native code at its first field at every call, and
// the call was no longer inlined after jitInlineExits of them.
func (b *builder) define(pc int) (*PropertyAdd, bool) {
	f := b.literalFB()
	if f == nil {
		return nil, false
	}
	add, ok := f.Define(pc)
	return add, ok && add != nil && add.Define
}

// referenceReads is p with the element reads whose speculation failed
// (Feedback's Generic) carried by their cells, as the reads of elements
// used as more than numbers are. p itself is not changed.
func referenceReads(p *ir.Program, fb Feedback) *ir.Program {
	if fb == nil {
		return p
	}
	var q *ir.Program
	for pc, in := range p.Code {
		if in.Op != ir.ArrayRead && in.Op != ir.ArrayUpdate || in.Reference || !reachable(p, pc) || !fb.Generic(pc) {
			continue
		}
		if q == nil {
			c := *p
			c.Code = append([]ir.Instruction(nil), p.Code...)
			q = &c
		}
		q.Code[pc].Reference = true
	}
	if q == nil {
		return p
	}
	return q
}

// goesOn reports whether the instruction at pc is a call Go makes from
// native code, and nothing else (GoCall): native code goes on after it as
// after any other value, in the same block, with no entry after it.
func (b *builder) goesOn(pc int) bool {
	calls := b.callsAt(pc)
	return len(calls) == 1 && calls[0].Go == GoCall
}

// AppendFeedback is Feedback that lets numbers written at arrays' lengths
// be appended natively (Func.ArrayProtos): the realm's prototypes, with
// their shapes as the code is to find them, or false where none may be --
// a prototype with an index in its table, which a shape does not tell of.
type AppendFeedback interface {
	ArrayProtos() ([2]Holder, bool)
}

// FrequencyFeedback is Feedback that knows how often each of a function's
// calls is made for each invocation of it, as the existing tiers counted
// them: V8's call frequency, a call site's count of calls over its
// function's invocations, which V8's feedback vector keeps from its lower
// tiers. Inlining takes the function's own calls made most often first,
// and none made less often than minInliningFrequency (plan,
// inlineSiteAt). A call inside a callee inlined is inlined however seldom
// it is made, as before the counts: V8 inlines the callee and leaves such
// a call a call, where an inlined frame here makes none (InlineCalls) --
// not inlining the callee for it would make a call of the callee, made
// at least that often, of a cold one inlined.
type FrequencyFeedback interface {
	// Frequency is how often the call at pc is made for each invocation
	// of the frame's function, if the feedback knows.
	Frequency(pc int) (float64, bool)
}

// minInliningFrequency is V8's min_inlining_frequency as V8 runs: a call
// made less often than this for each invocation of the function being
// compiled is not inlined, whatever its callee's size, as Turbofan's
// JSInliningHeuristic asks the frequency before it forces a small
// function in -- Turbofan being the optimizing compiler Node runs; the
// exemption of a small callee is Turbolev's (CanInlineCall). The flag's
// default is 0.15, but V8 lowers it to 0.05 wherever Maglev is on, as it
// is by default (flag-definitions.h's
// DEFINE_WEAK_VALUE_IMPLICATION(maglev, min_inlining_frequency, 0.05)):
// Node prints --min-inlining-frequency=0.05 among its flags' values, and
// its optimizing compiler inlines all twelve of AWFY CD's recurse's
// calls of Vector2D's plus and minus, each made in an eighth of
// recurse's runs.
const minInliningFrequency = 0.05

// TooSeldom reports whether a call made freq times for each invocation of
// the compile's function, where that is known, is made too seldom to
// inline (minInliningFrequency): the inliner offers no such call, and the
// VM's walk that gathers a background compile's callees gathers none.
func TooSeldom(freq float64, known bool) bool { return known && freq < minInliningFrequency }

// MinInliningFrequency is minInliningFrequency, for the VM, which decides
// a call made less often a native call, not one to inline (its
// regCallCold).
const MinInliningFrequency = minInliningFrequency

// siteFrequency is how often the root's call at pc, the frame being
// translated being the root's, is made for each invocation of it, if known
// (FrequencyFeedback).
func (b *builder) siteFrequency(pc int) (float64, bool) {
	if b.cur != b.root {
		return 0, false
	}
	ff := b.freqFB()
	if ff == nil {
		return 0, false
	}
	return ff.Frequency(pc)
}

// HasCacheFeedback is Feedback that has native code look the in
// operator's answers up in the VM's cache of them (Func.HasCache): the
// address of the VM's pointer to it, or 0 for none.
type HasCacheFeedback interface {
	HasCache() uintptr
}

// KeyAtomsFeedback is Feedback that has native code hand out a for...in's
// keys of an array's indices and read an element by a key string through
// the VM's tables of them (Func's KeyAtoms and IntStrings): their
// addresses, the strings' made if there is none yet, or 0 for none.
type KeyAtomsFeedback interface {
	KeyAtoms() (keyAtoms, intStrings uintptr)
}

// functionCalls reports whether calls are all of functions' code, through
// their links (CallSite's Entry), as opposed to built-ins native code makes
// itself or calls of Go.
func functionCalls(calls []*CallSite) bool {
	for _, t := range calls {
		if t.Entry == 0 || t.Go != 0 {
			return false
		}
	}
	return len(calls) != 0
}

// ResumeFeedback is Feedback that knows where Go has gone on after what it
// ran -- a call native code makes or inlines, an instruction a host exit
// left to it -- by the PC after it, the interpreter's: the code is built
// with an entry there (Func's Unresumed).
type ResumeFeedback interface {
	Resumed(pc int) bool
}

// resumed reports whether Go has gone on at pc, the PC after what it ran,
// in the function's code (ResumeFeedback).
func (b *builder) resumed(pc int) bool {
	f, ok := b.fb.(ResumeFeedback)
	return ok && f.Resumed(int(b.p.Maps[pc].PC))
}

// generic reports an arithmetic operation or a comparison at pc whose
// speculation failed (Feedback's Generic): what are not numbers go to Go,
// which resumes after it, as they do for == and %.
// specInt32 marks v, the sum or the difference of a number and an int32
// constant at the root's arithmetic site pc, a step (its Aux GuardExit),
// where the site's operands met int32s alone (OperandFeedback's
// OperandInt32) and no guard of it failed: intPhis may then make it an
// int32 operation that exits where it overflows (OpAddI32Ov), to its
// operand's unboxing's state, the site's (stepState) -- the step of a
// loop's counter an int32 phi carries, as V8's Maglev makes a site of
// SignedSmall feedback an Int32AddWithOverflow (or an increment's) and its
// phi representation selector untags the loop's phi. Its overflow fails
// the site, which the code compiled again makes of doubles (Generic). The
// mark is dropped where nothing took it (dropSpecInt32).
func (b *builder) specInt32(v *Value, pc int) {
	if b.cur != b.root || b.p.Kinds != nil || b.generic(pc) {
		return
	}
	if ops, ok := b.operands(pc); !ok || ops != abi.OperandInt32 {
		return
	}
	if !intConstOperand(v.Args[1]) && (v.Op != OpAddF64 || !intConstOperand(v.Args[0])) {
		return
	}
	v.Aux = int(ir.GuardExit)
}

// specInt32Bound marks comparison c, at a site whose operands met int32s
// alone, one whose bound may be taken as an int32 (cmpInt32Operands in its
// Key): int32Bounds checks it an int32 once, where it is unboxed, if the
// other operand is an int32 phi's conversion.
func (b *builder) specInt32Bound(c *Value, pc int) {
	if b.cur != b.root || b.p.Kinds != nil || b.generic(pc) {
		return
	}
	if ops, ok := b.operands(pc); !ok || ops != abi.OperandInt32 {
		return
	}
	c.Key = cmpInt32Operands
}

// intConstOperand reports an operand that is an int32's constant: a
// double, or a number's constant unboxed, before simplify makes it one.
func intConstOperand(v *Value) bool {
	switch {
	case v.Op == OpConstF64:
		return int32Const(math.Float64frombits(v.Const.Bits))
	case v.Op == OpUnboxF64 && v.Args[0].Op == OpConst && v.Args[0].Const.Kind == ir.Number:
		return int32Const(math.Float64frombits(v.Args[0].Const.Bits))
	}
	return false
}

func (b *builder) generic(pc int) bool {
	switch in := b.p.Code[pc]; {
	case in.Op == ir.Binary, in.Op == ir.Branch && in.Operator != ir.Truth, in.Op == ir.Rethrow, in.Op == ir.ArgumentRead,
		in.Op == ir.Unary && in.Operator != ir.Not, in.Op == ir.Update:
		// Or a register instruction's component after a commit (ir's
		// Generic), which may not leave -- where what came before it in
		// its origin committed as it was built (atomicInstruction): after
		// a property's read built to call nothing, add_prop's addition
		// speculates as an add does, and its exit runs the instruction
		// again from its start, the read with it.
		return in.Generic && b.atomic || b.fb != nil && b.fb.Generic(pc) || b.operandsGeneric(pc)
	}
	return false
}

// frame is a program the builder translates: the function's own, or a
// callee inlined at one of its calls.
type frame struct {
	p  *ir.Program
	fb Feedback
	// readCalls are the frame's property reads of register code built to
	// call -- an accessor, or Go for what a megamorphic site's own table
	// and the megamorphic cache do not have -- which commit
	// (commitsBuilt).
	readCalls    []int32
	readCallsBuf [8]int32
	// base is a callee's first slot among the builder's, past the
	// function's own and earlier callees'; place where that lies in the
	// function's frame, past its caller's slots alone (Func's PlaceSlots):
	// callees inlined at different calls of one frame, of which no more
	// than one runs at a time, share their place; blockAt its blocks, by
	// its PC.
	base    int
	place   int
	blockAt []*Block
	site    InlineSite
	// call is the state at the call, where every exit inside the callee
	// goes: Go makes the call, or the interpreter does, from the start. The
	// call's result goes to slot result, and code goes on at cont, the
	// block after the call. start sets the callee's slots: its arguments,
	// its receiver and undefined (init, by its slot), when the call has
	// been checked.
	call      *FrameState
	result    int
	cont      *Block
	start     *Block
	init      []*Value
	callBlock *Block // the caller's block that ends at the call
	// poly are, for a call of several functions inlined at once
	// (inlinePoly), the frames of those of its callees inlined, in the
	// order the call checks its function against them, each frame's the
	// same list; dispatch is the
	// caller's block that checks this frame's (planInlined), the first's
	// the call's own; and object, the first's, the function's object the
	// checks compare.
	poly     []*frame
	dispatch *Block
	object   *Value
	// through says the call of several has functions not inlined, or makes
	// its miss as a generic call, past its checks of those inlined
	// (inlinePoly): the root's call, or the caller's frame's (frameCall).
	// missGeneric says every known target was inlined and through is only
	// the cold generic-call miss path (Deferred).
	through     bool
	missGeneric bool
	// tailDeep says the call is in tail position in an inlined frame, the
	// callee inlined where the stack is shallow, and, deeper, the call made
	// natively from the caller's frame (frameCall) with that frame left
	// out (planInlined's through, InlineCache's CallState).
	tailDeep bool
	// tailUnmarked says the call is such a call in tail position, planned
	// with its frame left out deeper but for its site's feedback, which no
	// run made deep (InlineSite's TailDeep): deeper, the code deoptimizes
	// in the frame's state at the call (OpTailRoom, GuardExit), the
	// interpreter giving the frame up and noting the site, and the code
	// compiled again plans the frame left out. Planned for every such
	// call, the path left out had cost code that never goes deep --
	// Octane's Gameboy, its opcode functions' calls in tail position --
	// its join's phis and keep cells.
	tailUnmarked bool
	// parent is the frame of the call, the function's own or a callee's;
	// depth how many inlined frames this is inside, itself included; and
	// inlined the callees inlined in it, by the PC of their call; and
	// copyInlined those inlined in its loops' peeled iterations, each
	// planned again (peel.go's cloneFrame).
	parent      *frame
	depth       int
	inlined     map[int]*frame
	copyInlined map[int]*frame
	// unreached says no edge reaches its call, whose block a branch of a
	// known condition took out (leaveUnreached): it is no part of the function.
	unreached bool
	// receiver is an inlined construction's object, its result, and keep
	// the cell it is kept in, taken when the inlining was decided.
	receiver *Value
	keep     int
	// args are the arguments the call gave it, which a call it forwards
	// them to is given (InlineSite's Forward), and argSlot the first of
	// them among the caller's slots at the call, where an exit's frame
	// finds them (InlineSite's Arguments).
	args    []*Value
	argSlot int
	// nest is how deep it is inlined, as maxInlineDepth counts: depth, but
	// for forwarding constructors (InlineSite's Restart).
	nest int
	// hosts are host's answers, by PC: 0 for none yet, 1 for no, 2 for yes.
	// Never nil once the frame is planned, as host reads it unchecked:
	// buildCalls makes the root's (and plan the root's if it has none),
	// inlineFrame an inlined callee's, and a copy (cloneOne) shares its
	// original's, the same code's of the same feedback.
	hosts []uint8
	// asked are accessor's answers, by PC: 0 for none yet, 1 for no, 2 for
	// one of accessors.
	asked     []uint8
	accessors map[int]*AccessorSite
	// answers are property's and stringProperty's answers, once asked, and
	// answerAt, by PC, 1 plus the index of each's: the plan asks of each
	// property site whether it is left to Go (host) and whether it knows
	// a shape (unfed), and the translation asks again, and each answer is
	// a search of the VM's caches -- a fifth of a build had been the same
	// answers found again.
	answers  []siteAnswer
	answerAt []int32
	// answerOwner is, in a frame copied for a loop's peeled turn
	// (cloneOne), the frame it copies, whose answers it asks and keeps:
	// the same code's, of the same feedback.
	answerOwner *frame
	// literals are the literals the frame's code makes natively, by PC,
	// each with the keep cell planning gave it (literal): an inlined
	// callee's too, from its own code's pools. literalOwner is, in a
	// frame copied (cloneOne) once the frame it copies had some, the frame
	// whose list both ask and add to, so that a literal either asks for
	// first has one cell in both.
	literals     []literalEntry
	literalOwner *frame
	// paramArgs are a parameter list's arguments, the values its slots had
	// at the frame's start, which its prologue binds them from (ir's
	// ParamsDead), and which the states inside it keep past their operands
	// (ir.Program's PrologueArgs).
	paramArgs []*Value
	// path names the frame by the calls it is inlined at, the PC of each
	// in its caller's code, from the root's on (givenPath), and at is the
	// last of them.
	path string
	at   int
	// pending are, in a first build, the calls of what the frame is given
	// (InlineCallsGiven) it leaves to exits, whose states the build's
	// analysis reads (calledClosures). given says the frame is a closure
	// the root makes, inlined at such a call in a second build, made at
	// givenPC0 (givenSite), and callee the value its call calls there,
	// which the build checks is that closure (unmadeAlone).
	pending  []int
	given    bool
	givenPC0 int
	callee   *Value
	// calls are an inlined callee's calls native code makes from its
	// frame, by PC, each with the keep cell of its result (frameCall).
	calls map[int]frameCall
	// missCalls are, by PC, the generic calls past the checks of calls of
	// several in tail position, every function they know inlined
	// (polyThrough), made from the frame where the stack is shallow.
	missCalls map[int]frameCall
	// noCalls says no call of a function is made natively from the frame
	// (frameCall): the frame of a getter or a setter, of a loop's
	// callback, of a callee that keeps or hands on its arguments, an
	// arrow reading its maker's this, a closure the root gives -- and any
	// frame inlined in one -- or typed code's, whose frames Go makes
	// otherwise. A closure's not made makes its call in tail position
	// deep in the stack all the same, left out (leftOutAlone).
	noCalls bool
	// freq is how often the frame's call is made for each invocation of
	// the root, its frequency in its caller times its caller's
	// (callFrequency), and known whether every count it is made of is
	// known; loops how many loops hold its call, its callers' counted in.
	// inLoop is, by PC of the frame's code, 1 where one of its loops
	// holds the PC (builder's inLoop), nil until first asked; a frame
	// copied for a peeled turn (cloneOne) shares its original's.
	freq   float64
	known  bool
	loops  int32
	inLoop []byte
}

// end is the place past fr's slots (its place), where a callee inlined in
// it has its own.
func (fr *frame) end() int { return fr.place + fr.p.Locals + fr.p.StackSize }

// frameCall is a call an inlined callee makes natively from its frame
// (frame's calls): its sites, and the keep cell its result is kept in,
// taken as the inlining is decided, as a root's call's is (plan).
type frameCall struct {
	sites []*CallSite
	keep  int
}

// givenPath is the path of a frame inlined at pc in the code of the frame
// whose path is parent (frame's path).
func givenPath(parent string, pc int) string { return parent + "." + strconv.Itoa(pc) }

// siteAnswer is a property site, if the feedback has one, and a string
// property's (frame's answers).
type siteAnswer struct {
	site, str PropertySite
	ok, strOK bool
	asked     uint8
}

// answer is pc's entry in the frame's answers, made if need be: a
// copy's in those of the frame it copies (answerOwner).
func (b *builder) answer(pc int) *siteAnswer {
	fr := b.cur
	if fr.answerOwner != nil {
		fr = fr.answerOwner
	}
	if fr.answerAt == nil {
		// Room for an answer at each property site, made once: an entry
		// is 312 bytes, and a list grown by doubling had left each
		// doubling's room behind in the workspace, half again as much.
		fr.answerAt = b.f.int32s(len(b.p.Code))
		n := 0
		for i := range b.p.Code {
			if propertyOp(&b.p.Code[i]) {
				n++
			}
		}
		fr.answers = b.f.makeAnswers(n)
	}
	if k := fr.answerAt[pc]; k != 0 {
		return &fr.answers[k-1]
	}
	if len(fr.answers) < cap(fr.answers) {
		i := len(fr.answers)
		fr.answers = fr.answers[:i+1]
		fr.answerAt[pc] = int32(i + 1)
		return &fr.answers[i]
	}
	fr.answers = b.f.appendAnswer(fr.answers, siteAnswer{})
	fr.answerAt[pc] = int32(len(fr.answers))
	return &fr.answers[len(fr.answers)-1]
}

// The answers a site's entry holds (siteAnswer's asked).
const (
	askedSite uint8 = 1 << iota
	askedString
)

// inlinedAt is the callee inlined at pc in the frame being translated,
// in blk: in a loop's peeled iteration, its own (copyInlined).
func (b *builder) inlinedAt(blk *Block, pc int) *frame {
	if b.roleOf(blk) == roleCopy {
		if fr := b.cur.copyInlined[pc]; fr != nil {
			return fr
		}
	}
	if b.cur == b.root {
		return b.inlined[pc]
	}
	return b.cur.inlined[pc]
}

// enter makes fr the frame being translated.
func (b *builder) enter(fr *frame) {
	if b.cur != fr {
		b.fbc.done = 0
	}
	b.cur, b.p, b.fb = fr, fr.p, fr.fb
}

// fbCache caches optional Feedback interface assertions for the current frame
// (b.fb), reset via done = 0 when b.enter switches frames.
type fbCache struct {
	_            [0]func() // never compared: no equality function
	done         uint64
	goCallsVal   bool
	str          StringFeedback
	accessor     AccessorFeedback
	operand      OperandFeedback
	elem         ElementFeedback
	strElem      StringElementFeedback
	keyed        KeyedFeedback
	keyedWrite   KeyedWriteFeedback
	keyedStore   KeyedStoreFeedback
	typedKind    TypedKindFeedback
	upvalueTyped UpvalueTypedFeedback
	constant     ConstantFeedback
	literal      LiteralFeedback
	leaf         LeafFeedback
	freq         FrequencyFeedback
	cells        CellsFeedback
	closure      ClosureFeedback
	strContent   StringContentFeedback
	bigConst     BigIntConstFeedback
	bigInt       BigIntFeedback
	typeof       TypeofFeedback
	polyInline   PolyInlineFeedback
	args         ArgumentsFeedback
	bigElem      BigElementFeedback
}

const (
	fbcGoCalls uint64 = 1 << iota
	fbcString
	fbcAccessor
	fbcOperand
	fbcElem
	fbcStrElem
	fbcKeyed
	fbcKeyedWrite
	fbcKeyedStore
	fbcTypedKind
	fbcUpvalueTyped
	fbcConstant
	fbcLiteral
	fbcLeaf
	fbcFreq
	fbcCells
	fbcClosure
	fbcStrContent
	fbcBigConst
	fbcBigInt
	fbcTypeof
	fbcPolyInline
	fbcArgs
	fbcBigElem
)

func (b *builder) stringFB() StringFeedback {
	if b.fbc.done&fbcString == 0 {
		b.fbc.str, _ = b.fb.(StringFeedback)
		b.fbc.done |= fbcString
	}
	return b.fbc.str
}

func (b *builder) accessorFB() AccessorFeedback {
	if b.fbc.done&fbcAccessor == 0 {
		b.fbc.accessor, _ = b.fb.(AccessorFeedback)
		b.fbc.done |= fbcAccessor
	}
	return b.fbc.accessor
}

func (b *builder) operandFB() OperandFeedback {
	if b.fbc.done&fbcOperand == 0 {
		b.fbc.operand, _ = b.fb.(OperandFeedback)
		b.fbc.done |= fbcOperand
	}
	return b.fbc.operand
}

func (b *builder) elemFB() ElementFeedback {
	if b.fbc.done&fbcElem == 0 {
		b.fbc.elem, _ = b.fb.(ElementFeedback)
		b.fbc.done |= fbcElem
	}
	return b.fbc.elem
}

func (b *builder) stringElemFB() StringElementFeedback {
	if b.fbc.done&fbcStrElem == 0 {
		b.fbc.strElem, _ = b.fb.(StringElementFeedback)
		b.fbc.done |= fbcStrElem
	}
	return b.fbc.strElem
}

func (b *builder) keyedFB() KeyedFeedback {
	if b.fbc.done&fbcKeyed == 0 {
		b.fbc.keyed, _ = b.fb.(KeyedFeedback)
		b.fbc.done |= fbcKeyed
	}
	return b.fbc.keyed
}

func (b *builder) keyedWriteFB() KeyedWriteFeedback {
	if b.fbc.done&fbcKeyedWrite == 0 {
		b.fbc.keyedWrite, _ = b.fb.(KeyedWriteFeedback)
		b.fbc.done |= fbcKeyedWrite
	}
	return b.fbc.keyedWrite
}

func (b *builder) keyedStoreFB() KeyedStoreFeedback {
	if b.fbc.done&fbcKeyedStore == 0 {
		b.fbc.keyedStore, _ = b.fb.(KeyedStoreFeedback)
		b.fbc.done |= fbcKeyedStore
	}
	return b.fbc.keyedStore
}

func (b *builder) typedKindFB() TypedKindFeedback {
	if b.fbc.done&fbcTypedKind == 0 {
		b.fbc.typedKind, _ = b.fb.(TypedKindFeedback)
		b.fbc.done |= fbcTypedKind
	}
	return b.fbc.typedKind
}

func (b *builder) upvalueTypedFB() UpvalueTypedFeedback {
	if b.fbc.done&fbcUpvalueTyped == 0 {
		b.fbc.upvalueTyped, _ = b.fb.(UpvalueTypedFeedback)
		b.fbc.done |= fbcUpvalueTyped
	}
	return b.fbc.upvalueTyped
}

func (b *builder) constFB() ConstantFeedback {
	if b.fbc.done&fbcConstant == 0 {
		b.fbc.constant, _ = b.fb.(ConstantFeedback)
		b.fbc.done |= fbcConstant
	}
	return b.fbc.constant
}

func (b *builder) literalFB() LiteralFeedback {
	if b.fbc.done&fbcLiteral == 0 {
		b.fbc.literal, _ = b.fb.(LiteralFeedback)
		b.fbc.done |= fbcLiteral
	}
	return b.fbc.literal
}

func (b *builder) leafFB() LeafFeedback {
	if b.fbc.done&fbcLeaf == 0 {
		b.fbc.leaf, _ = b.fb.(LeafFeedback)
		b.fbc.done |= fbcLeaf
	}
	return b.fbc.leaf
}

func (b *builder) freqFB() FrequencyFeedback {
	if b.fbc.done&fbcFreq == 0 {
		b.fbc.freq, _ = b.fb.(FrequencyFeedback)
		b.fbc.done |= fbcFreq
	}
	return b.fbc.freq
}

func (b *builder) cellsFB() CellsFeedback {
	if b.fbc.done&fbcCells == 0 {
		b.fbc.cells, _ = b.fb.(CellsFeedback)
		b.fbc.done |= fbcCells
	}
	return b.fbc.cells
}

func (b *builder) closureFB() ClosureFeedback {
	if b.fbc.done&fbcClosure == 0 {
		b.fbc.closure, _ = b.fb.(ClosureFeedback)
		b.fbc.done |= fbcClosure
	}
	return b.fbc.closure
}

func (b *builder) strContentFB() StringContentFeedback {
	if b.fbc.done&fbcStrContent == 0 {
		b.fbc.strContent, _ = b.fb.(StringContentFeedback)
		b.fbc.done |= fbcStrContent
	}
	return b.fbc.strContent
}

func (b *builder) bigConstFB() BigIntConstFeedback {
	if b.fbc.done&fbcBigConst == 0 {
		b.fbc.bigConst, _ = b.fb.(BigIntConstFeedback)
		b.fbc.done |= fbcBigConst
	}
	return b.fbc.bigConst
}

func (b *builder) bigIntFB() BigIntFeedback {
	if b.fbc.done&fbcBigInt == 0 {
		b.fbc.bigInt, _ = b.fb.(BigIntFeedback)
		b.fbc.done |= fbcBigInt
	}
	return b.fbc.bigInt
}

func (b *builder) typeofFB() TypeofFeedback {
	if b.fbc.done&fbcTypeof == 0 {
		b.fbc.typeof, _ = b.fb.(TypeofFeedback)
		b.fbc.done |= fbcTypeof
	}
	return b.fbc.typeof
}

func (b *builder) polyInlineFB() PolyInlineFeedback {
	if b.fbc.done&fbcPolyInline == 0 {
		b.fbc.polyInline, _ = b.fb.(PolyInlineFeedback)
		b.fbc.done |= fbcPolyInline
	}
	return b.fbc.polyInline
}

func (b *builder) argumentsFB() ArgumentsFeedback {
	if b.fbc.done&fbcArgs == 0 {
		b.fbc.args, _ = b.fb.(ArgumentsFeedback)
		b.fbc.done |= fbcArgs
	}
	return b.fbc.args
}

func (b *builder) bigElemFB() BigElementFeedback {
	if b.fbc.done&fbcBigElem == 0 {
		b.fbc.bigElem, _ = b.fb.(BigElementFeedback)
		b.fbc.done |= fbcBigElem
	}
	return b.fbc.bigElem
}

// frameAt is the frame blk is in.
func (b *builder) frameAt(blk *Block) *frame {
	if blk.ID < len(b.frameOf) && b.frameOf[blk.ID] != nil {
		return b.frameOf[blk.ID]
	}
	return b.root
}

// inlineAt is the callee to inline at pc in the frame being translated, if
// any: a call the VM has seen call one function (Feedback's Inline), whose
// failures have not made it generic, within inlining's bounds; with the
// calls it makes inlined in it, every one, or it is not.
func (b *builder) inlineAt(pc int, total *inlineBudget) (*frame, bool) {
	return b.inlineSiteAt(pc, total, nil)
}

// inlineSiteAt is inlineAt with the site the feedback gives at pc, if
// known already (site), which planning asks for first to order the root's
// calls by what inlining them saves (plan).
func (b *builder) inlineSiteAt(pc int, total *inlineBudget, known *inlineAsked) (*frame, bool) {
	if b.refusals == nil {
		return b.inlineSiteOf(pc, total, known)
	}
	// What the call is answered, kept by its frame and PC, the last answer
	// the one that holds: why it is refused, or nothing where it is
	// inlined. The answers of the calls planned inside it are theirs.
	why, callee := b.why, b.whyCallee
	b.why, b.whyCallee = "", 0
	cur := b.cur
	fr, ok := b.inlineSiteOf(pc, total, known)
	at := refusalAt{fr: cur, pc: pc}
	if ok {
		delete(b.refusals, at)
	} else {
		if b.why == "" {
			b.why = "not asked"
		}
		b.refusals[at] = InlineRefusal{PC: pc, Nest: int(cur.nest), Callee: b.whyCallee, Why: b.why}
	}
	b.why, b.whyCallee = why, callee
	return fr, ok
}

// refusalAt is a call by the frame it is made in and its PC there
// (builder's refusals).
type refusalAt struct {
	fr *frame
	pc int
}

// inlineabilityWhy is why a callee's register code refuses it, by its
// ir.Inlineability (refusedByCode).
var inlineabilityWhy = [...]string{"refused by its code", "too large", "has handlers", "derived constructor", "loop too large", "refused by its code"}

// refuse is inlineSiteOf's refusal of a call, which says why (builder's
// refusals): a constant string.
func (b *builder) refuse(why string) (*frame, bool) {
	b.why = why
	return nil, false
}

// constructNoPool is refuse's why for a construction whose receiver has no
// pool to come from.
const constructNoPool = "construction: no pool"

// inlineSiteOf is inlineSiteAt, its refusals saying why (refuse).
func (b *builder) inlineSiteOf(pc int, total *inlineBudget, known *inlineAsked) (*frame, bool) {
	accessor, isAccessor := b.accessor(pc)
	// A closure the root makes, called where a callee calls what it is
	// given (givenSite), whatever else the call has called.
	given := known != nil && known.given
	if b.fb == nil || b.p.Code[pc].Op != ir.Host && !isAccessor {
		return b.refuse("no call")
	}
	if b.cur.nest >= b.depth {
		return b.refuse("too deep")
	}
	if !isAccessor && !given && b.fb.Generic(pc) {
		return b.refuse("generic site")
	}
	// Made too seldom to pay for its code, as V8's heuristic finds a call
	// below min_inlining_frequency, whatever the callee's size.
	if freq, counted := b.siteFrequency(pc); TooSeldom(freq, counted) {
		return b.refuse("too seldom")
	}
	var site InlineSite
	ok := false
	switch {
	case isAccessor:
		// A getter or a setter, called with the receiver and, for a setter,
		// the value (AccessorSite).
		if accessor.Inline != nil {
			site, ok = *accessor.Inline, true
		}
	case known != nil:
		site, ok = known.site, known.ok
	default:
		site, ok = b.fb.Inline(pc)
	}
	if !ok && !isAccessor && !given {
		// A call of several functions: each inlined behind a check of its
		// function, or none is (inlinePoly).
		var poly []InlineSite
		if known != nil {
			poly = known.poly
		} else {
			poly = b.polySites(pc)
		}
		if len(poly) >= 2 {
			if !b.polyFits(pc, total, poly) {
				return b.refuse("several functions: too large together")
			}
			return b.inlinePoly(pc, total, poly)
		}
	}
	if ok && b.refusedByCode(&site, isAccessor) {
		// Refused by its register code (InlineSite's Inlineability),
		// before its size is admitted or its feedback made: as V8 checks a
		// candidate's inlineability of its bytecode when it collects the
		// call's candidates, before the inlinee's graph or feedback is
		// built (js-inlining-heuristic.cc 110-116, 145-190).
		return b.refuse(inlineabilityWhy[min(int(site.Inlineability), len(inlineabilityWhy)-1)])
	}
	if !ok {
		return b.refuse("no callee learned")
	}
	b.whyCallee = site.Closure
	numbers := !isAccessor && b.heapNumberCall(pc)
	if !total.fits(site.size(), site.Inlined, numbers) {
		// Turned away by its size.
		return b.refuse("size budget")
	}
	if !site.resolve() {
		// Its feedback not made (InlineSite's Late).
		return b.refuse("callee's feedback not made")
	}
	var calls, givenCalls []int
	calls, givenCalls, ok = b.inlineCalls(site, isAccessor)
	if !ok || !b.typedInline(site) ||
		site.Argc < 0 || site.Params < 0 || pc+1 >= len(b.p.Code) || !reachable(b.p, pc+1) {
		return b.refuse("its calls, typing or shape")
	}
	if site.Window && isAccessor {
		// A register callee that is the accessor a register read or write
		// calls (AccessorSite's Inline): its window the function, from
		// its cell, the receiver and a setter's value (accessorInline);
		// a getter's result the read's register.
		if !site.Method || site.Argc != b2i(accessor.Setter) || site.Construct || site.Restart || site.Forward || site.Arguments ||
			site.ReadsArguments || site.LexThis || site.Captured != nil || site.ThisSlot >= 0 || site.Params < 2 || site.FunctionCell == 0 {
			return b.refuse("accessor's form")
		}
		result := b.cur.base + b.p.Code[pc].Dest
		if accessor.Setter {
			result = -1
		}
		return b.inlineFrame(site, calls, givenCalls, total, result, pc, b.cur.end(), numbers)
	}
	if in := &b.p.Code[pc]; in.Window || site.Window {
		// Register code's call of a register callee (InlineSite's Window):
		// its operands the call's window's registers, of its shape -- a
		// plain call, a method's or a construction -- its result the
		// call's register.
		if !in.Window || !site.Window || isAccessor || site.Restart || site.ThisSlot >= 0 || site.Params < 2 ||
			site.LexThis && (site.Construct || site.Method || site.Forward || site.LexThisSlot < 0) {
			// A closure the root makes (calledSite), what it captured the
			// root's own slots (Captured), is called plainly, an arrow's
			// this the root's (LexThis). One whose result is to a register
			// a closure captures has its return store it in its cell too
			// (storeCapturedAt).
			return b.refuse("window's form")
		}
		if site.Forward {
			// f.apply(x, arguments) -- apply_args, its window f, apply and
			// x -- in a callee inlined with its call's arguments
			// (Arguments): f called with x and those (inlineWindowCall).
			if in.Extra != 2 || site.Construct || site.Method || b.cur == b.root || !b.cur.site.Arguments || site.Argc != b.cur.site.Argc {
				return b.refuse("forwarding form")
			}
		} else if site.Argc != in.Extra || site.Method != in.When {
			return b.refuse("arguments or method form")
		}
		if site.Construct {
			// A construction's receiver, from its pool, is kept in a cell
			// as a call's result is.
			if site.Pool == 0 || site.Method {
				return b.refuse(constructNoPool)
			}
		}
		return b.inlineFrame(site, calls, givenCalls, total, b.cur.base+in.Dest, pc, b.cur.end(), numbers)
	}
	depth, after := b.p.Maps[pc].Depth, b.p.Maps[pc+1].Depth
	callee := site.Argc + 1
	if site.Method {
		callee++
	}
	if isAccessor && (site.Construct || site.Restart || site.Forward || !site.Method || site.Argc != b2i(accessor.Setter)) {
		// Its operands are the receiver and the value, the instruction's
		// own, no function; a getter's result is the instruction's.
		return b.refuse("accessor's form")
	}
	if site.Forward {
		// f, apply and the receiver; the arguments are the frame's own.
		callee = 3
		if b.cur == b.root || !b.cur.site.Restart && !b.cur.site.Arguments || site.Argc != b.cur.site.Argc {
			return b.refuse("forwarding form")
		}
	}
	if site.LexThis && (isAccessor || site.Construct || site.Forward || site.Coerce || site.ThisSlot < 0) {
		return b.refuse("lexical this")
	}
	if !isAccessor && (depth < callee || after != depth-callee+1 || site.ThisSlot >= 0 && !site.Method && !site.Construct && !site.Forward && !site.LexThis && site.ThisCell == 0) {
		return b.refuse("operands' form")
	}
	if site.Construct {
		// Its receiver is kept in a cell, as a call's result is.
		if site.Pool == 0 || site.Method {
			return b.refuse(constructNoPool)
		}
	}
	result := b.cur.base + b.p.Locals + after - 1
	if isAccessor {
		// A getter's result is the read's; a setter's is dropped.
		result = b.cur.base + b.p.Code[pc].Dest
		if accessor.Setter {
			result = -1
		}
	}
	return b.inlineFrame(site, calls, givenCalls, total, result, pc, b.cur.end(), numbers)
}

// maxCallPolymorphism is the most functions a call inlines at once, each
// behind a check of its function, as V8's JSInliningHeuristic does
// (kMaxCallPolymorphism, js-inlining-heuristic.h 69).
const maxCallPolymorphism = 4

// PolyInlineFeedback is Feedback that knows the functions a call of
// several has met, to inline them all at once (inlinePoly).
type PolyInlineFeedback interface {
	// InlineTargets is, at a call that has met from two to four
	// functions, none of which Inline gives alone, in the order the call
	// checks them, the callee of each to inline, as Inline gives one,
	// behind a check of its function, and a site of no Program for each
	// that is not, which the call makes natively; nil where none is to be
	// inlined, the call made natively as before.
	InlineTargets(pc int) []InlineSite
}

// polySites are, at the frame being translated's call at pc, the callees
// of a call that has met several functions (PolyInlineFeedback), to
// inline each behind a check of its function: none where the feedback has
// none, or the build is one that inlines what callees are given
// (calledClosures), whose frames are named by their paths.
func (b *builder) polySites(pc int) []InlineSite {
	if b.given != nil {
		return nil
	}
	pf := b.polyInlineFB()
	if pf == nil {
		return nil
	}
	sites := pf.InlineTargets(pc)
	if len(sites) < 2 || len(sites) > maxCallPolymorphism {
		return nil
	}
	if b.provisional {
		b.heldBack = true
		return nil
	}
	return sites
}

// inlinePoly is the frame of the first of the callees of sites inlined,
// each a callee of the frame being translated's call at pc, a register
// call of several functions, each inlined behind a check of the function
// the call calls (frame's poly), as V8 inlines a call of up to four
// (JSInliningHeuristic's polymorphic candidates): the call's function
// compared with each callee's in turn. Once the call fits as a whole
// (polyFits), each callee is judged alone, in the call's order, its size counted in the budget after those before it, as
// V8's InlineCandidate inlines each function it may while the budget lasts
// (js-inlining-heuristic.cc 844-866); one not inlined, or of no program
// (PolyInlineFeedback), the call makes natively past the checks (frame's
// through), as V8 leaves it a call in its branch -- the root's call, or
// the caller's frame's (polyThrough). Where every one is inlined, the
// last's is checked as a single callee's is, Go making the call where it
// is none of them. Where the call cannot be made natively, all are
// inlined or none is.
func (b *builder) inlinePoly(pc int, total *inlineBudget, sites []InlineSite) (*frame, bool) {
	if !b.p.Code[pc].Window {
		return b.refuse("several functions: no window call")
	}
	nslots, before, keeps, inlined, pend := b.nslots, *total, b.f.Keeps, len(b.f.Inlined), len(b.queue.pend)
	var framesBuf [4]*frame
	frames := framesBuf[:0]
	var asked inlineAsked
	for i := range sites {
		s := &sites[i]
		if s.Program == nil || !s.Window || s.Callee == 0 && s.ByCode == 0 || s.Construct || s.Forward || s.Restart || s.Arguments || s.LexThis || s.Captured != nil {
			continue
		}
		asked = inlineAsked{site: *s, ok: true}
		if fr, ok := b.inlineSiteAt(pc, total, &asked); ok {
			frames = append(frames, fr)
		}
	}
	allInlined := len(frames) == len(sites)
	through, ok := false, len(frames) != 0
	if ok {
		through, ok = b.polyThrough(pc, allInlined, frames)
	}
	if !ok {
		b.nslots, *total, b.f.Keeps = nslots, before, keeps
		b.f.Inlined = b.f.Inlined[:inlined]
		b.queue.drop(pend)
		return b.refuse("several functions: not made past them")
	}
	kept := b.f.makeFrameRefs(len(frames))
	copy(kept, frames)
	missGeneric := allInlined && through
	for _, fr := range kept {
		fr.poly, fr.through, fr.missGeneric = kept, through, missGeneric
	}
	return kept[0], true
}

// polyFits reports whether the frame being translated's call at pc, a call
// of the several functions of sites, may be inlined as a whole: small, each
// function that may be inlined small (smallCandidate), or within the
// function's budget with inlineReserve to spare of all of them together,
// each priced as one callee is (inlineBudget's fits), by its size and its
// code's inlined bytes -- as V8's JSInliningHeuristic sums a polymorphic
// candidate's total_size over the functions it can inline
// (js-inlining-heuristic.cc 266-276) and Finalize turns the candidate away
// as a whole where the budget does not hold it (364-375), before
// InlineCandidate inlines any of them (844-866). Only then is each judged
// alone (inlinePoly). A function its register code refuses
// (refusedByCode) is none V8 can inline (CanConsiderForInlining, 110-116),
// and counts for nothing.
func (b *builder) polyFits(pc int, total *inlineBudget, sites []InlineSite) bool {
	k := inlineAsked{poly: sites}
	if b.smallCandidate(&k, pc, total) {
		return true
	}
	size := 0
	for i := range sites {
		if s := &sites[i]; s.Program != nil && !b.refusedByCode(s, false) {
			size += s.size() + s.Inlined
		}
	}
	return total.inlined < maxInlineAbsolute && total.inlined+inlineReserved(size) <= maxInlineTotal
}

// polyThrough plans the miss path past inlinePoly's inlined callee checks at
// pc, returning (through, ok): ok is false if a through call is required and
// cannot be emitted (inlinePoly must then refuse). When allInlined is true
// and the site has never observed a generic/megamorphic target
// (!c0.GenericMet), it returns (false, true) so the closed polymorphic site
// keeps its speculative guard exit without injecting an OpCall into loops;
// once the site has observed a generic/megamorphic target (c0.GenericMet), it
// plans a generic-only Call on the cold miss path, and where it cannot,
// returns (false, true) too: the targets inlined behind the guard exit, as
// a closed site's. When !allInlined, it filters out already-inlined targets
// and adds the generic fallback where available, the generic call's fields
// of the site's first function (its Generic, its environment and realm,
// typed code's function table) kept where that function was inlined.
//
// A call in tail position in an inlined frame has its generic call apart
// from the frame's calls (frame's missCalls): it is made where the stack is
// shallow, the frame kept, where the call the frame may have at the same PC
// is deep's, the frame left out (tailDeep).
func (b *builder) polyThrough(pc int, allInlined bool, inlined []*frame) (through, ok bool) {
	inlinedSite := func(c *CallSite) bool {
		for _, fr := range inlined {
			s := &fr.site
			if s.ByCode != 0 {
				if c.ByCode == s.ByCode && c.Env == s.Env && c.Realm == s.Realm {
					return true
				}
			} else if c.ByCode == 0 && c.Callee == s.Callee {
				return true
			}
		}
		return false
	}
	buildSites := func(orig []*CallSite) ([]*CallSite, bool) {
		if len(orig) == 0 {
			return nil, false
		}
		c0 := orig[0]
		canGeneric := b.goCalls() && b.root.p.Kinds == nil && b.cur.p.Kinds == nil && c0.Window != 0 && c0.Go == 0 && !c0.New && c0.Pool == 0 &&
			!c0.Forward && !c0.Super && c0.Via == 0 && c0.Table == 0 && !c0.Push && !c0.Pop && !c0.Alloc && !c0.Receiver &&
			c0.GenericRealm != 0
		if allInlined {
			if !canGeneric {
				return nil, false
			}
			return b.f.oneSite(CallSite{
				Window:       c0.Window,
				Argc:         c0.Argc,
				Method:       c0.Method,
				ThisSlot:     -1,
				Generic:      true,
				GenericEnv:   c0.GenericEnv,
				GenericRealm: c0.GenericRealm,
			}), true
		}
		var rest []*CallSite
		for _, c := range orig {
			if !inlinedSite(c) {
				cp := *c
				rest = append(rest, b.f.callSite(cp))
			}
		}
		if len(rest) == 0 {
			if !canGeneric {
				return orig, true
			}
			return b.f.oneSite(CallSite{
				Window:       c0.Window,
				Argc:         c0.Argc,
				Method:       c0.Method,
				ThisSlot:     -1,
				Generic:      true,
				GenericEnv:   c0.GenericEnv,
				GenericRealm: c0.GenericRealm,
			}), true
		}
		if c0.Generic {
			rest[0].Generic, rest[0].GenericMet = true, c0.GenericMet
			rest[0].GenericEnv, rest[0].GenericRealm = c0.GenericEnv, c0.GenericRealm
			rest[0].Table, rest[0].TableLen = c0.Table, c0.TableLen
		}
		if canGeneric {
			rest[0].Generic = true
			rest[0].GenericEnv, rest[0].GenericRealm = c0.GenericEnv, c0.GenericRealm
		}
		return rest, true
	}
	if fr := b.cur; fr != b.root {
		if allInlined && b.p.Code[pc].Tail {
			sites, built := []*CallSite(nil), false
			if orig := b.nativeCalls(pc); len(orig) != 0 && orig[0].GenericMet && !fr.noCalls &&
				!slices.ContainsFunc(orig, func(s *CallSite) bool { return !frameCallable(s) }) {
				sites, built = buildSites(orig)
			}
			if built {
				if fr.missCalls == nil {
					fr.missCalls = b.allocFrameCallMap()
				}
				fr.missCalls[pc] = frameCall{sites: sites, keep: b.f.Keeps}
				b.f.Keeps++
			}
			return built, true
		}
		fc, planned := fr.calls[pc]
		if allInlined {
			var orig []*CallSite
			if planned {
				orig = fc.sites
			} else {
				orig = b.nativeCalls(pc)
			}
			if len(orig) == 0 || !orig[0].GenericMet || b.root.p.Kinds != nil || b.cur.p.Kinds != nil {
				return false, true
			}
		}
		if !planned {
			if allInlined && (fr.noCalls || !b.goCalls()) {
				return false, true
			}
			if !b.frameCall(fr, pc) {
				return false, allInlined
			}
			fc = fr.calls[pc]
		}
		sites, built := buildSites(fc.sites)
		if !built {
			if !planned {
				delete(fr.calls, pc)
				b.f.Keeps--
			}
			return false, allInlined
		}
		fc.sites = sites
		fr.calls[pc] = fc
		return true, true
	}
	orig := b.nativeCalls(pc)
	if allInlined && (len(orig) == 0 || !orig[0].GenericMet || b.root.p.Kinds != nil || b.cur.p.Kinds != nil) {
		return false, true
	}
	if !b.host(pc) {
		return false, allInlined
	}
	sites, built := buildSites(orig)
	if !built {
		return false, allInlined
	}
	b.callTables()
	b.calls[pc], b.callKeeps[pc] = sites, b.f.Keeps+1
	b.f.Keeps++
	return true, true
}

// frames are fr and the other callees inlined at its call, if it is a
// call of several (frame's poly).
func (fr *frame) frames() []*frame {
	if fr.poly != nil {
		return fr.poly
	}
	return []*frame{fr}
}

// planInlined plans fr, a callee inlined at the call its callBlock ends
// at, its returns going to cont (planInline), and, at a call of several
// functions inlined at once (frame's poly), the others: the call's block
// branches to the first's frame where the call's function is the first's
// (inlineWindowCall), else to a block of the caller's that checks it is
// the second's, and so on, the last's checked as a single callee's is
// (fillDispatch) -- or, where the call has functions not inlined (frame's
// through), branching to a block of the caller's at the call's PC that
// makes the call natively, going on to cont.
func (b *builder) planInlined(fr *frame, cont *Block) {
	if fr.poly == nil && !fr.tailDeep {
		b.planInline(fr, fr.callBlock, cont)
		return
	}
	call := fr.callBlock
	caller := b.frameAt(call)
	d := call
	// A block of the caller's, whose frame and role it has.
	block := func(pc int) *Block {
		var next *Block
		if b.translating {
			// Made while the blocks are filled, as planInline's are.
			next = b.blockAfter(call)
			next.PC = pc
		} else {
			next = b.f.newBlock(pc)
		}
		next.Kind = BlockPlain
		for len(b.frameOf) <= next.ID {
			b.frameOf = append(b.frameOf, nil)
			b.endOf = b.f.appendInt(b.endOf, 0)
		}
		if caller != b.root {
			b.frameOf[next.ID] = caller
		}
		if b.roleOf(call) == roleCopy {
			// A call in a loop's peeled iteration: its checks and its
			// call made natively are the copy's, whose keep cells are
			// its own (keepsApart).
			for len(b.role) <= next.ID {
				b.role = b.f.appendByte(b.role, 0)
			}
			b.role[next.ID] = roleCopy
		}
		return next
	}
	through := func(d, to *Block) *Block {
		// Past the last check, the call made natively, its result the
		// call's register, as the callees' returns write it, going on at
		// to, if any.
		at := b.endOf[call.ID]
		through := block(at)
		b.endOf[through.ID] = at
		b.setThrough(through)
		b.edge(d, through)
		if to != nil {
			b.edge(through, to)
		}
		return through
	}
	if fr.poly == nil {
		// A call in tail position in an inlined frame (frame's
		// tailDeep): the call's block branches to fr's frame where the
		// stack is shallow (inlineWindowCall's OpTailShallow), else to the
		// call made natively, the caller's frame left out.
		// The call made natively goes on at cont, seldom run and laid out
		// after the others (Deferred) -- or, where escape analysis keeps
		// out of the heap an object of the frame's that meets the call's
		// result at cont, returns to the code's lazy exit instead, the edge
		// to cont cut (escaper's deepJoin).
		call.Kind = BlockIf
		b.planInline(fr, call, cont)
		through(call, cont).Deferred = true
		return
	}
	if fr.tailDeep {
		// A call of several in tail position in an inlined frame: the
		// call's block branches on the depth first (inlineWindowCall's
		// OpTailShallow), to the first callee's check where the stack is
		// shallow, else to the call made natively with the caller's frame
		// left out, as for one callee's (above); the checks follow as
		// below.
		call.Kind = BlockIf
		first := block(call.PC)
		if b.dispatched == nil {
			b.dispatched = b.dispatchedBuf[:0]
		}
		b.dispatched = append(b.dispatched, dispatchedEntry{blk: first, fr: fr.poly[0]})
		b.edge(call, first)
		through(call, cont).Deferred = true
		d = first
	}
	for i, x := range fr.poly {
		x.callBlock, x.dispatch = call, d
		last := i == len(fr.poly)-1
		if last && !fr.through {
			d.Kind = BlockPlain
		} else {
			d.Kind = BlockIf
		}
		b.planInline(x, d, cont)
		if last && fr.through {
			t := through(d, cont)
			if fr.missGeneric {
				t.Deferred = true
				if caller != b.root && caller.missCalls[t.PC].sites != nil {
					b.role[t.ID] |= roleMiss
				}
			}
		}
		if last {
			break
		}
		next := block(call.PC)
		if b.dispatched == nil {
			b.dispatched = b.dispatchedBuf[:0]
		}
		b.dispatched = append(b.dispatched, dispatchedEntry{blk: next, fr: fr.poly[i+1]})
		b.edge(d, next)
		d = next
	}
}

// fillDispatch fills blk, the caller's block that checks a call of
// several functions inlined at once calls x's (planInlined): a branch to
// x's frame where the function is x's, else to the next check or, past
// the last where the call has functions not inlined (frame's through), to
// the call made natively; for the last where it has none, a check that it
// is.
// A function none of them is deoptimizes the code, which is compiled
// again knowing it, as V8's code deoptimizes at a map its polymorphic
// inlining did not know; in an inlined callee, whose guards Go finishes
// the frame of, Go makes the call.
func (b *builder) fillDispatch(blk *Block, x *frame) {
	object := x.poly[0].object
	if x == x.poly[len(x.poly)-1] && !x.through {
		kind := ir.GuardExit
		if b.cur != b.root {
			kind = ir.HostExit
		}
		same := b.f.newValue(blk, OpSameObject, None, object)
		same.Const = ir.Value{Bits: uint64(x.site.Callee)}
		if x.site.ByCode != 0 {
			same.Op = OpSameCode
			b.f.cache(same).Calls = b.f.oneSite(x.site.codeCheck())
		}
		same.Aux, same.State = int(kind), x.call
		same.State.addUse()
		return
	}
	blk.Control = b.calleeIs(blk, object, &x.site)
}

// calleeIs is whether the object a polymorphic call calls is site's
// callee (fillDispatch): the object (OpObjectIs), or, for one checked by
// its code, a closure of its function (OpCodeIs).
func (b *builder) calleeIs(blk *Block, object *Value, site *InlineSite) *Value {
	if site.ByCode != 0 {
		is := b.f.newValue(blk, OpCodeIs, Bool, object)
		b.f.cache(is).Calls = b.f.oneSite(site.codeCheck())
		return is
	}
	// The guard remains for a non-object exit. Its word already has
	// the reference in its low half, even where no use needs a pointer.
	if object.Op == OpObjectOf && object.Index == 0 {
		object = object.Args[0]
	}
	is := b.f.newValue(blk, OpObjectIs, Bool, object)
	is.Const = ir.Value{Bits: uint64(site.Callee)}
	return is
}

// codeCheck is the site whose function, environment and realm a check of
// s's callee by its code compares (OpSameCode, OpCodeIs).
func (s *InlineSite) codeCheck() CallSite {
	return CallSite{ByCode: s.ByCode, Env: s.Env, Realm: s.Realm, ThisSlot: -1}
}

// heapNumberCall reports whether the frame being translated's call at pc
// is given a number that is no small integer, or gives its result to
// arithmetic, as V8's JSInliningHeuristic asks of a call
// (js-inlining-heuristic.cc, HasHeapNumberInputOrOutput, 35-73): an
// argument copied from a number literal that is not a Smi -- an int32 not
// -0, a Smi of the 64-bit V8 without pointer compression that Node runs --
// just before the call, or the result read by the arithmetic right after
// it, its speculative number operations: -, *, /, %, **, the bitwise
// operators and shifts, and + where its other operand is a number literal,
// as + is a number's only where its feedback has met numbers. A register
// call's window is its operands' (InlineSite's Window); any other call
// has none of these.
func (b *builder) heapNumberCall(pc int) bool {
	p := b.p
	if pc < 0 || pc >= len(p.Code) {
		return false
	}
	call := p.Code[pc]
	if call.Op != ir.Host || !call.Window {
		return false
	}
	args := call.Left.Slot + 2
	for q := pc - 1; q >= 0; q-- {
		in := p.Code[q]
		if in.Op == ir.Jump || in.Op == ir.Branch || in.Dest < call.Left.Slot || in.Dest >= args+call.Extra {
			break
		}
		if in.Op == ir.Copy && in.Dest >= args && in.Left.Slot < 0 && in.Left.Literal.Kind == ir.Number {
			x := math.Float64frombits(in.Left.Literal.Bits)
			if x != math.Trunc(x) || x < math.MinInt32 || x > math.MaxInt32 || x == 0 && math.Signbit(x) {
				return true
			}
		}
	}
	reads := func(o ir.Operand) bool { return o.Slot >= 0 && o.Slot == call.Dest }
	number := func(o ir.Operand) bool { return o.Slot < 0 && o.Literal.Kind == ir.Number }
	for q := pc + 1; q < len(p.Code); q++ {
		in := p.Code[q]
		if in.Op == ir.Binary && (reads(in.Left) || reads(in.Right)) {
			switch in.Operator {
			case ir.Sub, ir.Mul, ir.Div, ir.Mod, ir.Pow, ir.BitAnd, ir.BitOr, ir.BitXor, ir.Shl, ir.Shr, ir.UShr:
				return true
			case ir.Add:
				if reads(in.Left) && number(in.Right) || reads(in.Right) && number(in.Left) {
					return true
				}
			}
		}
		if in.Op == ir.Jump || in.Op == ir.Branch || in.Op == ir.Host || in.Dest == call.Dest {
			break
		}
	}
	return false
}

// inlineCalls is what a callee to inline at a site leaves to Go
// (InlineCalls), and, where the build inlines calls of what callees are
// given -- a first one leaving them to exits for its analysis (pending),
// a second one inlining what its analysis found (given) -- those calls
// apart (InlineCallsGiven): not in an accessor, a construction or a
// frame Go makes again or of its arguments, whose callees are given
// nothing a closure could be.
func (b *builder) inlineCalls(site InlineSite, accessor bool) (calls, given []int, ok bool) {
	if b.callsAlone(&site, accessor) {
		calls, ok = b.inlineCallsOf(site.Program)
		return calls, nil, ok
	}
	cf, isCF := site.Feedback.(CalledClosureFeedback)
	if !isCF {
		calls, ok = b.inlineCallsOf(site.Program)
		return calls, nil, ok
	}
	return InlineCallsGiven(site.Program, func(pc int) (int, bool) {
		argc, method, ok := cf.CallShape(pc)
		return argc, ok && !method
	})
}

// callsAlone reports whether a callee to inline at site is decided by its
// own calls alone (InlineCalls), whatever its feedback: in a build that
// inlines no calls of what callees are given, and, in one that does, an
// accessor, a construction or a frame Go makes again or of its arguments
// (inlineCalls). Elsewhere its feedback decides (CalledClosureFeedback).
func (b *builder) callsAlone(site *InlineSite, accessor bool) bool {
	return !b.provisional && b.given == nil || accessor || site.Construct || site.Restart || site.Forward || site.Arguments || site.Captured != nil
}

// refusedByCode reports whether site's callee is refused by its register
// code (InlineSite's Inlineability): by its size, its handlers or a
// derived constructor's super() wherever it is called, and by a loop
// larger than a callee with a loop may be where its own calls decide it
// (callsAlone) -- not where the build inlines the calls of what it is
// given, whose loops may be larger (InlineCallsGiven). Each is a refusal
// InlineCalls and InlineCallsGiven make of the program after its feedback
// is made, decided here before.
func (b *builder) refusedByCode(site *InlineSite, accessor bool) bool {
	switch site.Inlineability {
	case ir.Inlineable:
		return false
	case ir.LoopTooLarge:
		return b.callsAlone(site, accessor)
	}
	return true
}

// inlineAnswer is InlineCalls' answer for p.
type inlineAnswer struct {
	p     *ir.Program
	calls []int
	ok    bool
}

// inlineCallsOf is InlineCalls(p), asked once a build for each program,
// which never changes while it builds: a callee is asked at each of its
// calls, and each call twice (plan, inlineSiteAt), and each answer checked
// the whole program (ir.Program's Validate) -- a sixth of the time a
// register build took to plan its inlining. The callers only read the
// calls.
func (b *builder) inlineCallsOf(p *ir.Program) ([]int, bool) {
	for i := range b.inlineAsked {
		if a := &b.inlineAsked[i]; a.p == p {
			return a.calls, a.ok
		}
	}
	calls, ok := inlineCallsWith(p, b.f)
	b.inlineAsked = append(b.inlineAsked, inlineAnswer{p: p, calls: calls, ok: ok})
	return calls, ok
}

// cellsBack has the cells a native call's frame takes at its entries go
// back to their pool when it returns natively (Func's CellsBack), where
// nothing past the call can hold them: every closure the function makes
// is a loop's callback it inlines and does not make (planCallback's
// made), whose frame Go makes, the closure with it, only at an exit,
// after which the frame is Go's and returns through Go; and no inlined
// callee makes a closure (InlineCalls). Code that makes other closures
// gives them back where its entry made none of them (Func's CellsKept):
// EarleyBoyer's deriv_trees, which takes ten cells at every entry and
// makes its closure on one path, had made the JIT allocate a third more
// than the interpreter. Not code that suspends, a generator's or an async
// function's.
func (b *builder) cellsBack() {
	p := b.root.p
	if !p.Cells {
		return
	}
	kept := len(b.made) == 0
	for pc, in := range p.Code {
		if in.Op == ir.Host && (in.Suspend || in.Await) {
			return
		}
		if in.Op == ir.Closure && reachable(p, pc) && b.made[pc] == 0 {
			kept = true
		}
	}
	fb, ok := b.fb.(CellsFeedback)
	if !ok {
		return
	}
	if pool, cells, ok := fb.CellsPool(); ok {
		b.f.CellsBack, b.f.CellsPool, b.f.CellsCount, b.f.CellsKept = true, pool, len(cells), kept
	}
}

// looped reports whether a backward branch of p goes to pc: a loop's
// header.
func looped(p *ir.Program, pc int) bool {
	for q, in := range p.Code {
		if (in.Op == ir.Jump || in.Op == ir.Branch) && in.Target == pc && pc <= q {
			return true
		}
	}
	return false
}

// calledSite is the callee to inline at pc, a call of the closure the
// function makes at pc0 (calledClosures): its function, as the VM gives it
// (CalledClosureFeedback), called with the call's arguments and no
// receiver, what it captured read and assigned as the function's own
// slots where they are (InlineSite's Captured), as a loop's callback the
// function makes is (planCallback); no check of the callee, which the
// analysis found is that closure.
func (b *builder) calledSite(pc, pc0 int) (InlineSite, bool) {
	if b.cur != b.root {
		return InlineSite{}, false
	}
	return b.givenSite(pc, pc0)
}

// givenSite is calledSite's callee in the frame being translated, the
// root's or a callee's: the closure the root makes at pc0, called at pc
// with no receiver, what it captured the root's slots where they are --
// in a callee, at a call of what the callee is given, where the closure
// is what the root gave it (calledClosures).
func (b *builder) givenSite(pc, pc0 int) (InlineSite, bool) {
	cf, ok := b.root.fb.(CalledClosureFeedback)
	at, ok2 := b.fb.(CalledClosureFeedback)
	if !ok || !ok2 {
		return InlineSite{}, false
	}
	made, s, ok := cf.CalledClosure(pc0)
	if !ok || s.Program == nil {
		return InlineSite{}, false
	}
	argc, method, ok := at.CallShape(pc)
	if !ok || method {
		return InlineSite{}, false
	}
	p := b.root.p
	s.Callee, s.Closure, s.Upvalues, s.Argc, s.Method = 0, made.Closure, 0, argc, false
	s.Captured = make([]int, len(made.Captures))
	for i, c := range made.Captures {
		k := int(c >> 1)
		switch {
		case c&1 != 0 && k < p.UpvalueBase && p.IsCaptured(k):
			s.Captured[i] = k
		case c&1 == 0 && k < p.Upvalues:
			s.Captured[i] = p.UpvalueBase + k
		default:
			return InlineSite{}, false
		}
	}
	if b.madeCalls == nil {
		b.madeCalls = map[int]*MadeCallback{}
	}
	b.madeCalls[pc0] = &made
	return s, true
}

// unmakeCalled leaves unmade the closures all of whose calls planning
// inlined (calledSite): their slots hold their templates, which only frame
// states name, as a loop's callback the function makes (MadeCallback).
func (b *builder) unmakeCalled() {
	if len(b.madeCalls) == 0 {
		return
	}
	// The closures a call of which was not inlined, by the PCs that make
	// them.
	left := map[int]bool{}
	for pc, at := range b.called {
		if fr := b.inlined[pc]; fr == nil || !fr.given {
			left[at] = true
		}
	}
	for path, at := range b.given {
		// And a call of one a callee it is given makes.
		if fr := b.frameAtPath(path); fr == nil || !fr.given || fr.givenPC0 != at {
			left[at] = true
		}
	}
	for pc0, made := range b.madeCalls {
		if left[pc0] || b.made[pc0] != 0 {
			delete(b.madeCalls, pc0)
			continue
		}
		if b.made == nil {
			b.made = map[int]uintptr{}
		}
		b.made[pc0] = made.Template
		b.f.unmade = append(b.f.unmade, made.Template)
		b.f.Called++
	}
}

// frameAtPath is the callee inlined at path (frame's path), if planning
// inlined one there, among the root's inlined calls and theirs.
func (b *builder) frameAtPath(path string) *frame {
	fr, at := b.root, b.inlined
	for _, part := range strings.Split(path, ".")[1:] {
		pc, err := strconv.Atoi(part)
		if err != nil || at == nil || at[pc] == nil {
			return nil
		}
		fr = at[pc]
		at = fr.inlined
	}
	if fr == b.root {
		return nil
	}
	return fr
}

// closureFrames are the callees inlined that are closures the root makes,
// called with no check of the callee (frame's given), in the root's
// inlined calls and theirs.
func (b *builder) closureFrames() []*frame {
	var out []*frame
	var walk func(at map[int]*frame)
	walk = func(at map[int]*frame) {
		for _, pc := range sortedKeysInto(at, b.f.ints(len(at))[:0]) {
			fr := at[pc]
			if fr.given && !fr.unreached {
				out = append(out, fr)
			}
			walk(fr.inlined)
			walk(fr.copyInlined)
		}
	}
	walk(b.inlined)
	walk(b.root.copyInlined)
	return out
}

// errUnmadeSeen is a second build's refusal of closures it left unmade
// (calledClosures) that its own SSA shows are seen, or not called, where
// the first build's did not show it: the first build had left a callee's
// calls of what it is given to exits (frame's pending), past which it
// built nothing.
var errUnmadeSeen = errors.New("ssa: a closure not made is seen")

// unmadeAlone checks, in a second build, each closure planning left unmade
// that the root makes and only calls (unmakeCalled): its values -- the
// template its slot holds, and phis merging nothing but those and the
// closure made where a call left out takes it (leftOutMakes), which may
// be used as any object is -- are used by nothing but frame states and
// its initialization's check, and are nothing script reads of a frame a
// call is made from (shownValues), and every call inlined of it with no
// check of its callee (closureFrames) calls one of them. The first build found so, but where it left a callee's
// calls of what it is given to exits, it built nothing past them -- a
// parameter assigned after its call, a closure given on to another call
// in the loop's turn -- which this one does.
func (b *builder) unmadeAlone() error {
	frames := b.closureFrames()
	p := b.root.p
	copies := newResumeCopies(b.f, p)
	defer copies.release()
	// The values that are each made closure, and those that may be in its
	// home without being another's: by ID, marked with the closure's
	// stamp, so that the tables are made once, whatever the closures.
	var set, also, made []int32
	stamp := int32(0)
	var shown []bool
	for pc0 := range b.madeCalls {
		tmpl := b.made[pc0]
		var closes []*frame
		for _, fr := range frames {
			if fr.givenPC0 == pc0 {
				closes = append(closes, fr)
			}
		}
		if tmpl == 0 {
			if len(closes) != 0 {
				// Inlined with no check of its callee, and made: the check
				// is only that its value is the closure, which a made one's
				// is not.
				return errUnmadeSeen
			}
			continue
		}
		// The local it is kept in, the instruction after it: an entry's
		// load of it is the closure too, made by the interpreter, as
		// calledClosures has it, and so is its dead zone's marker; and,
		// in register code, a copy of it an entry after an operation Go
		// ran loads (resumeCopies).
		home := calledHome(p, pc0, b.f.FrameLocals)
		if set == nil {
			set, also, made = b.f.int32List(b.f.nextID), b.f.int32s(b.f.nextID), b.f.int32s(b.f.nextID)
		}
		stamp++
		for _, m := range b.leftOutMade {
			if m.pc0 == pc0 && m.v.ID < len(made) {
				made[m.v.ID] = stamp
			}
		}
		if shown == nil {
			shown = b.f.shownValues(b.f.nextID)
		}
		var phis []*Value
		for _, blk := range b.f.Blocks {
			for _, v := range blk.Values {
				switch {
				case v.Op == OpLoadCell && len(v.Args) == 1 && v.Args[0].Op == OpConstCell && v.Args[0].Const.Bits == uint64(tmpl):
					set[v.ID] = stamp
				case v.Op == OpPhi:
					phis = append(phis, v)
				case home >= 0 && (v.Op == OpLoadSlot && blk.PC < 0 && v.Aux == home || v.Op == OpConst && v.Const.Kind == ir.Uninitialized):
					also[v.ID] = stamp
				}
			}
		}
		for _, v := range phis {
			set[v.ID] = stamp
		}
		for changed := true; changed; {
			changed = false
			for _, v := range phis {
				if set[v.ID] != stamp {
					continue
				}
				for _, a := range v.Args {
					if set[a.ID] != stamp && also[a.ID] != stamp && made[a.ID] != stamp && !copies.holds(a, set, stamp) {
						set[v.ID] = 0
						changed = true
						break
					}
				}
			}
		}
		for _, blk := range b.f.Blocks {
			if blk.Control != nil && set[blk.Control.ID] == stamp {
				return errUnmadeSeen
			}
			for _, v := range blk.Values {
				if set[v.ID] == stamp && shown[v.ID] {
					return errUnmadeSeen
				}
				if set[v.ID] == stamp && v.Op == OpPhi || v.Op == OpCheckInit {
					continue
				}
				for _, a := range v.Args {
					if set[a.ID] == stamp {
						return errUnmadeSeen
					}
				}
			}
		}
		for _, fr := range closes {
			if fr.callee == nil || fr.callee.ID >= len(set) || set[fr.callee.ID] != stamp && made[fr.callee.ID] != stamp {
				return errUnmadeSeen
			}
		}
	}
	return nil
}

// errCallbackSeen is a build's refusal of a loop's callback it left unmade
// (planCallback) that its own SSA shows is seen (callbackSeen): the
// function is built again with every loop's callback made (buildChosen).
var errCallbackSeen = errors.New("ssa: a loop's callback not made is seen")

// callbackSeen reports whether anything in the SSA reads the value of a
// loop's callback planning left unmade (planCallback): its template, which
// is no value of the program's and may be where the closure would be only
// in frame states, which Go makes the closure from. MadeCallback's Seen
// says so of the callback's code before the build; this is what the build
// came to, whatever read it.
func (b *builder) callbackSeen() bool {
	return b.f.unmadeUse(b.callbacks) != nil
}

// unmadeUse is a value that reads one of templates -- closures' the code
// does not make, by their cells' addresses -- or a phi that may be one, or
// the block's control that is; nil where none does. Phis hand it on, and
// a frame state may name it, but where script reads it of the frame while
// a call runs (shownValues), and the check that a binding is initialized
// may read it, which looks for the dead zone's marker alone; anything else
// is a use of the closure: a store, a call's operand, a comparison, a
// guard, a return.
func (f *Func) unmadeUse(templates []uintptr) *Value {
	if len(templates) == 0 {
		return nil
	}
	may, any := f.bools(f.nextID), false
	var phis []*Value
	for _, blk := range f.Blocks {
		for _, v := range blk.Values {
			switch {
			case v.Op == OpPhi:
				phis = append(phis, v)
			case v.Op == OpLoadCell && len(v.Args) == 1 && v.Args[0].Op == OpConstCell && slices.Contains(templates, uintptr(v.Args[0].Const.Bits)):
				may[v.ID], any = true, true
			}
		}
	}
	if !any {
		return nil
	}
	shown := f.shownValues(f.nextID)
	for changed := true; changed; {
		changed = false
		for _, v := range phis {
			if !may[v.ID] && slices.ContainsFunc(v.Args, func(a *Value) bool { return a != nil && may[a.ID] }) {
				may[v.ID], changed = true, true
			}
		}
	}
	for _, blk := range f.Blocks {
		if blk.Control != nil && may[blk.Control.ID] {
			return blk.Control
		}
		for _, v := range blk.Values {
			if may[v.ID] && shown[v.ID] {
				return v
			}
			if v.Op == OpPhi || v.Op == OpCheckInit {
				continue
			}
			for _, a := range v.Args {
				if a != nil && may[a.ID] {
					return v
				}
			}
		}
	}
	return nil
}

// shownValues marks, by ID below n, the values script may read of an
// inlined frame while a call made from it runs (InlineState's Shown),
// whether or not the frame's code does: Go makes the frames of the call's
// state while the callee runs (FrameDescribed), a slot of theirs a stack
// trace's receiver or an element of f.arguments, and what it read there is
// the value the code goes on with. Go could make no closure there from a
// template: the code would go on with another. A call made with its
// innermost frame left out (LeavesFrame) shows the others.
func (f *Func) shownValues(n int) []bool {
	shown := f.bools(n)
	for _, blk := range f.Blocks {
		for _, v := range blk.Values {
			if v.Op != OpCall || v.State == nil || v.State.Inline == nil || !v.Calls()[0].FrameDescribed() {
				continue
			}
			in := v.State.Inline
			if v.LeavesFrame() {
				in = in.Parent
			}
			for ; in != nil; in = in.Parent {
				for k := in.Base + 1; k <= in.Base+in.Shown; k++ {
					if x := v.State.Slot(k); x != nil && x.ID < n {
						shown[x.ID] = true
					}
				}
			}
		}
	}
	return shown
}

// inlineFrame is the frame of site inlined in the frame being translated,
// its result to slot result, if inlining's bounds allow it, with calls,
// those of its operations it leaves to Go (InlineCalls), inlined in it,
// every one, or it is not. Its slots lie from past on in the function's
// frame (frame's place): past its caller's, or its loop's.
func (b *builder) inlineFrame(site InlineSite, calls, given []int, total *inlineBudget, result, at, past int, numbers bool) (*frame, bool) {
	q := referenceReads(site.Program, site.Feedback)
	// Its slots follow the function's and earlier callees': every slot's
	// number stays below abi.MaxRecords, as records name slots by number.
	if b.nslots+q.Locals+q.StackSize > abi.MaxRecords {
		return b.refuse("frame's slots")
	}
	noCalls := b.cur.noCalls || b.noFrameCalls || site.FunctionCell != 0 || site.Restart || site.Forward || site.Arguments ||
		site.ReadsArguments || site.LexThis || site.Captured != nil || site.Callee == 0 && site.ByCode == 0 || b.root.p.Kinds != nil || q.Kinds != nil
	// Not where the build plans the closures the root gives its callees
	// (provisional, given), whose plans each depend on the frame's path,
	// nor for a frame given closures of its own.
	recall := !b.provisional && b.given == nil && len(given) == 0
	at0 := inlineFailure{p: site.Program, slots: b.nslots, depth: b.cur.depth, spent: total.inlined + total.smalls, noCalls: noCalls}
	if recall && b.inlineRefused(at0) {
		// Refused before with no more slots, no deeper and with no more of
		// the budget spent: planned again, it is refused again, after its
		// callees' plans are each refused again in turn -- a recursion
		// through calls of several functions in tail position, whose
		// frames cannot make their calls natively, had planned them over
		// and over, every frame kept, gigabytes in a second.
		return b.refuse("its calls not made")
	}
	b.f.InlinePlans++
	nslots, before, keeps := b.nslots, *total, b.f.Keeps
	// Counted by its own size now, the callees inlined in it after it,
	// each against what the budget has left, as V8 counts a candidate
	// once it inlines it and offers its calls as candidates in turn.
	total.charge(site.size(), site.Inlined, numbers)
	fr := b.f.newFrame()
	if b.f.Kinds != nil {
		// Typed code's slots each have a kind for the whole of the code
		// (frameKinds), so its callees' share no place; and it makes no
		// calls from them (noCalls), which alone would keep them in its
		// frame.
		past = b.nslots
	}
	*fr = frame{p: q, fb: site.Feedback, site: site, result: result, base: b.nslots, place: past,
		parent: b.cur, depth: b.cur.depth + 1, nest: b.cur.nest + 1, keep: -1, at: at, givenPC0: -1,
		hosts: b.f.bytes(len(q.Code))}
	fr.freq, fr.known = b.callFrequency(at)
	fr.loops = b.cur.loops + int32(b2i(b.inLoop(b.cur, at)))
	fr.noCalls = noCalls
	if b.provisional || b.given != nil {
		// Its path, which only a build inlining calls of what callees are
		// given asks for.
		fr.path = givenPath(b.cur.path, at)
	}
	if site.Construct {
		// Its receiver's keep cell, taken now, as a literal's is
		// (literal): the inlining is decided now.
		fr.keep = b.f.Keeps
		b.f.Keeps++
	}
	if site.Restart || site.Arguments {
		// A forwarding constructor is its call of the method it forwards
		// to: it does not count toward how deep calls are inlined.
		fr.nest = b.cur.nest
	}
	b.f.PlaceSlots(fr.base, fr.place, q.Locals+q.StackSize)
	b.nslots += q.Locals + q.StackSize
	inlined, pend := len(b.f.Inlined), len(b.queue.pend)
	cur := b.cur
	refuse := func(why string) (*frame, bool) {
		b.why = why
		b.enter(cur)
		b.nslots, *total, b.f.Keeps = nslots, before, keeps
		if recall {
			b.inlineFailed = append(b.inlineFailed, at0)
		}
		b.f.Inlined = b.f.Inlined[:inlined]
		b.queue.drop(pend)
		return nil, false
	}
	if len(calls) != 0 || len(given) != 0 {
		b.enter(fr)
		// fixed says a call in one of its loops calls the closure the root
		// gives it, inlined -- or, in a first build, left to an exit to
		// find whether it does.
		fixed := false
		for _, at := range calls {
			if b.nativeHost(at) || b.inlineExit(at) {
				// Made natively, or left to an exit in the callee's frame,
				// seldom taken (InlineExitFeedback).
				continue
			}
			child, ok := b.planCall(fr, at, total)
			if !ok {
				return refuse("its calls not made")
			}
			if child == nil {
				// Made natively from the inlined frame, perhaps inlined
				// later (inlineQueue).
				continue
			}
			if fr.inlined == nil {
				fr.inlined = b.allocFrameMap()
			}
			fr.inlined[at] = child
			if in := &q.Code[at]; in.Tail && in.Window && (child.poly == nil || !child.through || child.missGeneric) && b.leavesOut(fr) && !b.inLoop(fr, at) && !child.site.TailDeep {
				// No run made it deep: deeper, a deoptimization
				// (tailUnmarked), not a path left out.
				child.tailUnmarked = true
			} else if in.Tail && in.Window && (child.poly == nil || !child.through || child.missGeneric) && b.leavesOut(fr) && !b.inLoop(fr, at) && b.frameCallTail(fr, at) {
				// A call in tail position: the callee inlined where the
				// stack is shallow, where the interpreter makes the call as
				// any call; deeper, where it gives fr up to the callee, the
				// call made natively with fr left out (tailDeep). It had
				// left native code there, and the callee's code, judged to
				// leave too often, lost its link: Web Tooling's typescript
				// tool left 105,000 times a run so, all strict and deep.
				// So too a call of several functions all inlined behind
				// checks of the function (frame's poly), its checks past
				// the depth's branch (planInlined): left out, Prefixes'
				// normalize, this.decl(prop).normalize(prop) of several
				// classes', inlined in autoprefixer's checker, left native
				// code 13,800 times a run of every Web Tooling tool. Not
				// one whose other functions the call makes natively past
				// the checks (frame's through), whose call there would be
				// taken for the deep path's -- but where that is the
				// generic call alone, planned apart (missCalls).
				child.tailDeep = true
			} else if in.Tail && in.Window && child.site.TailDeep && fr.unmade() {
				// Deep, its call would leave native code each time: made
				// from a frame inlined in a closure not made, whose own
				// frame, which stays, no call may be made under (noCalls).
				// Refused, the closure is made, and inlined by what its
				// call's feedback says (inlineQueued).
				return refuse("its deep call in tail position not made")
			}
		}
		for _, at := range given {
			// A call of what it is given: in a first build an exit, whose
			// state says what the callee is (calledClosures) -- not what
			// the call's feedback inlines, a closure checked by its object,
			// which a closure the caller makes anew at each call fails;
			// in a second, the closure the root makes that the first found
			// there, inlined (givenSite); otherwise, as any call, what its
			// feedback inlines. Else the callee is not inlined at all: its
			// loop would leave native code at every turn.
			if b.provisional {
				fr.pending = append(fr.pending, at)
				b.pendingAny = true
				fixed = fixed || b.inLoop(fr, at)
				continue
			}
			var child *frame
			if pc0, found := b.given[givenPath(fr.path, at)]; found {
				if s, ok := b.givenSite(at, pc0); ok {
					noCalls := b.noFrameCalls
					b.noFrameCalls = true
					child, ok = b.inlineSiteAt(at, total, &inlineAsked{site: s, ok: true, given: true})
					b.noFrameCalls = noCalls
					if ok {
						child.given, child.givenPC0 = true, pc0
						fixed = fixed || b.inLoop(fr, at)
					}
				}
			} else if b.nativeHost(at) || b.inlineExit(at) {
				continue
			} else if c, ok := b.planCall(fr, at, total); !ok {
				return refuse("its calls not made")
			} else if child = c; child == nil {
				continue
			}
			if child == nil {
				return refuse("a closure it is given not inlined")
			}
			if fr.inlined == nil {
				fr.inlined = b.allocFrameMap()
			}
			fr.inlined[at] = child
		}
		if !fixed && looping(fr.p) {
			// A loop whose calls the inlining fixes none of: its call is
			// made once for all its turns (InlineCallsGiven).
			return refuse("a loop its inlining fixes nothing of")
		}
		b.enter(cur)
	}
	if b.f.FrameAt != 0 {
		// A plan given up rolls Inlined back. Drop its prices too.
		b.f.FramePrices = b.f.appendInt(b.f.FramePrices[:len(b.f.Inlined)], site.Inlined)
	}
	b.f.Inlined = b.f.appendUintptr(b.f.Inlined, site.Closure)
	b.inlineAccessors(fr, total)
	return fr, true
}

// unmade reports whether fr is inlined, at any depth, in a closure the
// root makes and only calls, or gives a callee that calls it (givenSite),
// and which is not made where every such call is inlined. Not a loop's
// callback (planCallback, its call a method's), which is inlined so or not
// at all, and called natively once it left too often (the VM's
// jitInlineLeft).
func (fr *frame) unmade() bool {
	for ; fr != nil; fr = fr.parent {
		if fr.unmadeItself() {
			return true
		}
	}
	return false
}

// unmadeItself reports whether fr is the frame of such a closure (unmade).
func (fr *frame) unmadeItself() bool { return fr.site.Captured != nil && !fr.site.Method }

// leftOutAlone reports whether a call in tail position may be made from fr
// with fr left out (frameCallTail) though no other may be made from it
// (noCalls): fr is the frame of a closure not made (unmadeItself), inlined
// in a frame calls are made from. A call's state describes the frames it
// is made under, for Go to make them, and a closure not made has none to
// make; left out, fr is not among them. The call takes values the frame
// read already, but for a closure not made, which is made for it
// (leftOutMakes). noCalls' other reasons hold here too: a function that
// reads its own closure, one that keeps or hands on its arguments, typed
// code.
func (b *builder) leftOutAlone(fr *frame) bool {
	s := &fr.site
	return fr.unmadeItself() && !fr.parent.noCalls && s.FunctionCell == 0 && !s.Restart && !s.Forward && !s.Arguments && !s.ReadsArguments &&
		b.root.p.Kinds == nil && fr.p.Kinds == nil
}

// frameCall reports whether native code makes the call at pc in fr, an
// inlined callee being planned, from fr's frame, and if so plans it (fr's
// calls), its result's keep cell taken now: a built-in native code makes
// with no frame of its own -- a push, a pop, a construction from a pool
// (CallSite's Push, Pop, Alloc) -- whose checks, failing, leave fr's level
// as any of its exits does (InlineState); or a call of functions that run
// register code (frameCallable), its callee's frame made past fr's, in the
// context as far past the root's as fr is inlined deep (mir's callSkip),
// as the interpreter's callee would run that many frames deeper, and fr's
// level and those it is in described by the call's state, which Go makes
// their frames of where it needs them (abi.CallState's Inlines). Every
// way the call is not made natively leaves fr's level, as its exits do.
func (b *builder) frameCall(fr *frame, pc int) bool {
	in := &b.p.Code[pc]
	if b.cur != fr || fr == b.root || !in.Window {
		return false
	}
	sites := b.nativeCalls(pc)
	if len(sites) == 0 {
		return false
	}
	frameless, fn := 0, 0
	for _, s := range sites {
		switch {
		case s.Push || s.Pop || s.Alloc:
			frameless++
		case frameCallable(s):
			fn++
		default:
			return false
		}
	}
	if fn != 0 && (frameless != 0 || in.Tail && !b.tailFrameCall || fr.noCalls && !(b.tailFrameCall && b.leftOutAlone(fr))) || b.tailFrameCall && fn == 0 {
		return false
	}
	if fr.calls == nil {
		fr.calls = b.allocFrameCallMap()
	}
	fr.calls[pc] = frameCall{sites: sites, keep: b.f.Keeps}
	b.f.Keeps++
	return true
}

// tailLeftOut reports whether register code's call in tail position at pc,
// in blk, in an inlined frame, is made where the stack is deep with the
// frame left out rather than leaving native code there (frame's tailDeep):
// the call's block, which branches on the depth, or the block of the call
// made natively past it (planInlined's through).
func (b *builder) tailLeftOut(blk *Block, pc int) bool {
	if b.cur == b.root {
		return false
	}
	if b.isThrough(blk) {
		return true
	}
	fr := b.inlinedAt(blk, pc)
	return fr != nil && fr.tailDeep
}

// tailUnmarked reports whether register code's call in tail position at
// pc, in blk, in an inlined frame, deoptimizes where the stack is deep, no
// run having made it there (frame's tailUnmarked).
func (b *builder) tailUnmarked(blk *Block, pc int) bool {
	if b.cur == b.root {
		return false
	}
	fr := b.inlinedAt(blk, pc)
	return fr != nil && fr.tailUnmarked
}

// goCall reports whether every one of sites is a call of Go of a function
// (CallSite's Go, GoCall), not a construction's, that learned a built-in
// it calls directly (TailBuiltin): a call native code makes by Go alone,
// which Go makes deep in the stack too. One that learned nothing, or a
// call through Function.prototype.call, leaves there: the exit teaches
// its code what to call (a via-leaf's call, made at any depth), which a
// call of Go made there had not, its callers inlining the function in
// the meantime with the call left to an exit.
func goCall(sites []*CallSite) bool {
	for _, s := range sites {
		if s.Go != GoCall || s.New || s.Via != 0 || !s.TailBuiltin {
			return false
		}
	}
	return len(sites) != 0
}

// framelessTail reports whether register code's call in tail position at
// pc, in the frame being translated, is a push or a pop native code makes
// itself (CallSite's Push, Pop) for each function the call is planned to
// call: no frame, no script run, at any depth (fill's call in tail
// position).
func (b *builder) framelessTail(pc int) bool {
	sites := b.callsAt(pc)
	for _, s := range sites {
		if s.Go != 0 || !s.Push && !s.Pop {
			return false
		}
	}
	return len(sites) != 0
}

// leavesOut reports whether fr, an inlined frame, may be left out of the
// stack at a call in tail position it makes, where the stack is deep
// (frame's tailDeep), as the interpreter gives up a call's frame there
// (the VM's regTail): fr is a call's frame, not a construction's -- whose
// frame the interpreter keeps -- inlined at its caller's register call, a
// plain call's or a method's, whichever the call in tail position is: the
// frame Go makes of the callee's level has the function and the receiver
// the native call wrote to its window (the VM's jitRegConstructs), and of
// the caller's instruction asks only whether it constructs. Asked to be
// of the same form too, the call had left native code where the forms
// differed, a method's body calling a function plainly in tail position:
// in Web Tooling's typescript tool, isExpression inlined in bindWorker and
// getNodePos in the parser's parseDecorators and parseDelimitedList, 9,300
// times a run.
func (b *builder) leavesOut(fr *frame) bool {
	if fr == b.root || fr.parent == nil || fr.site.Construct || !fr.site.Window || fr.at < 0 || fr.at >= len(fr.parent.p.Code) {
		return false
	}
	if call := &fr.parent.p.Code[fr.at]; !call.Window || call.Op != ir.Host || fr.site.Forward {
		return false
	}
	if b.provisional {
		// A first build: its exits at the calls of what callees are given
		// find the closures the root gives them. A second build's call made
		// natively takes such a closure made (leftOutMakes).
		b.heldBack = true
		return false
	}
	return true
}

// frameCallTail is frameCall of fr's call in tail position at pc, a call of
// functions alone, whose callee fr's plan inlines where the stack is
// shallow: made natively with fr left out deeper (frame's tailDeep).
func (b *builder) frameCallTail(fr *frame, pc int) bool {
	b.tailFrameCall = true
	ok := b.frameCall(fr, pc)
	b.tailFrameCall = false
	return ok
}

// frameCallable reports whether native code makes a call of s's function
// from an inlined frame (frameCall): register code's call of a function
// with code native callers call (Window), a plain call, a method's or a
// construction of a base constructor, made natively with nothing of Go's
// -- not through Function.prototype.call nor apply, no super(), no
// getter or setter, no typed code's table.
func frameCallable(s *CallSite) bool {
	return s.Go == 0 && s.Window != 0 && !s.Forward && !s.Super && s.Via == 0 && s.Accessor == AccessorNone &&
		!s.Derived && s.Parent == 0 && s.Table == 0 && !s.Receiver && !s.Literal && !s.Step
}

// FrameDescribed reports whether a call of s made from an inlined frame
// describes the frames it is made from (abi.CallState's Inlines), for Go
// to make them while script the call runs is under way: a call of a
// function (frameCallable), and an operator's or a comparison's routine,
// which calls its operands' conversions (operates).
func (s *CallSite) FrameDescribed() bool {
	return frameCallable(s) || s.Operate || s.Compare
}

// inlineAsked is what the feedback gave for a call of the root's to
// inline (Feedback's Inline), asked once while planning orders the calls
// (plan): whether it gave a site.
type inlineAsked struct {
	site InlineSite
	ok   bool
	// given says the site is a closure the root makes, called where a
	// callee calls what it is given (givenSite).
	given bool
	// loops is how many of the root's loops hold the PC (loopNesting).
	loops int32
	// freq is how often the call is made for each invocation of the
	// function, where known (siteFrequency).
	freq  float64
	known bool
	// size is the callee's size (inlineSize), where the feedback gave one,
	// a getter's or setter's among them; 0 where it gave none: of a call
	// of several functions (poly), theirs summed.
	size int32
	// poly are the callees of a call that has met several functions, each
	// to inline behind a check of its function (PolyInlineFeedback).
	poly []InlineSite
}

// frequency is how often k's call is made for each invocation of the
// function, to order the calls to inline by (inlineCandidate): the existing
// tiers' count where known (FrequencyFeedback); otherwise as often as the
// order before the counts took it, so that no call the counts do not know
// is judged colder than it was -- once for each invocation outside the
// function's loops, more often than any count inside one. V8 knows almost
// every call's frequency; a call here may be of a body the call path
// answers without a frame, which nothing counts.
func (k *inlineAsked) frequency() float64 {
	switch {
	case k.known:
		return k.freq
	case k.loops > 0:
		return math.Inf(1)
	}
	return 1
}

// totalSize is the size of k's callee as a candidate is priced, its own
// size and the bytes its code inlined (InlineSite's Inlined), as V8's
// candidate's total_size is (js-inlining-heuristic.cc 266-276): of a call
// of several functions, theirs summed; of a getter's or setter's,
// accessor's, where the call is one.
func (k *inlineAsked) totalSize(accessor *AccessorSite, isAccessor bool) int {
	switch {
	case k.ok && k.site.Program != nil:
		return k.site.size() + k.site.Inlined
	case isAccessor && accessor.Inline != nil && accessor.Inline.Program != nil:
		return inlineSize(accessor.Inline.Program) + accessor.Inline.Inlined
	}
	n := 0
	for i := range k.poly {
		if s := &k.poly[i]; s.Program != nil {
			n += s.size() + s.Inlined
		}
	}
	return n
}

// smallCandidate reports whether the frame being translated's call at pc,
// asked as k, inlines what is small (inlineBudget's small): its callee,
// or every one of a call of several functions, as V8 inlines such a
// candidate at once (js-inlining-heuristic.cc 315-324, candidate_is_small
// only where every function is).
func (b *builder) smallCandidate(k *inlineAsked, pc int, total *inlineBudget) bool {
	if k.ok {
		return k.site.Program != nil && total.small(k.site.size(), k.site.Inlined, b.heapNumberCall(pc))
	}
	if a, ok := b.accessor(pc); ok {
		return a.Inline != nil && a.Inline.Program != nil && total.small(inlineSize(a.Inline.Program), a.Inline.Inlined, false)
	}
	numbers, any := b.heapNumberCall(pc), false
	for i := range k.poly {
		s := &k.poly[i]
		if s.Program == nil {
			continue
		}
		if !total.small(s.size(), s.Inlined, numbers) {
			return false
		}
		any = true
	}
	return any
}

// callFrequency is how often the frame being translated's call at pc is
// made for each invocation of the root: the root's own count of it
// (FrequencyFeedback); in a callee, the callee's count of it times how
// often the callee's call is made (frame's freq), as V8 scales an
// inlinee's call frequencies by its call's (bytecode-graph-builder.cc
// 3098-3109, ComputeCallFrequency), a call counted never made never
// made. known is whether every count is. A call not counted is taken as
// made once for each invocation of its function outside its loops and
// more often than any inside one, as the plan takes the root's
// (inlineAsked's frequency).
func (b *builder) callFrequency(pc int) (float64, bool) {
	local, counted := 0.0, false
	if ff := b.freqFB(); ff != nil {
		local, counted = ff.Frequency(pc)
	}
	if !counted {
		local = 1
		if b.inLoop(b.cur, pc) {
			local = math.Inf(1)
		}
	}
	fr := b.cur
	switch {
	case fr == b.root:
		return local, counted
	case counted && local == 0:
		return 0, fr.known
	case fr.freq == 0:
		return 0, fr.known
	}
	return fr.freq * local, fr.known && counted
}

// askCall is what the feedback gives to inline at the frame being
// translated's call at pc, a call of a function's -- its callee, or a
// call of several functions' (polySites) -- asked once, which planCall
// and the queue then take (inlineSiteAt's known); false where
// inlineSiteAt would ask nothing.
func (b *builder) askCall(pc int) (inlineAsked, bool) {
	if b.fb == nil || b.p.Code[pc].Op != ir.Host || b.cur.nest >= b.depth || b.fb.Generic(pc) {
		return inlineAsked{}, false
	}
	if _, isAccessor := b.accessor(pc); isAccessor {
		return inlineAsked{}, false
	}
	var k inlineAsked
	if k.site, k.ok = b.fb.Inline(pc); !k.ok {
		k.poly = b.polySites(pc)
	}
	return k, true
}

// planCall plans fr's call at pc, fr the inlined callee being translated,
// a call it leaves to Go (InlineCalls): the callee inlined now (child),
// or the call made natively from fr's frame (frameCall; nil, true), or
// neither, which refuses fr (false). A call made natively that may be
// inlined is offered to the queue, inlined when it is taken where the
// budget holds it (inlineQueue), as V8 offers the calls of a callee it
// inlines as candidates in turn: unless its callee is small, inlined at
// once, as V8's is (js-inlining-heuristic.cc 315-324), or it is made too
// seldom, which is never inlined (min_inlining_frequency, 300-306). A
// call native code makes from no inlined frame -- a forward, a call of Go
// -- is inlined now, or fr is refused.
func (b *builder) planCall(fr *frame, pc int, total *inlineBudget) (*frame, bool) {
	freq, known := b.callFrequency(pc)
	cold := TooSeldom(freq, known)
	if cold && b.frameCall(fr, pc) {
		// Made natively whatever the feedback would inline: not asked.
		return nil, true
	}
	k, asked := b.askCall(pc)
	if asked {
		if (cold || !b.smallCandidate(&k, pc, total)) && b.frameCall(fr, pc) {
			if !cold && (k.ok || len(k.poly) != 0) {
				b.queue.offer(inlineCandidate{parent: fr, pc: int32(pc), k: k, InlineRank: InlineRank{Freq: freq,
					Size: int32(k.totalSize(nil, false)), Loops: fr.loops + int32(b2i(b.inLoop(fr, pc))),
					Construct: k.ok && k.site.Construct}})
			}
			return nil, true
		}
	}
	var site *inlineAsked
	if asked {
		site = &k
	}
	child, ok := b.inlineSiteAt(pc, total, site)
	if !ok && b.frameCall(fr, pc) {
		return nil, true
	}
	return child, ok
}

// inlineCandidate is a call the plan may inline, waiting in its queue
// (inlineQueue): the root's call at pc (parent nil), or, at pc in parent,
// an inlined callee's, made natively from its frame until taken
// (frameCall), each asked as k. freq is how often it is made
// for each invocation of the root (callFrequency), size its callee's
// (inlineAsked's totalSize), small whether it is inlined whatever the
// budget has spent (smallCandidate), loops how many loops hold it, its
// callers' counted, construct whether it is a construction, and seq the
// order it was offered in.
type inlineCandidate struct {
	parent *frame
	k      inlineAsked
	pc     int32
	InlineRank
}

// InlineRank is what orders the inliner's candidates (inlineCandidate's
// before): whether the callee is small, the call's frequency, the size
// it costs, the loops holding the call, whether it constructs, and the
// order it was offered in. The VM's walk that gathers a background
// compile's callees (jit_snapwalk.go) orders them by it too, so that it
// gathers what the inliner will ask for first.
type InlineRank struct {
	// Nothing compares one: no equality function is made for it.
	_                [0]func()
	Freq             float64
	Size, Loops, Seq int32
	Small, Construct bool
}

// before reports whether x is taken before y: a small callee first, as V8
// inlines one at once (js-inlining-heuristic.cc 315-324); then by what
// inlining each saves for the budget it spends, its frequency over its
// size, the larger first, as V8's CandidateCompare (878-901) orders its
// candidates; then the call more loops hold; then a construction -- one
// not inlined is made by a call of Go wherever its constructor has no
// code native callers may call, as RayTrace's colors and intersections
// had been; then the one offered first, the root's in the order of their
// PCs.
func (x *inlineCandidate) before(y *inlineCandidate) bool { return x.InlineRank.Before(&y.InlineRank) }

// Before is inlineCandidate's before of two ranks.
func (x *InlineRank) Before(y *InlineRank) bool {
	if x.Small != y.Small {
		return x.Small
	}
	if sx, sy := x.Freq/float64(max(x.Size, 1)), y.Freq/float64(max(y.Size, 1)); sx != sy {
		return sx > sy
	}
	if x.Loops != y.Loops {
		return x.Loops > y.Loops
	}
	if x.Construct != y.Construct {
		return x.Construct
	}
	return x.Seq < y.Seq
}

// inlineQueue is the plan's inlining candidates, one set for the root's
// calls and its inlined callees' at every depth, as V8's
// JSInliningHeuristic keeps its candidates_ (js-inlining-heuristic.cc
// 326-327): taken best first (inlineCandidate's before), each inlined
// where the budget holds it (inlineBudget's fits) and its frame's calls
// offered in turn, as V8's Finalize takes one candidate (335-379) and the
// calls in what it inlined become candidates beside the others. cands are
// the candidates, heap a heap of their indexes, and pend those offered
// while a callee is planned, which join the heap once its caller is
// inlined and are dropped where it is refused (drop).
type inlineQueue struct {
	cands []inlineCandidate
	heap  []int32
	pend  []inlineCandidate
	seq   int32
}

// start takes the queue's lists from the workspace's scratch.
func (q *inlineQueue) start(sc *scratch) {
	q.cands, q.heap, q.pend, q.seq = sc.cands[:0], sc.order[:0], sc.pend[:0], 0
	sc.cands, sc.order, sc.pend = nil, nil, nil
}

// done gives the queue's lists back to the scratch, cleared of the frames
// and feedback they name.
func (q *inlineQueue) done(sc *scratch) {
	clear(q.cands[:cap(q.cands)])
	clear(q.pend[:cap(q.pend)])
	sc.cands, sc.order, sc.pend = q.cands[:0], q.heap[:0], q.pend[:0]
	*q = inlineQueue{}
}

// push adds c to the queue.
func (q *inlineQueue) push(c inlineCandidate) {
	c.Seq = q.seq
	q.seq++
	q.cands = append(q.cands, c)
	q.heap = append(q.heap, int32(len(q.cands)-1))
	for i := len(q.heap) - 1; i > 0; {
		up := (i - 1) / 2
		if !q.cands[q.heap[i]].before(&q.cands[q.heap[up]]) {
			break
		}
		q.heap[i], q.heap[up] = q.heap[up], q.heap[i]
		i = up
	}
}

// pop takes the best candidate out of the queue: its index in cands.
func (q *inlineQueue) pop() int32 {
	top := q.heap[0]
	n := len(q.heap) - 1
	q.heap[0] = q.heap[n]
	q.heap = q.heap[:n]
	for i := 0; ; {
		l, best := 2*i+1, i
		if l < n && q.cands[q.heap[l]].before(&q.cands[q.heap[best]]) {
			best = l
		}
		if r := l + 1; r < n && q.cands[q.heap[r]].before(&q.cands[q.heap[best]]) {
			best = r
		}
		if best == i {
			break
		}
		q.heap[i], q.heap[best] = q.heap[best], q.heap[i]
		i = best
	}
	return top
}

// offer adds c, a call of a callee being planned, to the candidates its
// caller's inlining offers (pend).
func (q *inlineQueue) offer(c inlineCandidate) {
	q.pend = append(q.pend, c)
}

// drop drops the candidates offered past the first n, those of callees
// refused.
func (q *inlineQueue) drop(n int) {
	clear(q.pend[n:])
	q.pend = q.pend[:n]
}

// inlineQueued inlines the queue's candidates, best first, until none is
// left: the root's calls and the calls of the
// callees inlined, each in its caller's frame; each callee inlined offers
// its frame's calls (planCall), which join the queue. A root's call not
// inlined is made natively or by Go, as the plan decides after; a
// callee's, natively from its caller's frame, as planned when it was
// offered.
func (b *builder) inlineQueued(total *inlineBudget) {
	q := &b.queue
	for {
		for i := range q.pend {
			q.push(q.pend[i])
		}
		q.drop(0)
		if len(q.heap) == 0 {
			return
		}
		at := q.pop()
		if q.cands[at].parent != nil {
			b.inlineCandidate(at, total)
			continue
		}
		pc := int(q.cands[at].pc)
		// Inlining can grow the queue: keep the answer off its backing array.
		k := q.cands[at].k
		inlined := len(b.f.Inlined)
		fr, ok := b.inlineSiteAt(pc, total, &k)
		if pc0, called := b.called[pc]; ok && called && k.site.Captured != nil {
			fr.given, fr.givenPC0 = true, pc0
		} else if !ok && called {
			// The closure's calls are not made from a frame of a closure
			// not made (frame's noCalls), nor may what it calls be known:
			// made, and inlined as any other call, by what the call's
			// feedback says of it, the calls it makes made natively from
			// its frame. Called natively for its being only called, a
			// function nested in a loop that compares objects had lost the
			// inlining the first build gave it.
			k.site, k.ok, k.poly = InlineSite{}, false, nil
			if b.askInline(pc, &k); k.ok || k.poly != nil {
				fr, ok = b.inlineSiteAt(pc, total, &k)
			}
		}
		if ok && !b.host(pc) {
			// Not a call native code makes itself (nativeHost) -- an
			// intrinsic its feedback names, though another site's feedback
			// has it inline the function the call met.
			b.f.Inlined = b.f.Inlined[:inlined]
			q.drop(0)
			continue
		}
		if ok {
			if b.inlined == nil {
				b.inlined = b.allocInlinedMap()
			}
			b.inlined[pc] = fr
		}
	}
}

// askInline has k ask the feedback which callee, or callees, the root's
// call at pc inlines.
func (b *builder) askInline(pc int, k *inlineAsked) {
	if b.fb == nil || b.fb.Generic(pc) {
		return
	}
	if k.site, k.ok = b.fb.Inline(pc); !k.ok {
		k.poly = b.polySites(pc)
	}
}

// inlineCandidate inlines the queue's candidate at, a call an inlined
// callee makes natively from its frame (planCall), where inlining's bounds
// hold it now: in its frame (the candidate's parent), in place of the
// call.
func (b *builder) inlineCandidate(at int32, total *inlineBudget) {
	c := &b.queue.cands[at]
	fr, pc := c.parent, int(c.pc)
	k := c.k
	b.enter(fr)
	child, ok := b.inlineSiteAt(pc, total, &k)
	b.enter(b.root)
	if !ok {
		return
	}
	if fr.inlined == nil {
		fr.inlined = b.allocFrameMap()
	}
	fr.inlined[pc] = child
	if !child.through {
		delete(fr.calls, pc)
	}
}

// inlineNesting holds a PC's loop count and, at a header, one past its
// furthest back edge; ends counts the loops ending at the PC.
type inlineNesting struct{ loops, end, ends int32 }

// loopNesting has nesting, by PC, how many of p's loops hold each PC, and
// returns the most: a loop is a header, which a backward branch or jump
// goes to, and the code from it to the furthest such branch.
func loopNesting(p *ir.Program, nesting []inlineNesting) int {
	for pc, in := range p.Code {
		if (in.Op == ir.Jump || in.Op == ir.Branch) && in.Target <= pc && reachable(p, pc) {
			nesting[in.Target].end = max(nesting[in.Target].end, int32(pc+1))
		}
	}
	open, most := int32(0), int32(0)
	for pc := range nesting {
		k := &nesting[pc]
		if k.end != 0 {
			open++
			nesting[k.end-1].ends++
		}
		k.loops = open
		most = max(most, open)
		open -= k.ends
	}
	return int(most)
}

// blockEnd is the last instruction of the block at pc. The plan marks
// the instruction after every terminator, even where that instruction
// is unreachable and gets no block. The end of the program is marked
// too. No instruction needs its feedback asked for again here.
func blockEnd(leaders []bool, pc int) int {
	for !leaders[pc+1] {
		pc++
	}
	return pc
}

// planInline makes an inlined callee's blocks, between the block that ends
// at its call and cont, the block after the call: the start block, then a
// block at every target of a branch and after every branch, return and
// exit. A return goes to cont; an exit, wherever it is, goes to the call's
// state (frame.call), where Go makes the call and native code goes on
// after it.
func (b *builder) planInline(fr *frame, call, cont *Block) {
	defer b.enter(b.root)
	b.enter(fr)
	p := fr.p
	fr.cont = cont
	b.frameKinds(fr)
	leaders := b.f.bools(len(p.Code) + 1)
	leaders[0] = true
	for pc, in := range p.Code {
		if !reachable(p, pc) {
			continue
		}
		switch {
		case in.Op == ir.Jump || in.Op == ir.Branch:
			leaders[in.Target], leaders[pc+1] = true, true
		case in.Op == ir.Return || b.host(pc) || b.unfed(pc):
			leaders[pc+1] = true
		}
	}
	newBlock := func(pc, end int) *Block {
		var blk *Block
		if b.translating {
			// Made while the blocks are filled: a loop's callback
			// (inlineCallback), its IDs past every list's.
			blk = b.blockAfter(call)
			blk.PC = pc
			if blk.ID < len(b.role) {
				// The callee's own, whatever the call's block is.
				b.role[blk.ID] = 0
			}
		} else {
			blk = b.f.newBlock(pc)
		}
		for len(b.frameOf) <= blk.ID {
			b.frameOf = append(b.frameOf, nil)
			b.endOf = b.f.appendInt(b.endOf, 0)
		}
		b.frameOf[blk.ID], b.endOf[blk.ID] = fr, end
		return blk
	}
	fr.start = newBlock(0, -1)
	fr.start.Kind = BlockPlain
	fr.blockAt = b.f.blockList(len(p.Code) + 1)
	leaders[len(p.Code)] = true
	for pc := range p.Code {
		if leaders[pc] && reachable(p, pc) {
			fr.blockAt[pc] = newBlock(pc, blockEnd(leaders, pc))
		}
	}
	b.edge(call, fr.start)
	b.edge(fr.start, fr.blockAt[0])
	for _, blk := range fr.blockAt {
		if blk == nil {
			continue
		}
		end := b.endOf[blk.ID]
		switch last := p.Code[end]; {
		case b.unseen(end):
			// An operator whose operands met nothing, left to Go.
			blk.Kind = BlockExit
		case last.Op == ir.Jump:
			blk.Kind = BlockPlain
			b.edge(blk, fr.blockAt[last.Target])
		case last.Op == ir.Branch:
			blk.Kind = BlockIf
			taken, fall := fr.blockAt[last.Target], fr.blockAt[end+1]
			if last.When {
				b.edge(blk, taken)
				b.edge(blk, fall)
			} else {
				b.edge(blk, fall)
				b.edge(blk, taken)
			}
		case last.Op == ir.Return:
			blk.Kind = BlockPlain
			b.edge(blk, cont)
		case fr.inlined[end] != nil:
			// Into the callee inlined in it, whose returns go to the
			// block after it.
			blk.Kind = BlockPlain
			fr.inlined[end].callBlock = blk
		case b.host(end) && fr.calls[end].sites != nil:
			// A call native code makes from the frame (frame's calls),
			// which goes on after it.
			blk.Kind = BlockPlain
			b.edge(blk, fr.blockAt[end+1])
		case b.host(end) || b.unfed(end):
			blk.Kind = BlockExit
		default:
			blk.Kind = BlockPlain
			b.edge(blk, fr.blockAt[end+1])
		}
	}
	b.peelLoops(fr, fr.blockAt, fr.inlined)
	for _, pc := range sortedKeysInto(fr.inlined, b.f.ints(len(fr.inlined))[:0]) {
		if cl := fr.copyInlined[pc]; cl != nil {
			b.planInlined(cl, cl.cont)
		}
		b.planInlined(fr.inlined[pc], fr.blockAt[pc+1])
	}
}

// returnsNatively reports whether fr's code, inlined, returns on a path
// native code takes: from its start to a return through no exit, nor a
// callee inlined in it that does not return so itself. A loop's callback
// inlined in it (inlineCallback) must: the loop's turn goes on after it.
func (b *builder) returnsNatively(fr *frame) bool {
	cur := b.cur
	b.enter(fr)
	defer b.enter(cur)
	p := fr.p
	seen := b.f.bools(len(p.Code))
	var walk func(pc int) bool
	walk = func(pc int) bool {
		for pc < len(p.Code) && !seen[pc] {
			seen[pc] = true
			switch in := p.Code[pc]; {
			case in.Op == ir.Return:
				return true
			case b.unseen(pc):
				return false
			case fr.inlined[pc] != nil:
				for _, x := range fr.inlined[pc].frames() {
					if !b.returnsNatively(x) {
						return false
					}
				}
			case in.Op == ir.Jump:
				pc = in.Target
				continue
			case in.Op == ir.Branch:
				if walk(in.Target) {
					return true
				}
			case b.host(pc) || b.unfed(pc):
				return false
			}
			pc++
		}
		return false
	}
	return walk(0)
}

// inlineCallback makes the call of a loop's callback (forEachCall), of its
// operands ops -- this, the callback, its arguments -- in the loop's body,
// the callee fr inlined there, as V8's JSCallReducer inlines a forEach's
// callback into the loop it makes: the callee's frame given its arguments
// and its receiver, every exit inside it going to st, the loop's state at
// the call, past which the exit makes the callee's frame (InlineState) --
// Go finishes the callback, then the loop from its index
// (abi.Context's Loop). It returns the callback's result and the block the
// loop's body goes on in after it.
func (b *builder) inlineCallback(body *Block, fr *frame, ops []*Value, argSlot int, st *FrameState) (*Value, *Block) {
	f, site := b.f, fr.site
	fr.call = st
	undefined := f.newValue(body, OpConst, Tagged)
	undefined.Const = ir.Value{Kind: ir.Undefined}
	fr.init = f.refsOf(fr.p.Locals + fr.p.StackSize)
	for s := range fr.init {
		fr.init[s] = undefined
	}
	fr.args, fr.argSlot = ops[2:], argSlot
	if site.Window {
		// A register callee's frame is its window: the function in its
		// register 0, the receiver in 1, the arguments from 2, as
		// inlineWindowCall lays a call's out.
		fr.init[0], fr.init[1] = ops[1], ops[0]
		for i, a := range fr.args {
			if 2+i < site.Params && 2+i < len(fr.init) {
				fr.init[2+i] = a
			}
		}
	} else {
		for i := 0; i < site.Params && i < len(fr.args); i++ {
			fr.init[i] = fr.args[i]
		}
	}
	if site.ThisSlot >= 0 && site.LexThis {
		// An arrow the root makes: the root's own this, not the loop's.
		fr.init[site.ThisSlot] = b.read(b.root.base+site.LexThisSlot, body)
	} else if site.ThisSlot >= 0 {
		fr.init[site.ThisSlot] = ops[0]
	}
	// The body ends at the call; the rest of it goes on in after, which
	// the callee's returns go to.
	after := b.blockAfter(body)
	b.placeAfter(body, []*Block{after}, after)
	body.Kind, body.Succs, body.Control = BlockPlain, nil, nil
	b.inlineBlocks(fr, body, after)
	return b.read(fr.result, after), after
}

// inlineBlocks makes and fills the blocks of fr, a callee inlined at a
// call made while the blocks are being filled -- a loop's callback
// (inlineCallback) -- between from, the block that ends at the call, which
// is filled, and to, the block after it, which the callee's returns go
// to: planned as any inlined callee's (planInline), then put after from in
// reverse post-order from the callee's start, which is the order blocks
// are filled and kept in, those it does not reach -- an exit's -- dropped
// as translate drops them, and filled so.
func (b *builder) inlineBlocks(fr *frame, from, to *Block) {
	f := b.f
	first := len(f.Blocks)
	b.planInline(fr, from, to)
	b.checkNumbers()
	made := slices.Clone(f.Blocks[first:])
	f.Blocks = f.Blocks[:first]
	in := make(map[*Block]bool, len(made))
	for _, blk := range made {
		in[blk] = true
	}
	seen := make(map[*Block]bool, len(made))
	var order []*Block
	var visit func(*Block)
	visit = func(blk *Block) {
		if !in[blk] || seen[blk] {
			return
		}
		seen[blk] = true
		for i := len(blk.Succs) - 1; i >= 0; i-- {
			visit(blk.Succs[i])
		}
		order = append(order, blk)
	}
	visit(fr.start)
	slices.Reverse(order)
	for _, blk := range append(made, to) {
		preds := blk.Preds[:0]
		for _, p := range blk.Preds {
			if !in[p] || seen[p] {
				preds = append(preds, p)
			}
		}
		blk.Preds, blk.Backedge = preds, f.bools(len(preds))
		if blk != to {
			b.markBackedges(blk)
		}
	}
	at := slices.Index(f.Blocks, from) + 1
	f.Blocks = slices.Insert(f.Blocks, at, order...)
	// What the root's block being filled had under way, which filling the
	// callee's would take for its own.
	next, here, herePC, region, words := b.next, b.here, b.herePC, b.region, b.words
	b.next = nil
	b.filled[from.ID] = true
	for _, blk := range order {
		if b.peelDropped(blk) || !b.reached(blk) {
			continue
		}
		b.trySeal(blk)
		mark := len(b.splits)
		b.enter(b.frameAt(blk))
		b.fill(blk)
		b.enter(b.root)
		b.filled[blk.ID] = true
		for _, s := range blk.Succs {
			b.trySeal(s)
		}
		for _, s := range b.splits[mark:] {
			b.filled[s.ID] = true
			for _, t := range s.Succs {
				b.trySeal(t)
			}
		}
	}
	if !b.sealed[to.ID] {
		b.seal(to)
	}
	b.next, b.here, b.herePC, b.region, b.words = next, here, herePC, region, words
}

// inlineCall checks the call at pc calls the function inlined there, and
// gives the callee's start its slots: its arguments, past which undefined,
// its receiver, and undefined in every other.
func (b *builder) inlineCall(blk *Block, pc int, fr *frame, gd *guarder, state func() *FrameState) {
	site := fr.site
	if site.Window {
		b.inlineWindowCall(blk, pc, fr, gd, state)
		return
	}
	sp := b.cur.base + b.p.Locals + b.p.Maps[pc].Depth
	if site.Forward {
		b.forwardCall(blk, pc, sp, fr, gd)
		return
	}
	// Another callee is called by Go, from the call's state, as a call that
	// is not inlined is, and native code goes on after it -- but for a
	// closure the function makes, which the call calls (calledSite), no
	// object until an exit makes it.
	if site.Callee != 0 {
		object := gd.guard(OpObjectOf, Ptr, ir.HostExit, b.read(sp-site.Argc-1, blk))
		same := gd.guard(OpSameObject, None, ir.HostExit, object)
		same.Const = ir.Value{Bits: uint64(site.Callee)}
	} else if fr.given {
		// What the call calls, which the build checks is the closure it
		// was found to (unmadeAlone).
		fr.callee = b.read(sp-site.Argc-1, blk)
	}
	if site.Coerce && site.ThisSlot >= 0 {
		// A receiver that is not an object is coerced, which Go does.
		gd.guard(OpObjectOf, Ptr, ir.HostExit, b.read(sp-site.Argc-2, blk))
	}
	// Room past the operands for the callee's frame, which an exit inside
	// it writes there, and a context for Go to make it from, and one for
	// each inlined caller it is in.
	room := gd.guard(OpFrameRoom, None, ir.HostExit)
	room.Index = fr.end() - b.root.p.Locals
	room.Const = ir.Value{Bits: uint64(fr.depth)}
	fr.call = state()
	if site.Construct {
		// The receiver, from the pool, as a construction's, kept in a cell:
		// the call's operands from the function on, nothing run.
		args := b.f.refsOf(site.Argc + 1)
		for i := range args {
			args[i] = b.read(sp-site.Argc-1+i, blk)
		}
		call := gd.guard(OpCall, Tagged, ir.HostExit, args...)
		b.f.cache(call).Calls = b.f.oneSite(CallSite{Callee: site.Callee, Argc: site.Argc, ThisSlot: -1, Pool: site.Pool,
			ProtoIndex: site.ProtoIndex, ProtoKey: site.ProtoKey, ProtoShape: site.ProtoShape, Receiver: true})
		call.Index = fr.keep
		cell := b.f.newValue(blk, OpCallCell, Source, call)
		fr.receiver = b.f.newValue(blk, OpKept, Tagged, cell, call)
		fr.receiver.Shadow = cell
	}
	undefined := b.f.newValue(blk, OpConst, Tagged)
	undefined.Const = ir.Value{Kind: ir.Undefined}
	fr.init = b.f.refsOf(fr.p.Locals + fr.p.StackSize)
	for s := range fr.init {
		fr.init[s] = undefined
	}
	fr.args, fr.argSlot = b.f.refsOf(site.Argc), sp-site.Argc
	for i := range fr.args {
		fr.args[i] = b.read(sp-site.Argc+i, blk)
	}
	for i := 0; i < site.Params && i < site.Argc; i++ {
		fr.init[i] = fr.args[i]
	}
	switch {
	case site.ThisSlot >= 0 && site.Construct:
		fr.init[site.ThisSlot] = fr.receiver
	case site.ThisSlot >= 0 && site.LexThis:
		// An arrow the root makes: the root's own this, not a receiver.
		fr.init[site.ThisSlot] = b.read(b.root.base+site.LexThisSlot, blk)
	case site.ThisSlot >= 0 && site.ThisCell != 0 && !site.Method:
		// A plain call's: the global object or undefined (ThisCell).
		cell := b.f.newValue(blk, OpConstCell, Source)
		cell.Const = ir.Value{Bits: uint64(site.ThisCell)}
		this := b.f.newValue(blk, OpLoadCell, Tagged, cell)
		this.Shadow = cell
		fr.init[site.ThisSlot] = this
	case site.ThisSlot >= 0:
		fr.init[site.ThisSlot] = b.read(sp-site.Argc-2, blk)
	}
}

// returned makes v the result of the call of the frame being translated, an
// inlined callee's, in blk.
func (b *builder) returned(blk *Block, v *Value) {
	if b.cur.result < 0 {
		return
	}
	b.assign(b.cur.result, blk, v)
	if b.cur.parent == b.root && b.root.p.IsCaptured(b.cur.result) {
		// Register code's call whose result is a register a closure
		// captures, which its cell holds: stored there too, as a call's own
		// result is (assign), its exit the call's state -- no cell's write
		// leaves native code.
		b.storeCapturedAt(blk, b.cur.result, v, b.cur.call)
	}
}

// constructed is returned of an inlined construction whose callee returns v:
// the result is v where it is an object, a function or a proxy
// included, and the receiver otherwise. Which it is is told as the code
// runs (OpTypeIs of ir.TypeReceiver), each answer's result made on a branch
// of its own, but where the build knows: v is the receiver itself, as a
// class's constructor's is, or a primitive, undefined where the callee
// returns nothing (kindOf), or a phi of such; or v is another object made by
// an inlined construction. The question never exits: its state is the call's.
func (b *builder) constructed(blk *Block, v *Value) {
	receiver := b.cur.receiver
	gives := func(v *Value) bool {
		k := kindOfOne(v)
		return v == receiver || k != knownUnknown && k != knownObject
	}
	known := gives(v)
	if v.Op == OpPhi && len(v.Args) != 0 {
		known = !slices.ContainsFunc(v.Args, func(a *Value) bool { return !gives(a) })
	}
	switch {
	case known:
		b.returned(blk, receiver)
		return
	case kindOf(v) == knownObject:
		b.returned(blk, v)
		return
	}
	is := b.f.newValue(blk, OpTypeIs, Bool, v)
	is.Index, is.Aux, is.State = ir.TypeReceiver, int(ir.HostExit), b.cur.call
	is.State.addUse()
	object, other, _ := b.split(blk, is, true)
	b.returned(object, v)
	b.returned(other, receiver)
}

// inlineWindowCall is inlineCall of register code's call at pc of a
// register callee (InlineSite's Window): the function, the call's window's
// register 0, checked to be the callee, as a native call's is; a method
// call's receiver, register 1, checked to be an object where the callee
// would coerce it; room past the frame for the callee's, which an exit
// inside it writes there; a construction's receiver from its pool, kept in
// a cell; and the callee's start given its window -- the function, the
// receiver, the arguments, past which undefined.
func (b *builder) inlineWindowCall(blk *Block, pc int, fr *frame, gd *guarder, state func() *FrameState) {
	site, in := fr.site, b.p.Code[pc]
	a := b.cur.base + in.Left.Slot
	fn := b.read(a, blk)
	if site.Forward {
		b.windowForwardCall(blk, a, fn, fr, gd, state)
		return
	}
	if fr.poly != nil {
		// Each callee's frame made ready here, its function checked
		// against theirs in turn (planInlined, fillDispatch): the first's
		// here, the call's block's branch.
		fr.object = gd.guard(OpObjectOf, Ptr, ir.HostExit, fn)
		for _, x := range fr.poly {
			b.windowCallee(blk, x, gd, state, a, fn)
		}
		if fr.tailDeep {
			// In tail position: the checks where the stack is shallow,
			// else the call made natively, the caller's frame left out
			// (planInlined), the first check in a block of its own.
			shallow := b.f.newValue(blk, OpTailShallow, Bool)
			shallow.Index = b.cur.depth
			blk.Control = shallow
			return
		}
		blk.Control = b.calleeIs(blk, fr.object, &site)
		return
	}
	if site.Callee != 0 {
		object := gd.guard(OpObjectOf, Ptr, ir.HostExit, fn)
		same := gd.guard(OpSameObject, None, ir.HostExit, object)
		same.Const = ir.Value{Bits: uint64(site.Callee)}
	} else if site.ByCode != 0 {
		// A function made anew, checked by its code (InlineSite's
		// ByCode): any closure of it, its captured bindings read from it.
		object := gd.guard(OpObjectOf, Ptr, ir.HostExit, fn)
		same := gd.guard(OpSameCode, None, ir.HostExit, object)
		b.f.cache(same).Calls = b.f.oneSite(site.codeCheck())
	} else if fr.given {
		// What the call calls, which the build checks is the closure it
		// was found to (unmadeAlone); a closure the root makes and calls
		// (calledSite) is that closure, which no check needs.
		fr.callee = fn
	}
	b.windowCallee(blk, fr, gd, state, a, fn)
	if fr.tailDeep {
		// In tail position: the callee's frame where the stack is
		// shallow, else the call made natively, the caller's frame left
		// out (planInlined).
		shallow := b.f.newValue(blk, OpTailShallow, Bool)
		shallow.Index = b.cur.depth
		blk.Control = shallow
	}
}

// upvalueCell is the cell of the captured binding k of the inlined
// callee being translated (OpUpvalueCell): of the function that is
// its site's Upvalues (Aux 2), or, for one checked by its code
// (InlineSite's ByCode), of the function its call calls (Aux 3), its
// frame's register 0 -- no other value of the callee's is there -- found
// again at each binding's read, as Aux 2's cell is: no address of a
// closure's crosses an exit.
func (b *builder) upvalueCell(blk *Block, gd *guarder, k int) *Value {
	site := b.cur.site
	if site.ByCode == 0 {
		cell := b.f.newValue(blk, OpUpvalueCell, Source)
		cell.Index, cell.Aux, cell.Const = k, 2, ir.Value{Bits: uint64(site.Upvalues)}
		return cell
	}
	object := gd.guard(OpObjectOf, Ptr, ir.HostExit, b.read(b.cur.base, blk))
	cell := b.f.newValue(blk, OpUpvalueCell, Source, object)
	cell.Index, cell.Aux = k, 3
	return cell
}

// windowCallee makes fr, a register callee inlined at a call whose window
// is at slot a, its function fn, ready in blk, once its function is
// checked (inlineWindowCall): its receiver, its room, the call's state,
// a construction's receiver, and its slots' first values (frame's init).
func (b *builder) windowCallee(blk *Block, fr *frame, gd *guarder, state func() *FrameState, a int, fn *Value) {
	site := fr.site
	var this *Value
	if site.Method {
		this = b.read(a+1, blk)
		if site.Coerce {
			// A receiver that is not an object is coerced, which Go does.
			gd.guard(OpObjectOf, Ptr, ir.HostExit, this)
		}
	}
	room := gd.guard(OpFrameRoom, None, ir.HostExit)
	room.Index = fr.end() - b.root.p.Locals
	room.Const = ir.Value{Bits: uint64(fr.depth)}
	fr.call = state()
	if site.Construct {
		// The receiver, from the pool, as a construction's, kept in a cell:
		// the call's function and arguments its operands, nothing run.
		var argsBuf [8]*Value
		args := argsBuf[:0]
		if site.Argc+1 > len(argsBuf) {
			args = make([]*Value, 0, site.Argc+1)
		}
		args = append(args, fn)
		for i := range site.Argc {
			args = append(args, b.read(a+2+i, blk))
		}
		call := gd.guard(OpCall, Tagged, ir.HostExit, args...)
		b.f.cache(call).Calls = b.f.oneSite(CallSite{Callee: site.Callee, Argc: site.Argc, ThisSlot: -1, Pool: site.Pool,
			ProtoIndex: site.ProtoIndex, ProtoKey: site.ProtoKey, ProtoShape: site.ProtoShape, Receiver: true})
		call.Index = fr.keep
		cell := b.f.newValue(blk, OpCallCell, Source, call)
		fr.receiver = b.f.newValue(blk, OpKept, Tagged, cell, call)
		fr.receiver.Shadow = cell
		this = fr.receiver
	}
	undefined := b.f.newValue(blk, OpConst, Tagged)
	undefined.Const = ir.Value{Kind: ir.Undefined}
	fr.init = b.f.refsOf(fr.p.Locals + fr.p.StackSize)
	for s := range fr.init {
		fr.init[s] = undefined
	}
	fr.init[0] = fn
	switch {
	case this != nil:
		fr.init[1] = this
	case site.LexThis:
		// An arrow the root makes: the root's own this, not a receiver.
		fr.init[1] = b.read(b.root.base+site.LexThisSlot, blk)
	case site.ThisCell != 0:
		// A plain call's: the global object or undefined (ThisCell).
		cell := b.f.newValue(blk, OpConstCell, Source)
		cell.Const = ir.Value{Bits: uint64(site.ThisCell)}
		v := b.f.newValue(blk, OpLoadCell, Tagged, cell)
		v.Shadow = cell
		fr.init[1] = v
	}
	fr.args, fr.argSlot = b.f.refsOf(site.Argc), a+2
	for i := range fr.args {
		fr.args[i] = b.read(a+2+i, blk)
		if 2+i < site.Params && 2+i < len(fr.init) {
			fr.init[2+i] = fr.args[i]
		}
	}
}

// windowForwardCall is inlineWindowCall of apply_args, f.apply(x,
// arguments), in a register callee inlined with its call's arguments
// (InlineSite's Forward and Arguments): f, its window's register 0 at a,
// checked to be the callee, and apply, register 1, the realm's own; x,
// register 2, the callee's
// receiver, checked to be an object where the callee would coerce it;
// and the callee's window its function, x and the arguments the frame
// forwarding them was given, as V8 eliminates the arguments object.
func (b *builder) windowForwardCall(blk *Block, a int, fn *Value, fr *frame, gd *guarder, state func() *FrameState) {
	site := fr.site
	object := gd.guard(OpObjectOf, Ptr, ir.HostExit, fn)
	same := gd.guard(OpSameObject, None, ir.HostExit, object)
	same.Const = ir.Value{Bits: uint64(site.Callee)}
	apply := gd.guard(OpObjectOf, Ptr, ir.HostExit, b.read(a+1, blk))
	same = gd.guard(OpSameObject, None, ir.HostExit, apply)
	same.Const = ir.Value{Bits: uint64(site.Apply)}
	this := b.read(a+2, blk)
	if site.Coerce {
		// A receiver that is not an object is coerced, which Go does.
		gd.guard(OpObjectOf, Ptr, ir.HostExit, this)
	}
	room := gd.guard(OpFrameRoom, None, ir.HostExit)
	room.Index = fr.end() - b.root.p.Locals
	room.Const = ir.Value{Bits: uint64(fr.depth)}
	fr.call = state()
	undefined := b.f.newValue(blk, OpConst, Tagged)
	undefined.Const = ir.Value{Kind: ir.Undefined}
	fr.init = b.f.refsOf(fr.p.Locals + fr.p.StackSize)
	for s := range fr.init {
		fr.init[s] = undefined
	}
	fr.init[0], fr.init[1] = fn, this
	fr.args, fr.argSlot = b.cur.args, b.cur.argSlot
	for i, v := range fr.args {
		if 2+i < site.Params && 2+i < len(fr.init) {
			fr.init[2+i] = v
		}
	}
}

// maxArgumentSelect is the most arguments of an inlined call that
// argumentSelect picks among by a chain of compares of the key: past it a
// read of a key no constant leaves native code, as one past the count
// does.
const maxArgumentSelect = 8

// argumentSelect makes arguments[key] of an inlined call (InlineSite's
// ReadsArguments), in, a key not a constant: its argument of that index,
// the key checked to be a number, an integer below the call's count of
// them, as V8's code reads the elements of an inlined frame's arguments
// object, which escape analysis replaced by the call's values -- anything
// else leaves native code, as a constant past the count does, Go reading
// it in the callee's frame. The argument is
// picked by compares of the key with each index but the last's, each
// assigning its argument on a block of its own, the last's the value
// otherwise: EarleyBoyer's sc_list reads its arguments so, `var a =
// arguments; ... a[i]`, which had left native code in each call inlined.
// What aliases a parameter is never read so: a sloppy callee's arguments
// object of parameters is not inlined as one that reads it.
func (b *builder) argumentSelect(blk *Block, in ir.Instruction, key *Value, gd *guarder) {
	f := b.f
	args := b.cur.args
	n := len(args)
	constF := func(x float64) *Value {
		c := f.newValue(blk, OpConstF64, Float64)
		c.Const = ir.Float(x)
		return c
	}
	k := gd.guard(OpUnboxF64, Float64, ir.GuardExit, key)
	check := func(c *Value) { gd.guard(OpCheckTrue, None, ir.GuardExit, f.newValue(blk, OpBoxBool, Tagged, c)) }
	whole := f.newValue(blk, OpCmpF64, Bool, k, f.newValue(blk, OpTruncF64, Float64, k))
	whole.Aux = int(ir.Eq)
	check(whole)
	lo := f.newValue(blk, OpCmpF64, Bool, k, constF(0))
	lo.Aux = int(ir.Ge)
	check(lo)
	hi := f.newValue(blk, OpCmpF64, Bool, k, constF(float64(n)))
	hi.Aux = int(ir.Lt)
	check(hi)
	b.assign(in.Dest, blk, args[n-1])
	for j := range n - 1 {
		is := f.newValue(blk, OpCmpF64, Bool, k, constF(float64(j)))
		is.Aux = int(ir.Eq)
		yes, cont := b.splitOn(blk, is)
		b.assign(in.Dest, yes, args[j])
		blk = cont
	}
}

// constIndex is v as an array index, if it is a constant one: a number that
// is a non-negative integer, as a key that names an element.
func constIndex(v *Value) (int, bool) {
	var x float64
	switch {
	case v.Op == OpConstF64:
		x = math.Float64frombits(v.Const.Bits)
	case v.Op == OpConst && v.Const.Kind == ir.Number:
		x = math.Float64frombits(v.Const.Bits)
	case v.Op == OpBoxF64 && len(v.Args) == 1 && v.Args[0].Op == OpConstF64:
		x = math.Float64frombits(v.Args[0].Const.Bits)
	default:
		return 0, false
	}
	if x < 0 || x >= 1<<31 || x != math.Trunc(x) {
		return 0, false
	}
	return int(x), true
}

// GoFeedback is Feedback whose VM answers calls of Go from native code
// (CallSite's Go): a builder given one makes them.
type GoFeedback interface {
	GoCalls() bool
}

// WalkedCloseFeedback is Feedback whose VM says where native code finds
// the validity cell (abi's chain cells) that says, while it is valid, that
// closing an array walked in place runs nothing -- nothing up the array
// iterator's chain has a return method: the address of a word holding the
// cell's, or nil, the cell's first byte its valid flag. OpIterClosed
// closes such an array where it is valid, as V8's load of a property
// nothing has is kept by its chain's validity cell, and leaves any other
// for Go.
type WalkedCloseFeedback interface {
	WalkedCloseCell() uintptr
}

// goCalls reports whether the code may call Go (GoFeedback).
func (b *builder) goCalls() bool {
	if b.fbc.done&fbcGoCalls == 0 {
		f, ok := b.fb.(GoFeedback)
		b.fbc.goCallsVal = ok && f.GoCalls()
		b.fbc.done |= fbcGoCalls
	}
	return b.fbc.goCallsVal
}

// goAdd makes in, an addition, by a call of Go from native code (GoAdd),
// as V8's code calls its StringAdd builtin: what Go refuses leaves for Go to
// make after an exit.
func (b *builder) goAdd(blk *Block, in ir.Instruction, operand func(ir.Operand) *Value, gd *guarder) {
	release, old := b.bigRelease(blk, b.herePC, in)
	args := []*Value{operand(in.Left), operand(in.Right)}
	if old == nil && b.emptyAdd(blk, in, args) {
		return
	}
	var numbers uint16
	if old != nil {
		args = append(args, old)
	} else {
		numbers = addNumbers(args, in.Owned, in.Prefix)
	}
	call := gd.guard(OpCall, Tagged, ir.HostExit, args...)
	fb := b.bigFeedback()
	big := fb != nil && b.cur == b.root && fb.BigInt(b.herePC)
	b.f.cache(call).Calls, call.Index = b.f.oneSite(CallSite{Go: GoAdd, ThisSlot: -1, Release: release, Big: big, Owned: in.Owned, Prefix: in.Prefix, Numbers: numbers}), b.f.Keeps
	b.f.Keeps++
	cell := b.f.newValue(blk, OpCallCell, Source, call)
	r := b.f.newValue(blk, OpKept, Tagged, cell, call)
	r.Shadow = cell
	b.assign(in.Dest, blk, r)
}

// emptyAdd makes in, "" + x or x + "", an addition Go makes (GoAdd) one
// operand of which, args', is the empty string's constant, and reports
// whether it did: x itself where it is a string, told by its word, as
// V8's StringAdd of the empty string is the other operand, and Go's
// addition on a branch of its own where it is anything else -- a number
// it converts, a value it refuses -- native code going on after either.
// "" + x is how scripts convert to a string, and had been a call of Go
// for every string: an HTML escaper's of its input, the string it
// mostly is, 11% of its time.
func (b *builder) emptyAdd(blk *Block, in ir.Instruction, args []*Value) bool {
	var x *Value
	switch {
	case emptyStringConst(args[0]):
		x = args[1]
	case emptyStringConst(args[1]):
		x = args[0]
	default:
		return false
	}
	// A boxed arithmetic result always takes the conversion call.
	if x.Op == OpBoxF64 {
		return false
	}
	f := b.f
	st := b.state(blk, b.herePC)
	is := f.newValue(blk, OpTypeIs, Bool, x)
	is.Index, is.Aux, is.State = int(ir.TypeString), int(ir.HostExit), st
	st.addUse()
	yes, other, _ := b.split(blk, is, true)
	b.assign(in.Dest, yes, x)
	call := f.newValue(other, OpCall, Tagged, args...)
	f.cache(call).Calls = f.oneSite(CallSite{Go: GoAdd, ThisSlot: -1, Numbers: addNumbers(args, false, false)})
	call.Aux, call.State, call.Index = int(ir.HostExit), st, f.Keeps
	f.Keeps++
	st.addUse()
	cell := f.newValue(other, OpCallCell, Source, call)
	r := f.newValue(other, OpKept, Tagged, cell, call)
	r.Shadow = cell
	b.assign(in.Dest, other, r)
	return true
}

// emptyStringConst reports whether v is the empty string's constant: a
// load of a string constant's cell whose string is known to be empty
// (ConstString).
func emptyStringConst(v *Value) bool {
	s, ok := stringConst(v)
	return ok && s == ""
}

// stringConst is the string of v where v is a string's constant: a load
// of a string constant's cell whose string is known (ConstString).
func stringConst(v *Value) (string, bool) {
	if v == nil || v.Op != OpLoadCell || len(v.Args) != 1 {
		return "", false
	}
	return v.Args[0].ConstString()
}

// addNumbers is CallSite's Numbers of a + of args, a call of Go (GoAdd):
// the operand of a binding's builder's append (owned, not prefix), whose
// string it appends where it is a number -- no string's constant; any
// other sum's both, native code's StringAdd where they are short strings or
// a string and an int32; the operand added to the empty
// string's constant, whose string the sum is; none otherwise -- a string
// and a number's other sums Go makes, writing the digits into the sum.
func addNumbers(args []*Value, owned, prefix bool) uint16 {
	switch {
	case len(args) != 2:
	case owned:
		if _, ok := stringConst(args[1]); !prefix && !ok {
			return 1 << 1
		}
	case emptyStringConst(args[1]):
		return 1 << 0
	case emptyStringConst(args[0]):
		return 1 << 1
	case !prefix:
		// Any other sum: a short string native code makes (mir's
		// stringAddCall), both operands strings or one an int32.
		return 1<<0 | 1<<1
	}
	return 0
}

// goCompare is in, a relational comparison whose guard has failed, by a
// call of Go from native code (GoCompare): its result, a boolean.
func (b *builder) goCompare(blk *Block, in ir.Instruction, x, y *Value, gd *guarder) *Value {
	call := gd.guard(OpCall, Tagged, ir.HostExit, x, y)
	b.f.cache(call).Calls, call.Index = b.f.oneSite(CallSite{Go: GoCompare, Argc: int(in.Operator), ThisSlot: -1}), b.f.Keeps
	b.f.Keeps++
	cell := b.f.newValue(blk, OpCallCell, Source, call)
	r := b.f.newValue(blk, OpKept, Tagged, cell, call)
	r.Shadow = cell
	return r
}

// numbersFirst ends blk where the operands x and y of an operator, at a
// site that met other values, are two numbers -- num, a NaN among them too
// -- and where one is not, other, both of which go to cont, so that a site
// that met another value once is no slower for the numbers after it. Each
// operand that is no constant is tested, x first: other takes the first
// that is no number. st is the instruction's state. It makes nothing, cont
// nil, where an operand is a constant that is no number.
func (b *builder) numbersFirst(blk *Block, x, y *Value, st *FrameState) (num, other, cont *Block) {
	f := b.f
	test := func(at *Block, v *Value) *Value {
		is := f.newValue(at, OpTypeIs, Bool, v)
		is.Index, is.Aux, is.State = int(ir.TypeNumber), int(ir.HostExit), st
		st.addUse()
		return is
	}
	for _, v := range [...]*Value{x, y} {
		if v.Op == OpConst && v.Const.Kind != ir.Number {
			return nil, nil, nil
		}
	}
	if x.Op == OpConst {
		x, y = y, x
	}
	if y.Op == OpConst || x == y {
		return b.split(blk, test(blk, x), true)
	}
	// blk goes to second, y's test, or to other, which second goes to as
	// well: no call is made twice.
	second := b.blockAfter(blk)
	num, other, cont = b.blockAfter(blk), b.blockAfter(blk), b.blockAfter(blk)
	made := []*Block{second, num, other, cont}
	b.placeAfter(blk, made, cont)
	is := test(blk, x)
	blk.Kind, blk.Control, blk.State, blk.ExitKind = BlockIf, is, nil, 0
	is.Uses++
	blk.Succs = f.blocksOf(second, other)
	second.Preds, second.Backedge = f.blocksOf(blk), f.bools(1)
	b.seal(second)
	is = test(second, y)
	second.Kind, second.Control = BlockIf, is
	is.Uses++
	second.Succs = f.blocksOf(num, other)
	num.Kind, num.Succs, num.Preds, num.Backedge = BlockPlain, f.blocksOf(cont), f.blocksOf(second), f.bools(1)
	other.Kind, other.Succs, other.Preds, other.Backedge = BlockPlain, f.blocksOf(cont), f.blocksOf(blk, second), f.bools(2)
	cont.Preds, cont.Backedge = f.blocksOf(num, other), f.bools(2)
	for _, m := range made[1:] {
		b.seal(m)
	}
	if b.splits == nil {
		b.splits = b.splitsBuf[:0]
	}
	b.splits = append(b.splits, made...)
	b.next = cont
	return num, other, cont
}

// numberOf is the number v is known to be in blk, where numbersFirst found
// it one or it is a constant.
func (b *builder) numberOf(blk *Block, v *Value) *Value {
	if v.Op == OpConst {
		c := b.f.newValue(blk, OpConstF64, Float64)
		c.Const = v.Const
		return c
	}
	return b.f.newValue(blk, OpNumberF64, Float64, v)
}

// compared is a comparison's answer, a boxed boolean, of x and y at a site
// that met other values: of two numbers natively (numbersFirst), and as call
// makes it of anything else, in the block it is given (goCompare,
// wholeEqual), the instruction's code going on past both in the block it
// returns. A branch on it tests each answer where it is made
// (threadBooleans).
func (b *builder) compared(blk *Block, in ir.Instruction, x, y *Value, gd *guarder, call func(blk *Block) *Value) (*Block, *Value) {
	num, other, cont := b.numbersFirst(blk, x, y, gd.state())
	if cont == nil {
		return blk, call(blk)
	}
	c := b.f.newValue(num, OpCmpF64, Bool, b.numberOf(num, x), b.numberOf(num, y))
	c.Aux = int(in.Operator)
	gd.blk = other
	d := call(other)
	gd.blk, b.next = cont, cont
	return cont, b.f.newValue(cont, OpPhi, Tagged, b.f.newValue(num, OpBoxBool, Tagged, c), d)
}

// goArithAt reports whether in, the operator at pc of the frame being
// built -- the root's, or a callee's inlined, whose own feedback the
// builder asks -- met BigInts (BigIntFeedback) and is generic, or has no
// native form for BigInts held in their values (bigNative): Go makes it
// from native code (GoArith), which gives back no block of an inlined
// callee's (bigRelease). In a pure body, whose sites the interpreter never
// marks, an operand native code has unboxed already, a BigInt typed
// array's element, is a BigInt whatever the site met, as for bigNative:
// map's (x) => x * 2n over a BigInt64Array, inlined in map's loop, had
// left native code at its first product past the int64 range at every
// call once its speculation failed, as V8's code calls its BigInt
// multiply once its feedback is no BigInt64's. A generic addition is
// GoAdd's, a comparison GoCompare's.
func (b *builder) goArithAt(pc int, in ir.Instruction, operand func(ir.Operand) *Value) bool {
	switch op := in.Operator; op {
	case ir.Sub, ir.Mul:
		if !b.generic(pc) {
			return false
		}
	case ir.Div, ir.Mod, ir.Pow, ir.BitAnd, ir.BitOr, ir.BitXor, ir.Shl, ir.Shr:
	default:
		return false
	}
	fb := b.bigIntFB()
	if fb == nil || !b.goCalls() {
		return false
	}
	return fb.BigInt(pc) || b.pureBody() && in.Left.Slot >= 0 && in.Right.Slot >= 0 &&
		(boxedBig(operand(in.Left)) != nil || boxedBig(operand(in.Right)) != nil)
}

// goArith makes in, at a site goArithAt names, by a call of Go from native
// code (GoArith), as goCompare makes a comparison.
func (b *builder) goArith(blk *Block, in ir.Instruction, operand func(ir.Operand) *Value, gd *guarder) *Value {
	release, old := b.bigRelease(blk, b.herePC, in)
	args := []*Value{operand(in.Left), operand(in.Right)}
	if old != nil {
		args = append(args, old)
	}
	call := gd.guard(OpCall, Tagged, ir.HostExit, args...)
	big := in.Operator == ir.Add || in.Operator == ir.Sub || in.Operator == ir.Mul || in.Operator == ir.Div || in.Operator == ir.Mod
	b.f.cache(call).Calls, call.Index = b.f.oneSite(CallSite{Go: GoArith, Argc: int(in.Operator), ThisSlot: -1, Release: release, Big: big}), b.f.Keeps
	b.f.Keeps++
	cell := b.f.newValue(blk, OpCallCell, Source, call)
	r := b.f.newValue(blk, OpKept, Tagged, cell, call)
	r.Shadow = cell
	return r
}

// goHas makes in, the in operator, by a call of Go from native code
// (GoHas), as goIndex makes an element's read: its result, a boolean.
// private is its CallSite's Argc: 0, HasPrivate or HasPrivateTold.
func (b *builder) goHas(blk *Block, in ir.Instruction, private int, operand func(ir.Operand) *Value, gd *guarder) {
	call := gd.guard(OpCall, Tagged, ir.HostExit, operand(in.Left), operand(in.Right))
	b.f.cache(call).Calls, call.Index = b.f.oneSite(CallSite{Go: GoHas, Argc: private, ThisSlot: -1}), b.f.Keeps
	b.f.Keeps++
	cell := b.f.newValue(blk, OpCallCell, Source, call)
	r := b.f.newValue(blk, OpKept, Tagged, cell, call)
	r.Shadow = cell
	b.assign(in.Dest, blk, r)
}

// privateIn makes in, #x in o (ir.HasProperty's Private): true where o is
// of a shape the site met with the member -- of what kind the member is
// does not matter, and its value is not read -- and otherwise, on a branch
// of its own (split), Go's answer, called from native code (GoHas with
// HasPrivate), which goes on after either. The shapes are of the key one
// evaluation of the class minted: an object of one of them asked for
// another evaluation's member leaves for Go, which has the code compiled
// again to call Go for each (Generic; the VM's jitRegPrivateSeen). A right
// operand that is no object leaves too, and throws. A site that has met no
// object with the member, or none native code is compiled for, calls Go
// for each.
func (b *builder) privateIn(blk *Block, pc int, in ir.Instruction, operand func(ir.Operand) *Value, gd *guarder) {
	f := b.f
	site, ok := b.property(pc)
	generic, teaches := ok && b.fb.Generic(pc), HasPrivate
	if site.Megamorphic || generic {
		teaches = HasPrivateTold
	}
	if !ok || generic || site.Shape == 0 {
		b.goHas(blk, in, teaches, operand, gd)
		return
	}
	key, right := operand(in.Left), operand(in.Right)
	object := gd.guard(OpObjectOf, Ptr, ir.HostExit, right)
	cell := gd.guard(OpPropCell, Source, ir.HostExit, object)
	cell.Const, cell.Index, cell.Key = ir.Value{Bits: uint64(site.Shape)}, int(site.Index), site.Key
	f.setProperty(cell, nil, site.Cases, nil, nil)
	f.cache(cell).Try = true
	st := cell.State
	none := f.newValue(blk, OpCellNone, Bool, cell)
	miss, hit, _ := b.split(blk, none, true)
	same := f.newValue(hit, OpSameSymbol, None, key)
	same.Const, same.Aux, same.State = ir.Value{Bits: uint64(site.Private)}, int(ir.HostExit), st
	st.addUse()
	yes := f.newValue(hit, OpConst, Tagged)
	yes.Const = ir.Bool(true)
	b.assign(in.Dest, hit, yes)
	call := f.newValue(miss, OpCall, Tagged, key, right)
	call.Aux, call.State = int(ir.HostExit), st
	st.addUse()
	f.cache(call).Calls, call.Index = f.oneSite(CallSite{Go: GoHas, Argc: teaches, ThisSlot: -1}), f.Keeps
	f.Keeps++
	kept := f.newValue(miss, OpCallCell, Source, call)
	r := f.newValue(miss, OpKept, Tagged, kept, call)
	r.Shadow = kept
	b.assign(in.Dest, miss, r)
}

// capturesLocals reports whether a closure's Captures name a captured local
// of its maker's, a cell of the code's own (index<<1|1).
func capturesLocals(caps []int32) bool {
	for _, x := range caps {
		if x&1 != 0 {
			return true
		}
	}
	return false
}

// goDelete makes in, the delete operator, by a call of Go from native code
// (GoDelete, or GoDeleteStrict in strict code), as goHas makes in: its
// result, a boolean.
func (b *builder) goDelete(blk *Block, in ir.Instruction, operand func(ir.Operand) *Value, gd *guarder) {
	call := gd.guard(OpCall, Tagged, ir.HostExit, operand(in.Left), operand(in.Right))
	op := GoDelete
	if in.Strict {
		op = GoDeleteStrict
	}
	b.f.cache(call).Calls, call.Index = b.f.oneSite(CallSite{Go: op, ThisSlot: -1}), b.f.Keeps
	b.f.Keeps++
	cell := b.f.newValue(blk, OpCallCell, Source, call)
	r := b.f.newValue(blk, OpKept, Tagged, cell, call)
	r.Shadow = cell
	b.assign(in.Dest, blk, r)
}

// relational reports whether op is <, <=, > or >=.
func relational(op ir.Operator) bool {
	return op == ir.Lt || op == ir.Le || op == ir.Gt || op == ir.Ge
}

// goIndex makes in, an element read as it is, by a call of Go from native
// code (GoIndex), as goAdd makes an addition.
func (b *builder) goIndex(blk *Block, in ir.Instruction, operand func(ir.Operand) *Value, gd *guarder) {
	call := gd.guard(OpCall, Tagged, ir.HostExit, operand(in.Left), operand(in.Right))
	b.f.cache(call).Calls, call.Index = b.f.oneSite(CallSite{Go: GoIndex, ThisSlot: -1}), b.f.Keeps
	b.f.Keeps++
	cell := b.f.newValue(blk, OpCallCell, Source, call)
	r := b.f.newValue(blk, OpKept, Tagged, cell, call)
	r.Shadow = cell
	b.assign(in.Dest, blk, r)
}

// MapStepFeedback is Feedback that knows the realm's Map and Set
// iterators' next functions, whose cursors a loop's step walks natively
// (CallSite's MapNexts).
type MapStepFeedback interface {
	MapNexts() [2]uintptr
}

// GenStep is a generator's function a loop's step has met (CallSite's
// Gens): the address of its bytecode, which the step checks the
// generator's closure runs, and of the environment and realm the closure
// must have, the caller's; and the addresses of the cell its code's
// generator entry is in, 0 while it has none, and of the count of its
// native calls, its link's, which the VM keeps alive.
type GenStep struct {
	Fn, Env, Realm uintptr
	Entry, Count   uintptr
}

// GenStepFeedback is Feedback that knows the generators a loop's step at
// pc has met (CallSite's Gens), and the realm's %GeneratorPrototype%.next,
// whose cursors native code resumes by a native call.
type GenStepFeedback interface {
	GenSteps(pc int) []GenStep
	GenNext() uintptr
}

// genSteps are the generators the step at pc resumes natively
// (GenStepFeedback), and the realm's generators' next; none for none.
func (b *builder) genSteps(pc int) ([]GenStep, uintptr) {
	f, ok := b.fb.(GenStepFeedback)
	if !ok || b.cur != b.root {
		return nil, 0
	}
	gens := f.GenSteps(pc)
	if len(gens) == 0 {
		return nil, 0
	}
	return gens, f.GenNext()
}

// mapNexts are the realm's Map and Set iterators' next functions
// (MapStepFeedback), or none.
func (b *builder) mapNexts() [2]uintptr {
	if f, ok := b.fb.(MapStepFeedback); ok {
		return f.MapNexts()
	}
	return [2]uintptr{}
}

// goKeyedWrite makes in, an element's write, by a call of Go from native
// code (GoKeyedWrite), as V8's code calls its generic keyed store: Go
// stores what storing runs nothing for, and refuses the rest, which leaves
// for Go to store after an exit, native code going on after it. Each such
// write had left native code: microbench's prop_create, obj[i] = i of an
// object's own index properties, at every store.
func (b *builder) goKeyedWrite(blk *Block, in ir.Instruction, operand func(ir.Operand) *Value, gd *guarder) {
	call := gd.guard(OpCall, Tagged, ir.HostExit, operand(in.Left), operand(in.Right), operand(in.Third))
	b.f.cache(call).Calls, call.Index = b.f.oneSite(CallSite{Go: GoKeyedWrite, ThisSlot: -1}), b.f.Keeps
	b.f.Keeps++
}

// iterStep makes in, a loop's step, by a call of Go from native code
// (GoCall, Step) -- an exit and an entry at every turn had cost a small
// loop's body four times over -- and ends blk with the branch on its answer: the uninitialized value,
// which no step yields, for a cursor done, any other its next value. What
// Go refuses leaves for Go to make after an exit.
func (b *builder) iterStep(blk *Block, pc int, in ir.Instruction, operand func(ir.Operand) *Value, gd *guarder) {
	// Where the loop goes on, read before a guard splits blk, which gives
	// its successors to the block it goes on in.
	var on *Block
	if b.p.Origin != nil && !in.When && len(blk.Succs) == 2 {
		on = blk.Succs[1]
	}
	if b.userStep(blk, pc, in, on, operand) {
		return
	}
	x := operand(in.Left)
	// A loop's step: its operand a cursor, which only the loop's start
	// writes (OpCursorOf), checked by a guard of its own, which Optimize
	// moves onto the edges into the loop (entryGuards), so that it checks
	// once, before the loop, rather than every step.
	cursor := !in.When && !in.Rest
	if cursor {
		gd.guard(OpCursorOf, None, ir.HostExit, x)
	}
	call := gd.guard(OpCall, Tagged, ir.HostExit, x)
	if in.Rest {
		// A rest element's: no step natively, which takes one value.
		b.f.cache(call).Calls, call.Index = b.f.oneSite(CallSite{Go: GoCall, Rest: true, ThisSlot: -1}), b.f.Keeps
		b.f.Keeps++
	} else {
		gens, next := b.genSteps(pc)
		b.f.cache(call).Calls, call.Index = b.f.oneSite(CallSite{Go: GoCall, Step: true, Cursor: cursor, Fill: in.When, ThisSlot: -1, MapNexts: b.mapNexts(),
			Gens: gens, GenNext: next}), b.f.Keeps
		b.f.Keeps++
	}
	cell := b.f.newValue(blk, OpCallCell, Source, call)
	r := b.f.newValue(blk, OpKept, Tagged, cell, call)
	r.Shadow = cell
	if on != nil {
		// Register code's: its register written where the loop goes on
		// alone, the block after the step (Succs[1]), which the step
		// alone reaches (hostOf); done, it keeps what it held.
		if b.stepOn == nil {
			b.stepOn = map[*Block]stepDef{}
		}
		b.stepOn[on] = stepDef{in.Dest, r}
	} else {
		b.assign(in.Dest, blk, r)
	}
	// The step runs the iterator's next, which may assign a captured
	// binding, as a native call's callee may.
	if b.hasCells() {
		b.reloadAfterCall(blk)
	}
	if in.When {
		// A destructuring's: its value, undefined once done.
		return
	}
	done := b.f.newValue(blk, OpConst, Tagged)
	done.Const = ir.Value{Kind: ir.Uninitialized}
	// Never left: the constant is no string (OpEqTagged).
	is := gd.guard(OpEqTagged, Bool, ir.HostExit, r, done)
	is.Index = 1
	blk.Control = is
	is.Uses++
}

// ResultLayout is the layout of an iterator's next's result, its own data
// properties: its shape, and the positions of its done and its value -- no
// value, -1, in the result of an iterator's end that says only that.
type ResultLayout struct {
	Shape           uintptr
	DoneAt, ValueAt int
}

// stepCalls are the native calls of register code's loop's step at pc,
// in, of its iterator's next (StepCallFeedback), and the site of its
// answer's call of Go (CallSite's StepResult), or none.
func (b *builder) stepCalls(pc int, in ir.Instruction) (calls []*CallSite, result *CallSite) {
	if b.fb == nil || b.p.Origin == nil || in.Rest || b.cur != b.root || !b.goCalls() {
		return nil, nil
	}
	sites := b.fb.NativeCalls(pc)
	for i := range sites {
		switch site := &sites[i]; {
		case site.Go == GoCall && site.StepResult:
			result = site
		case site.Go == 0 && site.Method && site.Argc == 0 && site.Window != 0 && site.Pool == 0 && !site.Super && !site.Forward && site.Via == 0:
			calls = append(calls, site)
		}
	}
	if len(calls) == 0 || result == nil {
		return nil, nil
	}
	return calls, result
}

// userStep makes in, register code's loop's or destructuring's step at pc,
// whose cursor steps
// an iterator of a next its feedback knows (stepCalls) -- an iterator
// written in script, such as a class's [Symbol.iterator] returns -- by a
// native call of the next, as any native call of a function is made,
// through its link, its code's where it has some, Go's otherwise; and its
// answer by the iterator protocol, natively for a result of the shape the
// feedback knows (CallSite's StepResult), by Go otherwise. A cursor of
// anything else -- an array, a Map, a generator, an iterator of another
// next, one done -- Go steps, on a branch of its own (split), as iterStep
// has it: OpCursorCell's cell is none there. Each step of an iterator
// written in script had been a call of Go, which called the next in the
// interpreter. It reports whether it made the step; on, where the loop
// goes on, is given the step's value (stepOn), and blk's end the branch
// on it as iterStep's.
func (b *builder) userStep(blk *Block, pc int, in ir.Instruction, on *Block, operand func(ir.Operand) *Value) bool {
	calls, result := b.stepCalls(pc, in)
	if calls == nil || on == nil && !in.When {
		return false
	}
	f := b.f
	if in.When {
		// The feedback's sites are read-only.
		fill := *result
		fill.Fill = true
		result = f.callSite(fill)
	}
	st := b.state(blk, pc)
	cursor := operand(in.Left)
	iterCell := f.newValue(blk, OpCursorCell, Source, cursor)
	if len(calls) == 1 && !calls[0].Generic {
		// 0 for a next checked by its code: any function of script's.
		iterCell.Const = ir.Value{Bits: uint64(calls[0].Callee)}
	}
	none := f.newValue(blk, OpCellNone, Bool, iterCell)
	gen, nat, cont := b.split(blk, none, true)
	keep := func() int {
		k := f.Keeps
		f.Keeps++
		return k
	}
	made := func(at *Block, args []*Value, sites []*CallSite) (*Value, *Value) {
		call := f.newValue(at, OpCall, Tagged, args...)
		f.cache(call).Calls = sites
		call.Aux, call.State, call.Index = int(ir.HostExit), st, keep()
		st.addUse()
		cell := f.newValue(at, OpCallCell, Source, call)
		r := f.newValue(at, OpKept, Tagged, cell, call)
		r.Shadow = cell
		return call, r
	}
	// Go's step, as iterStep makes it.
	gens, next := b.genSteps(pc)
	_, r0 := made(gen, []*Value{cursor}, f.oneSite(CallSite{Go: GoCall, Step: true, Fill: in.When, ThisSlot: -1, MapNexts: b.mapNexts(), Gens: gens, GenNext: next}))
	// The next called natively, on the iterator, of no argument: its
	// window made of the two, its result its answer, whose protocol the
	// call of Go after it makes but where native code does.
	iter := f.newValue(nat, OpLoadCell, Tagged, iterCell)
	iter.Shadow = iterCell
	nextCell := f.newValue(nat, OpCursorCell, Source, cursor)
	nextCell.Index = 1
	fn := f.newValue(nat, OpLoadCell, Tagged, nextCell)
	fn.Shadow = nextCell
	call, res := made(nat, []*Value{iter, fn}, calls)
	// It consumes none of the frame's registers: its window is no one's.
	call.IC.Consumed = 0
	_, r1 := made(nat, []*Value{cursor, res}, f.siteOf(result))
	if b.hasCells() {
		// The next, or a getter of its result's, may assign a captured
		// binding, as any callee may.
		b.reloadAfterCall(nat)
		b.reloadAfterCall(gen)
	}
	// Where both meet, the step's value: the loop's end's test of it, and
	// its register where the loop goes on (stepOn), as iterStep's.
	r := f.newValue(cont, OpPhi, Tagged, r0, r1)
	if in.When {
		// A destructuring's: its value, undefined once done.
		b.assign(in.Dest, cont, r)
		return true
	}
	if b.stepOn == nil {
		b.stepOn = map[*Block]stepDef{}
	}
	b.stepOn[on] = stepDef{in.Dest, r}
	done := f.newValue(cont, OpConst, Tagged)
	done.Const = ir.Value{Kind: ir.Uninitialized}
	// Never left: the constant is no string (OpEqTagged).
	is := f.newValue(cont, OpEqTagged, Bool, r, done)
	is.Aux, is.State, is.Index = int(ir.HostExit), st, 1
	st.addUse()
	cont.Control = is
	is.Uses++
	return true
}

// iterCalls are the native calls, at the root, of the method the
// protocol's instruction at pc calls -- a for...of's start its iterable's
// Symbol.iterator, a cursor's close its iterator's return -- as a loop's
// step's are of its iterator's next (stepCalls), or none.
func (b *builder) iterCalls(pc int) (calls []*CallSite) {
	if b.fb == nil || !b.wholeAt(pc) {
		return nil
	}
	sites := b.fb.NativeCalls(pc)
	for i := range sites {
		if site := &sites[i]; site.Go == 0 && site.Method && site.Argc == 0 && site.Window != 0 && site.Pool == 0 && !site.Super && !site.Forward && site.Via == 0 {
			calls = append(calls, site)
		}
	}
	return calls
}

// iterPart is a call of Go, or, of sites, of a function natively, a part
// of the protocol's instruction whose state is st makes in blk, of args,
// and its result.
func (b *builder) iterPart(blk *Block, st *FrameState, sites []*CallSite, args ...*Value) (call, kept *Value) {
	f := b.f
	call = f.newValue(blk, OpCall, Tagged, args...)
	f.cache(call).Calls = sites
	call.Aux, call.State, call.Index = int(ir.HostExit), st, f.Keeps
	f.Keeps++
	st.addUse()
	cell := f.newValue(blk, OpCallCell, Source, call)
	kept = f.newValue(blk, OpKept, Tagged, cell, call)
	kept.Shadow = cell
	return call, kept
}

// iterMethod splits blk on whether Go's part part (abi.IterMethod,
// abi.IterReturn) finds on x a method native code may call: other is where
// it finds none, for Go to make the instruction whole, nat where it does.
func (b *builder) iterMethod(blk *Block, st *FrameState, part uint8, x *Value) (other, nat, cont *Block, method *Value) {
	f := b.f
	_, method = b.iterPart(blk, st, f.oneSite(CallSite{Go: GoCall, Iter: part, Argc: 1, ThisSlot: -1}), x)
	no := f.newValue(blk, OpConst, Tagged)
	no.Const = ir.Value{Kind: ir.Uninitialized}
	// Never left: the constant is no string (OpEqTagged).
	is := f.newValue(blk, OpEqTagged, Bool, method, no)
	is.Aux, is.State, is.Index = int(ir.HostExit), st, 1
	st.addUse()
	other, nat, cont = b.split(blk, is, true)
	return other, nat, cont, method
}

// iterStart makes in, register code's for...of's or pattern's start at pc
// whose iterable's Symbol.iterator its feedback knows (iterCalls), by a
// native call of that method between two parts Go makes without a frame
// where they run nothing: the method's lookup (abi.IterMethod), and the
// cursor of the iterator it returned (abi.IterOpen). An iterable of
// anything else -- an array, a generator, a built-in, one whose method a
// getter gives -- Go starts on a branch of its own, as whole has it. Each
// such start had been one call of Go, the method called from it, which
// cost more than the interpreter's. It reports whether it made it.
func (b *builder) iterStart(blk *Block, pc int, in ir.Instruction) bool {
	if b.p.Code[pc].Extra != 1 || in.Dest < 0 {
		return false
	}
	calls := b.iterCalls(pc)
	if len(calls) == 0 {
		return false
	}
	f := b.f
	var start *CallSite
	sites := b.fb.NativeCalls(pc)
	if site := &sites[len(sites)-1]; site.ForOf && site.Argc == 1 {
		start = site
	} else {
		return false
	}
	reads, _, dest, _ := in.WholeOperands(b.p.Regs)
	st := b.state(blk, pc)
	x := b.read(reads[0], blk)
	other, nat, cont, method := b.iterMethod(blk, st, abi.IterMethod, x)
	_, r0 := b.iterPart(other, st, f.siteOf(start), x)
	call, it := b.iterPart(nat, st, calls, x, method)
	// It consumes none of the frame's registers: its window is no one's.
	call.IC.Consumed = 0
	_, r1 := b.iterPart(nat, st, f.oneSite(CallSite{Go: GoCall, Iter: abi.IterOpen, Argc: 1, ThisSlot: -1}), it)
	f.HostsLeft = append(f.HostsLeft, pc)
	if b.hasCells() {
		// The method may assign a captured binding.
		b.reloadAfterCall(other)
		b.reloadAfterCall(nat)
	}
	b.assign(dest, cont, f.newValue(cont, OpPhi, Tagged, r0, r1))
	return true
}

// iterClose makes in, register code's close at pc of a cursor whose
// iterator's return method its feedback knows (iterCalls), as iterStart
// makes a start: the method found (abi.IterReturn), called natively, and
// the protocol on its result (abi.IterReturned), which throws of one that
// is no object. Any other cursor Go closes, on a branch of its own. It
// reports whether it made it.
func (b *builder) iterClose(blk *Block, pc int, in ir.Instruction) bool {
	calls := b.iterCalls(pc)
	if len(calls) == 0 {
		return false
	}
	f := b.f
	st := b.state(blk, pc)
	cursor := b.read(in.Left.Slot, blk)
	other, nat, _, method := b.iterMethod(blk, st, abi.IterReturn, cursor)
	b.iterPart(other, st, f.oneSite(CallSite{Go: GoCall, Whole: true, Argc: 1, ThisSlot: -1}), cursor)
	// The cell is there: IterReturn answers a method of a cursor of an
	// iterator whose next is a script's function alone, as it asks.
	cell := f.newValue(nat, OpCursorCell, Source, cursor)
	iter := f.newValue(nat, OpLoadCell, Tagged, cell)
	iter.Shadow = cell
	call, res := b.iterPart(nat, st, calls, iter, method)
	call.IC.Consumed = 0
	b.iterPart(nat, st, f.oneSite(CallSite{Go: GoCall, Iter: abi.IterReturned, Argc: 2, ThisSlot: -1}), cursor, res)
	f.HostsLeft = append(f.HostsLeft, pc)
	if b.hasCells() {
		b.reloadAfterCall(other)
		b.reloadAfterCall(nat)
	}
	return true
}

// goFrame makes in, a closure or the end of a scope that closes what
// closures captured, by a call of Go from native code on the function's
// own frame (GoClosure, GoClose), as the interpreter makes them: the
// captured locals are where the frame has them, as native code assigns
// them there (storeCaptured). What Go refuses -- a frame it has none of,
// as a native callee's -- leaves for Go to make after an exit.
func (b *builder) goFrame(blk *Block, pc int, in ir.Instruction, gd *guarder) {
	call := gd.guard(OpCall, Tagged, ir.HostExit)
	site := b.f.callSite(CallSite{Go: GoClosure, Argc: int(in.Key), ThisSlot: -1})
	if in.Op == ir.CloseUpvalues {
		site.Go, site.Closes = GoClose, in.Extra
	}
	if in.Op == ir.Closure {
		if fb := b.closureFB(); fb != nil {
			// Natively, from its pool: what it captures of the code's locals
			// is in cells of their own, none open on the frame -- or it
			// captures none, only its maker's own captured bindings and an
			// arrow's this, as AWFY Havlak's findSet's arrow does, which Go had
			// made at every call, 414,000 a run.
			if cs, ok := fb.Closure(pc); ok && cs.Pool != 0 && (b.p.Cells || !capturesLocals(cs.Captures)) {
				site.Pool, site.Captures, site.LexThis, site.LexThisReg, site.LexThisAt = cs.Pool, cs.Captures, cs.LexThis, cs.LexThisReg, cs.LexThisAt
			}
		}
	}
	if in.Op == ir.CloseUpvalues && b.p.Cells {
		if fb := b.cellsFB(); fb != nil {
			// Natively, from the function's pool of cells, as Go made each
			// one: AWFY Havlak's findLoops, whose loop's body makes an arrow
			// capturing a const of its iteration, 565,000 a run.
			if pool, cells, ok := fb.CellsPool(); ok {
				site.Pool, site.Captures = pool, cells
			}
		}
	}
	b.f.cache(call).Calls, call.Index = b.f.siteOf(site), b.f.Keeps
	switch {
	case in.Op == ir.Closure:
		// The cell planning took for it (closureKeep).
		call.Index = b.closureKeep(pc)
	default:
		b.f.Keeps++
	}
	cell := b.f.newValue(blk, OpCallCell, Source, call)
	r := b.f.newValue(blk, OpKept, Tagged, cell, call)
	r.Shadow = cell
	if in.Op == ir.Closure {
		b.assign(in.Dest, blk, r)
	}
}

// goConcat makes in, a concat, by a call of Go from native code (GoConcat),
// its parts the call's operands: what Go refuses leaves for Go to make
// after an exit.
func (b *builder) goConcat(blk *Block, in ir.Instruction, operand func(ir.Operand) *Value, gd *guarder) {
	// A call's operands at a time (abi.MaxGoArgs), each call's string the
	// next one's first part, as the compiler joins a chain past its 32: a
	// concat of more had left native code at every turn -- a template's,
	// or a chain of a few calls and the strings between them. A part Go
	// refuses leaves for Go, which joins them all again from the operands,
	// none of them changed, the parts joined so far having run nothing.
	var r *Value
	var partsBuf [abi.MaxGoArgs]*Value
	for at := 0; at < in.Extra; {
		parts := partsBuf[:0]
		if r != nil {
			parts = append(parts, r)
		}
		for ; at < in.Extra && len(parts) < abi.MaxGoArgs; at++ {
			parts = append(parts, operand(ir.Slot(in.Dest+at)))
		}
		call := gd.guard(OpCall, Tagged, ir.HostExit, parts...)
		// A template's one part, which native code converts where it is
		// a number (CallSite's Numbers). A join's parts are Go's to
		// convert: it writes a number's digits into the join, a
		// string not made yet made of none.
		var numbers uint16
		if _, ok := stringConst(parts[0]); len(parts) == 1 && !ok {
			numbers = 1
		}
		b.f.cache(call).Calls, call.Index = b.f.oneSite(CallSite{Go: GoConcat, Argc: len(parts), ThisSlot: -1, Numbers: numbers}), b.f.Keeps
		b.f.Keeps++
		cell := b.f.newValue(blk, OpCallCell, Source, call)
		r = b.f.newValue(blk, OpKept, Tagged, cell, call)
		r.Shadow = cell
	}
	b.assign(in.Dest, blk, r)
}

// nativeHost reports whether native code makes the host operation at pc
// itself: an intrinsic call or instanceof the VM knows.
func (b *builder) nativeHost(pc int) bool {
	if in := &b.p.Code[pc]; (in.Frame || in.Whole && b.wholeAt(pc)) && b.cur == b.root && b.goCalls() {
		// Go's from native code (GoHost, whole): one whole does not make
		// ends its block, with nothing after it to read what it wrote.
		return true
	}
	if b.cur != b.root && b.wholeAt(pc) {
		// An operator's or a comparison's routine, called from an inlined
		// frame.
		return true
	}
	if b.awaitAt(pc) {
		// An await native code goes on past in place (await).
		return true
	}
	if _, ok := b.intrinsic(pc); ok {
		return true
	}
	if _, ok := b.instanceOf(pc); ok {
		return true
	}
	if _, ok := b.fromCharCode(pc); ok {
		return true
	}
	return b.charCode(pc)
}

// awaitAt reports whether the instruction at pc is an async function's
// await (ir.Instruction's Await) that native code goes on past in place
// where the interpreter would (await): in the function's own frame, where
// Go may be called from native code.
func (b *builder) awaitAt(pc int) bool {
	in := &b.p.Code[pc]
	return in.Op == ir.Host && in.Await && b.cur == b.root && b.goCalls() && in.Left.Slot >= 0 && in.Dest >= 0 &&
		pc+1 < len(b.p.Code) && reachable(b.p, pc+1)
}

// await makes in, an async function's await at pc (awaitAt), as the
// interpreter's await (the VM's regSuspend) makes it: where the frame is
// one its await's job resumed and no job is queued (OpAwaitReady), the
// job the await would queue would be the queue's next, which would resume
// the frame with what the value settled to at once, so the frame goes on
// in place with that -- the value itself where it is not an object, and,
// where it is, what Go finds it settled to (GoAwait), a fulfilled promise
// of the realm's constructor's value -- native code going on after it on
// either branch (split). Anything else leaves at the await's state, where
// Go suspends the frame, as the interpreter would. The interpreter's
// interrupt check there is its budget's; native code's loops poll at
// their back edges. Left to Go, each in-place await was a host exit that
// Go made in place: async_await's loop, an await at each turn, was judged
// slow for its exits and ran in the interpreter.
func (b *builder) await(blk *Block, pc int, in ir.Instruction) {
	f := b.f
	x := b.read(in.Left.Slot, blk)
	st := b.state(blk, pc)
	obj := f.newValue(blk, OpAwaitReady, Bool, x)
	obj.Aux, obj.State = int(ir.HostExit), st
	st.addUse()
	yes, no, _ := b.split(blk, obj, true)
	b.assign(in.Dest, no, x)
	call := f.newValue(yes, OpCall, Tagged, x)
	f.cache(call).Calls, call.Index = f.oneSite(CallSite{Go: GoAwait, ThisSlot: -1}), f.Keeps
	f.Keeps++
	call.Aux, call.State = int(ir.HostExit), st
	st.addUse()
	kept := f.newValue(yes, OpCallCell, Source, call)
	r := f.newValue(yes, OpKept, Tagged, kept, call)
	r.Shadow = kept
	b.assign(in.Dest, yes, r)
}

// fromCharCode is the address of String.fromCharCode if the method call of
// one argument at pc calls it (FromCharCodeFeedback), which fromCharCodeCall
// makes.
func (b *builder) fromCharCode(pc int) (uintptr, bool) {
	if b.fb == nil || b.p.Code[pc].Op != ir.Host || pc+1 >= len(b.p.Code) || !reachable(b.p, pc+1) {
		return 0, false
	}
	if _, ok := b.callSlotsOf(pc, 1, true); !ok {
		return 0, false
	}
	f, ok := b.fb.(FromCharCodeFeedback)
	if !ok {
		return 0, false
	}
	return f.FromCharCode(pc)
}

// fromCharCodeCall makes the call of String.fromCharCode at pc, at address
// fn: checked to call it, its argument an integer below 256, the result is
// the runtime's string of that code unit (OpCodeChar), in the call's result
// slot, with nothing made; anything else leaves for Go. In the function's
// own code, where the call has a keep cell for its result, a number that is
// another code -- a character past Latin-1, as a font's glyphs are -- Go
// makes from native code, as V8's code makes a string of any code unit
// (StringFromSingleCharCode): a call of Go of the leaf (GoLeaf) on a branch
// of its own (split), native code going on after either. Leaving there,
// PDF.js's Font.charToGlyph, whose characters are past 255, left native
// code at each call, the interpreter finishing the rest of each.
func (b *builder) fromCharCodeCall(blk *Block, pc int, fn uintptr, gd *guarder) {
	s, _ := b.callSlotsOf(pc, 1, true)
	callee := b.read(s.fn, blk)
	object := gd.guard(OpObjectOf, Ptr, ir.HostExit, callee)
	same := gd.guard(OpSameObject, None, ir.HostExit, object)
	same.Const = ir.Value{Bits: uint64(fn)}
	x := b.read(s.arg, blk)
	code := gd.guard(OpUnboxF64, Float64, ir.HostExit, x)
	keep, kept := b.callKept(pc)
	if b.cur != b.root || !kept || !b.goCalls() {
		cell := gd.guard(OpCodeChar, Source, ir.HostExit, code)
		v := b.f.newValue(blk, OpLoadCell, Tagged, cell)
		v.Shadow = cell
		b.assign(s.dest, blk, v)
		return
	}
	f := b.f
	recv := b.read(s.recv, blk)
	cell := f.newValue(blk, OpCodeCharOr, Source, code)
	none := f.newValue(blk, OpCellNone, Bool, cell)
	st := b.state(blk, pc)
	miss, hit, _ := b.split(blk, none, true)
	v := f.newValue(hit, OpLoadCell, Tagged, cell)
	v.Shadow = cell
	b.assign(s.dest, hit, v)
	call := f.newValue(miss, OpCall, Tagged, callee, recv, x)
	f.cache(call).Calls = f.oneSite(CallSite{Go: GoLeaf, Argc: 1, Method: true, ThisSlot: -1, Leaf: fn, LeafWrites: WritesNothing})
	call.Aux, call.State, call.Index = int(ir.HostExit), st, keep
	st.addUse()
	kc := f.newValue(miss, OpCallCell, Source, call)
	r := f.newValue(miss, OpKept, Tagged, kc, call)
	r.Shadow = kc
	b.assign(s.dest, miss, r)
	if b.hasCells() {
		b.reloadAfterCall(miss)
	}
}

// typeofAt is the address of the table of the runtime's strings typeof
// answers (TypeofFeedback) if pc, in the function's own code, is a typeof
// Go makes otherwise (a GoCall site of TypeOf), which typeofCall makes.
func (b *builder) typeofAt(pc int) (uintptr, bool) {
	if b.fb == nil || b.cur != b.root || b.p.Code[pc].Op != ir.Host || pc+1 >= len(b.p.Code) || !reachable(b.p, pc+1) || !b.goCalls() {
		return 0, false
	}
	if in := &b.p.Code[pc]; in.Window {
		// Register code's, its operand and its result its registers
		// (typeofCall).
		if in.Left.Slot < 0 || in.Dest < 0 {
			return 0, false
		}
	} else if b.p.Maps[pc].Depth < 1 || b.p.Maps[pc+1].Depth != b.p.Maps[pc].Depth {
		return 0, false
	}
	if calls := b.callsAt(pc); len(calls) != 1 || calls[0].Go != GoCall || !calls[0].TypeOf {
		return 0, false
	}
	f, ok := b.fb.(TypeofFeedback)
	if !ok {
		return 0, false
	}
	cells, ok := f.TypeofCells()
	return cells, ok && cells != 0
}

// typeofCall makes the typeof at pc, its operand and its result its
// registers in register code's, the top of the stack in a slot program's:
// the runtime's string of the type, loaded from its cell in the table at
// cells (OpTypeofCell), with nothing made or called, as V8's code loads a
// type's name from its roots; what native code cannot tell, a proxy's, a
// call of Go (the site's GoCall) makes, on a branch of its own (split),
// native code going on after either. Register code's is windowTypeof's,
// whose result's register may be a captured variable's (assign).
func (b *builder) typeofCall(blk *Block, pc int, cells uintptr) {
	if in := &b.p.Code[pc]; in.Window {
		b.windowTypeof(blk, pc, *in, cells)
		return
	}
	f := b.f
	slot := b.p.Locals + b.p.Maps[pc].Depth - 1
	x := b.read(slot, blk)
	cell := f.newValue(blk, OpTypeofCell, Source, x)
	cell.Const = ir.Value{Bits: uint64(cells)}
	none := f.newValue(blk, OpCellNone, Bool, cell)
	st := b.state(blk, pc)
	miss, hit, _ := b.split(blk, none, true)
	v := f.newValue(hit, OpLoadCell, Tagged, cell)
	v.Shadow = cell
	b.write(slot, hit, v)
	call := f.newValue(miss, OpCall, Tagged, x)
	f.cache(call).Calls = b.callsAt(pc)
	call.Aux, call.State, call.Index = int(ir.HostExit), st, b.callKeepAt(pc)
	st.addUse()
	kept := f.newValue(miss, OpCallCell, Source, call)
	r := f.newValue(miss, OpKept, Tagged, kept, call)
	r.Shadow = kept
	b.write(slot, miss, r)
}

// windowTypeof is typeofCall for register code's typeof at pc, in (its
// Window): its operand the window's register, its result in.Dest's.
func (b *builder) windowTypeof(blk *Block, pc int, in ir.Instruction, cells uintptr) {
	f := b.f
	x := b.read(in.Left.Slot, blk)
	cell := f.newValue(blk, OpTypeofCell, Source, x)
	cell.Const = ir.Value{Bits: uint64(cells)}
	none := f.newValue(blk, OpCellNone, Bool, cell)
	st := b.state(blk, pc)
	miss, hit, _ := b.split(blk, none, true)
	v := f.newValue(hit, OpLoadCell, Tagged, cell)
	v.Shadow = cell
	b.assign(in.Dest, hit, v)
	call := f.newValue(miss, OpCall, Tagged, x)
	f.cache(call).Calls = b.callsAt(pc)
	call.Aux, call.State, call.Index = int(ir.HostExit), st, b.callKeepAt(pc)
	st.addUse()
	kept := f.newValue(miss, OpCallCell, Source, call)
	r := f.newValue(miss, OpKept, Tagged, kept, call)
	r.Shadow = kept
	b.assign(in.Dest, miss, r)
}

// substring is the address of String.prototype.substring, slice, substr
// or charAt if the method call at pc, of two arguments or one -- charAt's
// of one alone, and the others' of one only where the code calls Go -- in
// the function's own code, calls it (SubstringFeedback) and Go makes it
// otherwise (a GoCall site), which substringCall makes, and which it is.
func (b *builder) substring(pc int) (fn uintptr, kind int, ok bool) {
	if b.fb == nil || b.cur != b.root || b.p.Code[pc].Op != ir.Host || pc+1 >= len(b.p.Code) || !reachable(b.p, pc+1) || b.fb.Generic(pc) {
		// A call whose checks have failed is Go's (Feedback's Generic): one
		// known by its method's name, the call of another's.
		return 0, 0, false
	}
	calls := b.callsAt(pc)
	if len(calls) != 1 || calls[0].Go != GoCall || !calls[0].Method || calls[0].Argc != 1 && calls[0].Argc != 2 {
		return 0, 0, false
	}
	argc := calls[0].Argc
	if _, ok := b.callSlotsOf(pc, argc, true); !ok {
		return 0, 0, false
	}
	f, ok := b.fb.(SubstringFeedback)
	if !ok {
		return 0, 0, false
	}
	fn, kind, ok = f.Substring(pc)
	if !ok || kind == SubstrAt && argc != 1 || kind != SubstrAt && argc == 1 && !b.goCalls() {
		return 0, 0, false
	}
	return fn, kind, true
}

// substringLeaf is the leaf's kind (CallSite's LeafKind) of the call of
// String.prototype.substring, slice or substr (kind, OpSubstringChar's
// Aux), whose call native code's routine makes (mir's leafTarget); none
// for charAt.
func substringLeaf(kind int) LeafKind {
	switch kind {
	case 0:
		return LeafSubstring
	case SubstrSlice:
		return LeafSlice
	case SubstrLength:
		return LeafSubstr
	}
	return LeafOther
}

// substringCall makes the call of String.prototype.substring, slice,
// substr or charAt (kind, OpSubstringChar's Aux) at pc, at address fn,
// checked to call it. Of two arguments, or charAt's one, numbers: one code
// unit of a flat string, below 256, is the runtime's string of it
// (OpSubstringChar), with nothing made, as V8 makes a one-character string
// from its table of them; any other, a call of Go (the site's GoCall)
// makes, on a branch of its own (split), native code going on after it.
// Of one argument, substring's, slice's or substr's, or of a second that
// is undefined, whose end is the string's, the call alone, of any
// argument. A call of the leaf (GoLeaf)
// of substring, slice or substr is its routine's (LeafKind), which makes
// what it can natively, as the built-in would, and has Go make the rest.
func (b *builder) substringCall(blk *Block, pc int, fn uintptr, kind int, gd *guarder) {
	f := b.f
	argc := b.callsAt(pc)[0].Argc
	s, _ := b.callSlotsOf(pc, argc, true)
	// The receiver, the function and the arguments, in the order of a call
	// of Go's operands (GoCall).
	operands := []*Value{b.read(s.recv, blk), b.read(s.fn, blk)}
	for k := range argc {
		operands = append(operands, b.read(s.arg+k, blk))
	}
	recv, callee := operands[0], operands[1]
	object := gd.guard(OpObjectOf, Ptr, ir.HostExit, callee)
	same := gd.guard(OpSameObject, None, ir.HostExit, object)
	same.Const = ir.Value{Bits: uint64(fn)}
	if kind != SubstrAt && (argc == 1 || b.goCalls() && operands[3].Op == OpConst && operands[3].Const.Kind == ir.Undefined) {
		// The leaf's call (substring found that the code calls Go), its
		// arguments as they are: of one, or of an end that is undefined,
		// the string's end, which no character's string is cut to.
		call := gd.guard(OpCall, Tagged, ir.HostExit, append([]*Value{callee, recv}, operands[2:]...)...)
		f.cache(call).Calls = f.oneSite(CallSite{Go: GoLeaf, Argc: argc, Method: true, ThisSlot: -1, Leaf: fn, LeafKind: substringLeaf(kind), LeafWrites: WritesNothing})
		call.Index = b.callKeepAt(pc)
		kept := f.newValue(blk, OpCallCell, Source, call)
		r := f.newValue(blk, OpKept, Tagged, kept, call)
		r.Shadow = kept
		b.assign(s.dest, blk, r)
		if b.hasCells() {
			b.reloadAfterCall(blk)
		}
		return
	}
	args := []*Value{recv}
	for _, x := range operands[2:] {
		args = append(args, gd.guard(OpUnboxF64, Float64, ir.HostExit, x))
	}
	cell := f.newValue(blk, OpSubstringChar, Source, args...)
	cell.Aux = kind
	none := f.newValue(blk, OpCellNone, Bool, cell)
	st := b.state(blk, pc)
	miss, hit, _ := b.split(blk, none, true)
	v := f.newValue(hit, OpLoadCell, Tagged, cell)
	v.Shadow = cell
	b.assign(s.dest, hit, v)
	var call *Value
	if b.goCalls() {
		// The function checked is the realm's, a leaf: the call is one of
		// Go of the leaf (GoLeaf), as leafCall's is, its operands the
		// function, the receiver and the arguments, made without a frame
		// -- what its check refuses leaves for Go to make after an exit --
		// rather than the call Go would make with one.
		args := append([]*Value{callee, recv}, operands[2:]...)
		call = f.newValue(miss, OpCall, Tagged, args...)
		f.cache(call).Calls = f.oneSite(CallSite{Go: GoLeaf, Argc: argc, Method: true, ThisSlot: -1, Leaf: fn, LeafKind: substringLeaf(kind), LeafWrites: WritesNothing})
	} else {
		call = f.newValue(miss, OpCall, Tagged, operands...)
		f.cache(call).Calls = b.callsAt(pc)
	}
	call.Aux, call.State, call.Index = int(ir.HostExit), st, b.callKeepAt(pc)
	st.addUse()
	kept := f.newValue(miss, OpCallCell, Source, call)
	r := f.newValue(miss, OpKept, Tagged, kept, call)
	r.Shadow = kept
	b.assign(s.dest, miss, r)
	// A receiver Go converts may run script, which may assign a captured
	// binding, as a callee may.
	if b.hasCells() {
		b.reloadAfterCall(miss)
	}
}

// stringSelfCall makes the operation Go makes at pc (CallSite's Instr) of
// the one operand at slot, whose result is the operand itself where that is
// a string (StringSelf): told by its word, natively, as V8's ToPropertyKey
// takes a string as it is, and by the call, on a branch of its own
// (split), where it is anything else, native code going on after either.
func (b *builder) stringSelfCall(blk *Block, pc int, calls []*CallSite, slot int) {
	f := b.f
	x := b.read(slot, blk)
	st := b.state(blk, pc)
	is := f.newValue(blk, OpTypeIs, Bool, x)
	is.Index, is.Aux, is.State = int(ir.TypeString), int(ir.HostExit), st
	st.addUse()
	_, other, _ := b.split(blk, is, true)
	call := f.newValue(other, OpCall, Tagged, x)
	f.cache(call).Calls = calls
	call.Aux, call.State, call.Index = int(ir.HostExit), st, b.callKeepAt(pc)
	st.addUse()
	kept := f.newValue(other, OpCallCell, Source, call)
	r := f.newValue(other, OpKept, Tagged, kept, call)
	r.Shadow = kept
	b.write(slot, other, r)
	// A key's conversion may run script, which may assign a captured
	// binding, as a callee may.
	if b.hasCells() {
		b.reloadAfterCall(other)
	}
}

// keyAny reports whether the computed member's key at pc (ir.ArrayKey) is
// taken whatever it is, not speculated a number: its guard failed before
// (Generic), or the element's read that follows, of the same receiver and
// key, met what is no array's element by a number (keyedRead).
func (b *builder) keyAny(pc int) bool {
	if b.fb == nil {
		return false
	}
	if b.fb.Generic(pc) {
		return true
	}
	q := pc + 1
	if q >= len(b.p.Code) || !b.keyedRead(q) {
		return false
	}
	key, read := &b.p.Code[pc], &b.p.Code[q]
	return read.Left.Slot == key.Left.Slot && read.Right.Slot == key.Dest
}

// arrayKey makes the key of a computed member that is read and then
// written, a[k] += v, a property's key (ir.ArrayKey, key_of_base): the
// key itself where it is a number, a string or a symbol, whatever the
// receiver, which the read after it checks -- as the interpreter's handler
// does, and V8's ToName. The key is speculated a number, which the read
// takes it for too, until that failed or the read's feedback says
// otherwise (keyAny); it is told by its word from then on, and anything
// else -- an object, whose conversion may run script, a boolean -- Go
// converts, once, after its check of the receiver, native code going on
// after it. Where Go cannot be called with the frame it exits.
func (b *builder) arrayKey(blk *Block, pc int, in ir.Instruction, operand func(ir.Operand) *Value, gd *guarder) {
	f, key := b.f, operand(in.Right)
	if key.Op == OpBoxF64 {
		b.assign(in.Dest, blk, key)
		return
	}
	if !b.keyAny(pc) {
		gd.deopt(OpUnboxF64, Float64, key)
		b.assign(in.Dest, blk, key)
		return
	}
	base, st := operand(in.Left), gd.state()
	b.assign(in.Dest, blk, key)
	at, cont := blk, (*Block)(nil)
	for _, k := range [...]int{ir.TypeString, ir.TypeNumber, ir.TypeSymbol} {
		is := f.newValue(at, OpTypeIs, Bool, key)
		is.Index, is.Aux, is.State = k, int(ir.HostExit), st
		st.addUse()
		_, other, after := b.split(at, is, true)
		if cont == nil {
			cont = after
		}
		at = other
	}
	b.next, gd.blk = cont, cont
	if !b.wholeAt(pc) {
		// No number reaches here: an exit.
		no := f.newValue(at, OpUnboxF64, Float64, key)
		no.Aux, no.State = int(ir.HostExit), st
		st.addUse()
		return
	}
	call := f.newValue(at, OpCall, Tagged, base, key)
	f.cache(call).Calls, call.Index = f.oneSite(CallSite{Go: GoCall, Whole: true, Argc: 2, ThisSlot: -1}), f.Keeps
	f.Keeps++
	call.Aux, call.State = int(ir.HostExit), st
	st.addUse()
	f.HostsLeft = append(f.HostsLeft, pc)
	cell := f.newValue(at, OpCallCell, Source, call)
	r := f.newValue(at, OpKept, Tagged, cell, call)
	r.Shadow = cell
	b.assign(in.Dest, at, r)
	// The conversion may run script, which may assign a captured binding.
	if b.hasCells() {
		b.reloadAfterCall(at)
	}
}

// charCode reports whether the method call of one argument at pc calls
// String.prototype.charCodeAt (CharCodeFeedback), which charCodeCall
// makes.
func (b *builder) charCode(pc int) bool {
	if b.fb == nil || b.p.Code[pc].Op != ir.Host || pc+1 >= len(b.p.Code) || !reachable(b.p, pc+1) {
		return false
	}
	if _, ok := b.callSlotsOf(pc, 1, true); !ok {
		return false
	}
	f, ok := b.fb.(CharCodeFeedback)
	return ok && f.CharCode(pc)
}

// charCodeCall makes the call of String.prototype.charCodeAt at pc: its
// receiver a flat string, its argument an integer below its length, and
// its function the intrinsic (OpStringCode), the code unit there is its
// result, in the call's result slot; anything else leaves for Go.
func (b *builder) charCodeCall(blk *Block, pc int, gd *guarder, boxF func(*Value) *Value) {
	s, _ := b.callSlotsOf(pc, 1, true)
	key := gd.guard(OpUnboxF64, Float64, ir.HostExit, b.read(s.arg, blk))
	code := gd.guard(OpStringCode, Float64, ir.HostExit, b.read(s.fn, blk), b.read(s.recv, blk), key)
	b.assign(s.dest, blk, boxF(code))
}

// instanceOf is the instanceof at pc in the frame being translated, if the
// VM knows its constructor (InstanceOfFeedback): its operands the value and
// the constructor, its result in the value's slot.
func (b *builder) instanceOf(pc int) (InstanceOfSite, bool) {
	if b.fb == nil || b.p.Code[pc].Op != ir.Host || pc+1 >= len(b.p.Code) || !reachable(b.p, pc+1) {
		return InstanceOfSite{}, false
	}
	if in := &b.p.Code[pc]; in.Window {
		// Register code's, its operands its registers (instanceOfSlots).
		if in.Extra != 1 || in.Right.Slot < 0 || b.fb.Generic(pc) {
			return InstanceOfSite{}, false
		}
	} else if b.p.Maps[pc+1].Depth != b.p.Maps[pc].Depth-1 || b.p.Maps[pc].Depth < 2 {
		return InstanceOfSite{}, false
	}
	f, ok := b.fb.(InstanceOfFeedback)
	if !ok {
		return InstanceOfSite{}, false
	}
	k, ok := f.InstanceOf(pc)
	if !ok || k.HasInstance.Shape == 0 || k.Prototype.Shape == 0 {
		return InstanceOfSite{}, false
	}
	return k, true
}

// instanceOfOp makes the instanceof at pc (InstanceOfSite): checked to have
// its constructor, whose Symbol.hasInstance is still the realm's, read
// through its shape and Function.prototype's, and whose prototype property,
// read through its shape, is an object, the answer is found along the
// value's prototypes -- any check failing, Go makes it. A constructor known
// by its layouts alone is checked by them, and that it is a function not
// bound; a check of it failing deoptimizes, as a property read's of its
// receiver's layout does, the site learning the layout.
func (b *builder) instanceOfOp(blk *Block, pc int, k InstanceOfSite, gd *guarder, boxB func(*Value) *Value) {
	f := b.f
	// Its operands, the value and the constructor, and its result:
	// register code's in its registers, a slot program's on the operand
	// stack.
	sp := b.cur.base + b.p.Locals + b.p.Maps[pc].Depth
	value, ctorSlot, dest := sp-2, sp-1, b.cur.base+b.p.Locals+b.p.Maps[pc+1].Depth-1
	if in := &b.p.Code[pc]; in.Window {
		value, ctorSlot, dest = b.cur.base+in.Left.Slot, b.cur.base+in.Right.Slot, b.cur.base+in.Dest
	}
	kind := ir.HostExit
	if k.Ctor == 0 {
		kind = ir.GuardExit
	}
	ctor := gd.guard(OpObjectOf, Ptr, kind, b.read(ctorSlot, blk))
	if k.Ctor != 0 {
		same := gd.guard(OpSameObject, None, kind, ctor)
		same.Const = ir.Value{Bits: uint64(k.Ctor)}
	}
	read := func(site PropertySite) *Value {
		cell := gd.guard(OpPropCell, Source, kind, ctor)
		cell.Const, cell.Index, cell.Key = ir.Value{Bits: uint64(site.Shape)}, int(site.Index), site.Key
		var holders *HolderChain
		if site.Holders[0].Object != 0 {
			holders = b.f.holderChain(HolderChain{Holders: site.Holders, More: site.More, Table: site.Table, Method: site.Method, MethodCell: site.MethodCell})
		}
		f.setProperty(cell, holders, site.Cases, nil, nil)
		v := f.newValue(blk, OpLoadCell, Tagged, cell)
		v.Shadow = cell
		return v
	}
	has := gd.guard(OpObjectOf, Ptr, kind, read(k.HasInstance))
	fn := gd.guard(OpSameObject, None, kind, has)
	fn.Const = ir.Value{Bits: uint64(k.HasInstanceFn)}
	if k.Ctor == 0 {
		gd.guard(OpUnbound, None, kind, ctor)
	}
	proto := read(k.Prototype)
	gd.guard(OpObjectOf, Ptr, kind, proto)
	yes := gd.guard(OpInstanceOf, Bool, kind, b.read(value, blk), proto)
	b.assign(dest, blk, boxB(yes))
}

// intrinsic is the intrinsic the call at pc in the frame being translated
// makes, if any (IntrinsicFeedback): a method call whose operands are the
// receiver, the function and the arguments, one, or two for Math.pow.
func (b *builder) intrinsic(pc int) (Intrinsic, bool) {
	if b.fb == nil || b.p.Code[pc].Op != ir.Host || pc+1 >= len(b.p.Code) || !reachable(b.p, pc+1) {
		return Intrinsic{}, false
	}
	f, ok := b.fb.(IntrinsicFeedback)
	if !ok {
		return Intrinsic{}, false
	}
	k, ok := f.Intrinsic(pc)
	if !ok {
		return Intrinsic{}, false
	}
	switch k.Op {
	case OpSqrtF64, OpAbsF64, OpPowF64, OpMaxF64, OpMinF64, OpFloorF64, OpCeilF64, OpTruncF64, OpRoundF64, OpSignF64, OpFroundF64, OpMulI32, OpClz32:
	case OpMathCall:
		if k.Go != GoMath && k.Go != GoAtan2 && k.Go != GoHypot || !b.goCalls() {
			return Intrinsic{}, false
		}
	case OpRandomF64:
		if k.Random == 0 || !b.goCalls() {
			return Intrinsic{}, false
		}
	case OpZextW, OpSextW, OpBigOfF64:
		// A BigInt's, boxed in a keep cell, in the root (bigint.go).
		if b.cur != b.root || k.Fn < 0 || k.Fn > 64 || k.Plain != (k.Op == OpBigOfF64) {
			return Intrinsic{}, false
		}
	default:
		return Intrinsic{}, false
	}
	n := k.args()
	if n < 0 || n == 0 && k.Op != OpRandomF64 || n > maxIntrinsicArgs {
		return Intrinsic{}, false
	}
	if _, ok := b.callSlotsOf(pc, n, !k.Plain); !ok {
		return Intrinsic{}, false
	}
	return k, true
}

// args is how many arguments the intrinsic takes.
func (k Intrinsic) args() int {
	switch {
	case k.Op == OpRandomF64:
		return 0
	case k.Args != 0:
		return k.Args
	case k.Op == OpPowF64 || k.Op == OpMaxF64 || k.Op == OpMinF64 || k.Op == OpMathCall && k.Go != GoMath, k.Op == OpZextW || k.Op == OpSextW, k.Op == OpMulI32:
		return 2
	}
	return 1
}

// intrinsicCall makes the intrinsic call at pc (Intrinsic): checked to call
// the function, its argument a number -- either not, Go makes the call --
// its result is computed, in the call's result slot.
func (b *builder) intrinsicCall(blk *Block, pc int, k Intrinsic, gd *guarder, boxF func(*Value) *Value) {
	switch k.Op {
	case OpZextW, OpSextW:
		b.asNCall(blk, pc, k, gd)
		return
	case OpBigOfF64:
		b.bigOfCall(blk, pc, k, gd)
		return
	}
	n := k.args()
	s, _ := b.callSlotsOf(pc, n, !k.Plain)
	object := gd.guard(OpObjectOf, Ptr, ir.HostExit, b.read(s.fn, blk))
	same := gd.guard(OpSameObject, None, ir.HostExit, object)
	same.Const = ir.Value{Bits: uint64(k.Callee)}
	var xs [maxIntrinsicArgs]*Value
	for i := range n {
		xs[i] = gd.guard(OpUnboxF64, Float64, ir.HostExit, b.read(s.arg+i, blk))
	}
	var r *Value
	switch k.Op {
	case OpPowF64:
		r = gd.guard(OpPowF64, Float64, ir.HostExit, xs[0], xs[1])
	case OpMulI32:
		// Math.imul: each number's ToInt32, and their product's low half,
		// signed.
		x, y := b.f.newValue(blk, OpToInt32, Int32, xs[0]), b.f.newValue(blk, OpToInt32, Int32, xs[1])
		r = b.f.newValue(blk, OpI32ToF64, Float64, b.f.newValue(blk, OpMulI32, Int32, x, y))
	case OpClz32:
		// Math.clz32: the number's ToUint32, whose bits OpToInt32 gives,
		// and its leading zeros, a number from 0 to 32.
		x := b.f.newValue(blk, OpToInt32, Int32, xs[0])
		r = b.f.newValue(blk, OpI32ToF64, Float64, b.f.newValue(blk, OpClz32, Int32, x))
	case OpMaxF64, OpMinF64:
		// Of each in turn, which NaN and the zeros' order allow.
		r = xs[0]
		for _, y := range xs[1:n] {
			r = b.f.newValue(blk, k.Op, Float64, r, y)
		}
	case OpMathCall:
		r = b.f.newValue(blk, OpMathCall, Float64, xs[:n]...)
		r.Index, r.Aux = int(k.Go), k.Fn
	case OpRandomF64:
		r = b.f.newValue(blk, OpRandomF64, Float64)
		r.Const = ir.Value{Bits: uint64(k.Random)}
		if k.Valid != nil && !slices.Contains(b.f.Bindings, k.Valid) {
			b.f.Bindings = append(b.f.Bindings, k.Valid)
		}
	default:
		r = b.f.newValue(blk, k.Op, Float64, xs[0])
	}
	b.assign(s.dest, blk, boxF(r))
}

// forwardCall checks a forwarded call (InlineSite's Forward) calls the
// function inlined there through the realm's apply, and gives the callee's
// start its slots: the arguments the frame it is in was given, past which
// undefined, its receiver, and undefined in every other. The call's state,
// where the frames of an exit inside the callee go on, is the frame's at
// the call, not its call's: the frame is made there.
func (b *builder) forwardCall(blk *Block, pc, sp int, fr *frame, gd *guarder) {
	site := fr.site
	target := gd.guard(OpObjectOf, Ptr, ir.HostExit, b.read(sp-3, blk))
	same := gd.guard(OpSameObject, None, ir.HostExit, target)
	same.Const = ir.Value{Bits: uint64(site.Callee)}
	apply := gd.guard(OpObjectOf, Ptr, ir.HostExit, b.read(sp-2, blk))
	same = gd.guard(OpSameObject, None, ir.HostExit, apply)
	same.Const = ir.Value{Bits: uint64(site.Apply)}
	if site.Coerce && site.ThisSlot >= 0 {
		// A receiver that is not an object is coerced, which Go does.
		gd.guard(OpObjectOf, Ptr, ir.HostExit, b.read(sp-1, blk))
	}
	room := gd.guard(OpFrameRoom, None, ir.HostExit)
	room.Index = fr.end() - b.root.p.Locals
	room.Const = ir.Value{Bits: uint64(fr.depth)}
	fr.call = b.frameState(blk, pc)
	undefined := b.f.newValue(blk, OpConst, Tagged)
	undefined.Const = ir.Value{Kind: ir.Undefined}
	fr.init = b.f.refsOf(fr.p.Locals + fr.p.StackSize)
	for s := range fr.init {
		fr.init[s] = undefined
	}
	fr.args, fr.argSlot = b.cur.args, b.cur.argSlot
	for i := 0; i < site.Params && i < len(fr.args); i++ {
		fr.init[i] = fr.args[i]
	}
	if site.ThisSlot >= 0 {
		fr.init[site.ThisSlot] = b.read(sp-1, blk)
	}
}

// shifted is a callee's instruction with its slots made the builder's,
// base past its own. Extra is a slot but where it counts operands -- a
// concat's parts, an array literal's elements, a call's arguments -- which
// it does not move: shifted too, an inlined callee's concat, test262's
// decimalToPercentHexString's, read its parts that far past them, the
// caller's slots or none.
func shifted(in ir.Instruction, base int) ir.Instruction {
	for _, o := range []*ir.Operand{&in.Left, &in.Right, &in.Third} {
		if o.Slot >= 0 {
			o.Slot += base
		}
	}
	in.Dest += base
	switch in.Op {
	case ir.StringConcat, ir.ArrayLiteral, ir.Host, ir.Call:
	default:
		if in.Extra >= 0 {
			in.Extra += base
		}
	}
	if in.ChecksSlot() {
		in.CheckSlot += base
	}
	return in
}

// cell is the op that finds the site's binding.
func (s GlobalSite) cell() Op {
	switch {
	case s.Holder != 0:
		return OpBindingCell
	case s.Lexical:
		return OpLexCell
	}
	return OpGlobalCell
}

// globalCell is the guard that finds the site's binding, exiting as kind
// says where it is not there.
func (b *builder) globalCell(site GlobalSite, gd *guarder, kind ir.ExitKind) *Value {
	cell := gd.guard(site.cell(), Source, kind)
	cell.Index, cell.Key = int(site.Index), site.Key
	if site.Holder != 0 {
		cell.Const, cell.Global = ir.Value{Bits: uint64(site.Holder)}, site.Shadowable
	} else if site.Epoch != 0 && cell.Op == OpGlobalCell {
		cell.Const, cell.Epoch = ir.Value{Bits: uint64(site.Scope)}, site.Epoch
		if site.ScopeShape != 0 {
			// The global object with its shape, the binding's cell its
			// property's (knownFacts).
			b.f.cache(cell).Holders = b.f.holderChain(HolderChain{Holders: [2]Holder{{Object: site.Scope, Shape: site.ScopeShape}}})
		}
	}
	return cell
}

// global is the feedback for a global read at pc, if any.
func (b *builder) global(pc int) (GlobalSite, bool) {
	if op := b.p.Code[pc].Op; b.fb == nil || op != ir.BindingRead && op != ir.BindingWrite && op != ir.BindingCheck {
		return GlobalSite{}, false
	}
	site, ok := b.fb.Global(pc)
	if site.Valid != nil && !slices.Contains(b.f.Bindings, site.Valid) {
		b.f.Bindings = append(b.f.Bindings, site.Valid)
	}
	return site, ok
}

func reachable(p *ir.Program, pc int) bool {
	return pc >= 0 && pc < len(p.Code) && p.Maps[pc].Depth >= 0
}

// plan finds entries and blocks, and checks every operation is translatable.
func (b *builder) plan() error {
	p := b.p
	if b.cur.hosts == nil {
		b.cur.hosts = b.f.bytes(len(p.Code))
	}
	// By PC, one past the end included.
	entries, leaders := b.f.bools(len(p.Code)+2), b.f.bools(len(p.Code)+2)
	entries[0], leaders[0] = true, true
	for _, pc := range p.Entries {
		entries[pc], leaders[pc] = true, true
	}
	var total inlineBudget
	// The calls to inline, the root's and, as each callee is inlined, its
	// own, from one queue (inlineQueue), the most frequent for their size
	// first, and of those alike a construction first: what inlining's
	// budget (maxInlineTotal) allows goes to what saves the most, as V8's
	// goes to the candidates its feedback finds called most often for each
	// call of the function (JSInliningHeuristic's candidates_, by
	// frequency over size); a call whose frequency is not known is taken
	// as made once outside the function's loops, and more often than any
	// inside one (inlineAsked's frequency). A construction not inlined is
	// made by a call of Go wherever its constructor has no code native
	// callers may call -- one forwarding its arguments, Prototype's
	// Class.create's -- where any other call is a native call: inlined in
	// the order of their PCs, the calls before a function's constructions
	// had taken the bounds once callees reading globals and making
	// constructions of their own could be inlined, and RayTrace's
	// constructions of its colors and intersections were made by Go. By
	// PC, from the workspace's scratch. Only loop counts are by PC;
	// the feedback answers live on the queue's call candidates.
	sc := b.f.scr()
	nesting := idTable(sc.nesting, len(p.Code))
	sc.nesting = nesting
	b.queue.start(sc)
	defer b.queue.done(sc)
	loopNesting(p, nesting)
	for pc := range p.Code {
		if !reachable(p, pc) || b.inlined[pc] != nil {
			continue
		}
		op := p.Code[pc].Op
		var acc *AccessorSite
		var isAccessor bool
		if op == ir.PropertyRead || op == ir.PropertyWrite || op == ir.ReferenceRead {
			acc, isAccessor = b.accessor(pc)
		}
		if op != ir.Host && !isAccessor {
			continue
		}
		k := inlineAsked{loops: nesting[pc].loops}
		if k.freq, k.known = b.siteFrequency(pc); TooSeldom(k.freq, k.known) {
			// Made too seldom to inline whatever the feedback would
			// inline (inlineSiteAt): not asked.
			continue
		}
		if pc0, ok := b.called[pc]; ok {
			k.site, k.ok = b.calledSite(pc, pc0)
		}
		if !k.ok && op == ir.Host && !isAccessor {
			b.askInline(pc, &k)
		}
		if !k.ok && !isAccessor && k.poly == nil {
			// Nothing to inline (inlineSiteAt).
			continue
		}
		k.size = int32(k.totalSize(acc, isAccessor))
		b.queue.push(inlineCandidate{pc: int32(pc), k: k, InlineRank: InlineRank{Loops: k.loops, Small: b.smallCandidate(&k, pc, &total),
			Construct: k.ok && k.site.Construct, Freq: k.frequency(), Size: k.size}})
	}
	b.inlineQueued(&total)
	b.unmakeCalled()
	// What the build inlines, which a build inlining the function prices
	// it with (InlineSite's Inlined).
	b.f.InlinedSize = total.all
	// Go goes on natively after what it ran where it is sure to run it:
	// an instruction left to Go whole; a call, which leaves while the
	// collector marks. An element's write, which leaves only where Go
	// refuses it -- an append is a call of Go that goes on -- has an entry
	// after it only once Go has gone on there, as a call of a function
	// has (below). Anywhere else an exit
	// is a guard's, which seldom fails, and the interpreter runs on from
	// there, as from V8's deoptimizations: an entry is a block whose loads
	// merge with what native code computed, in phis, and in shadows, at
	// every merge after it, and entries had been most of what a compile
	// made -- a guard's after nearly every instruction. Nor is code
	// compiled with an entry where Go went on in the interpreter after a
	// guard's exit: as V8's code is entered only at a function's start and
	// by on-stack replacement at a loop, the interpreter goes on to the
	// next loop header, and native code from there. Entries Go had asked
	// for so, each a join where what the loop had proved held no longer,
	// had Gameboy's instruction dispatch run natively 40% longer with 46.
	// Where Go goes on after what it ran, code has an entry only once Go has
	// gone on there (ResumeFeedback), as after a call of a function: it is
	// compiled again with the entry then (Func's Unresumed). An entry is a
	// merge of every value live there with what the entry loads, which
	// loses what the code knows of them -- their shapes, what was read
	// from them -- at every merge after it, while of the V8 suite's,
	// Octane's and Are We Fast Yet's compiles, a resume was taken at most
	// a few hundred times a run at any one place, and at none in most.
	// DeltaBlue's removePropagateFrom had fourteen entries, none taken.
	// Code that suspends, a generator's, has its entries after what Go ran
	// from the first compile, its resumptions entries of their own.
	suspends := false
	for _, in := range p.Code {
		suspends = suspends || in.Suspend
	}
	resumeAt := func(pc int) {
		switch {
		case foldedLoad(p, pc):
			// A load of a comparison's boolean, which the lowering folded
			// into the comparison (foldedLoad), native code does nothing
			// for: an entry there would skip what the interpreter has yet
			// to do. Listed until Go first goes on there, so that the code
			// is compiled again for what the exit taught, as at any other
			// place, and never an entry.
			if !suspends && !b.resumed(pc) {
				b.f.Unresumed = b.f.appendInt(b.f.Unresumed, int(p.Maps[pc].PC))
			}
		case suspends || b.resumed(pc):
			entries[pc] = true
		default:
			b.f.Unresumed = b.f.appendInt(b.f.Unresumed, int(p.Maps[pc].PC))
		}
	}
	// Go goes on after what it ran at the register instruction after pc's:
	// at a host exit anywhere in a register instruction lowered to several
	// (ir.Program's Origin) it runs the whole instruction, so the place to
	// list is the first instruction of the next one, not pc+1. After a
	// comparison whose boolean the lowering folded into it, Go goes on at
	// either load of the boolean (foldedLoad): each is listed.
	resumeAfter := func(pc int) {
		if o := p.Origin; o != nil {
			for pc+1 < len(p.Code) && o[pc+1] == o[pc] {
				pc++
			}
		}
		for pc++; ; pc++ {
			resumeAt(pc)
			if pc+1 >= len(p.Code) || !foldedLoad(p, pc+1) {
				break
			}
		}
	}
	resumes := func(pc int) bool {
		switch op := p.Code[pc].Op; {
		case b.host(pc), b.keyedRead(pc), op == ir.ObjectLiteral, op == ir.ArrayLiteral, op == ir.StringAdd, op == ir.StringConcat, op == ir.StringPart, op == ir.ArrayWrite, op == ir.IterStep,
			op == ir.IterClose && !p.Code[pc].When, op == ir.HasProperty && !p.Code[pc].Private, op == ir.DeleteProperty, op == ir.ArgumentRead && b.cur == b.root,
			op == ir.Closure, op == ir.CloseUpvalues:
			return true
		}
		return false
	}
	for pc, in := range p.Code {
		if !reachable(p, pc) {
			continue
		}
		// The calls an instruction left to Go makes natively, decided once,
		// here, which the entries, the blocks and the translation take, and
		// the keep cell each one's result is kept in, taken now, as a
		// literal's is: planning and building must agree.
		if in.Op == ir.Host {
			if _, ok := b.fromCharCode(pc); ok && b.cur == b.root && b.inlined[pc] == nil && b.goCalls() {
				// String.fromCharCode's, which native code makes itself but for
				// a code past Latin-1, a call of Go's (fromCharCodeCall): its
				// result's keep cell.
				b.callTables()
				b.callKeeps[pc] = b.f.Keeps + 1
				b.f.Keeps++
			}
		}
		if b.host(pc) && b.inlined[pc] == nil {
			if calls := b.nativeCalls(pc); len(calls) != 0 {
				b.callTables()
				b.calls[pc], b.callKeeps[pc] = calls, b.f.Keeps+1
				b.f.Keeps++
				if site, ok := b.forEachAt(pc); ok && b.nslots+loopSlots(site.Kind) <= abi.MaxRecords {
					// A forEach made a loop of: its slots past every
					// other's, and its callback's result's keep cell --
					// and its array's, map's or filter's.
					if b.forEaches == nil {
						b.forEaches = map[int]forEachPlan{}
					}
					fp := forEachPlan{site: site, base: b.nslots, at: b.root.end(), keep: b.f.Keeps}
					if b.f.Kinds != nil {
						fp.at = fp.base
					}
					nslots, keeps, loops, loopsEnd := b.nslots, b.f.Keeps, b.f.Loops, b.f.LoopsEnd
					b.f.PlaceSlots(fp.base, fp.at, loopSlots(site.Kind))
					b.nslots += loopSlots(site.Kind)
					b.f.Keeps += loopKeeps(site.Kind)
					b.f.Loops, b.f.LoopsEnd = true, max(b.f.LoopsEnd, fp.end())
					planned := b.planCallback(pc, &fp, &total)
					// What the callback's frame offers the queue (inlineQueued).
					b.inlineQueued(&total)
					if site.Kind&abi.LoopKindMask == abi.LoopSort && !planned {
						// A sort is made natively with its comparator
						// inlined, or not at all: the call is Go's.
						b.nslots, b.f.Keeps, b.f.Loops, b.f.LoopsEnd = nslots, keeps, loops, loopsEnd
					} else {
						if planned && fp.unmade {
							// The closure is not made: nothing exits there,
							// for Go to go on after.
							entries[fp.site.Made.PC+1] = false
						}
						b.forEaches[pc] = fp
					}
				}
			}
		}
		switch in.Op {
		case ir.ArrayRead, ir.ArrayUpdate:
			if in.Reference && resumes(pc) {
				// Go reads what native code does not, and resumes after it.
				resumeAfter(pc)
			}
		case ir.ArrayLength:
			if b.fb != nil && b.fb.Generic(pc) && resumes(pc) {
				// A length native code did not read is Go's once its guard
				// has failed, which resumes after it.
				resumeAfter(pc)
			}
		case ir.Unary, ir.Update:
			if b.unseen(pc) || b.generic(pc) && resumes(pc) {
				// An operand not a number once its guard has failed: Go
				// converts it, as for a binary operator's, and resumes after.
				// So it does at a site whose operands met nothing yet
				// (unseen), Go's at a host exit.
				resumeAfter(pc)
			}
		case ir.Raw:
			// Typed code's: a conversion of what is no number, a float's
			// remainder and a power Go makes at a host exit, which resumes
			// after it (raw.go).
			switch in.Raw {
			case ir.RawConvI, ir.RawConvF, ir.RawFMod, ir.RawFMath:
				if resumes(pc) {
					resumeAfter(pc)
				}
			}
		case ir.Nop, ir.Copy, ir.CopyPair, ir.StoreLoad, ir.Swap, ir.Insert2, ir.Insert3,
			ir.Return, ir.StringFreeze:
		case ir.ArrayKey:
			// A key Go converts goes on natively after it, the call's; an
			// entry after it only once Go has gone on there, as after an
			// ArrayWrite.
			if b.keyAny(pc) && b.cur == b.root {
				if b.resumed(pc + 1) {
					entries[pc+1] = true
				} else {
					b.f.Unresumed = b.f.appendInt(b.f.Unresumed, int(p.Maps[pc+1].PC))
				}
			}
		case ir.UpvalueRead:
			// The function's own captured binding is read natively, its
			// check deoptimizing; an inlined callee's leaves at its call.
		case ir.IterClose:
			// Go goes on after a closing it made; a for...in's is never
			// Go's.
			if !in.When {
				resumeAfter(pc)
			}
		case ir.Coercible:
			// Go only throws at it.
		case ir.ParamsDead, ir.ParamInit, ir.ParamDefault:
			// A prologue's, entered only at the function's start.
		case ir.IterStep:
			// Go goes on after a step it made, past it or at the loop's
			// end (ir.Program's Entries), where native code did not; a
			// destructuring's step only past it.
			if !in.When {
				leaders[in.Target] = true
			}
			// Register code's step made natively has none after it: the
			// block after it, which assigns the step's register (stepOn),
			// is reached from the step alone. Where Go makes the step
			// after all, the interpreter goes on to the loop's header.
			if resumes(pc) && !(b.p.Origin != nil && !in.When && !b.host(pc)) {
				resumeAfter(pc)
			}
		case ir.Rethrow:
			// A normal completion goes on natively, any other deoptimizing;
			// once one has (Generic), Go runs each, and native code goes on
			// after a normal one.
			if b.host(pc) && resumes(pc) {
				resumeAfter(pc)
			}
		case ir.StringPart:
			// Checked natively, a failure deoptimizing; where one failed
			// before (Generic), Go converts the part, as a concat of one
			// part, and native code resumes after it.
			if b.fb != nil && b.fb.Generic(pc) && resumes(pc) {
				resumeAfter(pc)
			}
		case ir.TypeTest:
			// An object it cannot tell exits at the typeof, which Go makes;
			// the interpreter goes on, the boolean not where the typeof's
			// string was (compile's lowering of RJTypeof): no entry after it.
		case ir.ArrayWrite:
			// What native code does not store, Go does after an exit, which
			// seldom comes: an append is a call of Go that goes on (GoElemWrite,
			// GoElemStore). So, as after a call of a function (below), there
			// is no entry until Go has gone on there (ResumeFeedback), the
			// code compiled again with it then (Func's Unresumed). An entry
			// after each write had cut a loop of element updates, tab[k] += j
			// ten times a turn, into ten blocks joined by phis of every value
			// it carried, each reading the array's checks anew.
			if b.resumed(pc + 1) {
				entries[pc+1] = true
			} else {
				b.f.Unresumed = b.f.appendInt(b.f.Unresumed, int(p.Maps[pc+1].PC))
			}
		case ir.PropertyRead, ir.PropertyWrite, ir.ReferenceRead, ir.BindingRead,
			ir.StringMethod, ir.StringCode, ir.BindingWrite, ir.BindingCheck, ir.Resolved, ir.ObjectLiteral, ir.FieldDefine,
			ir.ArrayLiteral, ir.StringConst, ir.BigIntConst, ir.TemplateObject, ir.UpvalueWrite, ir.StringAdd, ir.StringConcat, ir.Closure, ir.CloseUpvalues, ir.HasProperty,
			ir.DeleteProperty, ir.ArgumentRead, ir.NewTarget:
			// What native code does not do exits to Go, which resumes after
			// it. A fixed global's check only deoptimizes: the binding can
			// never move, so it never fails, and what follows sees its
			// constant rather than a merge with a slot loaded at an entry.
			// A field Go defines from native code goes on natively.
			if site, ok := b.global(pc); (!ok || !site.Fixed) && resumes(pc) && !(in.Op == ir.FieldDefine && b.goesOn(pc)) {
				resumeAfter(pc)
			}
		case ir.Binary:
			if b.unseen(pc) || (in.Operator == ir.Eq || in.Operator == ir.Ne || in.Operator == ir.Mod || b.generic(pc)) && resumes(pc) {
				// A comparison or remainder of non-numbers exits to Go, which
				// resumes after it, as it does after a site whose operands
				// met nothing yet (unseen), Go's at a host exit.
				resumeAfter(pc)
			}
		case ir.Jump:
			leaders[in.Target] = true
			if in.Target <= pc {
				entries[in.Target] = true
			}
		case ir.Branch:
			leaders[in.Target] = true
			if in.Target <= pc {
				entries[in.Target] = true
			}
			if goMakes(b, pc, in) {
				// A comparison Go makes at a host exit goes on where the
				// branch goes: after it, or at its target.
				resumeAt(pc + 1)
				if in.Target > pc {
					resumeAt(in.Target)
				}
			}
		case ir.Host, ir.Call:
			switch {
			case b.goesOn(pc):
				// A call Go makes goes on natively: Go leaves it only for
				// a throw, the runtime stopping, or the code to be compiled
				// again -- then the interpreter runs on to the next loop
				// header, as from V8's deoptimizations.
			case !resumes(pc):
			case b.inlined[pc] == nil && functionCalls(b.callsAt(pc)) && !b.resumed(pc+1):
				// A call of a function native code makes returns to it: Go
				// goes on after it only where the call left -- its callee
				// not one the code checks for -- which seldom happens, and
				// at few of a program's calls. Unlike it, a built-in's that
				// native code makes itself, such as push, leaves whenever
				// its fast path does not apply; and an inlined callee is the
				// code itself, whose exits -- an operation it leaves to Go
				// -- leave the code there as the code's own do, where they
				// keep their entries: those calls keep theirs, which made
				// lazily had also cost the loops around them what entries
				// give, values reloaded and unboxed where they come in
				// (AWFY's Queens: placeQueen's column held boxed through the
				// loop, its spills doubled). An entry after each call of a
				// function, its live slots loaded and merged in phis at
				// every join after it, had been a sixth of Typescript's
				// compiles, for a few dozen of its thousands of calls that
				// Go ever went on after. As V8's code is entered only at a
				// function's start and at its loops, there is none until Go
				// has gone on there (ResumeFeedback): the code is compiled
				// again with the entry then (Func's Unresumed).
				b.f.Unresumed = b.f.appendInt(b.f.Unresumed, int(p.Maps[pc+1].PC))
			default:
				resumeAfter(pc)
			}
		default:
			return fmt.Errorf("%w: %d at pc %d", ErrUnsupported, in.Op, pc)
		}
		switch {
		case in.Op == ir.Jump || in.Op == ir.Branch || in.Op == ir.Return || in.Op == ir.IterStep && !in.When || b.host(pc) && !b.goesOn(pc) || b.unfed(pc):
			leaders[pc+1] = true
		}
	}
	for pc0 := range b.madeCalls {
		// The closure is not made: nothing exits there, for Go to go on
		// after.
		if !looped(p, pc0+1) {
			entries[pc0+1] = false
		}
	}
	// A parameter list's prologue binds its parameters from what their
	// slots had at the function's start (ParamsDead): native code is never
	// entered inside it, where the slots are in the dead zone. Where it
	// leaves, the interpreter goes on with the call's arguments, and native
	// code is entered again at a loop after the prologue.
	dead, prologue := -1, 0
	looped := b.f.bools(len(p.Code) + 1)
	for pc, in := range p.Code {
		if (in.Op == ir.Jump || in.Op == ir.Branch) && in.Target <= pc {
			looped[in.Target] = true
		}
		switch {
		case !reachable(p, pc):
		case in.Op == ir.ParamsDead:
			if dead >= 0 || b.cur != b.root {
				return fmt.Errorf("%w: a second parameter prologue at pc %d", ErrUnsupported, pc)
			}
			dead, prologue = int(in.Key), pc+1
		case in.Op == ir.ParamInit || in.Op == ir.ParamDefault:
			if int(in.Key) >= dead {
				return fmt.Errorf("%w: a parameter bound outside its prologue at pc %d", ErrUnsupported, pc)
			}
			prologue = pc + 1
		}
	}
	for pc := 1; pc < prologue; pc++ {
		if slices.Contains(p.Entries, pc) {
			return fmt.Errorf("%w: a loop in a parameter list's prologue at pc %d", ErrUnsupported, pc)
		}
		entries[pc] = false
	}
	if !suspends {
		b.loopEntries(entries, looped)
	}
	for pc, entry := range entries {
		if entry && reachable(p, pc) {
			b.entryPCs = append(b.entryPCs, pc)
			leaders[pc] = true
		}
	}

	b.blockAt = b.f.blockList(len(p.Code) + 2)
	first := len(b.f.Blocks)
	leaders[len(p.Code)] = true
	for pc, leader := range leaders {
		if leader && reachable(p, pc) {
			b.blockAt[pc] = b.f.newBlock(pc)
		}
	}
	b.endOf = b.f.ints(blockRoom * len(b.f.Blocks))[:len(b.f.Blocks)]
	for _, blk := range b.f.Blocks[first:] {
		end := blockEnd(leaders, blk.PC)
		b.endOf[blk.ID] = end
		last := p.Code[end]
		if b.unseen(end) {
			// An operator whose operands met nothing: Go makes it at a
			// host exit, a branch's too, the interpreter going on.
			blk.Kind = BlockExit
			continue
		}
		switch last.Op {
		case ir.Jump:
			blk.Kind = BlockPlain
			b.edge(blk, b.jumpTo(last.Target))
		case ir.Branch:
			blk.Kind = BlockIf
			taken, fall := b.jumpTo(last.Target), b.blockAt[end+1]
			if last.When {
				b.edge(blk, taken)
				b.edge(blk, fall)
			} else {
				b.edge(blk, fall)
				b.edge(blk, taken)
			}
		case ir.Return:
			blk.Kind = BlockReturn
		case ir.IterStep:
			if b.host(end) {
				blk.Kind = BlockExit
				break
			}
			if last.When {
				// A destructuring's step, which goes on.
				blk.Kind = BlockPlain
				b.edge(blk, b.blockAt[end+1])
				break
			}
			// Done, to the loop's end; else on, with the value.
			blk.Kind = BlockIf
			b.edge(blk, b.blockAt[last.Target])
			b.edge(blk, b.blockAt[end+1])
		case ir.Host, ir.Call, ir.PropertyRead, ir.PropertyWrite, ir.ReferenceRead, ir.BindingRead, ir.BindingWrite, ir.BindingCheck,
			ir.ObjectLiteral, ir.FieldDefine, ir.ArrayLiteral, ir.StringConst, ir.BigIntConst, ir.TemplateObject, ir.UpvalueRead, ir.UpvalueWrite, ir.StringAdd, ir.StringConcat, ir.Rethrow,
			ir.Closure, ir.CloseUpvalues, ir.HasProperty, ir.DeleteProperty, ir.ArgumentRead, ir.NewTarget:
			if fr := b.inlined[end]; fr != nil {
				// Into the callee, whose returns go to the block after it.
				blk.Kind = BlockPlain
				fr.callBlock = blk
				break
			}
			if b.unfed(end) {
				// A property operation that deoptimizes at every receiver.
				blk.Kind = BlockExit
				break
			}
			if !b.host(end) {
				blk.Kind = BlockPlain
				b.edge(blk, b.blockAt[end+1])
				break
			}
			if len(b.callsAt(end)) != 0 {
				blk.Kind = BlockPlain
				b.edge(blk, b.blockAt[end+1])
				break
			}
			blk.Kind = BlockExit
		default:
			blk.Kind = BlockPlain
			b.edge(blk, b.blockAt[end+1])
		}
	}
	b.peelLoops(b.root, b.blockAt, b.inlined)
	frames := b.f.scr()
	b.frameOf = idTable(frames.frameOf, blockRoom*len(b.f.Blocks))[:len(b.f.Blocks)]
	frames.frameOf = b.frameOf
	for _, pc := range sortedKeysInto(b.inlined, b.f.ints(len(b.inlined))[:0]) {
		if cl := b.root.copyInlined[pc]; cl != nil {
			b.planInlined(cl, cl.cont)
		}
		b.planInlined(b.inlined[pc], b.blockAt[pc+1])
	}
	// Entry blocks load the live slots and go to the block for their PC.
	// One is there only for Go to go on at after an instruction it ran
	// (Entry's Resume) unless a loop's back edge goes there, the lowering
	// asks for it -- a handler, a generator's first resumption -- or it is
	// the start; and none is in a generator whose yields a loop's step
	// resumes natively, at the entries after them (Func's GenResumes). An
	// async function's resumption after an await where no entry is runs in
	// the interpreter (the VM's jitRegEnter).
	if b.fb != nil {
		b.f.entryFb, b.f.entryMaps = b.fb, p.Maps
	}
	for _, pc := range b.entryPCs {
		e := b.f.newBlock(-1)
		e.Kind = BlockPlain
		e.Generic = b.fb != nil && b.fb.EntryGeneric(int(p.Maps[pc].PC))
		b.edge(e, b.peeledAt(pc))
		resume := pc != 0 && !looped[pc] && !suspends && !slices.Contains(p.Entries, pc)
		osr := pc != 0 && looped[pc] && !suspends && !slices.Contains(p.Entries, pc) && !b.resumed(pc)
		b.f.Entries = b.f.appendEntry(b.f.Entries, Entry{PC: pc, Depth: p.Maps[pc].Depth, Block: e, Resume: resume, OSR: osr})
	}
	// A loop header is reached by an edge from a block at or after it, in
	// one frame: a callee's blocks have their own PCs, and its loops their
	// own headers (InlineCallsGiven).
	for _, blk := range b.f.Blocks {
		blk.Backedge = b.f.bools(len(blk.Preds))
		b.markBackedges(blk)
	}
	if b.f.FrameAt != 0 {
		b.f.FramePrices = b.f.FramePrices[:len(b.f.Inlined)]
	}
	b.f.InlinedCode = total.all
	b.f.InlineWork = b.f.InlineWork[:0]
	for pc, fr := range b.inlined {
		b.f.InlineWork = b.f.appendInlineWork(b.f.InlineWork, InlineWork{PC: pc, Instrs: siteWork(fr)})
	}
	slices.SortFunc(b.f.InlineWork, func(x, y InlineWork) int { return x.PC - y.PC })
	return nil
}

// siteWork is the instructions of what a call inlines whose frame is fr
// (Func's InlineWork): its frame's, or for a call of several functions,
// the mean of theirs.
func siteWork(fr *frame) int {
	if len(fr.poly) > 1 {
		n := 0
		for _, f := range fr.poly {
			n += frameWork(f)
		}
		return n / len(fr.poly)
	}
	return frameWork(fr)
}

// frameWork is the instructions of an inlined frame's program and of
// what its own calls inline (siteWork).
func frameWork(fr *frame) int {
	n := len(fr.p.Code)
	for _, c := range fr.inlined {
		n += siteWork(c)
	}
	return n
}

// loopEntries drops, of code that does not suspend, the entries at its
// loops' headers, entries[pc] for each PC: the function's code is entered
// at its start alone -- and where Go has gone on after what it ran -- so
// that what the code knows at a header, the shapes of what the loop does
// not change, is what it knew before it. A frame the interpreter runs in
// a loop goes on natively in code compiled apart for that loop (on-stack
// replacement): Func's FrameAt is its header, the code's one entry at a
// loop, and the code is entered only there, so that it has no entry --
// the start's, a resume's -- that a path from the header does not reach:
// the code before the loop is not built, and nothing merges at the header
// but what comes round the loop. A loop around it is left at its header
// (jumpTo): its back edge leaves to the interpreter's state there, and the
// frame goes on in code compiled for that loop, so that the header is the
// code's outermost loop and nothing but its own back edges reaches it.
// Each header with no entry is listed in
// Unentered, the code for a frame there compiled apart (the VM's
// jitRegLoopCode), and is none Go goes on at after what it ran
// (Unresumed): a frame there goes on in that code.
//
// A generator's code keeps an entry at every header: its resumptions
// enter it where its frames were suspended, inside its loops.
func (b *builder) loopEntries(entries, heads []bool) {
	p := b.p
	osr := -1
	for pc := 1; pc < len(p.Code); pc++ {
		if !heads[pc] || !reachable(p, pc) {
			continue
		}
		rpc := int(p.Maps[pc].PC)
		if osr < 0 && b.f.FrameAt != 0 && rpc == b.f.FrameAt {
			osr = pc
			b.osr = pc
			entries[pc] = true
			continue
		}
		if slices.Contains(p.Entries, pc) {
			continue
		}
		entries[pc] = false
		if !slices.Contains(b.f.Unentered, rpc) {
			b.f.Unentered = b.f.appendInt(b.f.Unentered, rpc)
		}
	}
	b.f.Unresumed = slices.DeleteFunc(b.f.Unresumed, func(rpc int) bool { return slices.Contains(b.f.Unentered, rpc) })
	if osr < 0 {
		return
	}
	// What a path from the header reaches, a throw's to the handler in
	// force where it is thrown.
	seen := b.f.bools(len(p.Code) + 1)
	work := []int{osr}
	seen[osr] = true
	for len(work) != 0 {
		pc := work[len(work)-1]
		work = work[:len(work)-1]
		in := p.Code[pc]
		next := [3]int{-1, -1, -1}
		switch {
		case in.Op == ir.Jump:
			next[0] = in.Target
		case in.Op == ir.Branch || in.Op == ir.IterStep && !in.When:
			next[0], next[1] = in.Target, pc+1
		case in.Op == ir.Return:
		default:
			next[0] = pc + 1
		}
		if (in.Op == ir.Jump || in.Op == ir.Branch) && in.Target < osr {
			// A loop around the header's: the code leaves at its header
			// (jumpTo), and builds nothing before the header.
			next[0] = -1
		}
		if pc < len(p.HandlerAt) && p.HandlerAt[pc] != 0 {
			next[2] = int(p.Handlers[p.HandlerAt[pc]-1].PC)
		}
		for _, q := range next {
			if q >= 0 && q < len(p.Code) && !seen[q] {
				seen[q] = true
				work = append(work, q)
			}
		}
	}
	for pc := range entries {
		if entries[pc] && !seen[pc] {
			entries[pc] = false
		}
	}
}

// markBackedges marks the edges into blk from blocks of its frame at or
// after it -- but a callee's start, which goes to its first block -- as a
// loop's back edges, and blk its header.
func (b *builder) markBackedges(blk *Block) {
	if b.dispatchedOf(blk) != nil || b.isThrough(blk) {
		// A check of which callee a call of several calls (planInlined),
		// reached from the call's block, or the check before it, at the
		// call's own PC -- or the call made natively past them: no loop's.
		return
	}
	if b.roleOf(blk) != 0 {
		// A peeled iteration's, which has no loop, or a leave.
		return
	}
	fr := b.frameAt(blk)
	for i, pred := range blk.Preds {
		if pred.PC >= 0 && blk.PC >= 0 && pred.PC >= blk.PC && b.frameAt(pred) == fr && (fr == b.root || pred != fr.start) && b.roleOf(pred) == 0 {
			blk.Backedge[i] = true
			blk.LoopHeader = true
		}
	}
}

// jumpTo is the block a jump of the root's to target goes to: target's,
// or, in code compiled for a loop (Func's FrameAt), where target is the
// header of a loop around the code's (loopEntries), a block that leaves
// there, to the interpreter's state at the header (roleLeave): a poll's
// exit (ir.BudgetExit), after which the frame goes on in code for that
// loop, where it has some.
func (b *builder) jumpTo(target int) *Block {
	if b.osr == 0 || target >= b.osr {
		return b.blockAt[target]
	}
	blk := b.planBlock(target, -1, nil, roleLeave)
	blk.Kind = BlockExit
	return blk
}

// The roles of blocks planning makes besides those of a frame's
// instructions (builder's role).
const (
	// roleLeave is a jump to a header that leaves there (jumpTo).
	roleLeave uint8 = 1 + iota
	// roleCopy is a block of a loop's peeled iteration (peel.go).
	roleCopy
	// rolePoll is a peeled iteration's back edge to its loop's header,
	// which polls there (peel.go).
	rolePoll
	// roleThrough is a bit on a block making a call of several natively
	// past its checks of the functions it inlines (planInlined).
	roleThrough uint8 = 1 << 7
	// roleMiss is a bit on such a block of a call in tail position in an
	// inlined frame, made with the frame kept (frame's missCalls).
	roleMiss uint8 = 1 << 6
)

// roleOf is blk's role, or 0 for a block of a frame's instructions.
func (b *builder) roleOf(blk *Block) uint8 {
	if blk.ID < len(b.role) {
		return b.role[blk.ID] &^ (roleThrough | roleMiss)
	}
	return 0
}

func (b *builder) isThrough(blk *Block) bool {
	return blk.ID < len(b.role) && b.role[blk.ID]&roleThrough != 0
}

// isMiss reports whether blk makes the call of its frame's missCalls.
func (b *builder) isMiss(blk *Block) bool {
	return blk.ID < len(b.role) && b.role[blk.ID]&roleMiss != 0
}

func (b *builder) setThrough(blk *Block) {
	for len(b.role) <= blk.ID {
		b.role = b.f.appendByte(b.role, 0)
	}
	b.role[blk.ID] |= roleThrough
}

// planBlock is a block planning makes at pc in fr, nil for the root
// frame, its instructions to end, with role.
func (b *builder) planBlock(pc, end int, fr *frame, role uint8) *Block {
	blk := b.f.newBlock(pc)
	for len(b.endOf) <= blk.ID {
		b.endOf = b.f.appendInt(b.endOf, 0)
	}
	b.endOf[blk.ID] = end
	if b.frameOf != nil || fr != nil {
		for len(b.frameOf) <= blk.ID {
			b.frameOf = append(b.frameOf, nil)
		}
		b.frameOf[blk.ID] = fr
	}
	if role != 0 {
		for len(b.role) <= blk.ID {
			b.role = b.f.appendByte(b.role, 0)
		}
		b.role[blk.ID] = role
	}
	return blk
}

func (b *builder) edge(from, to *Block) {
	if to == nil {
		panic("ssa: edge to an unreachable PC")
	}
	from.Succs = b.f.appendBlock(from.Succs, to)
	to.Preds = b.f.appendBlock(to.Preds, from)
}

// translate fills every block, sealing each once its predecessors are filled
// (Braun et al., "Simple and Efficient Construction of Static Single
// Assignment Form").
func (b *builder) translate() {
	n := len(b.f.Blocks)
	b.nextBlock = n
	sc0 := b.f.scr()
	b.defs.reset(sc0.defEntries, sc0.defSpare, 4*n)
	b.marks, b.phiArgs, b.dirtyLists, b.mergeDiff = sc0.marks, sc0.phiArgs[:0], sc0.dirtyLists[:0], sc0.mergeDiff[:0]
	b.translating = true
	defer func() {
		sc0.defEntries, sc0.defSpare = b.defs.entries, b.defs.spare
		clear(b.dirtyLists[:cap(b.dirtyLists)])
		sc0.marks, sc0.phiArgs, sc0.dirtyLists, sc0.mergeDiff = b.marks, b.phiArgs[:0], b.dirtyLists[:0], b.mergeDiff[:0]
	}()
	b.last = b.f.lastStates(blockRoom * n)[:n]
	b.sealed, b.filled = b.f.bools(blockRoom * n)[:n], b.f.bools(blockRoom * n)[:n]
	sc := b.f.scr()
	b.incomplete = idTable(sc.incomplete, blockRoom*n)[:n]
	sc.incomplete = b.incomplete

	// Reverse post-order from the entries, so that a block's forward
	// predecessors are filled before it.
	order := b.f.blockList(n)[:0]
	seen := b.f.bools(n)
	var visit func(*Block)
	visit = func(blk *Block) {
		if seen[blk.ID] {
			return
		}
		seen[blk.ID] = true
		for i := len(blk.Succs) - 1; i >= 0; i-- {
			visit(blk.Succs[i])
		}
		order = append(order, blk)
	}
	for i := len(b.f.Entries) - 1; i >= 0; i-- {
		visit(b.f.Entries[i].Block)
	}
	for i, j := 0, len(order)-1; i < j; i, j = i+1, j-1 {
		order[i], order[j] = order[j], order[i]
	}
	// Blocks no entry reaches are dropped; the others are kept in this
	// order, which every later pass walks (Func.Blocks).
	b.f.Blocks = append(b.f.Blocks[:0], order...)
	for _, blk := range b.f.Blocks {
		preds := blk.Preds[:0]
		backedge := blk.Backedge[:0]
		for i, pred := range blk.Preds {
			if seen[pred.ID] {
				preds = append(preds, pred)
				backedge = append(backedge, blk.Backedge[i])
			}
		}
		blk.Preds, blk.Backedge = preds, backedge
	}

	// A loop planned peeled has its own blocks filled before its copy's,
	// which translate meets first, and its copy dropped if they have no
	// guard for it to take out (decidePeel).
	b.dropped = sc.peelDropped[:0]
	b.peelRegions(seen)
	for i, blk := range order {
		if b.filled[blk.ID] || b.peelDropped(blk) {
			continue
		}
		if blk.ID < len(b.peelFirst) && b.peelFirst[blk.ID] != 0 {
			b.decidePeel(int(b.peelFirst[blk.ID])-1, order[i+1:])
			if b.peelDropped(blk) {
				continue
			}
		}
		if !b.reached(blk) {
			continue
		}
		b.fillOne(blk)
		b.splits = b.splits[:0]
	}
	for _, blk := range order {
		if !b.sealed[blk.ID] && !b.peelDropped(blk) {
			b.seal(blk)
		}
	}
	b.leaveUnreached()
	// The function's own loops whose copy stayed (Func's Peeled).
	for i := range b.peels {
		if pl := &b.peels[i]; pl.fr == b.root && !b.peelDropped(pl.first) {
			b.f.Peeled = b.f.appendInt(b.f.Peeled, int(pl.fr.p.Maps[pl.pc].PC))
		}
	}
	// Each block's frame and role are planning's, by the number the block
	// has until the blocks are numbered in their order, next.
	b.checkNumbers()
	b.keepsApart()
	for i, blk := range b.f.Blocks {
		blk.ID = i
	}
}

// fillOne fills blk and seals what its filling and its splits' let be
// sealed; the splits stay listed (builder's splits) for the caller.
func (b *builder) fillOne(blk *Block) {
	b.trySeal(blk)
	b.enter(b.frameAt(blk))
	b.fill(blk)
	b.enter(b.root)
	b.filled[blk.ID] = true
	for _, s := range blk.Succs {
		b.trySeal(s)
	}
	mark := b.peelOf(blk)
	for _, s := range b.splits {
		b.filled[s.ID] = true
		if mark != 0 {
			// Of a loop planned peeled, as the block split.
			b.peelIn = growInt32At(b.peelIn, s.ID)
			b.peelIn[s.ID] = mark
			pl := &b.peels[mark-1]
			pl.blocks = b.f.appendBlock(pl.blocks, s)
		}
		for _, t := range s.Succs {
			b.trySeal(t)
		}
	}
}

func (b *builder) trySeal(blk *Block) {
	if b.sealed[blk.ID] {
		return
	}
	for _, p := range blk.Preds {
		if !b.filled[p.ID] {
			return
		}
	}
	b.seal(blk)
}

// slotPhi is a phi a block made for a slot before it was sealed.
type slotPhi struct {
	slot int
	phi  *Value
}

func (b *builder) seal(blk *Block) {
	// Slot by slot: completing a phi can make others, and their numbers
	// must not vary from one build to the next.
	pending := b.incomplete[blk.ID]
	slices.SortFunc(pending, func(x, y slotPhi) int { return x.slot - y.slot })
	for _, p := range pending {
		b.addPhiOperands(p.slot, p.phi)
	}
	b.incomplete[blk.ID] = nil
	b.sealed[blk.ID] = true
}

// assign is an instruction's write of a slot, which Func.Written records;
// write is also how reads record the phis they make.
func (b *builder) assign(slot int, blk *Block, v *Value) {
	if slot < len(b.f.written) {
		b.f.written[slot] = true
	}
	if b.cur == b.root && b.p.IsCaptured(slot) {
		b.storeCaptured(blk, slot, v)
	} else if b.cur == b.root && b.p.Homed(slot) {
		b.storeHome(blk, slot, v)
	}
	b.write(slot, blk, v)
}

// storeHome writes v, a parameter's new value, to the parameter's slot in
// the frame as well (ir.Program's HomeParams), where legacy
// Function.arguments reads it from another activation while this code
// runs: the frame slot of a captured local without cells of its own
// (cellOf), exiting, if it must, to the root frame's state. What was read
// of the slot before is a cell's (loadHome), kept where it is still used.
func (b *builder) storeHome(blk *Block, slot int, v *Value) {
	st := b.rootState()
	cell := b.f.newValue(blk, OpLocalCell, Source)
	cell.Index = slot
	w := b.f.newValue(blk, OpPropWrite, None, cell, v)
	w.Aux, w.State = int(ir.HostExit), st
	st.addUse()
	w.Key, w.Upvalue = localKey(slot), true
}

// loadHome is parameter slot, one the code writes to the frame as it
// assigns it (storeHome), read from there at an entry, blk.
func (b *builder) loadHome(blk *Block, slot int) *Value {
	cell := b.f.newValue(blk, OpLocalCell, Source)
	cell.Index = slot
	v := b.f.newValue(blk, OpLoadCell, Tagged, cell)
	v.Shadow = cell
	return v
}

func (b *builder) write(slot int, blk *Block, v *Value) {
	b.found(slot, blk, v)
	// For the block's next state to read again (stateSlots).
	ls := &b.last[blk.ID]
	ls.dirty = b.f.appendInt32(ls.dirty, int32(slot))
}

// found is write without the listing: readVar's record of what it found,
// the slot's value there as it was -- a slot a state names, the state's
// read found already, and one it does not the next state's liveness
// names apart (stateSlots).
func (b *builder) found(slot int, blk *Block, v *Value) {
	b.defs.put(blk.ID, slot, v)
	if blk == b.curDefBlk && uint(slot) < uint(len(b.curDefMark)) {
		b.curDef[slot] = v
		b.curDefMark[slot] = b.curDefGen
	}
}

func (b *builder) setCurDefBlock(blk *Block) {
	if b.curDefBlk == blk {
		return
	}
	b.curDefBlk = blk
	n := b.nslots
	if len(b.curDefMark) < n {
		b.curDef = b.f.refsOf(n)
		b.curDefMark = b.f.int32s(n)
		b.curDefGen = 1
		return
	}
	b.curDefGen++
	if b.curDefGen == 0 {
		clear(b.curDefMark)
		b.curDefGen = 1
	}
}

// dispatchedEntry is a block that checks for a callee of a call of
// several, and the callee's frame.
type dispatchedEntry struct {
	_   [0]func()
	blk *Block
	fr  *frame
}

// dispatchedOf is the callee whose check blk is, if it is one
// (builder's dispatched): found by its ID, as the checks are made in
// order of their blocks' IDs, each block made as its check is listed.
func (b *builder) dispatchedOf(blk *Block) *frame {
	d := b.dispatched
	i, _ := slices.BinarySearchFunc(d, blk.ID, func(e dispatchedEntry, id int) int { return e.blk.ID - id })
	if i < len(d) && d[i].blk == blk {
		return d[i].fr
	}
	return nil
}

// read is slot's value in blk: a captured binding marked stale there
// (reloadUpvalues) is loaded from its cell, where the instruction being
// built reads it, and exits, if a guard unboxes it, to that instruction's
// state -- not to the one after the call that made it stale, which the
// instructions between would be done again from. Loaded as each call left
// it, every binding at every call, a function of hundreds of bindings and
// a thousand calls -- RegExp's run blocks -- made hundreds of thousands
// of loads, most dead, and its compile a hundred megabytes.
func (b *builder) read(slot int, blk *Block) *Value {
	v := b.readVar(slot, blk)
	if v.Op != OpUpvalueStale {
		return v
	}
	var st *FrameState
	if blk == b.here && (b.fb == nil || !b.fb.Generic(b.herePC)) {
		st = b.state(blk, b.herePC)
	}
	v = b.loadUpvalue(blk, v.Index, st)
	b.write(slot, blk, v)
	return v
}

// readVar is slot's value in blk, as SSA construction finds it (Braun et
// al.): a captured binding's stale marker as it is.
func (b *builder) readVar(slot int, blk *Block) *Value {
	var cv *Value
	if blk == b.curDefBlk && uint(slot) < uint(len(b.curDefMark)) && b.curDefMark[slot] == b.curDefGen {
		cv = b.curDef[slot]
	} else if cv = b.defs.get(blk.ID, slot); cv != nil && blk == b.curDefBlk && uint(slot) < uint(len(b.curDefMark)) {
		b.curDef[slot] = cv
		b.curDefMark[slot] = b.curDefGen
	}
	if cv != nil {
		if cv.Block == &markBlock {
			// Reached again while its predecessors are read: a loop's,
			// whose phi this is, its arguments those reads find.
			cv = b.newPhiID(blk, cv.ID, slot)
			b.found(slot, blk, cv)
		}
		return cv
	}
	if ls := &b.last[blk.ID]; ls.s != nil && slot >= ls.fr.base && slot < ls.fr.base+ls.n {
		// The value the block's last state has, which nothing wrote since
		// (a write is a definition): a state that shares another's slots
		// does not read those that cannot have changed (stateSlots), and
		// its block need not look for them where they were defined.
		if v := ls.s.Slot(slot); v != nil {
			b.found(slot, blk, v)
			return v
		}
	}
	var v *Value
	switch {
	case !b.sealed[blk.ID]:
		v = b.newPhi(blk, slot)
		b.incomplete[blk.ID] = b.f.appendSlotPhi(b.incomplete[blk.ID], slotPhi{slot, v})
	case len(blk.Preds) == 1:
		v = b.readVar(slot, blk.Preds[0])
	case len(blk.Preds) == 0 && slot < 0:
		// A heap's base or length at an entry, which loads it where it is
		// read (heapRead).
		v = b.heapEntryStale(slot)
	case len(blk.Preds) == 0 && blk.PC < 0 && slot < blk.Header.Len():
		// A local an entry did not load, as the interpreter's liveness has
		// it dead there (fill): the frame's, as an entry loads it.
		if b.root.p.Homed(slot) {
			v = b.loadHome(blk, slot)
		} else {
			v = b.entryLoad(blk, slot)
		}
	case len(blk.Preds) == 0:
		// A slot read where nothing defined it: an operand slot past an
		// entry's depth. The slot IR never reads one; this keeps the form
		// total.
		v = b.constIn(blk, ir.Value{Kind: ir.Undefined})
	default:
		v = b.mergeVar(slot, blk)
	}
	if slot < 0 && v.Op == OpPhi {
		v.Type = Ptr
	}
	b.found(slot, blk, v)
	return v
}

// markBlock is the block of mergeVar's marks, which no value is of.
var markBlock Block

// mergeVar is slot's value in blk, sealed, of several predecessors: the
// value they all have, or a phi of theirs (Braun et al.'s marker
// algorithm). The block is marked while they are read, and a read that
// reaches it again, round a loop, makes its phi then; else the phi is
// made only where they differ. A phi made for every slot a block's first
// state names, at every block of several predecessors, had made a
// function of n values live across m branches' ends take n·m phis, nearly
// all of them one value's, which Optimize took away.
func (b *builder) mergeVar(slot int, blk *Block) *Value {
	// The mark holds the ID the phi is given, if it is made: the one it
	// had when it was made before the reads.
	if b.markDepth == len(b.marks) {
		b.marks = append(b.marks, &Value{})
	}
	mark := b.marks[b.markDepth]
	mark.Block = &markBlock
	b.markDepth++
	mark.ID = b.f.nextID
	b.f.nextID++
	b.found(slot, blk, mark)
	at := len(b.phiArgs)
	for _, p := range blk.Preds {
		a := b.readVar(slot, p)
		if a.Op == OpUpvalueStale && slot >= 0 {
			// The binding as the predecessor leaves it, from its cell.
			a = b.reloadStale(p, slot, a)
		}
		b.phiArgs = append(b.phiArgs, a)
		b.phiArgsTop = max(b.phiArgsTop, len(b.phiArgs))
	}
	args := b.phiArgs[at:]
	phi := b.defs.get(blk.ID, slot)
	if slot < 0 {
		// A heap's base or length: the one value its predecessors all
		// have, or else loaded here (heapMerge), never a phi.
		v := b.heapMerge(blk, slot, phi, mark, args)
		b.phiArgs = b.phiArgs[:at]
		b.markDepth--
		return v
	}
	if phi == mark {
		phi = nil
		same := true
		for _, a := range args[1:] {
			same = same && a == args[0]
		}
		if same {
			v := args[0]
			b.phiArgs = b.phiArgs[:at]
			b.markDepth--
			return v
		}
		phi = b.newPhiID(blk, mark.ID, slot)
		if slot < 0 {
			phi.Type = Ptr
		}
	}
	phi.Args = b.f.refsOf(len(args))[:0]
	for _, a := range args {
		a.Uses++
		phi.Args = append(phi.Args, a)
	}
	b.phiArgs = b.phiArgs[:at]
	b.markDepth--
	return phi
}

// newPhi is a phi of slot at the start of blk, marked with the captured
// binding the slot is, if it is one (Value's Binding).
func (b *builder) newPhi(blk *Block, slot int) *Value {
	v := b.f.alloc(Value{Op: OpPhi, Type: Tagged, Binding: b.bindingOf(slot), Block: blk})
	prepend(b.f, blk, v)
	return v
}

// bindingOf is Value's Binding for a phi of slot: which binding's cell
// (cellOf) the slot is the value of, or 0 for a slot that is no captured
// binding's, or a captured local's without a cell of its own. The
// bindings' slots are the root frame's: a heap's are below 0 (heapSlot),
// an inlined frame's past them all.
func (b *builder) bindingOf(slot int) int32 {
	p := b.root.p
	switch {
	case slot >= p.UpvalueBase && slot < p.UpvalueBase+p.Upvalues:
		return int32(2*(slot-p.UpvalueBase)) + 1
	case p.Cells && slot >= 0 && slot < p.UpvalueBase && p.IsCaptured(slot):
		return int32(2*cellIndex(p, slot)) + 2
	}
	return 0
}

// newPhiID is newPhi numbered id, an ID taken before (mergeVar).
func (b *builder) newPhiID(blk *Block, id, slot int) *Value {
	v := b.newPhi(blk, slot)
	b.f.nextID--
	v.ID = id
	return v
}

// prepend puts v first in blk's values.
func prepend(f *Func, blk *Block, v *Value) {
	blk.Values = f.appendValue(blk.Values, nil)
	copy(blk.Values[1:], blk.Values)
	blk.Values[0] = v
}

func (b *builder) addPhiOperands(slot int, phi *Value) {
	preds := phi.Block.Preds
	if slot < 0 {
		// A loop header's heap base or length: the one value its
		// predecessors have but the phi, or loaded here (heapMerge).
		at := len(b.phiArgs)
		for _, p := range preds {
			b.phiArgs = append(b.phiArgs, b.readVar(slot, p))
			b.phiArgsTop = max(b.phiArgsTop, len(b.phiArgs))
		}
		b.heapMerge(phi.Block, slot, phi, nil, b.phiArgs[at:])
		b.phiArgs = b.phiArgs[:at]
		return
	}
	if phi.Args == nil {
		phi.Args = b.f.refsOf(len(preds))[:0]
	}
	for _, p := range preds {
		a := b.readVar(slot, p)
		if a.Op == OpUpvalueStale {
			// The binding as the predecessor leaves it, from its cell.
			a = b.reloadStale(p, slot, a)
		}
		a.Uses++
		phi.Args = append(phi.Args, a)
	}
}

// constIn makes a tagged constant at the start of a block.
func (b *builder) constIn(blk *Block, c ir.Value) *Value {
	v := b.f.alloc(Value{Op: OpConst, Type: Tagged, Const: c, Block: blk})
	prepend(b.f, blk, v)
	return v
}

// equality is an Eq or Ne as a bool, of any two values: with null or
// undefined (nullish), or as OpEqTagged compares them. It returns nil for
// any other operation.
func (b *builder) equality(blk *Block, in ir.Instruction, operand func(ir.Operand) *Value, gd *guarder) *Value {
	if in.Operator != ir.Eq && in.Operator != ir.Ne {
		return nil
	}
	if c := b.nullish(blk, in, operand, gd); c != nil {
		return c
	}
	c := gd.guard(OpEqTagged, Bool, ir.HostExit, operand(in.Left), operand(in.Right))
	if in.Strict {
		c.Index = 1
	}
	if in.Operator == ir.Ne {
		c = b.f.newValue(blk, OpNot, Bool, c)
	}
	return c
}

// nullish is an Eq or Ne with null or undefined, as a bool, whatever the
// other operand is: compared natively, rather than taken for a number.
// It returns nil for any other comparison.
func (b *builder) nullish(blk *Block, in ir.Instruction, operand func(ir.Operand) *Value, gd *guarder) *Value {
	if in.Operator != ir.Eq && in.Operator != ir.Ne {
		return nil
	}
	isNullish := func(v *Value) bool {
		return v.Op == OpConst && (v.Const.Kind == ir.Null || v.Const.Kind == ir.Undefined)
	}
	x, y := operand(in.Left), operand(in.Right)
	if isNullish(x) {
		x, y = y, x
	}
	if !isNullish(y) {
		return nil
	}
	var c *Value
	if in.Strict {
		c = b.f.newValue(blk, OpStrictNullish, Bool, x)
		if y.Const.Kind == ir.Undefined {
			c.Aux = 1
		}
	} else {
		c = gd.guard(OpLooseNullish, Bool, ir.HostExit, x)
	}
	if in.Operator == ir.Ne {
		c = b.f.newValue(blk, OpNot, Bool, c)
	}
	return c
}

// stateFrame is what a state at a PC of a frame's code names: of the n
// slots from base, those live there (ir.Program's LiveAt) and, for the
// function's own frame (own), not a captured binding's nor a captured
// local's, which are in their cells; and forced, past base, live or not,
// or -1.
type stateFrame struct {
	p        *ir.Program
	base, n  int
	own      bool
	forced   int
	function bool
}

// excluded reports whether no state of the frame names slot i past its
// base.
func (sf *stateFrame) excluded(i int) bool {
	p := sf.p
	if p.Origin != nil && i >= p.Regs {
		// Register code's slots past its registers -- its captured
		// bindings', in their cells, and its expansions' scratch, live
		// only inside one register instruction -- which the register
		// frame has no place for (ir.Program's Regs).
		return true
	}
	return sf.own && (i >= p.UpvalueBase && i < p.UpvalueBase+p.Upvalues || p.IsCaptured(i))
}

// liveEnd is how many of n slots the liveness says which of: those past
// it are live wherever they are.
func (sf *stateFrame) liveEnd(n int) int {
	if sf.p.Live == nil {
		return 0
	}
	return min(n, sf.p.Live.N)
}

// names reports whether a state at pc, of n slots past the base, names
// slot i past it.
func (sf *stateFrame) names(pc, n, i int) bool {
	if i == sf.forced || i == 0 && sf.function {
		return true
	}
	if i >= n || sf.excluded(i) {
		return false
	}
	if i < sf.liveEnd(n) {
		return sf.p.Live.Has(pc, i)
	}
	return true
}

// slotsAt lists in l, in order, the slots past sf's base that a state at
// pc, of n slots past it, names. Found from the liveness's set there,
// slot by slot: a state's slots are some three times as many as it
// names.
func (sf *stateFrame) slotsAt(l []int32, pc, n int) []int32 {
	liveEnd := sf.liveEnd(n)
	if liveEnd > 0 {
		if m, ok := sf.p.Live.SlotsMask(pc); ok {
			for m != 0 {
				i := bits.TrailingZeros64(m)
				if i >= liveEnd {
					break
				}
				m &= m - 1
				if !sf.excluded(i) {
					l = append(l, int32(i))
				}
			}
		} else {
			for i := range sf.p.Live.Slots(pc) {
				if i >= liveEnd {
					break
				}
				if !sf.excluded(i) {
					l = append(l, int32(i))
				}
			}
		}
	}
	for i := liveEnd; i < n; i++ {
		if !sf.excluded(i) {
			l = append(l, int32(i))
		}
	}
	if sf.forced >= 0 {
		if at, found := slices.BinarySearch(l, int32(sf.forced)); !found {
			l = slices.Insert(l, at, int32(sf.forced))
		}
	}
	if sf.function && (len(l) == 0 || l[0] != 0) {
		l = slices.Insert(l, 0, 0)
	}
	return l
}

// slotsChanged lists in l, in order, the slots past sf's base whose
// value in a state at pc1, of n1 slots past it, may not be what one at
// pc0, of n0, has: those written since (dirty, by the builder's slot),
// and those one names and the other may not -- the liveness's sets told
// apart, where their trees differ, and the slots between the two's ends.
func (sf *stateFrame) slotsChanged(l []int32, pc0, n0, pc1, n1 int, dirty ...[]int32) []int32 {
	top := max(n0, n1)
	for _, d := range dirty {
		for _, x := range d {
			if i := int(x) - sf.base; i >= 0 && i < top {
				l = append(l, int32(i))
			}
		}
	}
	le0, le1 := sf.liveEnd(n0), sf.liveEnd(n1)
	if lo := min(le0, le1); lo > 0 && pc0 != pc1 {
		if m, ok := sf.p.Live.ChangedMask(pc0, pc1); ok {
			for m != 0 {
				i := bits.TrailingZeros64(m)
				if i >= lo {
					break
				}
				m &= m - 1
				l = append(l, int32(i))
			}
		} else {
			for i := range sf.p.Live.Changed(pc0, pc1) {
				if i >= lo {
					break
				}
				l = append(l, int32(i))
			}
		}
	}
	for i := min(le0, le1); i < max(le0, le1); i++ {
		l = append(l, int32(i))
	}
	for i := min(n0, n1); i < top; i++ {
		l = append(l, int32(i))
	}
	switch len(l) {
	case 0, 1:
		return l
	case 2:
		if l[0] == l[1] {
			return l[:1]
		}
		if l[0] > l[1] {
			l[0], l[1] = l[1], l[0]
		}
		return l
	}
	slices.Sort(l)
	return slices.Compact(l)
}

// lastState is the last state frameState made in a block: of frame fr,
// at pc, of n slots past the frame's base; and dirty, the slots written
// in the block since, or since it began.
type lastState struct {
	s     *FrameState
	fr    *frame
	pc, n int
	dirty []int32
}

// stateSlots gives s, the state at pc in blk of the frame being
// translated, the values of the slots sf names, and below sf's base
// call's: each read, in order, as SSA construction finds it (read). A
// state is made from the last its block made, or, the block's first,
// from the last of its only predecessor: it shares their nodes
// (slots.go), and reads again only the slots written since or named by
// one and not the other. A slot both name that nothing wrote since has
// the value it had, which a read finds again and makes nothing for --
// the last state's read left it in the block, or in the predecessor,
// where the block's read finds it -- so that what the reads make, and in
// which order, is what reading every slot made. A state made while
// another is (read's loads of captured bindings) reads every slot.
func (b *builder) stateSlots(s *FrameState, blk *Block, pc int, sf *stateFrame, call *FrameState) {
	f := b.f
	s.n = sf.base + sf.n
	f.openEdit()
	nested := b.stating
	b.stating = true
	var from *lastState
	dirty := b.dirtyLists[:0]
	if !nested {
		ls := &b.last[blk.ID]
		switch {
		case ls.s != nil:
			if ls.fr == b.cur {
				from, dirty = ls, append(dirty, ls.dirty)
			}
		case b.sealed[blk.ID] && len(blk.Preds) == 1:
			if from, dirty = b.lastOf(blk.Preds[0], dirty); from != nil {
				dirty = append(dirty, ls.dirty)
			}
		case b.sealed[blk.ID]:
			if from, dirty = b.mergeFrom(blk, dirty); from != nil {
				dirty = append(dirty, ls.dirty)
			}
		}
		if from != nil && (from.s.Args != 0 || from.s.Virtual != 0) {
			from = nil
		}
	}
	b.dirtyLists = dirty[:0]
	// The list is the state's own while it reads, as a state made inside
	// lists its own.
	l := b.named[:0]
	b.named = nil
	var pc0, n0 int
	if from != nil {
		s.shareSlots(from.s)
		pc0, n0 = from.pc, from.n
		l = sf.slotsChanged(l, pc0, n0, pc, sf.n, dirty...)
	} else {
		if call != nil {
			s.shareSlots(call)
		}
		l = sf.slotsAt(l, pc, sf.n)
	}
	if !nested {
		// What is written from here on is the next state's to read.
		b.last[blk.ID].dirty = b.last[blk.ID].dirty[:0]
	}
	for _, ix := range l {
		i := int(ix)
		if from != nil && !sf.names(pc, sf.n, i) {
			f.setSlot(s, sf.base+i, nil)
			continue
		}
		v := b.read(sf.base+i, blk)
		if sf.own && b.words != nil && b.words[v] != nil {
			// An operator made on low bits alone (wraps) has no value an
			// exit could write: its guards exit to the state before it.
			panic("ssa: a BigInt's low bits in a frame state")
		}
		f.setSlot(s, sf.base+i, v)
	}
	b.named = l[:0]
	b.stating = nested
	if !nested {
		ls := &b.last[blk.ID]
		ls.s, ls.fr, ls.pc, ls.n = s, b.cur, pc, sf.n
	}
}

// mergeFrom is the state a sealed block of several predecessors makes its
// first from, and the lists of the slots to read again, after dirty: its
// first predecessor's last state (lastOf), if each predecessor has one of
// the frame being translated; and those read again are the slots written
// in any since its last state and those whose values the last states do
// not agree on, found where their trees differ. A slot named alike by
// every one, which none wrote since, has that value in the block, which a
// read would find again without making anything (mergeVar): a function of
// n values live across m blocks of several predecessors had read all n at
// each, n·m reads and as many definitions.
func (b *builder) mergeFrom(blk *Block, dirty [][]int32) (*lastState, [][]int32) {
	first, dirty := b.lastOf(blk.Preds[0], dirty)
	if first == nil {
		return nil, dirty
	}
	diff := b.mergeDiff[:0]
	for _, p := range blk.Preds[1:] {
		var pl *lastState
		if pl, dirty = b.lastOf(p, dirty); pl == nil {
			return nil, dirty
		}
		if pl.s != first.s {
			diffSlots(first.s, pl.s, func(i int) { diff = append(diff, int32(i)) })
		}
	}
	b.mergeDiff = diff
	return first, append(dirty, diff)
}

// lastOf is the last state of the frame being translated that holds at
// blk's end, blk being filled or sealed, and the lists of the slots written
// since, after dirty: blk's own last state, or, for a block that made none
// and has one predecessor, sealed, that predecessor's (a block of a jump
// alone); nil where there is none, or it is a prologue's or a home's.
func (b *builder) lastOf(blk *Block, dirty [][]int32) (*lastState, [][]int32) {
	for {
		ls := &b.last[blk.ID]
		if ls.s != nil {
			if ls.fr != b.cur || ls.s.Args != 0 || ls.s.Virtual != 0 {
				return nil, dirty
			}
			return ls, append(dirty, ls.dirty)
		}
		if !b.sealed[blk.ID] || len(blk.Preds) != 1 {
			return nil, dirty
		}
		dirty = append(dirty, ls.dirty)
		blk = blk.Preds[0]
	}
}

// state captures the frame at a PC: every live slot's current value. Inside
// an inlined callee it is the caller's at the call and the callee's
// (InlineState).
func (b *builder) state(blk *Block, pc int) *FrameState {
	if b.atomic && b.atomicErr == nil {
		b.atomicErr = fmt.Errorf("ssa: register pc %d: an exit after the instruction committed", b.p.Origin[pc])
	}
	if fr := b.cur; fr != b.root && fr.site.Restart {
		// Go makes the call over again (InlineSite's Restart): the
		// caller's state at it, a copy, its slots shared.
		call := fr.call
		s := b.f.newState(FrameState{PC: call.PC, Depth: call.Depth, Site: call.Site, Inline: call.Inline, Args: call.Args})
		s.shareSlots(call)
		s.n = call.n
		return s
	}
	return b.frameState(blk, pc)
}

// frameState is the state at pc in the frame being translated, its
// callers' at their calls below it.
func (b *builder) frameState(blk *Block, pc int) *FrameState {
	depth := b.p.Maps[pc].Depth
	if fr := b.cur; fr != b.root {
		call := fr.call
		s := b.f.newState(FrameState{PC: call.PC, Depth: call.Depth, Site: call.Site})
		// The callee's locals live there, as the caller's below.
		sf := stateFrame{p: b.p, base: fr.base, n: b.p.Locals + depth, forced: -1}
		if fr.site.Window {
			// A register callee's receiver, its window's register 1, live
			// or not, as an inlined frame's state names it (InlineState's
			// ThisSlot): Go makes a construction's
			// result of it where the callee returns no object, and the
			// frame it makes of the level has it as its this, which a
			// stack trace names the frame by -- left out where the callee
			// did not read it, the frame had whatever the window held
			// ("Number.leaf" for "Leaf.leaf").
			sf.forced = 1
		}
		// A callee checked by its code (InlineSite's ByCode): its function,
		// register 0, live or not, which Go makes its frame of.
		sf.function = fr.site.ByCode != 0
		b.stateSlots(s, blk, pc, &sf, call)
		s.Inline = b.f.inlineState(InlineState{Parent: call.Inline, Closure: fr.site.Closure, Callee: fr.site.Callee, Base: fr.base, Locals: b.p.Locals, ThisSlot: fr.site.ThisSlot,
			PC: b.p.Maps[pc].PC, Depth: depth, Site: pc})
		b.markLearned(s, pc)
		if fr.site.Arguments || fr.site.ReadsArguments {
			s.Inline.Args = uint64(len(fr.args)+1)<<32 | uint64(fr.base-fr.argSlot)
		}
		if fr.site.Window {
			s.Inline.Shown = 1
			if b.p.ShownParams {
				s.Inline.Shown += b.p.Params
			}
		}
		b.prologueArgs(s, fr, pc)
		return s
	}
	s := b.f.newState(FrameState{PC: b.p.Maps[pc].PC, Depth: depth, Site: pc})
	b.markLearned(s, pc)
	// Not a local the interpreter writes before it reads from here: not
	// written, nor kept alive for the exit, as V8 leaves dead registers out
	// of a frame state. Nor a captured binding, which is in its cell.
	sf := stateFrame{p: b.p, n: b.p.Locals + depth, own: true, forced: -1}
	b.stateSlots(s, blk, pc, &sf, nil)
	b.prologueArgs(s, b.root, pc)
	return s
}

// prologueArgs adds to s, the state at pc in fr's code, the arguments of
// fr's call past its operands, where pc is inside its parameter list's
// prologue after ParamsDead (ir.Program's PrologueArgs): the interpreter,
// going on there, binds the parameters still in the dead zone from them,
// which a frame Go makes of a native or an inlined callee's has nowhere
// else.
func (b *builder) prologueArgs(s *FrameState, fr *frame, pc int) {
	n, inSlots, ok := fr.p.PrologueAt(pc)
	if !ok || inSlots || len(fr.paramArgs) != n {
		return
	}
	at := s.n
	s.n, s.Args = at+n, n
	for i, v := range fr.paramArgs {
		b.f.setSlot(s, at+i, v)
	}
}

func (b *builder) fill(blk *Block) {
	b.setCurDefBlock(blk)
	f := b.f
	if x := b.dispatchedOf(blk); x != nil {
		b.fillDispatch(blk, x)
		return
	}
	if fr := b.cur; fr != b.root && blk == fr.start {
		for s, v := range fr.init {
			b.write(fr.base+s, blk, v)
		}
		return
	}
	if blk.PC < 0 {
		e, _ := f.entryForBlock(blk)
		h := f.newState(FrameState{PC: b.p.Maps[e.PC].PC, Depth: e.Depth, Site: -1})
		h.n = b.p.Locals + e.Depth
		blk.Header = h
		// A local the interpreter writes before it reads from here is not
		// loaded, as frame states leave it out: an entry's state names a
		// slot's own load, which an exit leaves as it is, and the load had
		// been dead but for that. Read anyway, it is loaded then (read).
		// Nor is a captured binding's slot, as frame states leave it out:
		// the binding is in its cell, read there where it is read
		// (reloadUpvalues), and the VM's frame has no slot for it. Loaded
		// at every entry, a function of many bindings and many calls made
		// a load of each at each, that the entry's state alone kept:
		// RegExp's runBlock11, 34,767 of them.
		sf := stateFrame{p: b.p, n: h.n, own: true, forced: -1}
		l := sf.slotsAt(b.named[:0], e.PC, h.n)
		f.openEdit()
		for _, ix := range l {
			i := int(ix)
			v := b.entryLoad(blk, i)
			b.write(i, blk, v)
			f.setSlot(h, i, v)
		}
		b.named = l[:0]
		if b.cur == b.root {
			// The state the block's next is made from (stateSlots).
			b.last[blk.ID] = lastState{s: h, fr: b.root, pc: e.PC, n: h.n, dirty: b.last[blk.ID].dirty[:0]}
		}
		if b.p.Cells && b.cur == b.root {
			// Its captured locals' cells, made at each entry (GoCells), as
			// V8's code allocates a function's context: a call of Go that
			// exits, refused, to the entry's state.
			call := f.newValue(blk, OpCall, Tagged)
			call.Aux, call.State = int(ir.HostExit), blk.Header
			site := f.callSite(CallSite{Go: GoCells, ThisSlot: -1})
			if fb, ok := b.fb.(CellsFeedback); ok {
				if pool, cells, ok := fb.CellsPool(); ok {
					site.Pool, site.Captures = pool, cells
				}
			}
			f.cache(call).Calls, call.Index = f.siteOf(site), 0
		}
		if b.cur == b.root && b.p.HomeParams != nil {
			// A parameter the code writes to its slot as it assigns it
			// (storeHome) is read as a captured local is, from the slot as a
			// cell: a reference used past the assignment is kept then, where
			// a slot's own load is taken to be there for good.
			for _, ix := range l {
				if i := int(ix); b.p.Homed(i) && !b.p.IsCaptured(i) {
					b.write(i, blk, b.loadHome(blk, i))
				}
			}
		}
		// A captured binding is what its cell holds, which native code
		// assigns (ir.UpvalueWrite).
		b.reloadUpvalues(blk)
		return
	}
	if b.roleOf(blk) == rolePoll {
		// A peeled iteration's back edge, which counts toward the back
		// edges' budget as the interpreter's does (peel.go).
		v := f.newValue(blk, OpPoll, None)
		v.Aux, v.State = int(ir.HostExit), b.state(blk, blk.PC)
		return
	}
	if b.roleOf(blk) == roleLeave {
		// The header of a loop around the code's: left there (jumpTo).
		blk.State, blk.ExitKind = b.state(blk, blk.PC), ir.BudgetExit
		blk.State.Site = -1
		return
	}
	if blk.LoopHeader {
		blk.Header = b.state(blk, blk.PC)
		blk.Header.Site = -1
	}
	if d, ok := b.stepOn[blk]; ok {
		// The register a register loop's step writes where the loop
		// goes on (iterStep). A captured one is stored to its cell,
		// exiting to the root frame's state here (storeCaptured): the
		// block's own, at its first instruction. The state the last
		// instruction translated left was another block's -- the code
		// past the loop, which is filled before the loop's body -- and
		// named values that do not dominate the body.
		delete(b.stepOn, blk)
		if len(blk.Preds) != 1 {
			panic("ssa: a register loop step's block is reached from elsewhere")
		}
		b.rootSt, b.rootBlk, b.rootPC = nil, blk, blk.PC
		b.assign(d.slot, blk, d.v)
	}
	end := b.endOf[blk.ID]
	if b.cur == b.root && blk.PC == 0 && b.p.Origin != nil && !looped(b.p, 0) && !b.isThrough(blk) {
		// Register code's start, where a call enters it -- a native
		// caller's above all, which no interpreter's call counts -- polls
		// as a back edge does (OpPoll): a recursion that runs natively, no
		// loop in it, is checked for cancellation, its deadline and the
		// memory limit as the interpreter's calls are.
		v := b.f.newValue(blk, OpPoll, None)
		v.Aux, v.State = int(ir.HostExit), b.state(blk, 0)
		b.startPoll = v
	}
	// BigInt operators made on their low bits end in their block (wraps).
	b.region, b.words = nil, nil
	for pc := blk.PC; pc <= end; pc++ {
		b.atomicInstruction(blk, pc)
		if b.next != nil {
			// The instruction branched: the rest of the block goes on where
			// both ways meet (splitOn).
			blk, b.next = b.next, nil
		}
	}
	b.region, b.words = nil, nil
}

// splitOn ends blk, the root frame's block being filled, at the
// instruction being built, with a branch on cond, a boolean: true, to
// other, a block for the instruction to fill, which goes to cont; false,
// to cont, which the rest of blk's instructions go on in, and which takes
// blk's end and its successors. The false edge is the one native code
// takes without a jump of its own (mir's branch). Both are sealed: their
// predecessors are all there are. The instructions after go on in cont
// (fill), and the blocks are filled with blk's (translate). So an
// instruction makes a diamond of its own: a megamorphic site's write, its
// native store and, where that finds no property to store to, a call of
// Go, which only the branch that makes it has.
func (b *builder) splitOn(blk *Block, cond *Value) (other, cont *Block) {
	other, _, cont = b.split(blk, cond, false)
	return other, cont
}

// split is splitOn, or, both, splitOn with a block of its own for the
// false edge too, no, which goes to cont: an instruction whose two ways
// each make a value, which cont's phi takes -- a megamorphic site's read,
// the value loaded from its cell where it finds one and Go's otherwise.
func (b *builder) split(blk *Block, cond *Value, both bool) (yes, no, cont *Block) {
	yes = b.blockAfter(blk)
	var room [3]*Block
	made := append(room[:0], yes)
	if both {
		no = b.blockAfter(blk)
		made = append(made, no)
	}
	cont = b.blockAfter(blk)
	made = append(made, cont)
	b.placeAfter(blk, made, cont)
	blk.Kind, blk.Control, blk.State, blk.ExitKind = BlockIf, cond, nil, 0
	cond.Uses++
	f := b.f
	yes.Kind, yes.Succs, yes.Preds, yes.Backedge = BlockPlain, f.blocksOf(cont), f.blocksOf(blk), f.bools(1)
	if both {
		no.Kind, no.Succs, no.Preds, no.Backedge = BlockPlain, f.blocksOf(cont), f.blocksOf(blk), f.bools(1)
		blk.Succs = f.blocksOf(yes, no)
		cont.Preds, cont.Backedge = f.blocksOf(yes, no), f.bools(2)
	} else {
		blk.Succs = f.blocksOf(yes, cont)
		cont.Preds, cont.Backedge = f.blocksOf(blk, yes), f.bools(2)
	}
	for _, x := range made {
		b.seal(x)
	}
	if b.splits == nil {
		b.splits = b.splitsBuf[:0]
	}
	b.splits = append(b.splits, made...)
	b.next = cont
	return yes, no, cont
}

// blockRoom is how many times the blocks of a program's plan its block
// tables have room for: split and loop add them as the translation goes,
// and each table copied at each would be most of what they cost.
const blockRoom = 2

// blockAfter is a new block of blk's PC and frame, for split and loop.
func (b *builder) blockAfter(blk *Block) *Block {
	nb := b.f.newBlock(blk.PC)
	nb.ID = b.nextBlock
	b.nextBlock++
	// The block's ID past every list's, which each grows to.
	for len(b.last) <= nb.ID {
		b.last = b.f.appendLastState(b.last, lastState{})
	}
	for len(b.sealed) <= nb.ID {
		b.sealed = b.f.appendBool(b.sealed, false)
	}
	for len(b.filled) <= nb.ID {
		b.filled = b.f.appendBool(b.filled, false)
	}
	for len(b.incomplete) <= nb.ID {
		b.incomplete = append(b.incomplete, nil)
	}
	for len(b.endOf) <= nb.ID {
		b.endOf = b.f.appendInt(b.endOf, 0)
	}
	for len(b.frameOf) <= nb.ID {
		b.frameOf = append(b.frameOf, nil)
	}
	if blk.ID < len(b.frameOf) {
		b.frameOf[nb.ID] = b.frameOf[blk.ID]
	}
	if b.roleOf(blk) == roleCopy {
		for len(b.role) <= nb.ID {
			b.role = b.f.appendByte(b.role, 0)
		}
		b.role[nb.ID] = roleCopy
	}
	return nb
}

// placeAfter puts made, blocks blockAfter made, right after blk, in the
// order the blocks are filled and kept in -- a block after its dominator,
// the last after the others -- and has cont, the last, end as blk did:
// the rest of blk's instructions are cont's (b.next).
func (b *builder) placeAfter(blk *Block, made []*Block, cont *Block) {
	f := b.f
	// The new blocks are the list's last: they move to just after blk.
	n := len(f.Blocks) - len(made)
	at := 0
	for i, x := range f.Blocks[:n] {
		if x == blk {
			at = i + 1
			break
		}
	}
	copy(f.Blocks[at+len(made):], f.Blocks[at:n])
	copy(f.Blocks[at:], made)
	cont.Kind, cont.Control, cont.Succs, cont.State, cont.ExitKind = blk.Kind, blk.Control, blk.Succs, blk.State, blk.ExitKind
	cont.Yield, cont.YieldSlot, blk.Yield = blk.Yield, blk.YieldSlot, false
	for _, s := range cont.Succs {
		for i, p := range s.Preds {
			if p == blk {
				s.Preds[i] = cont
			}
		}
	}
	b.endOf[cont.ID] = b.endOf[blk.ID]
}

// loop ends blk, the root frame's block being filled, at a loop of blocks
// of its own, as an instruction that loops -- a forEach made natively --
// makes it: blk goes to head, which goes to body or, the loop done, to
// cont; body goes back to head, its back edge, where native code polls.
// cont ends as blk did, and the rest of blk's instructions are cont's.
// The caller fills head, gives it its Control and Header, fills body, and
// then seals head (body and cont are sealed: their one predecessor is
// known).
func (b *builder) loop(blk *Block) (head, body, cont *Block) {
	head, body, cont = b.blockAfter(blk), b.blockAfter(blk), b.blockAfter(blk)
	made := []*Block{head, body, cont}
	b.placeAfter(blk, made, cont)
	blk.Kind, blk.Control, blk.State, blk.ExitKind = BlockPlain, nil, nil, 0
	blk.Succs = []*Block{head}
	head.Kind, head.Succs = BlockIf, []*Block{body, cont}
	head.Preds, head.Backedge, head.LoopHeader = []*Block{blk, body}, []bool{false, true}, true
	body.Kind, body.Succs, body.Preds, body.Backedge = BlockPlain, []*Block{head}, []*Block{head}, []bool{false}
	cont.Preds, cont.Backedge = []*Block{head}, []bool{false}
	b.seal(body)
	b.seal(cont)
	if b.splits == nil {
		b.splits = b.splitsBuf[:0]
	}
	b.splits = append(b.splits, made...)
	b.next = cont
	return head, body, cont
}

// loopTest ends body, a loop's (loop), at test, a value in it: true goes
// to yes, a block of its own, false to step, which ends as body did, going
// back to the loop's head; yes goes to step too or, exits, to cont, the
// loop's end -- a some's callback that found what it was asked to. step is
// placed after body, then yes; the caller fills them.
func (b *builder) loopTest(body, cont *Block, test *Value, exits bool) (yes, step *Block) {
	step, yes = b.blockAfter(body), b.blockAfter(body)
	made := []*Block{step, yes}
	b.placeAfter(body, made, step)
	body.Kind, body.Control, body.State, body.ExitKind = BlockIf, test, nil, 0
	test.Uses++
	body.Succs = []*Block{yes, step}
	yes.Kind, yes.Preds, yes.Backedge = BlockPlain, []*Block{body}, []bool{false}
	if exits {
		yes.Succs = []*Block{cont}
		cont.Preds, cont.Backedge = append(cont.Preds, yes), append(cont.Backedge, false)
		step.Preds, step.Backedge = []*Block{body}, []bool{false}
	} else {
		yes.Succs = []*Block{step}
		step.Preds, step.Backedge = []*Block{body, yes}, []bool{false, false}
	}
	b.seal(yes)
	b.seal(step)
	if b.splits == nil {
		b.splits = b.splitsBuf[:0]
	}
	b.splits = append(b.splits, made...)
	return yes, step
}

func (f *Func) entryForBlock(blk *Block) (Entry, bool) {
	for _, e := range f.Entries {
		if e.Block == blk {
			return e, true
		}
	}
	return Entry{}, false
}

// atomicInstruction is instruction, keeping the atomicity rule of register
// code's program (ir.Program's Origin): an exit at one of a register
// instruction's IR instructions runs the whole register instruction again,
// so none may be made once one of them has committed. ir.Validate proves
// the IR keeps it -- those after a commit are Generic -- but how an
// instruction is built decides what it commits and whether it exits
// (commitsBuilt), and a build that makes an exit after a commit is
// refused (atomicErr). The instructions of an origin are reached only one
// from the one before it, so what came before is theirs alone.
func (b *builder) atomicInstruction(blk *Block, pc int) {
	p := b.p
	if p.Origin == nil {
		b.instruction(blk, pc)
		return
	}
	b.atomic = false
	for q := pc - 1; q >= 0 && p.Origin[q] == p.Origin[pc]; q-- {
		b.atomic = b.atomic || b.commitsBuilt(q)
	}
	b.instruction(blk, pc)
	b.atomic = false
}

// originGoesOn reports whether the instruction at pc is followed, within
// its register instruction's (ir.Program's Origin), by one that may leave
// -- add_prop's read, which its addition and its write follow. Such a read
// is not built to call Go at a megamorphic site's miss, which would commit
// it (commitsBuilt), the addition after it then generic, Go's, which may
// leave, and the program refused for an exit after a commit (atomicErr):
// it leaves for Go at the miss instead, before anything committed, as a
// site Go's calls may not serve does. Copies, which never leave, are no
// such instruction: get_method_w's read, which the method's and the
// receiver's copies into the call's window follow, calls Go at its miss
// as a get_prop's does.
func (b *builder) originGoesOn(pc int) bool {
	o := b.p.Origin
	if o == nil {
		return false
	}
	for q := pc + 1; q < len(o) && o[q] == o[pc]; q++ {
		if b.p.Code[q].Op != ir.Copy {
			return true
		}
	}
	return false
}

// readCalled notes that the read at pc of the frame being translated, of
// register code, is built to call (frame's readCalls).
func (b *builder) readCalled(pc int) {
	if b.p.Origin != nil {
		if b.cur.readCalls == nil {
			b.cur.readCalls = b.cur.readCallsBuf[:0]
		}
		b.cur.readCalls = append(b.cur.readCalls, int32(pc))
	}
}

// commitsBuilt reports whether register code's instruction pc commits as
// the builder makes it (ir.Program's CommitsAt): a property's read only
// where it was built to call -- an accessor the feedback gives, or Go for
// a megamorphic site's miss (readCalls), which may run a getter; a private
// member's presence, an arithmetic operation, a comparison or a string's
// addition never, Generic or not, as Go makes what it does not of them only
// where that runs nothing (GoHas with HasPrivate, GoAdd, GoCompare,
// GoNumber), leaving the rest to an exit.
func (b *builder) commitsBuilt(pc int) bool {
	in := &b.p.Code[pc]
	switch in.Op {
	case ir.PropertyRead, ir.ReferenceRead:
		if slices.Contains(b.cur.readCalls, int32(pc)) {
			return true
		}
	case ir.Binary, ir.Unary, ir.Update, ir.Branch, ir.StringConcat, ir.StringPart:
	case ir.HasProperty:
		if !in.Private {
			return b.p.CommitsAt(pc)
		}
	case ir.StringAdd:
		if in.Owned {
			return true
		}
	default:
		return b.p.CommitsAt(pc)
	}
	a, c := in.Writes()
	return a >= 0 && a < b.p.Regs || c >= 0 && c < b.p.Regs
}

// A guarder makes an instruction's guards: values that exit as their
// kinds say, in the instruction's frame state (state), in the block the
// instruction's code is at. A method of a type, where it had been a
// closure the instruction gave its helpers, so that a guard's arguments
// stay on the stack: a variadic call through a func value puts them on
// the heap, some ten thousand lists of one or two values a run of
// Typescript's compiles. Its state is its own for the same reason: the
// instruction's closure, kept in it, put the instruction's block and
// state on the heap.
type guarder struct {
	b *builder
	// blk is the instruction's block, which the instruction sets again
	// as its code goes on in another; pc is the instruction's, and root
	// whether it is the root frame's.
	blk  *Block
	pc   int
	root bool
	// st is an inlined callee's instruction's state, made once asked for.
	st *FrameState
}

// state is the instruction's frame state: the root frame's, the builder's,
// which an assignment to a captured local shares (storeCaptured); an
// inlined callee's, this call's.
func (g *guarder) state() *FrameState {
	b := g.b
	if g.root && b.region != nil {
		// Inside BigInt operators made on their low bits (wraps): the
		// state before the first of them, which nothing since has changed
		// but those operators, which Go makes over again.
		return b.region
	}
	if g.root {
		return b.rootState()
	}
	if g.st == nil {
		g.st = b.state(g.blk, g.pc)
	}
	return g.st
}

// guard is a value of op, of type t, of args, that exits as kind -- or to
// Go, inside an inlined callee, where Go does the operation in the
// callee's frame and native code goes on where it can.
func (g *guarder) guard(op Op, t Type, kind ir.ExitKind, args ...*Value) *Value {
	if g.b.cur != g.b.root {
		kind = ir.HostExit
	}
	return g.exitAs(op, t, kind, args...)
}

// deopt is a value of op, of type t, of args, that deoptimizes in every
// frame, an inlined callee's too (ir.GuardExit): a check of what the
// code's feedback never saw, whose failure the function's next compile is
// made for (frame's tailUnmarked), where Go doing the operation would
// leave native code at each.
func (g *guarder) deopt(op Op, t Type, args ...*Value) *Value {
	return g.exitAs(op, t, ir.GuardExit, args...)
}

// exitAs is guard's and deopt's value, which exits as kind.
func (g *guarder) exitAs(op Op, t Type, kind ir.ExitKind, args ...*Value) *Value {
	b := g.b
	v := b.f.newValue(g.blk, op, t, args...)
	v.Aux = int(kind)
	v.State = g.state()
	v.State.addUse()
	return v
}

func (b *builder) instruction(blk *Block, pc int) {
	f, in := b.f, b.p.Code[pc]
	if b.cur != b.root {
		in = shifted(in, b.cur.base)
	}
	// The root frame's instruction's state is the builder's, which an
	// assignment to a captured local shares (storeCaptured); an inlined
	// callee's, this call's.
	root := b.cur == b.root
	if root {
		b.rootSt, b.rootBlk, b.rootPC = nil, blk, pc
	}
	gd := &guarder{b: b, blk: blk, pc: pc, root: root}
	state := gd.state
	b.here, b.herePC = blk, pc
	operand := func(o ir.Operand) *Value {
		if o.Slot < 0 {
			v := f.newValue(blk, OpConst, Tagged)
			v.Const = o.Literal
			return v
		}
		return b.read(o.Slot, blk)
	}
	number := func(o ir.Operand, kind ir.ExitKind) *Value {
		if o.Slot < 0 && o.Literal.Kind == ir.Number {
			v := f.newValue(blk, OpConstF64, Float64)
			v.Const = o.Literal
			return v
		}
		return gd.guard(OpUnboxF64, Float64, kind, operand(o))
	}
	// numberOf is number, but for an operand that a comparison or a Not
	// wrote (ir.Instruction's Bools), a boolean: its number.
	numberOf := func(o ir.Operand, kind ir.ExitKind, boolean bool) *Value {
		if boolean {
			if v := operand(o); v.Op == OpBoxBool {
				return f.newValue(blk, OpBoolToF64, Float64, v.Args[0])
			}
		}
		return number(o, kind)
	}
	// oddballs is whether the site's operands met oddballs beside numbers
	// and nothing else (oddballSite): each operand a number or an oddball,
	// converted natively (OpOddballF64), anything else a guard's failure.
	oddballs := b.oddballSite(pc)
	// numberOrOddball is numberOf for such a site.
	numberOrOddball := func(o ir.Operand, boolean bool) *Value {
		if v := operand(o); boolean && v.Op == OpBoxBool {
			return f.newValue(blk, OpBoolToF64, Float64, v.Args[0])
		}
		if o.Slot < 0 && o.Literal.Kind == ir.Number {
			return number(o, ir.GuardExit)
		}
		return gd.guard(OpOddballF64, Float64, ir.GuardExit, operand(o))
	}
	// numeric is numberOf for an operator not equality's, generic once its
	// guard failed: an oddball converted natively (OpOddballF64), anything
	// else Go's at a host exit.
	numeric := func(o ir.Operand, generic, boolean bool) *Value {
		if !generic {
			if oddballs {
				return numberOrOddball(o, boolean)
			}
			return numberOf(o, ir.GuardExit, boolean)
		}
		if v := operand(o); boolean && v.Op == OpBoxBool {
			return f.newValue(blk, OpBoolToF64, Float64, v.Args[0])
		}
		if o.Slot < 0 && o.Literal.Kind == ir.Number {
			return number(o, ir.HostExit)
		}
		v := gd.guard(OpOddballF64, Float64, ir.HostExit, operand(o))
		if b.goCalls() {
			// A string's number by Go (GoNumber): an arithmetic operator's
			// operand, as a relational one is compared by Go here.
			v.Index = 1
		}
		return v
	}
	boxF := func(x *Value) *Value { return f.newValue(blk, OpBoxF64, Tagged, x) }
	boxB := func(x *Value) *Value { return f.newValue(blk, OpBoxBool, Tagged, x) }
	one := func() *Value {
		v := f.newValue(blk, OpConstF64, Float64)
		v.Const = ir.Float(1)
		return v
	}

	if in.ChecksSlot() {
		gd.guard(OpCheckInit, None, b.thisCheckKind(pc, in.CheckSlot), b.read(in.CheckSlot, blk))
	}
	if in.Raw != ir.RawNone {
		// Typed code's (raw.go).
		b.rawInstruction(blk, pc, in, operand, number, gd)
		return
	}
	if b.unseen(pc) {
		// A site whose operands met nothing: Go makes the instruction at a
		// host exit, which invalidates nothing, native code going on after
		// it, and the lattice learns what it met there (OperandFeedback).
		// In a callee inlined, whose frames an exit leaves to the
		// interpreter to finish -- no entry inside them to go on at, the
		// caller's run ending there -- it deoptimizes, as V8's code does
		// for insufficient feedback (its type hint lowering's
		// unconditional Deoptimize, an eager deoptimization, which
		// invalidates the code): the interpreter makes it, the lattice
		// learning what it met, and the code compiled again makes it of
		// that. Left to Go at a host exit there, it ended the run at every
		// arrival until the code was compiled again on the learning's
		// budget: source-map's comparator, inlined in its quicksort, at
		// sites of a field's subtraction that run only where the fields
		// before are equal, 541 runs a process.
		blk.ExitKind = ir.HostExit
		if b.cur != b.root {
			blk.ExitKind = ir.GuardExit
		}
		blk.State = state()
		blk.State.addUse()
		return
	}
	switch in.Op {
	case ir.Nop, ir.Jump:
	case ir.Copy:
		b.assign(in.Dest, blk, operand(in.Left))
	case ir.CopyPair:
		l, r := operand(in.Left), operand(in.Right)
		b.assign(in.Dest, blk, l)
		b.assign(in.Extra, blk, r)
	case ir.StoreLoad:
		b.assign(in.Dest, blk, operand(in.Left))
		b.assign(in.Extra, blk, operand(in.Right))
	case ir.Swap:
		d, e := b.read(in.Dest, blk), b.read(in.Extra, blk)
		b.assign(in.Dest, blk, e)
		b.assign(in.Extra, blk, d)
	case ir.Insert3:
		n := in.Dest
		x, y, z := b.read(n, blk), b.read(n+1, blk), b.read(n+2, blk)
		b.assign(n, blk, z)
		b.assign(n+1, blk, x)
		b.assign(n+2, blk, y)
		b.assign(n+3, blk, z)
	case ir.Insert2:
		n := in.Dest
		x, y := b.read(n, blk), b.read(n+1, blk)
		b.assign(n, blk, y)
		b.assign(n+1, blk, x)
		b.assign(n+2, blk, y)
	case ir.Binary:
		if t, ok := b.knownBool(blk, &in); ok {
			b.assign(in.Dest, blk, b.boolean(blk, t))
			break
		}
		if c := b.equality(blk, in, operand, gd); c != nil {
			b.assign(in.Dest, blk, boxB(c))
			break
		}
		if b.wraps(pc) {
			b.wrapOp(blk, pc, in, gd)
			break
		}
		if v := b.bigNative(blk, pc, in, operand, gd); v != nil {
			if v.Type == Bool {
				v = boxB(v)
			}
			b.assign(in.Dest, blk, v)
			break
		}
		if b.goArithAt(pc, in, operand) {
			b.assign(in.Dest, blk, b.goArith(blk, in, operand, gd))
			break
		}
		if in.Operator == ir.Add && b.generic(pc) && b.goCalls() {
			// An addition whose operands were not numbers: Go makes it, as
			// a string's (ir.StringAdd).
			b.goAdd(blk, in, operand, gd)
			break
		}
		if relational(in.Operator) && b.generic(pc) && b.goCalls() {
			x, y := operand(in.Left), operand(in.Right)
			at, c := b.compared(blk, in, x, y, gd, func(blk *Block) *Value {
				return b.goCompare(blk, in, x, y, gd)
			})
			b.assign(in.Dest, at, c)
			break
		}
		kind := ir.GuardExit
		if in.Operator == ir.Eq || in.Operator == ir.Ne || in.Operator == ir.Mod || b.generic(pc) {
			kind = ir.HostExit
		}
		var x, y *Value
		if in.Operator != ir.Eq && in.Operator != ir.Ne && (b.generic(pc) || in.Operator == ir.Mod && b.goCalls()) {
			// A remainder's operands too, which leave for Go, not
			// deoptimize, from the first: one that is no number, a
			// string's, had left at every remainder, learning nothing.
			x, y = numeric(in.Left, true, in.Bools&1 != 0), numeric(in.Right, true, in.Bools&2 != 0)
		} else if oddballs && kind == ir.GuardExit {
			x, y = numberOrOddball(in.Left, in.Bools&1 != 0), numberOrOddball(in.Right, in.Bools&2 != 0)
		} else {
			x, y = numberOf(in.Left, kind, in.Bools&1 != 0), numberOf(in.Right, kind, in.Bools&2 != 0)
		}
		if in.Operator == ir.Mod {
			b.assign(in.Dest, blk, boxF(gd.guard(OpModF64, Float64, ir.HostExit, x, y)))
			break
		}
		if in.Operator == ir.Pow {
			// As Math.pow's, where exact, and Go's at an exit otherwise.
			b.assign(in.Dest, blk, boxF(gd.guard(OpPowF64, Float64, ir.HostExit, x, y)))
			break
		}
		if in.Operator == ir.Add || in.Operator == ir.Sub {
			// A sum or a difference, which may be a loop's counter's step
			// (specInt32).
			op := OpAddF64
			if in.Operator == ir.Sub {
				op = OpSubF64
			}
			r := f.newValue(blk, op, Float64, x, y)
			b.specInt32(r, pc)
			b.assign(in.Dest, blk, boxF(r))
			break
		}
		b.assign(in.Dest, blk, b.binary(blk, in.Operator, x, y, boxF, boxB))
	case ir.Unary:
		if in.Operator == ir.Not {
			if t, ok := b.knownBool(blk, &in); ok {
				b.assign(in.Dest, blk, b.boolean(blk, t))
				break
			}
			t := gd.guard(OpTruth, Bool, ir.GuardExit, operand(in.Left))
			b.assign(in.Dest, blk, boxB(f.newValue(blk, OpNot, Bool, t)))
			break
		}
		if v := b.bigUnary(blk, pc, in, operand, gd); v != nil {
			b.assign(in.Dest, blk, v)
			break
		}
		if in.Operator == ir.Pos {
			// A postfix step's conversion, of a BigInt itself.
			x := operand(in.Left)
			if big, other := b.bigElse(blk, pc, x, gd); big != nil {
				b.assign(in.Dest, big, x)
				blk, gd.blk = other, other
			}
		}
		// An operand not a number, once its guard has failed, is converted
		// natively, an oddball, or by Go at a host exit: guarded again, the
		// code had failed there at every compile -- s[i] | 0 of a string's
		// character, o.x | 0 of an undefined property.
		x := numeric(in.Left, b.generic(pc), in.Bools&1 != 0)
		switch in.Operator {
		case ir.Neg:
			x = f.newValue(blk, OpNegF64, Float64, x)
		case ir.Int32:
			x = f.newValue(blk, OpI32ToF64, Float64, f.newValue(blk, OpToInt32, Int32, x))
		case ir.BitNot:
			x = f.newValue(blk, OpI32ToF64, Float64, f.newValue(blk, OpNotI32, Int32, f.newValue(blk, OpToInt32, Int32, x)))
		}
		b.assign(in.Dest, blk, boxF(x))
	case ir.Update:
		old := operand(in.Left)
		if v := b.bigStep(blk, pc, in, operand, gd); v != nil {
			b.assign(in.Dest, blk, v)
			if in.Extra >= 0 {
				if in.Postfix {
					v = old
				}
				b.assign(in.Extra, blk, v)
			}
			break
		}
		generic := b.generic(pc)
		var x *Value
		operated := pc > 0 && b.p.Code[pc-1].Operate && b.p.Origin[pc-1] == b.p.Origin[pc]
		if !operated {
			if big, other := b.bigElse(blk, pc, old, gd); big != nil {
				gd.blk = big
				v := b.bigStepGo(big, in, old, gd)
				b.assign(in.Dest, big, v)
				if in.Extra >= 0 {
					if in.Postfix {
						v = old
					}
					b.assign(in.Extra, big, v)
				}
				blk, gd.blk = other, other
			}
		}
		if operated {
			// The old value an operator's routine gave (ir.FormPostInc), a
			// number: nothing to check, once it may have run script.
			generic, x = false, f.newValue(blk, OpNumberF64, Float64, old)
		} else {
			x = numeric(in.Left, generic, false)
		}
		if generic || oddballs {
			// A postfix's value is the old one's number: an oddball's too.
			old = boxF(x)
		}
		op := OpAddF64
		if in.Operator == ir.Sub {
			op = OpSubF64
		}
		r := f.newValue(blk, op, Float64, x, one())
		b.specInt32(r, pc)
		v := boxF(r)
		b.assign(in.Dest, blk, v)
		if in.Extra >= 0 {
			if in.Postfix {
				v = old
			}
			b.assign(in.Extra, blk, v)
		}
	case ir.Branch:
		if t, ok := b.knownBool(blk, &in); ok && b.foldBranch(blk, t) {
			break
		}
		var c *Value
		if in.Whole && b.wholeAt(pc) {
			x, y := operand(in.Left), operand(in.Right)
			blk, c = b.compared(blk, in, x, y, gd, func(blk *Block) *Value {
				return b.wholeEqual(blk, pc, in, x, y, gd)
			})
			c = gd.guard(OpTruth, Bool, ir.GuardExit, c)
		} else if in.Operator == ir.Truth {
			c = gd.guard(OpTruth, Bool, ir.GuardExit, operand(in.Left))
		} else if in.Operator == ir.Nullish {
			// ?? and ?.: null or undefined, no conversion.
			c = f.newValue(blk, OpStrictNullish, Bool, operand(in.Left))
			c.Aux = 2
		} else if n := b.equality(blk, in, operand, gd); n != nil {
			c = n
		} else if v := b.relationalBig(blk, pc, in, operand, gd); v != nil {
			c = v
		} else if relational(in.Operator) && b.generic(pc) && b.goCalls() {
			// Go's comparison's boolean, which native code branches on.
			x, y := operand(in.Left), operand(in.Right)
			blk, c = b.compared(blk, in, x, y, gd, func(blk *Block) *Value {
				return b.goCompare(blk, in, x, y, gd)
			})
			c = gd.guard(OpTruth, Bool, ir.GuardExit, c)
		} else {
			kind := ir.GuardExit
			if in.Operator == ir.Eq || in.Operator == ir.Ne || b.generic(pc) {
				kind = ir.HostExit
			}
			var x, y *Value
			if in.Operator != ir.Eq && in.Operator != ir.Ne && b.generic(pc) {
				x, y = numeric(in.Left, true, false), numeric(in.Right, true, false)
			} else if oddballs && kind == ir.GuardExit {
				x, y = numberOrOddball(in.Left, false), numberOrOddball(in.Right, false)
			} else {
				x, y = number(in.Left, kind), number(in.Right, kind)
			}
			c = f.newValue(blk, OpCmpF64, Bool, x, y)
			c.Aux = int(in.Operator)
			if relational(in.Operator) {
				b.specInt32Bound(c, pc)
			}
		}
		blk.Control = c
		c.Uses++
	case ir.Return:
		v := operand(in.Left)
		gd.guard(OpCheckInit, None, b.initExit(pc), v)
		if b.cur != b.root {
			// The call's result, and on after it.
			if b.cur.receiver != nil {
				b.constructed(blk, v)
				break
			}
			b.returned(blk, v)
			break
		}
		if b.p.Captured != nil && !b.p.Cells {
			// What closures captured of its locals closed before it
			// returns, as the interpreter's frame's are as it is popped:
			// a native callee's frame is gone once it returns (GoClose,
			// which native code makes only while any is open). Always:
			// with the keep cells all taken, a callee that had made a
			// closure before returned with it open on its dead frame.
			b.goFrame(blk, pc, ir.Instruction{Op: ir.CloseUpvalues}, gd)
		}
		blk.Control = v
		v.Uses++
	case ir.ArrayRead, ir.ArrayUpdate:
		if a, ok := b.keyedAccessor(pc); ok {
			// One key's getter, called where the key is that key's
			// string; any other key is read as below.
			blk = b.keyedAccessorOp(blk, pc, in, a, state)
			gd.blk = blk
		}
		if in.Op == ir.ArrayRead && in.Key != 0 && b.p.Kinds != nil {
			// Typed code's function table's element, at the index raw slot
			// Key-1 holds (compile's LowerTyped): what a call of it finds its
			// function by (tableRead).
			defer b.tableRead(blk, in)
		}
		// The element's key, and an update's updated key: the key's own
		// value before or after (Postfix).
		keyOf := func(kind ir.ExitKind) (key, updated *Value) {
			if in.Op != ir.ArrayUpdate {
				return number(in.Right, kind), nil
			}
			old := gd.guard(OpUnboxF64, Float64, kind, operand(in.Right))
			op := OpAddF64
			if in.Operator == ir.Sub {
				op = OpSubF64
			}
			updated = f.newValue(blk, op, Float64, old, one())
			if in.Postfix {
				return old, updated
			}
			return updated, updated
		}
		if in.Reference && in.Op == ir.ArrayRead && b.stringReceiver(pc) {
			// A string's element, a string of one ASCII character, as the
			// runtime has it; Go reads any other's.
			key, _ := keyOf(ir.HostExit)
			cell := gd.guard(OpStringChar, Source, ir.HostExit, operand(in.Left), key)
			v := f.newValue(blk, OpLoadCell, Tagged, cell)
			v.Shadow = cell
			b.assign(in.Dest, blk, v)
			break
		}
		if t, ok := b.typedBigRead(pc); ok && in.Reference && in.Op == ir.ArrayRead {
			// A BigInt64Array's or a BigUint64Array's element, a BigInt
			// held in its value; Go reads any other's.
			array := gd.guard(OpIndexedOf, Ptr, ir.HostExit, operand(in.Left))
			key, _ := keyOf(ir.HostExit)
			b.assign(in.Dest, blk, b.bigBoxed(blk, gd.guard(OpBigElemRead, t, ir.HostExit, array, key)))
			break
		}
		if in.Reference && in.Op == ir.ArrayRead && b.typedReceiver(pc, operand(in.Left)) {
			// A typed array's number; Go reads any other's.
			array := gd.guard(OpIndexedOf, Ptr, ir.HostExit, operand(in.Left))
			key, _ := keyOf(ir.HostExit)
			elem := gd.guard(OpElemRead, Float64, ir.HostExit, array, key)
			b.typedSite(pc, elem)
			b.assign(in.Dest, blk, boxF(elem))
			break
		}
		if in.Reference && in.Op == ir.ArrayRead && b.keyedRead(pc) {
			// Any receiver's, by Go from native code; what Go does not read
			// leaves, and native code goes on after it.
			b.goIndex(blk, in, operand, gd)
			break
		}
		if _, ok := b.argumentsRead(pc); ok && in.Reference && in.Op == ir.ArrayRead {
			// An unmapped arguments object's element, by its cell, as an
			// Array's (ArrayOfArguments); Go reads any other's. Each had
			// been a call of Go (KeyedRead's).
			array := gd.guard(OpArrayOf, Ptr, ir.HostExit, operand(in.Left))
			array.Index = ArrayOfArguments
			key, _ := keyOf(ir.HostExit)
			cell := gd.guard(OpElemCell, Source, ir.HostExit, array, key)
			v := f.newValue(blk, OpLoadCell, Tagged, cell)
			v.Shadow = cell
			b.assign(in.Dest, blk, v)
			break
		}
		if in.Reference {
			// Whatever the element holds, by its cell; Go reads the rest,
			// and makes an update's of its key. An update's key, a[i++],
			// is written once the read has succeeded, before the element.
			array := gd.guard(OpArrayOf, Ptr, ir.HostExit, operand(in.Left))
			key, updated := keyOf(ir.HostExit)
			cell := gd.guard(OpElemCell, Source, ir.HostExit, array, key)
			v := f.newValue(blk, OpLoadCell, Tagged, cell)
			v.Shadow = cell
			if updated != nil {
				b.assign(in.Extra, blk, boxF(updated))
			}
			b.assign(in.Dest, blk, v)
			break
		}
		// Every check exits to the state before the instruction, so their
		// order is free; the key's update is written only once the read
		// has succeeded, before the element, which wins if both name one
		// slot.
		array := b.elementsOf(pc, gd, ir.GuardExit, operand(in.Left))
		key, updated := keyOf(ir.GuardExit)
		elem := gd.guard(OpElemRead, Float64, ir.GuardExit, array, key)
		b.typedSite(pc, elem)
		if updated != nil {
			b.assign(in.Extra, blk, boxF(updated))
		}
		b.assign(in.Dest, blk, boxF(elem))
	case ir.ArrayLength:
		// An array's, a typed array's or a string's; another receiver's, or
		// a typed array native code does not find in its buffer, leaves.
		// Once that has failed it is Go's, which goes on after it: there
		// is no more generic form, and the guard had failed at every
		// invocation, the rest of each run by the interpreter -- PDF.js's
		// inflater, its tables' lengths.
		kind := ir.GuardExit
		if b.fb != nil && b.fb.Generic(pc) {
			kind = ir.HostExit
			if b.p.Origin != nil && b.whole(blk, pc, in, gd) {
				// Register code's: get_length run whole on the register
				// frame (CallSite's Whole), where a slot program's GoHost
				// below runs it on the frame's operands -- an arguments
				// object's, EarleyBoyer's sc_list's, had left native code
				// at every call.
				break
			}
			if b.cur == b.root && b.goCalls() && b.p.Origin == nil {
				// Go reads it from native code, on the frame (GoHost), as
				// the interpreter does: an arguments object's, EarleyBoyer's
				// sc_list's, had left native code at every call.
				call := gd.guard(OpCall, Tagged, ir.HostExit, operand(in.Left))
				b.f.cache(call).Calls, call.Index = b.f.oneSite(CallSite{Go: GoHost, Argc: 1, ThisSlot: -1}), b.f.Keeps
				b.f.Keeps++
				b.f.HostsLeft = append(b.f.HostsLeft, pc)
				cell := f.newValue(blk, OpCallCell, Source, call)
				r := f.newValue(blk, OpKept, Tagged, cell, call)
				r.Shadow = cell
				b.assign(in.Dest, blk, r)
				if b.hasCells() {
					b.reloadAfterCall(blk)
				}
				break
			}
		}
		n := gd.guard(OpLength, Float64, kind, operand(in.Left))
		if site, ok := b.argumentsRead(pc); ok && kind == ir.GuardExit {
			// An arguments object's or plain object's own length property in
			// the shapes the site met (ArgumentsFeedback): each had been a
			// call of Go.
			for i, s := range site.Objects {
				if s != 0 {
					b.f.cache(n).Cases = append(b.f.cache(n).Cases, PropertyCase{Shape: s, Index: site.Indices[i]})
					n.Index |= LengthOfObject
				}
			}
			for _, s := range site.Shapes {
				if s != 0 {
					b.f.cache(n).Cases = append(b.f.cache(n).Cases, PropertyCase{Shape: s})
					n.Index |= LengthOfArguments
				}
			}
			if site.Function {
				n.Index |= LengthOfFunction
				if site.FunctionOwn {
					n.Index |= LengthOfOwn
				}
			}
		}
		b.assign(in.Dest, blk, boxF(n))
	case ir.ArrayKey:
		b.arrayKey(blk, pc, in, operand, gd)
	case ir.ArrayWrite:
		// A keyed store whose guard failed once has met a key its site did
		// not know, or may: Go's, as below.
		keyed := false
		if site, ok := b.keyedStore(pc); ok && !site.Define {
			var stored bool
			blk, stored = b.keyedStores(blk, site, pc, in, operand(in.Left), operand(in.Right), operand(in.Third), gd, state)
			gd.blk = blk
			if stored {
				break
			}
			keyed = b.fb.Generic(pc) && b.goCalls()
		}
		if keyed || b.keyedWrite(pc) {
			// Any receiver's, by Go from native code; what Go does not
			// store leaves, and native code goes on after it.
			b.goKeyedWrite(blk, in, operand, gd)
			break
		}
		if _, ok := b.argumentsRead(pc); ok {
			// An unmapped arguments object's element, stored over in
			// place, as an Array's (ArrayOfArguments); any other store,
			// an index it has no element at among them, leaves, Go
			// storing it, as V8's keyed store stores an arguments
			// object's element in bounds alone (src/ic/ic.cc:2591-2596;
			// Maglev bounds a store into an object no array by its
			// elements' length, maglev-graph-builder.cc:6408-6413). Each
			// had left native code.
			array := gd.guard(OpArrayOf, Ptr, ir.HostExit, operand(in.Left))
			array.Index = ArrayOfArguments
			gd.guard(OpElemStore, None, ir.HostExit, array, number(in.Right, ir.HostExit), operand(in.Third))
			break
		}
		// Any value, by its words; a number's, once it is known to be one,
		// as a number (simplify). Go stores what native code does not.
		array := b.elementsOf(pc, gd, ir.HostExit, operand(in.Left))
		key := number(in.Right, ir.HostExit)
		if o := in.Third; o.Slot < 0 && o.Literal.Kind == ir.Number && !b.storesOver(pc) {
			b.typedSite(pc, gd.guard(OpElemWrite, None, ir.HostExit, array, key, number(o, ir.HostExit)))
			break
		}
		if unsigned, ok := b.typedBigWrite(pc); ok {
			// A site that has met BigInt64Arrays alone, or BigUint64Arrays
			// alone: the value's low 64 bits, a BigInt held in its value
			// (OpBigLow), stored as its type's word, as V8's keyed store
			// stores a BigInt64Array's element as a machine word; anything
			// else Go stores after the exit.
			w := gd.guard(OpBigElemWrite, None, ir.HostExit, array, key, gd.guard(OpBigLow, Uint64, ir.HostExit, operand(in.Third)))
			if unsigned {
				w.Index = 1
			}
			break
		}
		b.typedSite(pc, gd.guard(OpElemStore, None, ir.HostExit, array, key, operand(in.Third)))
	case ir.StringMethod:
		cell := gd.guard(OpStringMethod, Source, ir.HostExit, operand(in.Left))
		v := f.newValue(blk, OpLoadCell, Tagged, cell)
		v.Shadow = cell
		b.assign(in.Dest, blk, v)
	case ir.StringCode:
		code := gd.guard(OpStringCode, Float64, ir.HostExit, operand(in.Left), operand(in.Right), number(in.Third, ir.HostExit))
		b.assign(in.Dest, blk, boxF(code))
	case ir.BindingRead:
		site, ok := b.global(pc)
		if !ok {
			blk.ExitKind = ir.HostExit
			blk.State = state()
			blk.State.addUse()
			break
		}
		// Where the binding is no longer where the site found it -- a
		// script's lexical binding shadows it, or the global object's
		// bindings have changed but by appends -- the code deoptimizes:
		// compiled again, it reads the binding where the interpreter's
		// cache then has it. As a host exit, it had left native code at
		// that read for good, with nothing at the exit to learn from. A
		// site that goes on failing is generic (Generic), and Go's, which
		// goes on after it. A fixed one has no entry after it to go on at,
		// what follows having its constant: once generic, its check is of
		// the binding's place alone, which nothing fails again
		// (fixedRefails), and stays a deoptimization, marked so
		// (FixedChecked).
		kind := ir.GuardExit
		if !site.Fixed && b.fb.Generic(pc) {
			kind = ir.HostExit
		}
		var cell *Value
		switch {
		case site.Valid == nil:
			cell = b.globalCell(site, gd, kind)
			cell.FixedChecked = site.Fixed && b.fb.Generic(pc)
		case !site.Fixed:
			cell = f.newValue(blk, OpConstCell, Source)
			cell.Const = ir.Value{Bits: uint64(site.Value)}
			ic := f.cache(cell)
			ic.Global, ic.Object, ic.Function = true, site.Object, site.Function
		}
		if site.Fixed {
			k := f.newValue(blk, OpConst, Tagged)
			k.Const = site.Constant
			b.assign(in.Dest, blk, k)
			break
		}
		v := f.newValue(blk, OpLoadCell, Tagged, cell)
		v.Shadow = cell
		if site.Typed {
			if b.typedArrays == nil {
				b.typedArrays = map[*Value]uint8{}
			}
			b.typedArrays[v] = site.TypedKind
			if site.TypedKind == 0 {
				b.typedArrays[v] = typedAny
			}
		}
		b.assign(in.Dest, blk, v)
	case ir.PropertyRead, ir.PropertyWrite, ir.ReferenceRead:
		if a, ok := b.accessor(pc); ok {
			b.readCalled(pc)
			b.accessorOp(blk, pc, in, a, operand, state)
			break
		}
		if s, ok := b.stringProperty(pc); ok {
			// A string's method, read where String.prototype has it, as
			// V8 reads one off the String map's prototype; or another
			// primitive's -- a BigInt's, a number's, a boolean's -- where
			// the prototype the realm fixed for it, the site's holder, has
			// it, as V8 reads a number's off the HeapNumber map's.
			//
			// A site that has met objects too, or primitives of several
			// kinds: each primitive's kind is a case beside the others',
			// told by the receiver's word (OpTypeIs, which exits for none
			// of these kinds), as a V8 IC keeps the HeapNumber map or the
			// String map among the objects' maps. Each kind's read is made
			// on a branch of its own, the objects' on the last, as the
			// site's object cases have it; all go on where they meet. A
			// read of the last kind with no objects beside it checks the
			// kind itself, any other receiver leaving for Go. Each
			// receiver of a case the site did not compile had left native
			// code, which taught the code nothing.
			site, fed := b.property(pc)
			objects := fed && !in.Private && !unfedSite(&site)
			var cont *Block
			for i := range len(s.PrimitiveCases) + 1 {
				k := s
				if i > 0 {
					k = s.PrimitiveCases[i-1]
				}
				var no *Block
				if i < len(s.PrimitiveCases) || objects {
					is := f.newValue(blk, OpTypeIs, Bool, operand(in.Left))
					is.Index, is.Aux, is.State = primitiveType(k.Primitive), int(ir.HostExit), state()
					is.State.addUse()
					var yes, c *Block
					yes, no, c = b.split(blk, is, true)
					if cont == nil {
						cont = c
					}
					blk = yes
					gd.blk = blk
				}
				cell := gd.guard(OpStringProp, Source, ir.HostExit, operand(in.Left))
				cell.Const, cell.Index, cell.Key = ir.Value{Bits: uint64(k.Shape)}, int(k.Index), k.Key
				if k.Primitive != PrimitiveString || k.Holders[0].Object != 0 {
					c := f.cache(cell)
					c.Holders, c.Primitive = b.f.holderChain(HolderChain{Holders: k.Holders, More: k.More}), k.Primitive
				}
				v := f.newValue(blk, OpLoadCell, Tagged, cell)
				v.Shadow = cell
				b.assign(in.Dest, blk, v)
				if no != nil {
					blk = no
					gd.blk = blk
				}
			}
			if cont != nil {
				// The rest goes on where the ways meet, past any the
				// objects' read makes of its own.
				defer func() { b.next = cont }()
			}
			if !objects {
				break
			}
		}
		site, ok := b.property(pc)
		if !ok {
			if in.Private && b.whole(blk, pc, in, gd) {
				// Register code's private member Go reads or writes from
				// native code, which goes on after it: a site whose cache
				// holds no own field of its key.
				break
			}
			blk.ExitKind = ir.HostExit
			blk.State = state()
			blk.State.addUse()
			break
		}
		if !in.Private && unfedSite(&site) {
			// A site that knows no shape deoptimizes, as V8's code does for
			// insufficient feedback: the interpreter makes the operation,
			// its cache learning the shape (unfed).
			blk.ExitKind = ir.GuardExit
			if b.cur == b.root {
				f.UnfedGuards = f.appendInt(f.UnfedGuards, pc)
			}
			blk.State = state()
			blk.State.addUse()
			break
		}
		// A receiver none of the site's cases has deoptimizes, as V8's map
		// checks do, but at a megamorphic site, which leaves for Go only
		// what neither its receiver's own table nor the megamorphic cache
		// has (PropertySite's Megamorphic); and a private member's, whose
		// shapes Go learns at its exits (the VM's jitRegPrivateSeen).
		kind := ir.GuardExit
		if site.Megamorphic || in.Private {
			kind = ir.HostExit
		}
		if b.cur == b.root && site.Scan && site.Shape == 0 && len(site.Cases) == 0 {
			// A read of no shape that searches the receiver's own table,
			// deoptimizing where it does not have the key: a site the code
			// was compiled with no feedback for, as an unfed one.
			f.UnfedGuards = f.appendInt(f.UnfedGuards, pc)
		}
		if in.Private {
			// The key this evaluation of the class minted, the one the
			// site's shapes have.
			k := gd.guard(OpSameSymbol, None, ir.HostExit, operand(in.Third))
			k.Const = ir.Value{Bits: uint64(site.Private)}
		}
		object := gd.guard(OpObjectOf, Ptr, kind, operand(in.Left))
		// A read the receiver's prototypes answered checks them too; a
		// write, which makes a property of the receiver's own, never meets
		// one.
		var holders *HolderChain
		if site.Holders[0].Object != 0 && site.Shape != 0 && in.Op != ir.PropertyWrite {
			holders = b.f.holderChain(HolderChain{Holders: site.Holders, More: site.More, Table: site.Table, Method: site.Method, MethodCell: site.MethodCell})
		} else if site.Holders[0].Object != 0 {
			site.Shape = 0
		}
		var cases []PropertyCase
		if site.Shape != 0 || in.Op == ir.PropertyWrite {
			cases = site.Cases
		}
		if in.Op == ir.PropertyWrite && site.Shape == 0 && len(cases) != 0 {
			// A write whose cache holds no shape native code is compiled
			// for -- one it gave up, a dictionary's, an accessor's -- and
			// which met objects of other shapes it wrote to (the feedback's
			// cases): compiled for the first of them, the rest its cases, as
			// a read past its cache's chain is. The code compares the
			// receiver's shape with the site's first: a site of shape 0 had
			// matched an object with no properties, whose shape is none and
			// whose table is too, and stored through the table, at address
			// 8 -- the FormatJS Intl polyfill's top level, every time.
			site.Shape, site.Index = cases[0].Shape, cases[0].Index
			cases = cases[1:]
			if len(cases) == 0 {
				cases = nil
			}
		}
		if in.Define && site.Shape == 0 && len(cases) == 0 && site.Add == nil && len(site.Adds) == 0 {
			// A field no layout of the site's says how to define: Go's.
			if !b.goCalls() {
				blk.ExitKind = ir.HostExit
				blk.State = state()
				blk.State.addUse()
				break
			}
			b.defineByGo(blk, operand(in.Left), operand(in.Right), site.Key, state())
			break
		}
		if (in.Op == ir.ReferenceRead || in.Op == ir.PropertyRead) && site.Megamorphic && !in.Private && b.goCalls() &&
			!b.originGoesOn(pc) {
			// A megamorphic site's read: what neither the receiver's own
			// table nor the megamorphic cache has -- a shape the site never
			// met, a property found where the code does not look -- Go
			// reads, on a branch of its own (split): the property's cell
			// is none there (Try), and a call of Go (GoCall) reads it as
			// the interpreter does, native code going on after it, the
			// value the one loaded from the cell where there is one, as
			// V8's megamorphic loads call the runtime on a miss rather
			// than leave. A number's read is a value's so, which its uses
			// unbox.
			// Of a primitive too, where the site has met one: it has no
			// cell, and Go reads its property (ObjectOfTry).
			// Inside an inlined callee too, where Go reads it only as it
			// needs no frame (abi.GoCallState's Inline, the VM's
			// jitPlainRead) -- a data property an ordinary object or its
			// prototypes have, or none -- and leaves otherwise: a getter's
			// call needs the callee's frame, and a callee whose megamorphic
			// read has met one is not inlined (the VM's jitMegaGetter).
			// Each such miss had left native code, the interpreter finishing
			// the invocation.
			if site.Primitives {
				object.Index = ObjectOfTry
			}
			b.readCalled(pc)
			recv := operand(in.Left)
			var cell *Value
			if site.Primitives {
				cell = gd.guard(OpPropCell, Source, kind, object, recv)
			} else {
				cell = gd.guard(OpPropCell, Source, kind, object)
			}
			cell.Const, cell.Index, cell.Key = ir.Value{Bits: uint64(site.Shape)}, int(site.Index), site.Key
			f.setProperty(cell, holders, cases, nil, nil)
			f.cache(cell).Mega, f.cache(cell).Try, f.cache(cell).OwnNames = true, true, site.OwnNames
			if site.Scan && site.Shape == 0 && cases == nil && holders == nil {
				f.cache(cell).Scan = true
			}
			st := cell.State
			none := f.newValue(blk, OpCellNone, Bool, cell)
			miss, hit, _ := b.split(blk, none, true)
			v := f.newValue(hit, OpLoadCell, Tagged, cell)
			v.Shadow = cell
			b.assign(in.Dest, hit, v)
			call := f.newValue(miss, OpCall, Tagged, recv)
			call.Aux, call.State = int(ir.HostExit), st
			st.addUse()
			f.cache(call).Calls, call.Index = f.oneSite(CallSite{Go: GoCall, Accessor: AccessorGet, Key: site.Key, ThisSlot: -1}), f.Keeps
			f.Keeps++
			kept := f.newValue(miss, OpCallCell, Source, call)
			r := f.newValue(miss, OpKept, Tagged, kept, call)
			r.Shadow = kept
			b.assign(in.Dest, miss, r)
			// A getter Go calls may assign a captured binding, as a callee
			// may (ir.Host's calls).
			if b.hasCells() {
				b.reloadAfterCall(miss)
			}
			break
		}
		if in.Op == ir.ReferenceRead || in.Op == ir.PropertyRead && (b.fb != nil && b.fb.Generic(pc) || site.Scan && site.Megamorphic && site.Shape == 0) {
			// A reference's read; or a number's that met a value that was
			// not one, read as a value now, whose uses that want a number
			// unbox it (Feedback's Generic); or one of no shape that looks
			// in the megamorphic cache, an object pattern's in an inlined
			// callee, whose values are anything.
			cell := gd.guard(OpPropCell, Source, kind, object)
			cell.Const, cell.Index, cell.Key = ir.Value{Bits: uint64(site.Shape)}, int(site.Index), site.Key
			f.setProperty(cell, holders, cases, nil, nil)
			if site.Megamorphic {
				f.cache(cell).Mega, f.cache(cell).OwnNames = true, site.OwnNames
			}
			if site.Scan && site.Shape == 0 && cases == nil && holders == nil {
				f.cache(cell).Scan = true
			}
			v := f.newValue(blk, OpLoadCell, Tagged, cell)
			v.Shadow = cell
			b.assign(in.Dest, blk, v)
			break
		}
		if in.Op == ir.PropertyRead {
			v := gd.guard(OpPropRead, Float64, kind, object)
			v.Const, v.Index, v.Key = ir.Value{Bits: uint64(site.Shape)}, int(site.Index), site.Key
			f.setProperty(v, holders, cases, nil, nil)
			if site.Megamorphic {
				f.cache(v).Mega, f.cache(v).OwnNames = true, site.OwnNames
			}
			if site.Scan && site.Shape == 0 && cases == nil && holders == nil {
				f.cache(v).Scan = true
			}
			b.assign(in.Dest, blk, boxF(v))
			break
		}
		v := gd.guard(OpPropWrite, None, kind, object, operand(in.Right))
		v.Const, v.Index, v.Key = ir.Value{Bits: uint64(site.Shape)}, int(site.Index), site.Key
		// A property the write adds, as V8's stores do along a map's
		// transition; or, to an object that has it, stores: of any of the
		// shapes the site met.
		f.setProperty(v, nil, cases, site.Add, site.Adds)
		if in.Define {
			// A field's definition, never the megamorphic cache's, which
			// says what a store does. What a private one's layouts, or a
			// megamorphic one's, do not answer Go defines, on a branch of
			// its own, as a megamorphic store's -- but in a constructor
			// inlined where its object is made, whose layouts are the
			// ones of its class: another exits, and the object need not be
			// made for the branch.
			if (site.Megamorphic || in.Private && !b.cur.site.Construct) && b.goCalls() {
				st, recv := v.State, operand(in.Left)
				v.Type = Bool
				miss, _ := b.splitOn(blk, v)
				b.defineByGo(miss, recv, v.Args[1], site.Key, st)
			}
			break
		}
		if site.Megamorphic {
			f.cache(v).Mega = true
			if in.Op == ir.PropertyWrite && !in.Private && b.goCalls() {
				// What neither the receiver's own table nor the megamorphic
				// cache has -- a property the write adds, an object of a
				// shape it never met -- Go writes, on a branch of its own
				// (splitOn): the write says whether it left the store to Go,
				// a boolean, and where it did, a call of Go (GoCall) writes
				// it as the interpreter does, native code going on after it,
				// as V8's megamorphic stores call the runtime on a miss
				// rather than leave. The analyses see the call on the branch
				// that makes it, and none where the store is native. Each
				// miss had left native code: RayTrace's testIntersection, at
				// best.hitCount, best one of the intersections' many shapes,
				// at a call in eleven, the interpreter finishing it. Inside
				// an inlined callee too, where Go makes it only as it needs
				// no frame (abi.GoCallState's Inline) -- an addition to an
				// ordinary object, a data property's store, an array's
				// length -- and leaves otherwise, as the write had at each:
				// Typescript's AST nodes, of a class each, constructed
				// through ASTSpan's constructor, inlined in theirs, whose
				// this.minChar = -1 met a new shape at nearly every one; a
				// length's write, rd.actuals.length = 0, which no site's
				// cache holds.
				// A receiver that is no object -- a number, a string, a
				// boolean, which the site met (PropertySite's Primitives)
				// -- is written so too, not left for: its object is none
				// (ObjectOfTry), the write a miss, and Go writes the
				// property of the primitive on the call's branch, as the
				// interpreter does -- a setter on its prototype called with
				// it as this, nothing in sloppy code otherwise, a TypeError
				// in strict code, which leaves at the call. Each such
				// receiver had left native code at the write, the
				// interpreter running the rest of the invocation: a loop
				// whose receiver was a number on every other turn ran 3.6
				// times as long as in the interpreter.
				if site.Primitives {
					object.Index = ObjectOfTry
				}
				st, recv := v.State, operand(in.Left)
				v.Type = Bool
				miss, _ := b.splitOn(blk, v)
				call := f.newValue(miss, OpCall, Tagged, recv, v.Args[1])
				call.Aux, call.State = int(ir.HostExit), st
				st.addUse()
				f.cache(call).Calls, call.Index = f.oneSite(CallSite{Go: GoCall, Accessor: AccessorSet, Key: site.Key, Argc: 1, ThisSlot: -1}), f.Keeps
				f.Keeps++
				// A setter Go calls may assign a captured binding, as a
				// callee may (ir.Host's calls).
				if b.hasCells() {
					b.reloadAfterCall(miss)
				}
			}
		}
	case ir.BindingWrite:
		// The binding's cell, as a read finds it, written as a property
		// store writes one: the stores' checks and keeps take it for a
		// store of the name (aliases), which it is.
		site, ok := b.global(pc)
		if !ok || site.Fixed {
			blk.ExitKind = ir.HostExit
			blk.State = state()
			blk.State.addUse()
			break
		}
		if site.Same {
			// A constant binding's: nothing to store where the value is the
			// one it has.
			same := gd.guard(OpSameBits, None, ir.HostExit, operand(in.Left))
			same.Const = ir.Value{Bits: uint64(site.Value)}
			if site.Number {
				same.Index = 1
			}
			break
		}
		cell := b.globalCell(site, gd, ir.HostExit)
		w := gd.guard(OpPropWrite, None, ir.HostExit, cell, operand(in.Left))
		w.Key, w.Global = site.Key, true
	case ir.BindingCheck:
		// The name resolves: its binding's cell is there.
		site, ok := b.global(pc)
		if !ok {
			blk.ExitKind = ir.HostExit
			blk.State = state()
			blk.State.addUse()
			break
		}
		b.globalCell(site, gd, ir.HostExit)
		k := f.newValue(blk, OpConst, Tagged)
		k.Const = ir.Bool(true)
		b.assign(in.Dest, blk, k)
	case ir.IterStep:
		if b.host(pc) {
			if b.whole(blk, pc, in, gd) {
				break
			}
			blk.ExitKind = ir.HostExit
			blk.State = state()
			blk.State.addUse()
			break
		}
		b.iterStep(blk, pc, in, operand, gd)
	case ir.StringFreeze:
		// A string only: what is known to be anything else has nothing to
		// freeze. It is a store, so that removeDead keeps it, and exits to
		// nothing, so that plan need make no entry after it.
		if x := operand(in.Left); x.Type == Tagged {
			b.f.newValue(blk, OpFreeze, None, x)
		}
	case ir.IterClose:
		if in.When {
			// A for...in's, left early: marked done (OpForInDone).
			f.newValue(blk, OpForInDone, None, operand(in.Left))
			break
		}
		// A cursor closed as a destructuring or a loop ends: nothing to do
		// for one done, or for an array walked in place while nothing up
		// its iterator's chain has a return method (WalkedCloseFeedback);
		// Go closes any other -- by a call of Go native code goes on after
		// (GoIterClose, Index 1) where that runs no script, a generator's
		// a destructuring left suspended, after an exit otherwise. Where
		// one did leave (Generic), Go closes each by a call on the frame,
		// native code going on after it: an iterator with a return method
		// of the script's had left at every loop it was broken from.
		if b.fb != nil && b.fb.Generic(pc) && (b.iterClose(blk, pc, in) || b.whole(blk, pc, in, gd)) {
			break
		}
		c := gd.guard(OpIterClosed, None, ir.HostExit, operand(in.Left))
		if w, ok := b.fb.(WalkedCloseFeedback); ok {
			c.Const.Bits = uint64(w.WalkedCloseCell())
		}
		if b.goCalls() {
			c.Index = 1
		}
	case ir.Closure, ir.CloseUpvalues:
		if tmpl := b.made[pc]; tmpl != 0 && in.Op == ir.Closure && b.cur == b.root {
			// A loop's callback inlined in it, which nothing else sees
			// (madeAt): not made. Its slot holds its template, a cell's,
			// which only frame states name -- Go makes the closure from it
			// where an exit's frame has it, as V8's deoptimizer
			// materializes an object escape analysis removed.
			cell := f.newValue(blk, OpConstCell, Source)
			cell.Const = ir.Value{Bits: uint64(tmpl)}
			v := f.newValue(blk, OpLoadCell, Tagged, cell)
			v.Shadow = cell
			b.assign(in.Dest, blk, v)
			break
		}
		if b.host(pc) {
			blk.ExitKind = ir.HostExit
			blk.State = state()
			blk.State.addUse()
			break
		}
		b.goFrame(blk, pc, in, gd)
	case ir.Rethrow:
		if b.host(pc) {
			blk.ExitKind = ir.HostExit
			blk.State = state()
			blk.State.addUse()
			break
		}
		// The completion record is a normal completion's, which is
		// dropped; for any other the interpreter reproduces it, from the
		// state before the rethrow -- but a return's where the lowering
		// says it may return natively (When), as the interpreter's rethrow
		// returns: `try { return x } finally { ... }` had deoptimized at
		// each return.
		normal := f.newValue(blk, OpConstF64, Float64)
		normal.Const = ir.Float(ir.RethrowNormal)
		kind := number(in.Left, ir.GuardExit)
		is := f.newValue(blk, OpCmpF64, Bool, kind, normal)
		is.Aux = int(ir.Eq)
		if !in.When || b.cur != b.root {
			gd.guard(OpCheckTrue, None, ir.GuardExit, boxB(is))
			break
		}
		ret, cont := b.blockAfter(blk), b.blockAfter(blk)
		b.placeAfter(blk, []*Block{ret, cont}, cont)
		blk.Kind, blk.Control, blk.State, blk.ExitKind = BlockIf, is, nil, 0
		is.Uses++
		blk.Succs = []*Block{cont, ret}
		cont.Preds, cont.Backedge = []*Block{blk}, []bool{false}
		ret.Kind, ret.Preds, ret.Backedge = BlockReturn, []*Block{blk}, []bool{false}
		b.seal(ret)
		b.seal(cont)
		b.splits = append(b.splits, ret, cont)
		b.next = cont
		blk = ret
		gd.blk = blk
		two := f.newValue(blk, OpConstF64, Float64)
		two.Const = ir.Float(ir.RethrowReturn)
		returns := f.newValue(blk, OpCmpF64, Bool, kind, two)
		returns.Aux = int(ir.Eq)
		gd.guard(OpCheckTrue, None, ir.GuardExit, boxB(returns))
		v := operand(ir.Slot(in.Left.Slot - 1))
		gd.guard(OpCheckInit, None, b.initExit(pc), v)
		if b.p.Captured != nil && !b.p.Cells {
			// Closed before it returns, as a return closes them.
			b.goFrame(blk, pc, ir.Instruction{Op: ir.CloseUpvalues}, gd)
		}
		blk.Control = v
		v.Uses++
	case ir.ParamsDead:
		// The arguments, what the slots have at the function's start --
		// undefined where one is missing, as the VM's call fills them --
		// and the slots in the dead zone.
		// An inlined callee's are its own slots, past its caller's.
		fr := b.cur
		fr.paramArgs = f.refsOf(int(in.Key))
		for i := range fr.paramArgs {
			fr.paramArgs[i] = operand(ir.Slot(fr.base + i))
		}
		for i := range fr.paramArgs {
			u := f.newValue(blk, OpConst, Tagged)
			u.Const = ir.Value{Kind: ir.Uninitialized}
			b.assign(fr.base+i, blk, u)
		}
	case ir.ParamInit:
		b.assign(in.Dest, blk, b.cur.paramArgs[in.Key])
	case ir.ParamDefault:
		// Undefined, passed or missing, is what makes a default run.
		undef := f.newValue(blk, OpStrictNullish, Bool, b.cur.paramArgs[in.Key])
		undef.Aux = 1
		b.assign(in.Dest, blk, boxB(undef))
	case ir.Coercible:
		// Neither null nor undefined, as ?? asks; else Go throws, from an
		// exit at the check.
		nullish := f.newValue(blk, OpStrictNullish, Bool, operand(in.Left))
		nullish.Aux = 2
		gd.guard(OpCheckTrue, None, ir.HostExit, boxB(f.newValue(blk, OpNot, Bool, nullish)))
	case ir.Resolved:
		// True where native code checked; Go's answer, after an exit,
		// checked here, and Go throws for an unresolved name.
		gd.guard(OpCheckTrue, None, ir.HostExit, operand(in.Left))
		b.assign(in.Dest, blk, operand(in.Right))
	case ir.ObjectLiteral, ir.ArrayLiteral:
		// The pool's next object, kept in a cell as a construction's
		// receiver is: nothing runs. An array's elements are the operands
		// (CallSite's Argc of them), written into it.
		site, keep, ok := b.literal(pc)
		if !ok {
			blk.ExitKind = ir.HostExit
			blk.State = state()
			blk.State.addUse()
			break
		}
		var elems []*Value
		var shared []SharedElem
		if in.Op == ir.ArrayLiteral && !site.Shared {
			elems = f.refsOf(in.Extra)
			for i := range elems {
				elems[i] = operand(ir.Slot(in.Dest + i))
			}
		} else if in.Op == ir.ArrayLiteral && site.Shared && in.Extra <= maxVirtualArrayLen {
			okShared := true
			sh := make([]SharedElem, in.Extra)
			for i := range sh {
				x := operand(ir.Slot(in.Dest + i))
				switch {
				case x.Op == OpConst:
					sh[i] = SharedElem{Val: x.Const}
				case x.Op == OpBoxF64 && x.Args[0].Op == OpConstF64:
					sh[i] = SharedElem{Val: x.Args[0].Const}
				case x.Op == OpLoadCell && x.Args[0].Op == OpConstCell:
					sh[i] = SharedElem{Cell: x.Args[0].Const.Bits}
				default:
					okShared = false
				}
				if !okShared {
					break
				}
			}
			if okShared {
				shared = sh
			}
		}
		call := gd.guard(OpCall, Tagged, ir.HostExit, elems...)
		ic := b.f.cache(call)
		ic.Calls = f.oneSite(CallSite{Pool: site.Pool, Alloc: true, Literal: true, Array: in.Op == ir.ArrayLiteral, Argc: len(elems), ThisSlot: -1,
			Shared: in.Op == ir.ArrayLiteral && site.Shared, Reused: site.Reused})
		if shared != nil {
			f.SetSharedElems(call, shared)
		}
		call.Index = keep
		cell := f.newValue(blk, OpCallCell, Source, call)
		r := f.newValue(blk, OpKept, Tagged, cell, call)
		r.Shadow = cell
		b.assign(in.Dest, blk, r)
	case ir.StringAdd:
		if !b.goCalls() {
			blk.ExitKind = ir.HostExit
			blk.State = state()
			blk.State.addUse()
			break
		}
		b.goAdd(blk, in, operand, gd)
	case ir.HasProperty:
		if !b.goCalls() {
			blk.ExitKind = ir.HostExit
			blk.State = state()
			blk.State.addUse()
			break
		}
		if in.Private {
			b.privateIn(blk, pc, in, operand, gd)
			break
		}
		b.goHas(blk, in, 0, operand, gd)
	case ir.ArgumentRead:
		if b.host(pc) {
			blk.ExitKind = ir.HostExit
			blk.State = state()
			blk.State.addUse()
			break
		}
		if b.cur == b.root {
			// The function's own arguments, which Go reads from the frame
			// it entered the code with (GoArgument): arguments[k], or with
			// When arguments.length.
			args := []*Value{operand(in.Left), operand(in.Third)}
			argc := 2
			if in.When {
				args, argc = args[1:], 1
			} else {
				// The parameters a mapped object aliases, as they are, for
				// a key that is one's alias (ir.Program's ArgumentParams),
				// from the frame's first parameter's slot (ParamBase):
				// register code's registers 0 and 1 are its function and
				// its this.
				for i := range b.p.ArgumentParams {
					args = append(args, b.read(b.p.ParamBase+i, blk))
				}
				argc += b.p.ArgumentParams
			}
			call := gd.guard(OpCall, Tagged, ir.HostExit, args...)
			b.f.cache(call).Calls, call.Index = f.oneSite(CallSite{Go: GoArgument, Argc: argc, ThisSlot: -1, FrameArgs: b.p.FrameArgs}), b.f.Keeps
			b.f.Keeps++
			cell := f.newValue(blk, OpCallCell, Source, call)
			r := f.newValue(blk, OpKept, Tagged, cell, call)
			r.Shadow = cell
			b.assign(in.Dest, blk, r)
			break
		}
		// arguments[k] of an inlined call (InlineSite's ReadsArguments), a
		// constant k below the arguments' count, is its argument k, as V8
		// eliminates the arguments object; any other key deoptimizes, and
		// the interpreter, Go's from the next compile on (generic), makes
		// it, its frame given the call's arguments.
		if in.When {
			// arguments.length (register code's args_len), the call's
			// count.
			n := f.newValue(blk, OpConst, Tagged)
			n.Const = ir.Float(float64(len(b.cur.args)))
			b.assign(in.Dest, blk, n)
			break
		}
		if k, ok := constIndex(operand(in.Left)); ok && k < len(b.cur.args) {
			b.assign(in.Dest, blk, b.cur.args[k])
			break
		}
		if n := len(b.cur.args); n > 0 && n <= maxArgumentSelect {
			b.argumentSelect(blk, in, operand(in.Left), gd)
			break
		}
		no := f.newValue(blk, OpConst, Tagged)
		no.Const = ir.Bool(false)
		gd.guard(OpCheckTrue, None, ir.GuardExit, no)
		b.assign(in.Dest, blk, operand(in.Left))
	case ir.NewTarget:
		if b.host(pc) {
			blk.ExitKind = ir.HostExit
			blk.State = state()
			blk.State.addUse()
			break
		}
		if b.cur == b.root {
			b.assign(in.Dest, blk, b.kept(blk, f.newValue(blk, OpNewTarget, Tagged)))
			break
		}
		if b.cur.site.Construct {
			b.assign(in.Dest, blk, b.read(b.cur.base, blk))
			break
		}
		v := f.newValue(blk, OpConst, Tagged)
		v.Const = ir.Value{Kind: ir.Undefined}
		b.assign(in.Dest, blk, v)
	case ir.DeleteProperty:
		if !b.goCalls() {
			blk.ExitKind = ir.HostExit
			blk.State = state()
			blk.State.addUse()
			break
		}
		b.goDelete(blk, in, operand, gd)
	case ir.StringPart:
		// A part's conversion the concat that reads it makes (compile's
		// regStringParts): checked to be a primitive that converts calling
		// nothing, as it is; where the check failed before, converted by
		// Go there, as to_string is.
		if b.fb != nil && b.fb.Generic(pc) {
			if !b.goCalls() {
				blk.ExitKind = ir.HostExit
				blk.State = state()
				blk.State.addUse()
				break
			}
			b.goConcat(blk, ir.Instruction{Op: ir.StringConcat, Dest: in.Dest, Extra: 1}, func(ir.Operand) *Value { return operand(in.Left) }, gd)
			break
		}
		v := operand(in.Left)
		gd.guard(OpPrimitive, None, ir.GuardExit, v)
		b.assign(in.Dest, blk, v)
	case ir.StringConcat:
		if !b.goCalls() {
			blk.ExitKind = ir.HostExit
			blk.State = state()
			blk.State.addUse()
			break
		}
		b.goConcat(blk, in, operand, gd)
	case ir.UpvalueRead, ir.UpvalueWrite:
		if b.cur != b.root && b.cur.site.Captured != nil && int(in.Key) < len(b.cur.site.Captured) {
			// A callback the root never made (InlineSite's Captured): its
			// captured binding the root's own slot, read where the root
			// has it and assigned as the root assigns it -- in its cell,
			// where an exit's frame and what Go runs find it -- exiting
			// to the callee's state.
			slot := b.cur.site.Captured[in.Key]
			if in.Op == ir.UpvalueRead || in.Check {
				v := b.read(slot, blk)
				if in.Check {
					gd.guard(OpCheckInit, None, b.initExit(pc), v)
				}
				if in.Op == ir.UpvalueRead {
					b.assign(in.Dest, blk, v)
					break
				}
			}
			x := operand(in.Left)
			w := gd.guard(OpPropWrite, None, ir.HostExit, b.cellOf(blk, slot), x)
			w.Key, w.Upvalue = localKey(slot), true
			if b.root.p.Cells || slot >= b.root.p.UpvalueBase {
				w.Key = upvalueKey
			}
			b.write(slot, blk, x)
			break
		}
		if b.cur != b.root && (b.cur.site.Upvalues != 0 || b.cur.site.ByCode != 0) {
			// An inlined callee's captured binding, read from its cell
			// anew each time (OpUpvalueCell's Aux 2): a call may assign it.
			// One checked by its code (ByCode) reads the cells of the
			// function the call calls, its frame's register 0, checked
			// at the call (OpSameCode): Aux 3, of that function's object.
			cell := b.upvalueCell(blk, gd, int(in.Key))
			if in.Op == ir.UpvalueRead || in.Check {
				v := f.newValue(blk, OpLoadCell, Tagged, cell)
				v.Shadow = cell
				if in.Check {
					gd.guard(OpCheckInit, None, b.initExit(pc), v)
				}
				if in.Op == ir.UpvalueRead {
					b.typedUpvalue(pc, v)
					b.assign(in.Dest, blk, v)
					break
				}
			}
			// Assigned in its cell, as the function's own are: the cell may
			// be one the function's code reads -- a binding both captured, a
			// local of its own the callee captured -- whose value it has
			// read before, which it reads again (reloadUpvalues).
			w := gd.guard(OpPropWrite, None, ir.HostExit, cell, operand(in.Left))
			w.Key, w.Upvalue = upvalueKey, true
			b.reloadUpvalues(blk)
			break
		}
		if b.cur != b.root {
			blk.ExitKind = ir.HostExit
			blk.State = state()
			blk.State.addUse()
			break
		}
		slot := b.p.UpvalueBase + int(in.Key)
		if in.Op == ir.UpvalueRead {
			v := b.read(slot, blk)
			if in.Check {
				gd.guard(OpCheckInit, None, b.initExit(pc), v)
			}
			b.typedUpvalue(pc, v)
			b.assign(in.Dest, blk, v)
			break
		}
		if in.Check {
			gd.guard(OpCheckInit, None, b.initExit(pc), b.read(slot, blk))
		}
		cell := f.newValue(blk, OpUpvalueCell, Source)
		cell.Index = int(in.Key)
		x := operand(in.Left)
		w := gd.guard(OpPropWrite, None, ir.HostExit, cell, x)
		w.Key, w.Upvalue = upvalueKey, true
		b.write(slot, blk, x)
	case ir.StringConst, ir.TemplateObject:
		cell, word, ok := b.stringCell(pc)
		if !ok {
			blk.ExitKind = ir.HostExit
			blk.State = state()
			blk.State.addUse()
			break
		}
		c := f.newValue(blk, OpConstCell, Source)
		c.Const = ir.Value{Bits: uint64(cell)}
		if sf := b.strContentFB(); sf != nil && in.Op == ir.StringConst {
			if s, ok := sf.StringContent(pc); ok {
				ic := f.cache(c)
				ic.Str, ic.HasStr, ic.StrWord = s, true, word
			}
		}
		v := f.newValue(blk, OpLoadCell, Tagged, c)
		v.Shadow = c
		b.assign(in.Dest, blk, v)
	case ir.BigIntConst:
		var cell uintptr
		var bits uint64
		kind, ok := BigConstHeap, false
		if fb := b.bigConstFB(); fb != nil {
			cell, bits, kind, ok = fb.BigIntCell(pc)
		}
		if !ok || cell == 0 {
			blk.ExitKind = ir.HostExit
			blk.State = state()
			blk.State.addUse()
			break
		}
		c := f.newValue(blk, OpConstCell, Source)
		c.Const = ir.Value{Bits: uint64(cell)}
		v := f.newValue(blk, OpLoadCell, Tagged, c)
		v.Shadow = c
		if kind == BigConstInt64 || kind == BigConstUint64 {
			// Its bits, which an unboxing takes (OpConstI64).
			v.Aux, v.Const = kind, ir.Value{Bits: bits}
		}
		b.assign(in.Dest, blk, v)
	case ir.FieldDefine:
		add, ok := b.define(pc)
		if calls := b.callsAt(pc); !ok && len(calls) == 1 && calls[0].Instr != 0 && b.cur == b.root {
			// A field Go defines, called from native code (CallSite's
			// Instr): one whose literal's layout Define does not plan --
			// past a spread, a computed key or __proto__ -- as V8's code
			// calls its DefineKeyedOwnIC's runtime. Each had left native
			// code.
			call := gd.guard(OpCall, Tagged, ir.HostExit, operand(in.Left), operand(in.Right))
			b.f.cache(call).Calls, call.Index = calls, b.callKeepAt(pc)
			cell := f.newValue(blk, OpCallCell, Source, call)
			r := f.newValue(blk, OpKept, Tagged, cell, call)
			r.Shadow = cell
			b.write(in.Left.Slot, blk, r)
			if b.hasCells() {
				b.reloadAfterCall(blk)
			}
			break
		}
		if !ok {
			if b.whole(blk, pc, in, gd) {
				break
			}
			blk.ExitKind = ir.HostExit
			blk.State = state()
			blk.State.addUse()
			break
		}
		object := gd.guard(OpObjectOf, Ptr, ir.HostExit, operand(in.Left))
		w := gd.guard(OpPropWrite, None, ir.HostExit, object, operand(in.Right))
		w.Key, b.f.cache(w).Add = add.Key, add
	case ir.TypeTest:
		if t, ok := b.knownBool(blk, &in); ok {
			b.assign(in.Dest, blk, b.boolean(blk, t))
			break
		}
		v := gd.guard(OpTypeIs, Bool, ir.HostExit, operand(in.Left))
		v.Index = int(in.Key)
		if !in.When {
			v.Const = ir.Value{Bits: 1}
		}
		b.assign(in.Dest, blk, boxB(v))
	case ir.Host, ir.Call:
		if in.Op == ir.Host && b.awaitAt(pc) {
			b.await(blk, pc, in)
			break
		}
		if in.Op == ir.Host && in.Frame && b.cur == b.root && b.goCalls() {
			// Go makes it from native code, on the frame it entered the code
			// with (GoHost), and native code goes on after it.
			sp := b.p.Locals + b.p.Maps[pc].Depth
			args := f.refsOf(in.Extra)
			for i := range args {
				args[i] = b.read(sp-in.Extra+i, blk)
			}
			call := gd.guard(OpCall, Tagged, ir.HostExit, args...)
			site := f.callSite(CallSite{Go: GoHost, Argc: in.Extra, ThisSlot: -1})
			if fb, ok := b.fb.(FrameMadeFeedback); ok && b.p.FrameArgs && in.Extra == 0 && in.Dest >= 0 {
				// A rest parameter's array, an arguments object: natively
				// where the code runs as a native callee (mir's frameMade).
				if m, ok := fb.FrameMade(pc); ok && m.Pool != 0 && m.Made != MadeNone {
					site.Pool, site.Made, site.MadeFrom = m.Pool, m.Made, m.From
				}
			}
			b.f.cache(call).Calls, call.Index = f.siteOf(site), b.f.Keeps
			b.f.Keeps++
			b.f.HostsLeft = append(b.f.HostsLeft, pc)
			if in.Dest >= 0 {
				cell := f.newValue(blk, OpCallCell, Source, call)
				r := f.newValue(blk, OpKept, Tagged, cell, call)
				r.Shadow = cell
				b.assign(in.Dest, blk, r)
			}
			// A getter or a setter Go calls may assign a captured binding.
			if b.hasCells() {
				b.reloadAfterCall(blk)
			}
			break
		}
		if in.Op == ir.Host && in.Whole && b.wholeAt(pc) && b.goCalls() {
			// A computed key's define the site's keys tell, ahead of Go's.
			if site, ok := b.keyedStore(pc); ok && site.Define {
				if reads, n, _, _ := in.WholeOperands(b.p.Regs); n == 3 {
					var stored bool
					blk, stored = b.keyedStores(blk, site, pc, in, b.read(reads[0], blk), b.read(reads[1], blk), b.read(reads[2], blk), gd, state)
					gd.blk = blk
					if stored {
						break
					}
				}
			}
		}
		if in.Op == ir.Host && in.Whole && (b.iterStart(blk, pc, in) || b.whole(blk, pc, in, gd)) {
			break
		}
		if in.Tail && in.Window {
			// A non-reentrant built-in intrinsic or leaf (Math.*, String.prototype.charCodeAt,
			// String.fromCharCode, String.prototype.charAt/slice/substring/substr, RegExp.prototype.test,
			// Object.prototype.hasOwnProperty.call, etc.) never pushes a JS frame or recurses,
			// and exits at pc on any guard miss or refusal so Go still performs proper tail call
			// elimination.
			if in.Op == ir.Host {
				if k, ok := b.intrinsic(pc); ok {
					b.intrinsicCall(blk, pc, k, gd, boxF)
					break
				}
				if b.charCode(pc) {
					b.charCodeCall(blk, pc, gd, boxF)
					break
				}
				if fn, ok := b.fromCharCode(pc); ok {
					b.fromCharCodeCall(blk, pc, fn, gd)
					break
				}
				if fn, kind, ok := b.substring(pc); ok && b.goCalls() {
					b.substringCall(blk, pc, fn, kind, gd)
					break
				}
			}
			if b.cur == b.root {
				if calls := b.callsAt(pc); len(calls) == 1 {
					if c := calls[0]; c.Go == GoCall && !c.New && !c.InstanceOf && !c.TypeOf && c.Argc <= abi.MaxGoArgs-2 && b.goCalls() && !b.fb.Generic(pc) {
						if lf := b.leafFB(); lf != nil {
							if fn, ok := lf.Leaf(pc); ok {
								b.windowLeaf(blk, pc, in, c, fn, gd)
								break
							}
						}
						if vf, ok := b.fb.(ViaLeafFeedback); ok && c.Method && c.Argc >= 1 {
							if call, fn, ok := vf.ViaLeaf(pc); ok {
								b.windowViaLeaf(blk, pc, in, c, call, fn, gd)
								break
							}
						}
					}
				}
			}
			// Register code's call in tail position: shallow in the stack,
			// the ordinary call, its result the instruction's register.
			// Deeper, where the interpreter gives the frame to the callee
			// in place (the VM's regTailTo), a call of the closure the frame
			// runs is a jump to the code's start (OpTailSelf): the window's function, receiver and arguments
			// its registers 0, 1 and on -- the receiver a method call's,
			// undefined otherwise -- undefined in the rest; an arrow's
			// register 1 is the this it captured, which a call of itself
			// keeps (TailArrow) and a call of another function, which
			// takes the call's receiver, does not. Any other call there
			// leaves for the interpreter to make (OpTailRoom's), as does
			// one in an inlined frame, or in code whose frame holds what
			// it may not give up: registers a closure captures, the
			// arguments it keeps.
			if b.framelessTail(pc) {
				// A push or a pop native code makes itself, which runs no
				// script and makes no frame: the frame it would give up is
				// none any frame Go makes reads, so it is made as any call,
				// at any depth, as an intrinsic's is above -- its checks'
				// failure leaving at the call, where the interpreter makes
				// it. An inlined pop_node's this.stack.pop() had left native
				// code at each call deep in uglify-js's walk, 18,000 times a
				// run.
			} else if p := b.root.p; b.cur == b.root && p.GivesFrame() && (p.Captured == nil || len(b.given) == 0 && !b.provisional || b.inlinedAt(blk, pc) == nil) {
				a := in.Left.Slot
				args := f.refsOf(in.Extra + 3)[:0]
				fn := b.read(a, blk)
				args = append(args, fn, fn)
				switch {
				case in.When:
					args = append(args, b.read(a+1, blk))
				default:
					this := f.newValue(blk, OpConst, Tagged)
					this.Const = ir.Value{Kind: ir.Undefined}
					args = append(args, this)
				}
				for i := range in.Extra {
					args = append(args, b.read(a+2+i, blk))
				}
				v := gd.guard(OpTailSelf, None, ir.HostExit, args...)
				v.Index, v.Const = p.ParamBase+p.Params, ir.Value{Bits: uint64(p.Regs)}
				v.Key = TailWindow
				if p.Captured != nil {
					// Its captured registers in cells of their own: a
					// native callee's frame given up (TailCells), where
					// they had left native code at every such call --
					// prepack's, prettier's and uglify-js's walkers,
					// 18,000 to 33,000 times a run. Not in a build that
					// inlines the closures the root gives its callees
					// (provisional, given) where it inlines the call's
					// callee, whose plan a jump that takes such a closure
					// made would break: AWFY's Vector's contains, which
					// gives hasSome its test in tail position, ran Havlak
					// 16% slower so.
					v.Key |= TailCells
				}
				if p.ArrowThis {
					// The call's receiver went to register 1 in a call of
					// the arrow itself too, and so to the callee of a call
					// of another function that its jump made -- Babel's
					// name => this.scope.removeBinding(name), deep in a
					// traversal, ran removeBinding with the arrow's this.
					v.Key |= TailArrow
				}
				if p.Origin != nil && !looped(p, 0) {
					// The start polls (OpPoll), which the jump goes to.
					v.Key |= TailPolled
				}
				calls := b.callsAt(pc)
				if goCall(calls) && b.inlinedAt(blk, pc) == nil {
					// The call made where the stack is shallow is Go's: deep
					// in a native callee's frame, the call of Go where the
					// call jumps to no code, Go giving the frame up for a
					// built-in -- the prelude's Container index,
					// this.nodes.indexOf(child), had left native code at
					// each call deep in the stack, 10,400 times in every Web
					// Tooling tool's process, Babel's newFn's fn.apply(this,
					// arguments) 24,700 times a run.
					v.Key |= TailGo
				}
				if fr := b.inlinedAt(blk, pc); fr != nil && (fr.through && !fr.missGeneric || (len(calls) == 0 || fr.missGeneric) && !b.provisional && b.given == nil) {
					// A callee the code inlines, where the stack is
					// shallow: deeper, its code, which its native callers
					// call, jumped to all the same -- but in a build that
					// inlines a closure the root gives, which the jump
					// would take made (leavesOut). It had left native code
					// at every such call. So too the functions of a call
					// of several inlined behind checks, whose call past
					// them (polyThrough) has only those not inlined, or
					// only its generic call.
					calls = b.nativeCalls(pc)
				} else if fr != nil {
					// A first build, whose callee's code another build jumps
					// to here.
					b.heldBack = b.heldBack || b.provisional
					if fr.missGeneric {
						calls = nil
					}
				}
				if len(calls) != 0 && calls[0].Go == 0 {
					// In a native callee's frame, a call of another of
					// the functions the call has is a jump to its code,
					// its window in place of this one, as the stack
					// form's (mir's windowTailJump), and of any other
					// function through its link (genericWindowTailJump).
					b.f.cache(v).Calls = calls
				} else if len(calls) == 1 && calls[0].Go == GoCall && calls[0].GenericRealm != 0 && !calls[0].New {
					// A call that learned no function, made by Go where
					// the stack is shallow: deeper, any function's code
					// through its link, its frame in this one's place
					// (genericWindowTailJump), as V8's code calls what its
					// feedback has not seen through its Call builtin. Each
					// had left native code: esprima's parser 96,000 times
					// a run, of functions with code.
					c0 := calls[0]
					b.f.cache(v).Calls = b.f.oneSite(CallSite{Generic: true, GenericEnv: c0.GenericEnv, GenericRealm: c0.GenericRealm,
						Argc: c0.Argc, Method: c0.Method, ThisSlot: -1})
				}
			} else if !b.tailLeftOut(blk, pc) {
				if p := b.root.p; b.provisional && b.cur == b.root && p.GivesFrame() && p.Captured != nil {
					b.heldBack = true // the frame given up here, by another build
				}
				var room *Value
				if b.cur == b.root && goCall(b.callsAt(pc)) && b.inlinedAt(blk, pc) == nil {
					// The call made past it Go's, as OpTailSelf's TailGo,
					// its function the guard's operand: deep in a native
					// callee's frame made all the same where it is a
					// built-in, Go giving the frame up -- Babel's newFn,
					// which keeps its arguments, fn.apply(this, arguments),
					// 24,700 times a run.
					room = gd.guard(OpTailRoom, None, ir.HostExit, b.read(b.cur.base+in.Left.Slot, blk))
					room.Key |= TailGo
				} else if b.tailUnmarked(blk, pc) {
					room = gd.deopt(OpTailRoom, None)
				} else {
					room = gd.guard(OpTailRoom, None, ir.HostExit)
				}
				room.Index = b.cur.depth
			}
		} else if in.Tail {
			// Deep in the stack the frame is given up, where it holds no
			// captured local: native code makes a call of the function
			// itself a jump to its start, and, in a native callee's frame,
			// one of a function the call is seen to call a jump to that
			// function's code, its frame in place of this one (OpTailSelf);
			// Go makes any other.
			if p := b.root.p; b.cur == b.root && p.Captured == nil && !p.ArrowThis && !p.ClassConstructor && !p.FrameArgs {
				sp := p.Locals + p.Maps[pc].Depth
				args := f.refsOf(in.Extra + 2)[:in.Extra+1]
				for i := range args {
					args[i] = b.read(sp-in.Extra-1+i, blk)
				}
				if in.When || p.This {
					// A method's receiver, below the function, or none.
					this := f.newValue(blk, OpConst, Tagged)
					this.Const = ir.Value{Kind: ir.Undefined}
					if in.When {
						this = b.read(sp-in.Extra-2, blk)
					}
					args = append(args, this)
				}
				v := gd.guard(OpTailSelf, None, ir.HostExit, args...)
				v.Index, v.Const = p.Params, ir.Value{Bits: uint64(p.UpvalueBase)}
				if in.When || p.This {
					v.Key |= 1
				}
				if p.This {
					v.Key |= 2
				}
				if calls := b.callsAt(pc); len(calls) != 0 && calls[0].Go == 0 {
					b.f.cache(v).Calls = calls
				}
			} else {
				// An inlined callee's frame is not a level of its own: the
				// frames it is inlined in count, as the interpreter's
				// frames would (OpTailRoom's Index).
				room := gd.guard(OpTailRoom, None, ir.HostExit)
				room.Index = b.cur.depth
			}
		}
		if k, ok := b.intrinsic(pc); ok && in.Op == ir.Host {
			b.intrinsicCall(blk, pc, k, gd, boxF)
			break
		}
		if in.Op == ir.Host && b.charCode(pc) {
			b.charCodeCall(blk, pc, gd, boxF)
			break
		}
		if fn, ok := b.fromCharCode(pc); ok && in.Op == ir.Host {
			b.fromCharCodeCall(blk, pc, fn, gd)
			break
		}
		if fp, ok := b.forEaches[pc]; ok && in.Op == ir.Host && b.cur == b.root {
			if fp.site.Kind&abi.LoopKindMask == abi.LoopSort {
				b.sortCall(blk, pc, fp)
				break
			}
			b.forEachCall(blk, pc, fp)
			break
		}
		if fn, ok := b.parseIntAt(pc); ok && in.Op == ir.Host {
			b.parseIntCall(blk, pc, fn, gd)
			break
		}
		if fn, kind, ok := b.indexOfAt(pc); ok && in.Op == ir.Host {
			b.indexOfCall(blk, pc, fn, kind, gd)
			break
		}
		if fn, ok := b.leafAt(pc); ok && in.Op == ir.Host {
			b.leafCall(blk, pc, fn, gd)
			break
		}
		if fn, ok := b.bigStringAt(pc); ok && in.Op == ir.Host {
			b.bigStringCall(blk, pc, fn, gd)
			break
		}
		if fn, kind, ok := b.substring(pc); ok && in.Op == ir.Host {
			b.substringCall(blk, pc, fn, kind, gd)
			break
		}
		if k, ok := b.instanceOf(pc); ok && in.Op == ir.Host {
			b.instanceOfOp(blk, pc, k, gd, boxB)
			break
		}
		if cells, ok := b.typeofAt(pc); ok && in.Op == ir.Host {
			b.typeofCall(blk, pc, cells)
			break
		}
		if fr := b.inlinedAt(blk, pc); fr != nil && !b.isThrough(blk) {
			b.inlineCall(blk, pc, fr, gd, state)
			break
		}
		if b.isMiss(blk) {
			b.windowCall(blk, pc, in, b.cur.missCalls[pc].sites, gd)
			break
		}
		if calls := b.callsAt(pc); calls != nil && in.Window {
			b.windowCall(blk, pc, in, calls, gd)
			break
		}
		if calls := b.callsAt(pc); calls != nil && b.cur == b.root {
			// The call's operands, from the receiver or the function on; its
			// result is the slot below them, and in a keep cell.
			n := calls[0].Argc + 1
			if calls[0].Method {
				n++
			}
			if calls[0].Super {
				// The this slot, then the arguments.
				n = calls[0].Argc + 1
			}
			if calls[0].Instr != 0 {
				// An operation's operands (CallSite's Instr).
				n = calls[0].Argc
			}
			sp := b.p.Locals + b.p.Maps[pc].Depth
			if calls[0].StringSelf && n == 1 && len(calls) == 1 {
				b.stringSelfCall(blk, pc, calls, sp-1)
				break
			}
			args := f.refsOf(n)
			for i := range args {
				if i > 0 || !calls[0].Super {
					args[i] = b.read(sp-n+i, blk)
				}
			}
			if calls[0].Super {
				args[0] = b.read(b.p.Locals-1, blk)
			}
			if calls[0].Forward {
				// f.apply(x, arguments) of the realm's apply, which the
				// call makes (CallSite's Forward); any other apply is the
				// interpreter's, which makes the arguments object.
				apply := gd.guard(OpObjectOf, Ptr, ir.HostExit, args[1])
				same := gd.guard(OpSameObject, None, ir.HostExit, apply)
				same.Const = ir.Value{Bits: uint64(calls[0].Apply)}
			}
			call := gd.guard(OpCall, Tagged, ir.HostExit, args...)
			b.f.cache(call).Calls, call.Index = calls, b.callKeepAt(pc)
			if calls[0].Go == GoCall {
				// Go makes it, which counts it as an exit's would.
				b.f.HostsLeft = append(b.f.HostsLeft, pc)
			}
			cell := f.newValue(blk, OpCallCell, Source, call)
			r := f.newValue(blk, OpKept, Tagged, cell, call)
			r.Shadow = cell
			b.write(b.p.Locals+b.p.Maps[pc+1].Depth-1, blk, r)
			if calls[0].Super && b.p.This {
				// The this it bound, which the frame's this slot, the
				// program's last local, holds from here (jitcompile's
				// push_this checks it is bound).
				b.write(b.p.Locals-1, blk, r)
			}
			// The callee may have assigned a captured binding. A guard
			// after the call exits to the next instruction, as the site
			// there fails: never again, once it has (Generic).
			if b.hasCells() {
				b.reloadAfterCall(blk)
			}
			break
		}
		if b.unfedCall(pc, in) {
			// A call neither the interpreter nor native code has made
			// deoptimizes, as V8's code does for insufficient feedback (its
			// graph builders' unconditional deoptimization): the
			// interpreter makes it, its caches learning the target, which
			// the function's next compile, on its own budget, calls. Not a
			// host exit, which Go would make at every arrival -- nor one
			// counted among the code's host operations.
			blk.ExitKind = ir.GuardExit
			f.UnfedGuards = f.appendInt(f.UnfedGuards, pc)
			blk.State = state()
			blk.State.addUse()
			break
		}
		if b.cur == b.root {
			b.f.HostsLeft = append(b.f.HostsLeft, pc)
		}
		blk.ExitKind = ir.HostExit
		blk.State = state()
		blk.State.addUse()
		if b.provisional && b.cur != b.root && slices.Contains(b.cur.pending, pc) {
			// A call of what the callee is given, which the analysis reads
			// the callee of here (calledClosures).
			b.givenStates = append(b.givenStates, givenState{fr: b.cur, pc: pc, state: blk.State})
		}
		// A generator's yield, which code a loop's step resumed natively
		// makes itself (Block's Yield): its value in its operand's
		// register, its handlers the code's by register pc, which a
		// resumption finds again without anything saved.
		if in.Suspend && b.cur == b.root {
			blk.Yield, blk.YieldSlot = true, in.Left.Slot
		}
	}
}

// defineByGo makes in blk the call of Go that defines the class field key of
// recv as val (a PropertyWrite's Define), at state st.
func (b *builder) defineByGo(blk *Block, recv, val *Value, key uint32, st *FrameState) {
	f := b.f
	call := f.newValue(blk, OpCall, Tagged, recv, val)
	call.Aux, call.State = int(ir.HostExit), st
	st.addUse()
	f.cache(call).Calls, call.Index = f.oneSite(CallSite{Go: GoCall, Accessor: AccessorSet, Key: key, Argc: 1, ThisSlot: -1}), f.Keeps
	f.Keeps++
	if b.hasCells() {
		b.reloadAfterCall(blk)
	}
}

// whole makes register code's instruction at pc, in, which the builder
// leaves to Go, a call of Go that runs it whole on the register frame
// (CallSite's Whole), at the root -- an operator (CallSite's Operate), in
// an inlined frame too (wholeAt) -- where it is its origin's only
// instruction and its operands are its registers (ir.Instruction's
// WholeOperands): its operands the registers it reads, its result the one
// it writes, and native code goes on after it. What Go refuses, or what
// does not go on to the next instruction -- a throw, code found invalid --
// leaves at the call, Go finishing it there. It reports whether it made
// the call.
func (b *builder) whole(blk *Block, pc int, in ir.Instruction, gd *guarder) bool {
	if !b.wholeAt(pc) {
		return false
	}
	p := b.p
	reads, n, dest, _ := in.WholeOperands(p.Regs)
	f := b.f
	var site *CallSite
	if in.Operate {
		// Its operands', in an inlined frame past the root's registers,
		// which WholeOperands counts by; the second may be an immediate.
		reads[0], reads[1], dest = in.Left.Slot, in.Right.Slot, in.Dest
		site = f.callSite(CallSite{Go: GoCall, Whole: true, Operate: true, Operator: in.Operator, Form: in.Form, Argc: 2, ThisSlot: -1})
	} else if sites := b.fb.NativeCalls(pc); len(sites) != 0 && sites[len(sites)-1].Whole && sites[len(sites)-1].Argc == n {
		// What native code makes of it itself first, as of the stack
		// form's operation's site (CallSite's ArrayIter, Append, Copies,
		// ObjectRest), past the methods a for...of's start calls
		// (iterStart).
		site = &sites[len(sites)-1]
	} else {
		site = f.callSite(CallSite{Go: GoCall, Whole: true, Argc: n, ThisSlot: -1})
	}
	if site.StringSelf && n == 1 && dest == reads[0] {
		// A computed key's conversion of its own register (StringSelf): a
		// string is its own key, told natively; Go converts any other.
		b.wholeStringSelf(blk, pc, site, dest)
		return true
	}
	if in.Operate {
		// Two numbers natively, the routine's call beside them.
		if other, cont := b.operateNumbers(blk, in, dest, gd); cont != nil {
			blk, gd.blk = other, other
			defer func() { b.next, gd.blk = cont, cont }()
		}
		if b.operatesStrings(pc, in) {
			b.operateStrings(blk, pc, in, site, dest, gd.state())
			return true
		}
	}
	args := f.refsOf(site.Argc)
	for i := range args {
		if in.Operate && reads[i] < 0 {
			// The instruction's immediate.
			v := f.newValue(blk, OpConst, Tagged)
			v.Const = in.Right.Literal
			args[i] = v
			continue
		}
		args[i] = b.read(reads[i], blk)
	}
	call := gd.guard(OpCall, Tagged, ir.HostExit, args...)
	calls := b.spreadSites(pc, n)
	if calls == nil {
		calls = f.siteOf(site)
		b.operatedFrom(pc)
	}
	f.cache(call).Calls, call.Index = calls, f.Keeps
	f.Keeps++
	if dest >= 0 {
		cell := f.newValue(blk, OpCallCell, Source, call)
		r := f.newValue(blk, OpKept, Tagged, cell, call)
		r.Shadow = cell
		b.assign(dest, blk, r)
	}
	// What it runs may assign a captured binding.
	if b.hasCells() {
		b.reloadAfterCall(blk)
	}
	return true
}

// spreadSites are the functions the call_spread at pc, of n operands, calls
// natively (CallSite's Spread), or nil where Go makes it.
func (b *builder) spreadSites(pc, n int) []*CallSite {
	sites := b.fb.NativeCalls(pc)
	if n != 3 || len(sites) == 0 || !sites[0].Spread {
		return nil
	}
	var calls []*CallSite
	for i := range sites {
		calls = b.f.appendSite(calls, &sites[i])
	}
	return calls
}

// wholeEqual is the condition of a branch Go compares whole (ir's Whole on
// a Branch) -- a loose equality's, a relational comparison's -- at the
// root or in an inlined frame (wholeAt), where an operand's conversion to a primitive may run script: a
// call of Go of the comparison of its two operands (CallSite's Compare),
// the immediate or the bound read from its cell among them, its result
// the comparison's, which the branch takes. What Go refuses, or what does
// not go on at the branch's target or after it -- a throw, code found
// invalid -- leaves at the call, Go finishing it there. The result is a
// boolean, whose truth never leaves.
func (b *builder) wholeEqual(blk *Block, pc int, in ir.Instruction, x, y *Value, gd *guarder) *Value {
	f := b.f
	call := gd.guard(OpCall, Tagged, ir.HostExit, x, y)
	f.cache(call).Calls, call.Index = f.oneSite(CallSite{Go: GoCall, Whole: true, Compare: true, Operator: in.Operator, Argc: 2, ThisSlot: -1}), f.Keeps
	f.Keeps++
	b.operatedFrom(pc)
	cell := f.newValue(blk, OpCallCell, Source, call)
	r := f.newValue(blk, OpKept, Tagged, cell, call)
	r.Shadow = cell
	// What it runs may assign a captured binding.
	if b.hasCells() {
		b.reloadAfterCall(blk)
	}
	return r
}

// wholeStringSelf is whole's call of Go of site, the operation at pc of
// the one register reg it writes too, whose result is the register itself
// where that holds a string (CallSite's StringSelf): told by its word,
// natively, and by the call, on a branch of its own, for anything else,
// native code going on after either.
func (b *builder) wholeStringSelf(blk *Block, pc int, site *CallSite, reg int) {
	f := b.f
	x := b.read(reg, blk)
	st := b.state(blk, pc)
	is := f.newValue(blk, OpTypeIs, Bool, x)
	is.Index, is.Aux, is.State = int(ir.TypeString), int(ir.HostExit), st
	st.addUse()
	_, other, _ := b.split(blk, is, true)
	call := f.newValue(other, OpCall, Tagged, x)
	f.cache(call).Calls, call.Index = f.siteOf(site), f.Keeps
	f.Keeps++
	call.Aux, call.State = int(ir.HostExit), st
	st.addUse()
	f.HostsLeft = append(f.HostsLeft, pc)
	kept := f.newValue(other, OpCallCell, Source, call)
	r := f.newValue(other, OpKept, Tagged, kept, call)
	r.Shadow = kept
	b.assign(reg, other, r)
	// A key's conversion may run script, which may assign a captured
	// binding, as a callee may.
	if b.hasCells() {
		b.reloadAfterCall(other)
	}
}

// operated is the answer of in, an operator (ir.Instruction's Operate) but
// a remainder or a power, of the numbers x and y, in its form (ir.Form).
func (b *builder) operated(blk *Block, in ir.Instruction, x, y *Value) *Value {
	f := b.f
	box := func(v *Value) *Value { return f.newValue(blk, OpBoxF64, Tagged, v) }
	var r *Value
	if in.Operator == ir.Mul && in.Right.Slot < 0 && in.Right.Literal.Bits == math.Float64bits(1) {
		// The number itself: +x, a step's old value.
		r = box(x)
	} else {
		r = b.binary(blk, in.Operator, x, y, box, nil)
	}
	if in.Form == ir.FormInt32 {
		r = box(f.newValue(blk, OpI32ToF64, Float64, f.newValue(blk, OpToInt32, Int32, r.Args[0])))
	}
	return r
}

// operateNumbers makes in, an operator its routine makes (ir.Instruction's
// Operate), of two numbers in blk (numbersFirst), its answer to dest: the
// routine is other's to call, and the code goes on in cont.
func (b *builder) operateNumbers(blk *Block, in ir.Instruction, dest int, gd *guarder) (other, cont *Block) {
	if dest < 0 {
		return nil, nil
	}
	gd.state()
	x := b.read(in.Left.Slot, blk)
	var y *Value
	if in.Right.Slot >= 0 {
		y = b.read(in.Right.Slot, blk)
	} else {
		y = b.f.newValue(blk, OpConst, Tagged)
		y.Const = in.Right.Literal
	}
	num, other, cont := b.numbersFirst(blk, x, y, gd.state())
	if cont == nil {
		return nil, nil
	}
	n, m := b.numberOf(num, x), b.numberOf(num, y)
	switch in.Operator {
	case ir.Mod, ir.Pow:
		// As an ordinary site's: Go's at an exit where not exact.
		op := OpModF64
		if in.Operator == ir.Pow {
			op = OpPowF64
		}
		gd.blk = num
		b.assign(dest, num, b.f.newValue(num, OpBoxF64, Tagged, gd.guard(op, Float64, ir.HostExit, n, m)))
	default:
		b.assign(dest, num, b.operated(num, in, n, m))
	}
	return other, cont
}

// operatesStrings reports whether the operator at pc, in (ir.Instruction's
// Operate), met strings beside its objects, by the lattice or for want of
// one, and converts them to numbers itself: one of a register and an immediate that is no
// addition of theirs, nor a remainder or a power, whose native code leaves
// where it is not exact.
func (b *builder) operatesStrings(pc int, in ir.Instruction) bool {
	if in.Right.Slot >= 0 || in.Left.Slot < 0 || in.Right.Literal.Kind != ir.Number {
		return false
	}
	switch in.Form {
	case ir.FormAppend, ir.FormPrepend:
		return false
	}
	switch in.Operator {
	case ir.Add, ir.Mod, ir.Pow:
		return false
	}
	fb := b.operandFB()
	if fb == nil {
		return false
	}
	k, ok := fb.Operands(pc)
	return !ok || k&abi.OperandString != 0
}

// operateStrings is whole's call of the routine of site, the operator at pc
// of a register and an immediate (operatesStrings), beside the native
// conversion of a string (OpOddballF64), told by its word, whose digits
// native code reads: the routine makes an object's conversion natively and
// leaves a string's to Go, so that a site that met one object had called
// Go for each of its strings.
func (b *builder) operateStrings(blk *Block, pc int, in ir.Instruction, site *CallSite, dest int, st *FrameState) {
	f := b.f
	x := b.read(in.Left.Slot, blk)
	is := f.newValue(blk, OpTypeIs, Bool, x)
	is.Index, is.Aux, is.State = int(ir.TypeString), int(ir.HostExit), st
	st.addUse()
	str, other, _ := b.split(blk, is, true)

	n := f.newValue(str, OpOddballF64, Float64, x)
	n.Aux, n.State = int(ir.HostExit), st
	st.addUse()
	if b.goCalls() {
		// Go's conversion of what is no plain number's digits (GoNumber).
		n.Index = 1
	}
	y := f.newValue(str, OpConstF64, Float64)
	y.Const = in.Right.Literal
	b.assign(dest, str, b.operated(str, in, n, y))

	k := f.newValue(other, OpConst, Tagged)
	k.Const = in.Right.Literal
	call := f.newValue(other, OpCall, Tagged, x, k)
	f.cache(call).Calls, call.Index = f.siteOf(site), f.Keeps
	f.Keeps++
	call.Aux, call.State = int(ir.HostExit), st
	st.addUse()
	b.operatedFrom(pc)
	kept := f.newValue(other, OpCallCell, Source, call)
	r := f.newValue(other, OpKept, Tagged, kept, call)
	r.Shadow = kept
	b.assign(dest, other, r)
	// What it runs may assign a captured binding.
	if b.hasCells() {
		b.reloadAfterCall(other)
	}
}

// wholeAt reports whether whole, or wholeEqual, makes the instruction at pc
// a call of Go that runs it whole: at the root, its origin's only
// instruction, its operands its register instruction's own. In an inlined
// frame, whose registers Go does not have, an operator or a branch's
// comparison alone (operates), which its routine makes of its operands'
// values, where the frame may be made by Go while an operand's conversion
// runs (frame's noCalls), as a call of a function made from it has it made
// (frameCall).
func (b *builder) wholeAt(pc int) bool {
	p := b.p
	if !b.goCalls() || p.Origin == nil || pc+1 >= len(p.Code) || !p.WholeAlone(pc) {
		return false
	}
	in := &p.Code[pc]
	if b.cur != b.root && (!operates(in) || b.cur.noCalls) {
		return false
	}
	_, _, _, ok := in.WholeOperands(p.Regs)
	return ok
}

// operates reports whether in is an operator (ir.Instruction's Operate) or
// a branch's comparison (its Whole) that its routine makes
// (abi.GoStubCompare) of its two operands' values: what Go too makes
// without the frame's registers.
func operates(in *ir.Instruction) bool {
	return in.Operate || in.Op == ir.Branch && in.Whole
}

// operatedFrom notes a call at pc of an operator's or a comparison's
// routine: at the root, among the operations the code leaves to Go
// (Func's HostsLeft); from an inlined frame, the frame's slots, which Go
// writes the frame to while an operand's conversion runs, as a call of a
// function's from it (windowCall).
func (b *builder) operatedFrom(pc int) {
	if fr := b.cur; fr != b.root {
		b.f.InlineCallsEnd = max(b.f.InlineCallsEnd, fr.end())
		return
	}
	b.f.HostsLeft = append(b.f.HostsLeft, pc)
}

// windowCall makes register code's call at pc, in (ir.Instruction's
// Window), by calls, as a slot program's is made: its operands read from
// the window's registers in a slot program's order -- a method's receiver,
// the function, the arguments; a plain call's and a construction's
// function and arguments, register 1 of the window being no operand of
// theirs; a typeof's operand; an instanceof's object and constructor --
// and its result, kept in its cell, written to its register.
func (b *builder) windowCall(blk *Block, pc int, in ir.Instruction, calls []*CallSite, gd *guarder) {
	if calls[0].Super {
		b.superCall(blk, pc, in, calls, gd)
		return
	}
	if c := calls[0]; len(calls) == 1 && c.Go == GoCall && !c.New && !c.InstanceOf && !c.TypeOf && c.Argc <= abi.MaxGoArgs-2 && b.goCalls() && !b.fb.Generic(pc) {
		// A leaf's call (LeafFeedback).
		if lf := b.leafFB(); lf != nil {
			if fn, ok := lf.Leaf(pc); ok {
				b.windowLeaf(blk, pc, in, c, fn, gd)
				return
			}
		}
		if vf, ok := b.fb.(ViaLeafFeedback); ok && c.Method && c.Argc >= 1 {
			// G.call(x, ...) of a leaf G (ViaLeafFeedback).
			if call, fn, ok := vf.ViaLeaf(pc); ok {
				b.windowViaLeaf(blk, pc, in, c, call, fn, gd)
				return
			}
		}
	}
	f, a := b.f, in.Left.Slot
	// The call's arguments, which its value copies (newValue).
	args := f.refsOf(in.Extra + 2)[:0]
	if calls[0].Forward {
		// f.apply(x, arguments) (CallSite's Forward): f, apply and x, its
		// window's first three registers; the realm's apply checked, any
		// other the interpreter's, which may make an object of the
		// arguments: no frame that has one runs this code (the VM's
		// jitArgumentsMade).
		args = append(args, b.read(a, blk), b.read(a+1, blk), b.read(a+2, blk))
		apply := gd.guard(OpObjectOf, Ptr, ir.HostExit, args[1])
		same := gd.guard(OpSameObject, None, ir.HostExit, apply)
		same.Const = ir.Value{Bits: uint64(calls[0].Apply)}
		call := gd.guard(OpCall, Tagged, ir.HostExit, args...)
		f.cache(call).Calls, call.Index = calls, b.callKeepAt(pc)
		cell := f.newValue(blk, OpCallCell, Source, call)
		r := f.newValue(blk, OpKept, Tagged, cell, call)
		r.Shadow = cell
		b.assign(in.Dest, blk, r)
		if b.hasCells() {
			b.reloadAfterCall(blk)
		}
		return
	}
	switch {
	case calls[0].InstanceOf:
		args = append(args, b.read(a, blk), b.read(in.Right.Slot, blk))
	case calls[0].TypeOf:
		if b.goCalls() {
			if tf := b.typeofFB(); tf != nil {
				if cells, ok := tf.TypeofCells(); ok && cells != 0 {
					// Its name loaded from the runtime's table, Go's for what
					// native code cannot tell: a call of Go at each had been
					// register code's.
					b.windowTypeof(blk, pc, in, cells)
					return
				}
			}
		}
		args = append(args, b.read(a, blk))
	}
	if calls[0].Method {
		args = append(args, b.read(a+1, blk))
	}
	if !calls[0].InstanceOf && !calls[0].TypeOf {
		args = append(args, b.read(a, blk))
		for i := range in.Extra {
			args = append(args, b.read(a+2+i, blk))
		}
	}
	if calls[0].Table != 0 {
		calls = b.tableCall(blk, calls, b.read(a, blk))
	}
	if b.cur != b.root && frameCallable(calls[0]) && in.Tail && b.isThrough(blk) && !b.isMiss(blk) && len(b.madeCalls) != 0 {
		// Made with its frame left out (below), of a closure the root
		// gives a callee and does not make: made first.
		b.leftOutMakes(blk, args, gd)
	}
	call := gd.guard(OpCall, Tagged, ir.HostExit, args...)
	f.cache(call).Calls, call.Index = calls, b.callKeepAt(pc)
	if b.isMiss(blk) {
		call.Index = b.cur.missCalls[pc].keep
	}
	if !calls[0].InstanceOf && !calls[0].TypeOf && b.cur == b.root {
		call.IC.Consumed = b.windowConsumed(pc, in)
	}
	if fr := b.cur; fr != b.root && frameCallable(calls[0]) {
		// A call of a function from an inlined frame (frameCall): the
		// frame takes the inlined frames' slots, its callee's window past
		// them.
		f.InlineCallsEnd = max(f.InlineCallsEnd, fr.end())
		if in.Tail && b.isThrough(blk) && !b.isMiss(blk) {
			// In tail position where the stack is deep (frame's
			// tailDeep): fr left out, as the interpreter gives it up,
			// the call described by the state at fr's own call, whose
			// answer is the callee's.
			call.IC.LeavesFrame, f.leavesFrame = true, true
		}
	}
	if calls[0].Go == GoCall {
		// Go makes it, which counts it as an exit's would.
		f.HostsLeft = append(f.HostsLeft, pc)
	}
	cell := f.newValue(blk, OpCallCell, Source, call)
	r := f.newValue(blk, OpKept, Tagged, cell, call)
	r.Shadow = cell
	b.assign(in.Dest, blk, r)
	// The callee may have assigned a captured binding.
	if b.hasCells() {
		b.reloadAfterCall(blk)
	}
}

// leftOutMake is a closure of the root's planning left unmade, made where a
// call made natively with its inlined frame left out takes it
// (leftOutMakes): the make's value and the closure's PC.
type leftOutMake struct {
	v   *Value
	pc0 int
}

// leftOutMakes makes, in blk, a call's block made natively with its
// inlined frame left out deep in the stack (frame's tailDeep), each
// closure among the call's operands args that the root gives a callee and
// planning left unmade (madeCalls): its value is its template, which Go
// makes the closure from at an exit, and a callee called natively would
// be given the template. The closure is made there -- natively from its
// pool, or else the call leaves at its state, as its misses do (CallSite's
// Deep) -- and takes the template's place in args, in every slot of the
// call's state (gd's, which the call is made with: its exits', and the
// frames' Go makes of the levels below if the callee leaves native code,
// InlineCache's CallState) and in the slots' values past the call, so
// that the callee, an exit and the code after the call all have the one
// object the interpreter has: autoprefixer's up, given reduceSpaces'
// callback, inlined there, had left native code at its call of checker
// in tail position at every call deep in the stack, its frame not left
// out.
//
// Only the template itself, the value its instruction left: one merged
// with a made one -- a second such call, a loop's -- the closure maybe
// made already, is not made again, and unmadeAlone refuses the build, as
// a closure seen.
func (b *builder) leftOutMakes(blk *Block, args []*Value, gd *guarder) {
	var st *FrameState
	for i, v := range args {
		pc0, ok := b.unmadeTemplate(v)
		if !ok {
			continue
		}
		m := b.leftOutMake(blk, pc0, gd)
		for j := i; j < len(args); j++ {
			if args[j] == v {
				args[j] = m
			}
		}
		if st == nil {
			// The state the makes exit at, the templates in it, copied for
			// the call.
			s := gd.state()
			st = b.f.newState(FrameState{PC: s.PC, Depth: s.Depth, Site: s.Site, Inline: s.Inline, Args: s.Args, Virtual: s.Virtual})
			st.shareSlots(s)
			st.n = s.n
			b.f.openEdit()
		}
		for k := range st.n {
			if st.Slot(k) == v {
				b.f.setSlot(st, k, m)
				b.write(k, blk, m)
			}
		}
		b.leftOutMade = append(b.leftOutMade, leftOutMake{v: m, pc0: pc0})
	}
	if st != nil {
		gd.st = st
	}
}

// unmadeTemplate reports whether v is the template of a closure the root
// gives a callee and planning left unmade (madeCalls), as the root's
// instruction leaves it, and its PC.
func (b *builder) unmadeTemplate(v *Value) (int, bool) {
	if v.Op != OpLoadCell || len(v.Args) != 1 || v.Args[0].Op != OpConstCell {
		return 0, false
	}
	for pc0 := range b.madeCalls {
		if tmpl := b.made[pc0]; tmpl != 0 && v.Args[0].Const.Bits == uint64(tmpl) {
			return pc0, true
		}
	}
	return 0, false
}

// leftOutMake is the closure the root makes at pc0, made in blk at a call
// left out (leftOutMakes), its keep cell the closure's own (closureKeep).
func (b *builder) leftOutMake(blk *Block, pc0 int, gd *guarder) *Value {
	keep := b.closureKeep(pc0)
	root := b.root.p
	site := b.f.callSite(CallSite{Go: GoClosure, Argc: int(root.Code[pc0].Key), ThisSlot: -1, Deep: true})
	if cf, ok := b.root.fb.(ClosureFeedback); ok {
		if cs, ok := cf.Closure(pc0); ok && cs.Pool != 0 && (root.Cells || !capturesLocals(cs.Captures)) {
			site.Pool, site.Captures, site.LexThis, site.LexThisReg, site.LexThisAt = cs.Pool, cs.Captures, cs.LexThis, cs.LexThisReg, cs.LexThisAt
		}
	}
	call := gd.guard(OpCall, Tagged, ir.HostExit)
	b.f.cache(call).Calls, call.Index = b.f.siteOf(site), keep
	cell := b.f.newValue(blk, OpCallCell, Source, call)
	r := b.f.newValue(blk, OpKept, Tagged, cell, call)
	r.Shadow = cell
	return r
}

// windowConsumed is the slots of the window of register code's call at
// pc, in, the root's, that the call consumes (InlineCache's Consumed):
// its function's, its receiver's and its arguments' registers that no
// instruction reads past the call's register instruction before writing
// them -- live neither at the next one's start nor at the handler in
// force -- and the result's, which the call writes. The rest, a register
// read again past the call, its state describes for Go to write.
func (b *builder) windowConsumed(pc int, in ir.Instruction) uint64 {
	p := b.p
	if p.Origin == nil || p.Live == nil {
		return 0
	}
	next := pc + 1
	for next < len(p.Code) && p.Origin[next] == p.Origin[pc] {
		next++
	}
	handler := -1
	if p.HandlerAt != nil && p.HandlerAt[pc] != 0 {
		handler = int(p.Handlers[p.HandlerAt[pc]-1].PC)
	}
	var m uint64
	for k := range min(2+in.Extra, 64) {
		slot := in.Left.Slot + k
		if slot >= p.Regs {
			continue
		}
		dead := slot == in.Dest || next < len(p.Code) && !p.LiveAt(next, slot)
		if dead && handler >= 0 && handler < len(p.Code) && p.LiveAt(handler, slot) {
			dead = false
		}
		if dead {
			m |= 1 << k
		}
	}
	return m
}

// superCall makes register code's super(...) at pc, in, of a derived
// constructor (CallSite's Super): its
// operands the this slot (ir.Program's This), the binding, which the call
// checks is unbound, and the arguments, from the window's first register,
// Left; the this it binds, its result, kept in its cell, is R[Dest]'s,
// register 1's -- as the interpreter's super_call writes them -- and the
// this slot's from here, which the call stores in the context's This.
func (b *builder) superCall(blk *Block, pc int, in ir.Instruction, calls []*CallSite, gd *guarder) {
	f, p := b.f, b.p
	this := p.UpvalueBase + p.Upvalues
	args := f.refsOf(in.Extra + 1)[:0]
	args = append(args, b.read(this, blk))
	for i := range in.Extra {
		args = append(args, b.read(in.Left.Slot+i, blk))
	}
	call := gd.guard(OpCall, Tagged, ir.HostExit, args...)
	f.cache(call).Calls, call.Index = calls, b.callKeepAt(pc)
	if calls[0].Go == GoCall {
		// Go makes it, which counts it as an exit's would.
		f.HostsLeft = append(f.HostsLeft, pc)
	}
	cell := f.newValue(blk, OpCallCell, Source, call)
	r := f.newValue(blk, OpKept, Tagged, cell, call)
	r.Shadow = cell
	b.assign(in.Dest, blk, r)
	b.assign(1, blk, r)
	b.write(this, blk, r)
	if b.hasCells() {
		b.reloadAfterCall(blk)
	}
}

// callTables makes the tables of the calls by PC, once one has a site.
func (b *builder) callTables() {
	if b.calls == nil {
		n := len(b.p.Code)
		b.calls, b.callKeeps = b.f.callLists(n), b.f.ints(n)
	}
}

// callsAt is calls at pc, which is the function's, or an inlined callee's,
// past the table's end: none.
func (b *builder) callsAt(pc int) []*CallSite {
	if b.cur != b.root {
		return b.cur.calls[pc].sites
	}
	if pc < len(b.calls) {
		return b.calls[pc]
	}
	return nil
}

// callKept is the keep cell of the call at pc, and whether it has one.
func (b *builder) callKept(pc int) (int, bool) {
	if b.cur != b.root {
		c, ok := b.cur.calls[pc]
		return c.keep, ok
	}
	if pc < len(b.callKeeps) && b.callKeeps[pc] != 0 {
		return b.callKeeps[pc] - 1, true
	}
	return 0, false
}

// callKeepAt is the keep cell of the call at pc, which has one.
func (b *builder) callKeepAt(pc int) int {
	keep, _ := b.callKept(pc)
	return keep
}

// nativeCalls are the functions the call at pc may call natively, if any
// (CallSite): those the VM has seen it call, if speculation has not given
// up on it and there is an entry after it to go on at; or the call of Go
// that makes it (GoCall), which speculates nothing.
func (b *builder) nativeCalls(pc int) []*CallSite {
	if b.fb == nil || pc+1 >= len(b.p.Code) || !reachable(b.p, pc+1) {
		return nil
	}
	if a, ok := b.accessor(pc); ok {
		return b.accessorCalls(a)
	}
	generic := b.fb.Generic(pc)
	var calls []*CallSite
	// The feedback's sites are read-only; copy only a site whose coercion
	// the call can omit.
	sites := b.fb.NativeCalls(pc)
	for i := range sites {
		site := &sites[i]
		if in := &b.p.Code[pc]; in.Op == ir.Host && in.Whole && site.Go != GoCall {
			// A for...of's start's method (iterStart).
			continue
		}
		if site.Go == GoCall && (!b.goCalls() || len(calls) != 0) || site.Go != GoCall && generic || site.Unfed && b.cur == b.root {
			// A call of no feedback in the function's own frame
			// deoptimizes (unfedCall): planned as no call.
			continue
		}
		depth, after := b.p.Maps[pc].Depth, b.p.Maps[pc+1].Depth
		operands := site.Argc + 1
		if site.Method {
			operands++
		}
		if site.Super || site.Instr != 0 {
			// Its arguments alone; an operation's operands.
			operands = site.Argc
		}
		if site.Forward && (site.Argc != 2 || site.Method) {
			continue
		}
		// A callee that reads its receiver gets the method call's, or a
		// construction's, from its pool, or a super()'s, the instance --
		// or, an arrow, the this it
		// captured (ArrowThis), which the call reads from its function
		// object: left out, an arrow reading its this, learned at a miss,
		// missed at every call -- AWFY CD's Vector.forEach, 45,000 exits a
		// run.
		if in := &b.p.Code[pc]; in.Window {
			// Register code's call: its operands are its window's
			// registers, not the operand stack's top (windowCall), the
			// site's shape the instruction's.
			super := site.Super && b.p.This && b.cur == b.root
			if site.Argc != in.Extra || site.Method != in.When || site.Super != super || site.Instr != 0 || site.Accessor != AccessorNone || site.Step || site.ForOf || site.ForIn ||
				site.TypeOf && (in.Extra != 0 || site.Go != GoCall) || site.InstanceOf && (in.Extra != 1 || site.Go != GoCall) || site.Literal || site.Via != 0 && (!in.When || in.Extra < 1) ||
				site.Go == 0 && !site.Push && !site.Pop && !site.Alloc && (site.Window != in.Left.Slot+1 && !super || site.ThisSlot >= 0 || site.Function ||
					site.Pool != 0 && site.Method) {
				// A native call's callee's window is made from the
				// instruction's (CallSite's Window); a super()'s, of
				// a derived constructor's own code, from its this slot and
				// its arguments (superCall). A push or a pop native code
				// makes itself has no frame, nor a built-in's construction
				// from a pool (Alloc).
				continue
			}
		} else if site.Argc < 0 || depth < operands || after != depth-operands+1 {
			continue
		}
		if site.ThisSlot >= 0 && !site.Method && site.Pool == 0 && !site.ArrowThis && !site.Super && !site.PlainThis && !site.Forward {
			continue
		}
		if site.ThisSlot < 0 && site.Window == 0 && site.Coerce {
			// A receiver it never reads needs no coercing: register code's
			// callee's is in its window, as the feedback says.
			copy := *site
			site = &copy
			site.Coerce = false
		}
		calls = b.f.appendSite(calls, site)
	}
	return calls
}

// unfedCall reports whether in, register code's call at pc in the
// function's own frame, is one its feedback has nothing of (CallSite's
// Unfed), which the code deoptimizes at.
func (b *builder) unfedCall(pc int, in ir.Instruction) bool {
	if b.fb == nil || b.cur != b.root || !in.Window || in.Op != ir.Host {
		return false
	}
	sites := b.fb.NativeCalls(pc)
	return len(sites) == 1 && sites[0].Unfed
}

func (s *FrameState) addUse() {}

// binary is a slot IR binary operator on two unboxed numbers.
func (b *builder) binary(blk *Block, op ir.Operator, x, y *Value, boxF, boxB func(*Value) *Value) *Value {
	f := b.f
	switch op {
	case ir.Add:
		return boxF(f.newValue(blk, OpAddF64, Float64, x, y))
	case ir.Sub:
		return boxF(f.newValue(blk, OpSubF64, Float64, x, y))
	case ir.Mul:
		return boxF(f.newValue(blk, OpMulF64, Float64, x, y))
	case ir.Div:
		return boxF(f.newValue(blk, OpDivF64, Float64, x, y))
	case ir.Lt, ir.Le, ir.Gt, ir.Ge, ir.Eq, ir.Ne:
		c := f.newValue(blk, OpCmpF64, Bool, x, y)
		c.Aux = int(op)
		return boxB(c)
	}
	l := f.newValue(blk, OpToInt32, Int32, x)
	r := f.newValue(blk, OpToInt32, Int32, y)
	var v *Value
	switch op {
	case ir.BitAnd:
		v = f.newValue(blk, OpAndI32, Int32, l, r)
	case ir.BitOr:
		v = f.newValue(blk, OpOrI32, Int32, l, r)
	case ir.BitXor:
		v = f.newValue(blk, OpXorI32, Int32, l, r)
	case ir.Shl:
		v = f.newValue(blk, OpShlI32, Int32, l, r)
	case ir.Shr:
		v = f.newValue(blk, OpSarI32, Int32, l, r)
	case ir.UShr:
		return boxF(f.newValue(blk, OpU32ToF64, Float64, f.newValue(blk, OpShrU32, Int32, l, r)))
	default:
		panic(fmt.Sprintf("ssa: binary operator %d", op))
	}
	return boxF(f.newValue(blk, OpI32ToF64, Float64, v))
}

// sortedKeysInto appends m's keys into keys in sorted order, so that
// blocks are made the same every time.
func sortedKeysInto(m map[int]*frame, keys []int) []int {
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys
}

// foldedLoad reports whether the instruction at pc is one of the three
// register instructions after a comparison whose boolean the lowering
// folded into it (the compile package's boolBranch) -- its loads of false
// and true and the jump between them -- each a Nop of its own register pc
// after the comparison's Binary, or after its Not where the boolean is
// negated. Native code does nothing for them: the comparison wrote the
// register they load.
func foldedLoad(p *ir.Program, pc int) bool {
	o := p.Origin
	if o == nil {
		return false
	}
	for s := pc; s > 0 && s >= pc-2; s-- {
		if p.Code[s].Op != ir.Nop || o[s]+uint32(pc-s) != o[pc] || o[s-1]+1 != o[s] {
			return false
		}
		c := p.Code[s-1]
		if c.Op == ir.Nop {
			continue
		}
		if c.Op == ir.Unary && c.Operator == ir.Not && s >= 2 && o[s-2] == o[s-1] {
			c = p.Code[s-2]
		}
		if c.Op != ir.Binary {
			return false
		}
		switch c.Operator {
		case ir.Eq, ir.Lt, ir.Le, ir.Gt, ir.Ge:
			return true
		}
		return false
	}
	return false
}

// goMakes reports whether the branch in, at pc, may leave to Go at a host
// exit that makes it whole and goes on where it goes: a relational
// comparison whose operands met nothing yet (unseen), its block ending at
// the exit, or one whose speculation failed, where what it meets is no
// primitive Go compares from native code (goCompare) -- an object, before
// it is learned as one Go compares whole (ir's Whole); and a loose
// equality, == or !=, which meets an object compared with a primitive
// neither null nor undefined (GoEqual's refusal) before it is learned so.
// Only a relational branch is an operand site (operandSite), so an unseen
// branch is one; a truth test, ?? and ?.'s test and a strict equality are
// made natively whatever they meet.
func goMakes(b *builder, pc int, in ir.Instruction) bool {
	switch in.Operator {
	case ir.Eq, ir.Ne:
		return !in.Strict
	}
	return relational(in.Operator) && (b.unseen(pc) || b.generic(pc))
}

// inlineFailure is a callee's inlining in a frame refused (inlineFrame's
// refuse): its program, and the slots, the depth and the budget the build
// had spent where it was asked, and whether its frame might make no call
// natively (frame's noCalls).
type inlineFailure struct {
	p                   *ir.Program
	slots, depth, spent int
	noCalls             bool
}

// inlineRefused reports whether at, an inlining about to be planned, is
// one refused before (inlineFailed) at no more slots, no deeper and with
// no more of the budget spent: what refuses a plan -- a callee of its
// calls whose slots pass the records' bound, a depth past the build's, a
// budget spent -- refuses it again with as many or more.
func (b *builder) inlineRefused(at inlineFailure) bool {
	for i := range b.inlineFailed {
		if f := &b.inlineFailed[i]; f.p == at.p && f.slots <= at.slots && f.depth <= at.depth && f.spent <= at.spent && (!f.noCalls || at.noCalls) {
			return true
		}
	}
	return false
}
