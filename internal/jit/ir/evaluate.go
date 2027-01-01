package ir

import (
	"errors"
	"fmt"
	"math"
	"unsafe"
)

// ErrState reports an invalid scratch size or a non-resumable entry PC.
var ErrState = errors.New("jit IR: invalid execution state")

// ErrGeneric reports a Generic instruction whose check failed after an
// instruction of its origin had committed: what Go would make there, which
// the evaluator has no Go for, and no exit may leave (Program's Origin).
var ErrGeneric = errors.New("jit IR: a generic operation needs Go")

// Evaluate executes a validated program in Go for at most budget instructions.
// Slots is caller-owned scratch, containing locals followed by operands. Exits
// leave all live slots in interpreter order; unused slots may hold stale values.
// It can resume at every reachable state map, including with budget zero.
func (p *Program) Evaluate(slots []Value, pc int, budget uint64) (Exit, error) {
	return p.EvaluateArrays(slots, nil, pc, budget)
}

// EvaluateArrays is the correctness oracle for borrowed dense array storage.
func (p *Program) EvaluateArrays(slots []Value, arrays []ArrayView, pc int, budget uint64) (Exit, error) {
	return p.EvaluateHost(slots, arrays, nil, pc, budget)
}

// A Runner makes what the evaluator does not: an instruction it would leave
// at -- a host operation, a guard that failed, a Generic instruction's
// slow path -- is the host's to run whole, as Go runs it at a host exit,
// before the evaluator leaves. Run runs in, instruction pc of p, over
// slots, and reports whether it did, and where the code goes on; where it
// did not, the evaluator leaves as it would have. The VM's, which runs
// the register instruction on the frame's registers, is one
// (vm.RegLowerCall).
type Runner interface {
	Run(p *Program, pc int, in *Instruction, slots []Value) (next int, ok bool, err error)
}

// EvaluateHost is EvaluateArrays with h, if not nil, making what the
// evaluator does not.
func (p *Program) EvaluateHost(slots []Value, arrays []ArrayView, h Runner, pc int, budget uint64) (Exit, error) {
	if p == nil || len(slots) != p.Locals+p.StackSize || pc < 0 || pc >= len(p.Code) ||
		len(p.Maps) != len(p.Code) || p.Maps[pc].Depth < 0 || !p.starts(pc) {
		return Exit{}, ErrState
	}
	read := func(o Operand) Value {
		if o.Slot == -1 {
			return o.Literal
		}
		return slots[o.Slot]
	}
	var steps uint64
	// committed says an instruction of the current origin's has changed
	// what an exit at it would run again (Program's Origin): a register
	// written, or memory. Only register code's programs have origins; an
	// exit is at an origin's start, which a budget's exit and an entry
	// are too.
	committed := false
	for {
		if p.starts(pc) {
			committed = false
		}
		exit := Exit{Kind: GuardExit, State: p.Maps[pc], Steps: steps}
		if steps >= budget && p.starts(pc) {
			exit.Kind = BudgetExit
			return exit, nil
		}
		in := p.Code[pc]
		var err error
		if in.ChecksSlot() && slots[in.CheckSlot].Kind == Uninitialized {
			// A dead zone's check: the host's to throw, which it may not.
		} else {
			exit, err = p.evaluate(&in, slots, arrays, read, exit, &pc)
		}
		if exit.Kind != running {
			if err != nil || exit.Kind == Returned {
				return exit, err
			}
			if h != nil {
				next, ok, err := h.Run(p, pc, &in, slots)
				if err != nil {
					return Exit{}, err
				}
				if ok {
					// Made whole, as Go makes it.
					committed = committed || p.Origin != nil && p.CommitsAt(pc)
					steps++
					pc = next
					continue
				}
			}
			if committed && in.Generic {
				// Go's to make, which the evaluator is not.
				return Exit{}, ErrGeneric
			}
			if committed {
				return Exit{}, fmt.Errorf("jit IR: pc %d: an exit after register pc %d committed", pc, p.Origin[pc])
			}
			return exit, err
		}
		if p.Origin != nil {
			a, b := in.Writes()
			committed = committed || a >= 0 && a < p.Regs || b >= 0 && b < p.Regs || in.Op == PropertyWrite || in.Op == ArrayWrite
		}
		steps++
	}
}

// running is the kind evaluate returns where the instruction did not leave,
// pc then where the code goes on.
const running ExitKind = 255

// evaluate runs in, the instruction at *pc, with exit its state's exit,
// and returns that exit, of its kind, where it leaves, or one of the kind
// running with *pc the next instruction.
func (p *Program) evaluate(inp *Instruction, slots []Value, arrays []ArrayView, read func(Operand) Value, exit Exit, pcp *int) (Exit, error) {
	in, pc := *inp, *pcp
	steps := exit.Steps
	{
		next := pc + 1
		switch in.Op {
		case Nop:
		case Host, Call, IterStep, IterClose, StringFreeze, Closure, CloseUpvalues, TypeTest, BindingWrite, BindingCheck, Resolved, ObjectLiteral, FieldDefine, ArrayLiteral, StringConst, BigIntConst, TemplateObject, UpvalueRead, UpvalueWrite, StringAdd, StringConcat, HasProperty, DeleteProperty, ArgumentRead, NewTarget:
			// TypeTest's objects are Go's to classify, HasProperty's
			// chains Go's to search and DeleteProperty's objects Go's to
			// change.
			exit.Kind = HostExit
			return exit, nil
		case ParamsDead, ParamInit, ParamDefault:
			// The arguments are Go's.
			exit.Kind = HostExit
			return exit, nil
		case Coercible:
			if k := read(in.Left).Kind; k == Null || k == Undefined {
				exit.Kind = HostExit
				return exit, nil
			}
		case StringPart:
			v := read(in.Left)
			if v.Kind == Opaque || v.Kind == Uninitialized {
				exit.Kind = HostExit
				return exit, nil
			}
			slots[in.Dest] = v
		case StringMethod, StringCode:
			exit.Kind = HostExit
			receiver := read(in.Left)
			if in.Op == StringCode {
				callee := receiver
				if callee.Kind != Opaque || callee.Bits >= uint64(len(arrays)) || arrays[callee.Bits].DenseLength != CharCodeAtBuiltin {
					return exit, nil
				}
				receiver = read(in.Right)
			}
			if receiver.Kind != String || receiver.Bits >= uint64(len(arrays)) {
				return exit, nil
			}
			view := arrays[receiver.Bits]
			if in.Op == StringMethod {
				if view.WritableHole == 0 || view.WritableHole > uint64(len(arrays)) {
					return exit, nil
				}
				slots[in.Dest] = Value{Kind: Opaque, Bits: view.WritableHole - 1}
			} else {
				index := read(in.Third)
				i := math.Float64frombits(index.Bits)
				if index.Kind != Number || i < 0 || i >= float64(view.DenseLength) || i != math.Trunc(i) || view.Data == nil || view.Length != 1 && view.Length != 2 {
					return exit, nil
				}
				var code uint16
				if view.Length == 1 {
					code = uint16(*(*byte)(unsafe.Add(view.Data, uintptr(i))))
				} else {
					code = *(*uint16)(unsafe.Add(view.Data, uintptr(i)*2))
				}
				slots[in.Dest] = Float(float64(code))
			}
		case ReferenceRead:
			exit.Kind = HostExit
			obj := read(in.Left)
			if obj.Kind != Opaque || obj.Bits >= uint64(len(arrays)) {
				return exit, nil
			}
			view := arrays[obj.Bits]
			if view.Data == nil || view.DenseLength > MaxProperties || view.NumberLimit != 0 || view.WritableHole != 0 || view.Length == 0 {
				return exit, nil
			}
			found := false
			for _, ref := range unsafe.Slice((*ReferenceCell)(view.Data), int(view.DenseLength)) {
				if ref.Key != in.Key {
					continue
				}
				cell := ref.Cell
				if cell == nil || cell.Key != in.Key || cell.Flags&^uint8(7) != 0 || cell.Bits != ref.Bits || cell.Reference != ref.Reference || ref.Handle >= uint64(len(arrays)) {
					return exit, nil
				}
				slots[in.Dest] = Value{Kind: Opaque, Bits: ref.Handle}
				found = true
				break
			}
			if !found {
				return exit, nil
			}
		case PropertyRead, PropertyWrite, BindingRead:
			exit.Kind = HostExit
			obj := read(in.Left)
			if obj.Kind != Opaque || obj.Bits >= uint64(len(arrays)) {
				return exit, nil
			}
			view := arrays[obj.Bits]
			if view.NumberLimit != 0 || view.Data == nil || view.DenseLength > MaxProperties || view.WritableHole == 0 && (view.Length == 0 || in.Op == BindingRead) {
				return exit, nil
			}
			var cell *PropertyCell
			for i := uint64(0); i < view.DenseLength; i++ {
				var p *PropertyCell
				if view.WritableHole != 0 {
					p = (*PropertyCell)(unsafe.Add(view.Data, uintptr(i)*unsafe.Sizeof(PropertyCell{})))
				} else {
					ref := (*ReferenceCell)(unsafe.Add(view.Data, uintptr(i)*unsafe.Sizeof(ReferenceCell{})))
					if ref.Key != in.Key {
						continue
					}
					p = ref.Cell
				}
				if p != nil && p.Key == in.Key {
					cell = p
					break
				}
			}
			limit := view.WritableHole
			if limit == 0 {
				limit = view.Length
			}
			if cell == nil || cell.Flags&^uint8(7) != 0 || cell.Bits >= limit {
				return exit, nil
			}
			if in.Op != PropertyWrite {
				slots[in.Dest] = Value{Kind: Number, Bits: cell.Bits}
			} else {
				value := read(in.Right)
				if cell.Flags&1 == 0 || value.Kind != Number {
					return exit, nil
				}
				bits := value.Bits
				if math.IsNaN(math.Float64frombits(bits)) {
					bits = 0x7ff8000000000000
				}
				cell.Bits = bits
			}
		case Insert3:
			n := in.Dest
			a, b, c := slots[n], slots[n+1], slots[n+2]
			slots[n], slots[n+1], slots[n+2], slots[n+3] = c, a, b, c
		case Insert2:
			n := in.Dest
			a, b := slots[n], slots[n+1]
			slots[n], slots[n+1], slots[n+2] = b, a, b
		case ArrayKey:
			key := read(in.Right)
			if key.Kind != Number {
				return exit, nil
			}
			slots[in.Dest] = key
		case ArrayRead, ArrayWrite, ArrayUpdate, ArrayLength:
			if in.Op == ArrayWrite {
				exit.Kind = HostExit
			}
			obj := read(in.Left)
			if obj.Kind != Opaque || obj.Bits >= uint64(len(arrays)) {
				return exit, nil
			}
			view := arrays[obj.Bits]
			if view.NumberLimit == 0 {
				return exit, nil
			}
			if in.Op == ArrayLength {
				slots[in.Dest] = Float(float64(view.Length))
				break
			}
			key := read(in.Right)
			old := key
			if in.Op == ArrayUpdate {
				var ok bool
				key, ok = binary(in.Operator, old, Float(1))
				if !ok {
					return exit, nil
				}
				if in.Postfix {
					key = old
				}
			}
			if key.Kind != Number {
				return exit, nil
			}
			x := math.Float64frombits(key.Bits)
			if x < 0 || x > math.MaxUint32 || math.Trunc(x) != x {
				return exit, nil
			}
			if uint64(x) >= view.DenseLength || view.Data == nil {
				return exit, nil
			}
			cell := (*uint64)(unsafe.Add(view.Data, uintptr(x)*16))
			if *cell >= view.NumberLimit && !(in.Op == ArrayWrite && view.WritableHole != 0 && *cell == view.WritableHole) {
				return exit, nil
			}
			if in.Op == ArrayWrite {
				v := read(in.Third)
				if v.Kind != Number {
					return exit, nil
				}
				if math.IsNaN(math.Float64frombits(v.Bits)) {
					v.Bits = 0x7ff8000000000000
				}
				*cell = v.Bits
			} else {
				v := Value{Bits: *cell, Kind: Number}
				if in.Op == ArrayUpdate {
					slots[in.Extra], _ = binary(in.Operator, old, Float(1))
				}
				slots[in.Dest] = v
			}
		case Copy:
			slots[in.Dest] = read(in.Left)
		case CopyPair:
			a, b := read(in.Left), read(in.Right)
			slots[in.Dest], slots[in.Extra] = a, b
		case StoreLoad:
			slots[in.Dest] = read(in.Left)
			slots[in.Extra] = read(in.Right)
		case Swap:
			slots[in.Dest], slots[in.Extra] = slots[in.Extra], slots[in.Dest]
		case Binary:
			a, b := read(in.Left), read(in.Right)
			if in.Bools&1 != 0 {
				a = boolNumber(a)
			}
			if in.Bools&2 != 0 {
				b = boolNumber(b)
			}
			v, ok := binary(in.Operator, a, b)
			if !ok {
				v, ok = nullEquality(in.Operator, a, b, in.Strict)
			}
			if !ok {
				if in.Operator == Eq || in.Operator == Ne || in.Operator == Mod || in.Operator == Pow {
					exit.Kind = HostExit
				}
				return exit, nil
			}
			slots[in.Dest] = v
		case Unary:
			a := read(in.Left)
			if in.Operator == Not {
				b, ok := truth(a)
				if !ok {
					return exit, nil
				}
				slots[in.Dest] = Bool(!b)
			} else {
				if in.Bools&1 != 0 {
					a = boolNumber(a)
				}
				if a.Kind != Number {
					return exit, nil
				}
				if in.Operator == Int32 || in.Operator == BitNot {
					n := ToUint32(math.Float64frombits(a.Bits))
					if in.Operator == BitNot {
						n = ^n
					}
					a = Float(float64(int32(n)))
				}
				if in.Operator == Neg {
					a.Bits ^= 1 << 63
				}
				slots[in.Dest] = a
			}
		case Update:
			old := read(in.Left)
			v, ok := binary(in.Operator, old, Float(1))
			if !ok {
				return exit, nil
			}
			slots[in.Dest] = v
			if in.Extra >= 0 {
				if in.Postfix {
					v = old
				}
				slots[in.Extra] = v
			}
		case Jump:
			next = in.Target
		case Branch:
			var condition bool
			var ok bool
			if in.Operator == Truth {
				condition, ok = truth(read(in.Left))
			} else if in.Operator == Nullish {
				k := read(in.Left).Kind
				condition, ok = k == Null || k == Undefined, true
			} else {
				var v Value
				l, r := read(in.Left), read(in.Right)
				v, ok = binary(in.Operator, l, r)
				if !ok {
					v, ok = nullEquality(in.Operator, l, r, in.Strict)
				}
				condition = v.Bits != 0
			}
			if !ok {
				if in.Operator == Eq || in.Operator == Ne {
					exit.Kind = HostExit
				}
				return exit, nil
			}
			if condition == in.When {
				next = in.Target
			}
		case Return:
			v := read(in.Left)
			if v.Kind == Uninitialized {
				return exit, nil
			}
			exit.Kind, exit.Value, exit.Steps = Returned, v, steps+1
			return exit, nil
		case Rethrow:
			// A normal completion goes on; the interpreter reproduces any
			// other.
			if v := read(in.Left); v != Float(RethrowNormal) {
				return exit, nil
			}
		default:
			return Exit{}, ErrState
		}
		*pcp = next
		return Exit{Kind: running}, nil
	}
}

func binary(op Operator, a, b Value) (Value, bool) {
	if a.Kind != Number || b.Kind != Number {
		return Value{}, false
	}
	x, y := math.Float64frombits(a.Bits), math.Float64frombits(b.Bits)
	if op >= BitAnd && op <= UShr {
		l, r := ToUint32(x), ToUint32(y)
		switch op {
		case BitAnd:
			l &= r
		case BitOr:
			l |= r
		case BitXor:
			l ^= r
		case Shl:
			l <<= r & 31
		case Shr:
			l = uint32(int32(l) >> (r & 31))
		case UShr:
			return Float(float64(l >> (r & 31))), true
		}
		return Float(float64(int32(l))), true
	}
	switch op {
	case Add:
		return Float(x + y), true
	case Sub:
		return Float(x - y), true
	case Mul:
		return Float(x * y), true
	case Div:
		return Float(x / y), true
	case Mod:
		return Float(math.Mod(x, y)), true
	case Lt:
		return Bool(x < y), true
	case Le:
		return Bool(x <= y), true
	case Gt:
		return Bool(x > y), true
	case Ge:
		return Bool(x >= y), true
	case Eq:
		return Bool(x == y), true
	case Ne:
		return Bool(x != y), true
	}
	return Value{}, false
}

// nullEquality is a == b, or a != b, strictly where strict says, where one
// of them is null or undefined and the other no object: an object may be
// Annex B's [[IsHTMLDDA]], which == null takes for null.
func nullEquality(op Operator, a, b Value, strict bool) (Value, bool) {
	nullish := func(v Value) bool { return v.Kind == Null || v.Kind == Undefined }
	if op != Eq && op != Ne || !nullish(a) && !nullish(b) {
		return Value{}, false
	}
	var eq bool
	switch o := b; {
	case !nullish(a):
		o = a
		fallthrough
	case !nullish(b):
		if o.Kind != Number && o.Kind != Boolean && o.Kind != String {
			return Value{}, false
		}
	default:
		eq = !strict || a.Kind == b.Kind
	}
	return Bool(eq == (op == Eq)), true
}

// ToUint32 implements JavaScript's numeric truncation modulo 2^32. Native
// emitters use it for literals; the oracle uses an independent remainder-based
// algorithm to check the emitters' IEEE exponent/mantissa conversion paths.
func ToUint32(n float64) uint32 {
	if math.IsNaN(n) || math.IsInf(n, 0) {
		return 0
	}
	n = math.Mod(math.Trunc(n), 4294967296)
	if n < 0 {
		n += 4294967296
	}
	return uint32(n)
}

func truth(v Value) (bool, bool) {
	switch v.Kind {
	case Undefined, Null:
		return false, true
	case Boolean:
		return v.Bits != 0, true
	case Number:
		n := math.Float64frombits(v.Bits)
		return n != 0 && !math.IsNaN(n), true
	}
	return false, false
}

// boolNumber is v, or, a boolean, its number: 1 or 0 (Instruction's
// Bools).
func boolNumber(v Value) Value {
	if v.Kind == Boolean {
		if v.Bits != 0 {
			return Float(1)
		}
		return Float(0)
	}
	return v
}
