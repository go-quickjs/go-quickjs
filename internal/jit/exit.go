package jit

import (
	"fmt"
	"math"
	"slices"
	"unsafe"

	"github.com/go-quickjs/go-quickjs/internal/jit/abi"
)

// ApplyExit writes the frame of an exit that left it to Go (abi.ExitTable)
// from its description and the registers it saved, as the exit's code
// would have written it, records applied, and puts the exit's own kind,
// PC, depth and site in ctx -- and its inlined callees' frames in the
// contexts past it. For any other exit it does nothing. Run and Resume
// apply it to the context they were given; one who runs native calls
// applies it to the deepest callee's, where that is the one that left.
//
// Every value is read before any slot is written, as Go applies an exit's
// records and V8's deoptimizer translates a frame into its output frames
// before it writes them: a slot may be another's source, and the frame
// the exit writes may lie over what the code kept. It returns how many of the
// slots it wrote held a reference, before or after: what an exit's code
// would have left to Go as records.
func ApplyExit(ctx *abi.Context) (refs int) {
	var s ExitScratch
	return s.Apply(ctx, nil)
}

// KeepHeader keeps the header words of the level whose context is ctx,
// whose operands' first is stack and whose code's frame layout is f, in
// its InWords (abi.HeaderKept), before Go writes the interpreter's frame
// -- past every register, where a native call entered the frame with its
// parameters alone, and the inlined frames' past its operands -- over the
// region past its values: ApplyExit's, ExpandCall's; an exit of the code
// keeps them itself, by the same layout (mir's keepHeader). Go reads them
// there from then on (the VM's jitExpanded).
func KeepHeader(ctx *abi.Context, stack unsafe.Pointer, f *abi.ExitFrame) {
	if ctx.In == 0 || f == nil {
		return
	}
	k := &ctx.Ins().Kept
	for w := abi.LevelWord(0); w < abi.NumLevelWords; w++ {
		p := abi.HeaderWord(stack, f, w)
		switch {
		case p == nil:
		case w.Ref():
			k.Refs[w] = *(*unsafe.Pointer)(unsafe.Pointer(p))
		default:
			k.Nums[w] = *p
		}
	}
	if ctx.Code != 0 {
		// Marked until native code enters the context again
		// (abi.CodeKept).
		ctx.Code |= abi.CodeKept
	}
	k.Valid, k.Locals, k.Code = 1, uintptr(ctx.Locals), ctx.Code
}

// RebaseExitLocals has an exit that left its frame to Go (abi.ExitTable),
// whose code's frame was at from, write it at to instead: the locals'
// register it saved, if it is from, made to. Go moves a frame so where
// native code ran on memory of the VM's own (a register generator's
// values) and Go reads the frame where it reads any frame's. Any other
// exit it leaves alone.
func RebaseExitLocals(ctx *abi.Context, from, to unsafe.Pointer) {
	if ctx.ExitKind != abi.ExitTable {
		return
	}
	d := (*abi.ExitDescriptor)(asPointer((*uint64)(unsafe.Pointer(&ctx.ExitDesc))))
	if at := &ctx.Regs[d.LocalsReg]; asPointer(at) == from {
		*at = uint64(uintptr(to))
	}
}

// ExitScratch is the memory ApplyExit reads an exit's values into before
// it writes them, kept from exit to exit: an array on the stack, cleared at
// each exit as Go clears any memory that holds pointers, cost more than the
// rest of the exit. A runtime keeps one.
type ExitScratch struct {
	// keepSources are the sources of a poll's state's slots, which
	// emptyKeeps checks the keep cells against.
	keepSources []uintptr
	writes      []exitWrite
	// rehomes and sources are Rehome's.
	rehomes []rehomeEntry
	sources []uintptr
	keys    []uint64
}

// exitWrite is a slot an exit writes, and the words it writes; virtual
// says num is an unmade object's word its description gives
// (describedVirtual), value that the slot is one of values, not a typed
// slot's raw word.
type exitWrite struct {
	at             unsafe.Pointer
	num            uint64
	ref            unsafe.Pointer
	virtual, value bool
}

// ExitNotes is what applying exits and call states tells Go of the
// slots it wrote: Virtual, those written with an object escape analysis
// left unmade, as their descriptions name one (describedVirtual), the
// slots Go makes those objects of (the VM's jitRegMaterialize); and
// Unnamed, how many slots of values were written with a word that looks
// like such an object's but that no description named so -- a way of
// writing one Go is not told of, which the VM's tests hold to none.
type ExitNotes struct {
	Virtual []unsafe.Pointer
	Unnamed int
}

// Apply is ApplyExit, with s's memory, noting in notes, if not nil, the
// slots it wrote with an unmade object's word (ExitNotes).
func (s *ExitScratch) Apply(ctx *abi.Context, notes *ExitNotes) (refs int) {
	if ctx.ExitKind != abi.ExitTable {
		return 0
	}
	// The description, which the code keeps alive (Code.Exits), by its
	// address: a word native code writes, not a pointer the collector sees.
	d := (*abi.ExitDescriptor)(asPointer((*uint64)(unsafe.Pointer(&ctx.ExitDesc))))
	f := exitFrame{ctx: ctx, d: d.Frame, enc: d.Frame.Enc,
		locals: asPointer(&ctx.Regs[d.LocalsReg]), stack: asPointer(&ctx.Regs[d.StackReg])}
	KeepHeader(ctx, f.stack, d.Frame)
	f.dst = dstStack(d.Frame, f.locals, f.stack)
	// The frame state translated first, every value read where the code
	// left it, then written: no slot is read once one has been written,
	// so the frame the exit writes may lie over what the code kept.
	writes := s.writes[:0]
	if d.Root != 0 {
		writes = f.readNode(d.Root, writes)
	}
	clearCompact(ctx, d.Frame, f.locals, f.stack, f.dst)
	for _, x := range writes {
		refs += f.write(x.at, x.num, x.ref)
		switch {
		case notes == nil:
		case x.virtual:
			notes.Virtual = append(notes.Virtual, x.at)
		case x.ref == nil && x.value && isVirtualBits(x.num):
			notes.Unnamed++
		}
	}
	// The scratch keeps no pointer past the exit.
	clear(writes)
	s.writes = writes[:0]
	setInlines(ctx, d.Frame, d.InlineAt, d.InlineN, f.dst)
	ctx.Records = 0
	ctx.ExitKind, ctx.ExitPC, ctx.ExitDepth, ctx.ExitSite = uint64(d.Kind), uint64(d.PC), uint64(d.Depth), uint64(int64(d.Site))
	return refs
}

// readNode appends to writes what the slots of node off of the frame's
// Tree are to be written with.
func (f *exitFrame) readNode(off uint32, writes []exitWrite) []exitWrite {
	t := f.d.Tree
	h := t[off]
	for _, k := range t[off+1 : off+1+h>>1] {
		if h&1 == 0 {
			writes = f.readNode(k, writes)
		} else if at, n, r, ok := f.value(&f.d.Slots[k]); ok {
			sl := &f.d.Slots[k]
			writes = append(writes, exitWrite{at, n, r, describedVirtual(f.d, sl, n), valueSlot(f.d, sl.Slot)})
		}
	}
	return writes
}

// describedVirtual reports whether word n, slot s's value in the frame d
// describes, is a VirtualWord its description gives: a constant, as escape
// analysis names an object it left unmade (ssa's escape.go), in a slot of
// values rather than a typed slot's raw word. Those are the slots Go makes
// the objects of, never a slot whose bits merely look like such a word's,
// as a raw double read from a Float64Array and left where a frame's homes
// lie may.
func describedVirtual(d *abi.ExitFrame, s *abi.ExitSlot, n uint64) bool {
	return s.Value.Kind == abi.ExitConst && valueSlot(d, s.Slot) && isVirtualBits(n)
}

// valueSlot reports whether slot i of the frame d describes holds values,
// as every slot does but a typed code's raw ones (abi.ExitFrame's Kinds).
func valueSlot(d *abi.ExitFrame, i int32) bool {
	k := d.Kinds
	return i < 0 || int(i) >= len(k) || k[i] == abi.SlotValue
}

// isVirtualBits reports whether n has the bits of an unmade object's word.
func isVirtualBits(n uint64) bool {
	_, _, ok := abi.IsVirtualWord(n)
	return ok
}

// exitFrame is the frame an exit leaves, as its description and the
// registers it saved find it: its window at locals, its operands at stack,
// where the code keeps them, and dst, where the interpreter's frame has
// them, which an exit writes them to (dstStack).
type exitFrame struct {
	ctx                *abi.Context
	d                  *abi.ExitFrame
	enc                *abi.Encoding
	locals, stack, dst unsafe.Pointer
	// record is, for a native call's state that has one (recorded), where
	// its frame record lies, in bytes past the operands' first (abi.CallState's
	// RecordSlot), which no slot it reads may be.
	record   int32
	recorded bool
	// snap is set for a frame suspended in a call of Go that saved its
	// registers past the frame's end (a poll's: mir's savingCall): its
	// registers' words are there (abi.SnapshotWord), not in the context's
	// exit record.
	snap bool
}

// reg is the word of general register n as the frame's code left it: in the
// snapshot past the frame's end for a frame in a call of Go (snap), else in
// the context's exit record.
func (f *exitFrame) reg(n int32) *uint64 {
	if f.snap {
		return abi.SnapshotWord(f.stack, f.d, int(n), false)
	}
	return &f.ctx.Regs[n]
}

// xreg is reg's for float register n.
func (f *exitFrame) xreg(n int32) *uint64 {
	if f.snap {
		return abi.SnapshotWord(f.stack, f.d, int(n), true)
	}
	return &f.ctx.XRegs[n]
}

// recordAt is where the frame record of the native call st describes lies,
// in bytes past the frame's operands' first, and whether it has one there.
func recordAt(st *abi.CallState) (int32, bool) {
	if st.RecordSlot == abi.NoRecordSlot {
		return 0, false
	}
	return int32(st.RecordSlot) * st.Frame.Enc.ValueSize, true
}

// dstStack is where an exit writes the operands of the frame d lays out,
// whose window is at locals and whose code keeps its operands at stack:
// past every register and the scratch slots, where the interpreter's frame
// has them. A frame a native call entered with its parameters alone
// (ExitFrame's CallRegs) keeps them past those, the rest of its window
// none of its; a frame Go entered has every register, its operands where
// the interpreter's are already.
func dstStack(d *abi.ExitFrame, locals, stack unsafe.Pointer) unsafe.Pointer {
	if d.Header[abi.LevelGenObject] >= 0 {
		return stack
	}
	size := uintptr(d.Enc.ValueSize)
	base := uintptr(locals) + uintptr(d.CallRegs+d.Scratch)*size
	if d.Header[abi.LevelArgc] >= 0 {
		// A FrameArgs frame entered natively lays 0..MaxGoArgs argument
		// slots between CallRegs and stack (mir's argsEntry); Go's
		// expanded frame places operands at FrameLocals+Scratch.
		if uintptr(stack) >= base && uintptr(stack) <= base+uintptr(abi.MaxGoArgs)*size && (uintptr(stack)-base)%size == 0 {
			return unsafe.Add(locals, int(uintptr(d.FrameLocals+d.Scratch)*size))
		}
		return stack
	}
	if d.CallRegs < d.FrameLocals && uintptr(stack) == base {
		return unsafe.Add(locals, int(uintptr(d.FrameLocals+d.Scratch)*size))
	}
	return stack
}

// addr is the address of the slot a says, as mir's slotSource has it.
func (f *exitFrame) addr(a abi.ExitAddr) unsafe.Pointer {
	switch a.Base {
	case abi.ExitInLocals:
		return f.unrecorded(unsafe.Add(f.locals, int(a.Off)))
	case abi.ExitInStack:
		return f.unrecorded(unsafe.Add(f.stack, int(a.Off)))
	case abi.ExitInThis:
		// A derived constructor's this binding, its header's
		// (abi.LevelThis).
		if p := abi.HeaderWord(f.stack, f.d, abi.LevelThisNum); p != nil {
			return unsafe.Add(unsafe.Pointer(p), -int(f.enc.NumOffset))
		}
		return unsafe.Add(unsafe.Pointer(&f.ctx.This), -int(f.enc.NumOffset))
	}
	cell := *(*unsafe.Pointer)(unsafe.Add(upvalues(f.stack, f.d), int(a.Off)*8))
	return *(*unsafe.Pointer)(unsafe.Add(cell, int(f.enc.UpvalueSlot)))
}

// unrecorded is p, a slot of the frame a native call's state reads,
// checked not to be one of the two its frame record lies in: they lie past
// every value's slot (mir's recordBase), which this check holds to what
// the states read.
func (f *exitFrame) unrecorded(p unsafe.Pointer) unsafe.Pointer {
	if f.recorded {
		at := int64(uintptr(p)) - int64(uintptr(f.stack))
		if at >= int64(f.record) && at < int64(f.record)+2*int64(f.enc.ValueSize) {
			panic(fmt.Sprintf("jit: a native call's state reads the slot %d bytes past its frame's operands' first, where its frame record lies", at))
		}
	}
	return p
}

// slot is the address of slot i, for a source that is one's.
func (f *exitFrame) slot(i int32) unsafe.Pointer {
	d, size := f.d, f.enc.ValueSize
	switch {
	case i < d.FrameLocals && i >= 0 && int(i) < len(d.RegHomes) && d.RegHomes[i] >= 0:
		// A register the code keeps in a home of its own (ExitFrame's
		// RegHomes).
		return f.addr(abi.ExitAddr{Base: abi.ExitInStack, Off: d.RegHomes[i] * size})
	case i < d.FrameLocals:
		return f.addr(abi.ExitAddr{Base: abi.ExitInLocals, Off: i * size})
	case i == d.ThisSlot:
		return f.addr(abi.ExitAddr{Base: abi.ExitInThis})
	case i < d.Locals:
		return f.addr(abi.ExitAddr{Base: abi.ExitInCell, Off: i - d.FrameLocals})
	}
	return f.addr(abi.ExitAddr{Base: abi.ExitInStack, Off: (i - d.Locals) * size})
}

// dstSlot is where an exit writes slot i: a register's in the window, an
// operand's where the interpreter's frame has it (dstStack), any other
// where slot has it.
func (f *exitFrame) dstSlot(i int32) unsafe.Pointer {
	switch {
	case i >= 0 && i < f.d.FrameLocals:
		return f.unrecorded(unsafe.Add(f.locals, int(i*f.enc.ValueSize)))
	case i >= f.d.Locals && f.dst != nil:
		return unsafe.Add(f.dst, int((i-f.d.Locals)*f.enc.ValueSize))
	}
	return f.slot(i)
}

// keep is the address of the keep cell at slot n past the frame's
// operands' first (mir's keepSlot), where the exit left them.
func (f *exitFrame) keep(n int32) unsafe.Pointer {
	return f.addr(abi.ExitAddr{Base: abi.ExitInStack, Off: n * f.enc.ValueSize})
}

func (f *exitFrame) num(p unsafe.Pointer) uint64 {
	return *(*uint64)(unsafe.Add(p, int(f.enc.NumOffset)))
}

func (f *exitFrame) ref(p unsafe.Pointer) unsafe.Pointer {
	return *(*unsafe.Pointer)(unsafe.Add(p, int(f.enc.RefOffset)))
}

// spill is the address of spill slot n's word: in the frame, past its
// values (ExitFrame's SpillBase), from its operands' first.
func (f *exitFrame) spill(n int32) *uint64 {
	return (*uint64)(unsafe.Add(f.stack, int((f.d.SpillBase+n)*f.enc.ValueSize+f.enc.NumOffset)))
}

// word is the word l says where to find.
func (f *exitFrame) word(l abi.ExitLoc) uint64 {
	enc := f.enc
	switch l.Kind {
	case abi.ExitObjectReg, abi.ExitObjectSpill:
		return enc.Object
	case abi.ExitTableReg, abi.ExitTableSpill:
		var at *uint64
		if l.Kind == abi.ExitTableReg {
			at = f.reg(l.N & 0xffff)
		} else {
			at = f.spill(l.N & 0xffff)
		}
		slot := uint32(l.N) >> 16
		return uint64(uintptr(unsafe.Add(asPointer(at), uintptr(slot)*uintptr(enc.ValueSize))))
	case abi.ExitReg:
		return *f.reg(l.N)
	case abi.ExitSpill:
		return *f.spill(l.N)
	case abi.ExitConst:
		if l.N < 0 {
			return 0
		}
		return f.d.Words[l.N]
	case abi.ExitF64Reg, abi.ExitF64Spill:
		bits := uint64(0)
		if l.Kind == abi.ExitF64Reg {
			bits = *f.xreg(l.N & 31)
		}
		if l.Kind == abi.ExitF64Spill {
			bits = *f.spill(l.N)
		}
		if f := math.Float64frombits(bits); f != f {
			return enc.CanonicalNaN
		}
		return bits
	case abi.ExitI32Reg, abi.ExitI32Spill:
		w := uint64(0)
		if l.Kind == abi.ExitI32Reg {
			w = *f.reg(l.N & 31)
		}
		if l.Kind == abi.ExitI32Spill {
			w = *f.spill(l.N)
		}
		return math.Float64bits(float64(int32(uint32(w))))
	case abi.ExitBoolReg, abi.ExitBoolSpill:
		b := uint64(0)
		if l.Kind == abi.ExitBoolReg {
			b = *f.reg(l.N & 31)
		}
		if l.Kind == abi.ExitBoolSpill {
			b = *f.spill(l.N)
		}
		if uint32(b) != 0 {
			return enc.True
		}
		return enc.False
	case abi.ExitSlotAddr:
		return uint64(uintptr(f.slot(l.N)))
	case abi.ExitSlotWord:
		return f.num(f.slot(l.N))
	case abi.ExitKeepAddr:
		// The keep cell, a slot of the frame past its operands' first.
		return uint64(uintptr(f.keep(l.N)))
	case abi.ExitKeepWord:
		return f.num(f.keep(l.N))
	}
	return 0
}

// big is the words of the unboxed BigInt l says where to find (ExitLoc's
// IsBig).
func (f *exitFrame) big(l abi.ExitLoc) (uint64, uint64) {
	bits := uint64(0)
	if l.Kind != abi.ExitI64Spill && l.Kind != abi.ExitU64Spill {
		bits = *f.reg(l.N & 31)
	}
	if l.Kind == abi.ExitI64Spill || l.Kind == abi.ExitU64Spill {
		bits = *f.spill(l.N)
	}
	_, unsigned := l.IsBig()
	return f.enc.BigWords(bits, unsigned)
}

// value is where slot s is and what is written there -- its number and
// pointer words -- or false where nothing is: it holds its value already.
func (f *exitFrame) value(s *abi.ExitSlot) (at unsafe.Pointer, n uint64, r unsafe.Pointer, ok bool) {
	at = f.dstSlot(s.Slot)
	switch s.Value.Kind {
	case abi.ExitObjectReg:
		return at, f.enc.Object, asPointer(f.reg(s.Value.N)), true
	case abi.ExitObjectSpill:
		return at, f.enc.Object, asPointer(f.spill(s.Value.N)), true
	}
	if big, _ := s.Value.IsBig(); big {
		// Both its words, made of the unboxed BigInt: its pointer word an
		// address outside Go's heap (abi.Encoding's ShortBigHigh).
		num, ref := f.big(s.Value)
		return at, num, *(*unsafe.Pointer)(unsafe.Pointer(&ref)), true
	}
	w := f.word(s.Value)
	n = w
	if k := f.d.Kinds; int(s.Slot) < len(k) && s.Slot >= 0 && k[s.Slot] != abi.SlotValue {
		// Typed code's raw slot: its word raw, no reference.
		return at, abi.RawWord(k[s.Slot], w), nil, true
	}
	switch {
	case s.Shadow.Kind != abi.ExitNone:
		// Where the reference came from is known only now: the slot's
		// own value is unchanged; a source's reference is copied.
		fw := f.word(s.Shadow)
		from := asPointer(&fw)
		if from == at && f.dst == f.stack {
			return nil, 0, nil, false
		}
		if from != nil {
			if p := f.ref(from); p != nil {
				n, r = f.num(from), p
			}
		}
	case s.Origin >= 0:
		// The reference a slot held on entry, if it holds it still.
		o := f.slot(s.Origin)
		if p := f.ref(o); p != nil && (s.Load || w == f.num(o)) {
			if o == at && f.dst == f.stack {
				return nil, 0, nil, false
			}
			n, r = f.num(o), p
		}
	}
	return at, n, r, true
}

// write writes a slot's words, and reports 1 if it held a reference or
// holds one now.
func (f *exitFrame) write(at unsafe.Pointer, n uint64, r unsafe.Pointer) (refs int) {
	if r != nil || f.ref(at) != nil {
		refs = 1
	}
	*(*uint64)(unsafe.Add(at, int(f.enc.NumOffset))) = n
	*(*unsafe.Pointer)(unsafe.Add(at, int(f.enc.RefOffset))) = r
	return refs
}

// asPointer is the address a word holds, as a pointer: native code's words
// are addresses Go's memory holds still (ssa's origin.go).
func asPointer(w *uint64) unsafe.Pointer { return *(*unsafe.Pointer)(unsafe.Pointer(w)) }

// ExpandCall writes the state of the native call ctx's code is making, if
// it described it (abi.Context's CallState), into ctx as the call's code had
// written it: the abi.RecordDirect records Go makes the caller's frame from
// if the callee leaves native code -- each value's words where the
// description finds them, the frame and the spill slots as the call left
// them -- and the exit's kind (abi.ExitHost), PC, depth and site. Go
// expands every context below the one native code left from before it
// reads any of them. It does nothing for a context already expanded.
func ExpandCall(ctx *abi.Context) {
	if ctx.CallState == 0 {
		return
	}
	// The description, which the code keeps alive (Code.Calls), by its
	// address.
	st := (*abi.CallState)(asPointer((*uint64)(unsafe.Pointer(&ctx.CallState))))
	ctx.CallLast, ctx.CallState = ctx.CallState, 0
	f := exitFrame{ctx: ctx, d: st.Frame, enc: st.Frame.Enc, locals: ctx.Locals, stack: ctx.Stack}
	KeepHeader(ctx, ctx.Stack, st.Frame)
	f.record, f.recorded = recordAt(st)
	n := len(st.Records)
	if st.Shared != 0 {
		n = st.NumRecords()
	}
	records, refs := ctx.MakeCallRecords(n)
	put := func(i int, rec *abi.CallRecord) {
		n, r := f.callRecord(rec)
		slot := uint64(rec.Slot) | abi.RecordDirect
		if _, _, ok := abi.IsVirtualWord(n); ok && rec.Num.Kind == abi.ExitConst {
			// An object escape analysis left unmade, as the description
			// names it (describedVirtual).
			slot |= abi.RecordVirtual
		}
		records[i], refs[i] = abi.Record{Slot: slot, Word: n}, r
	}
	for i := range st.Records {
		put(i, &st.Records[i])
	}
	if st.Shared != 0 {
		i := len(st.Records)
		st.Frame.EachCall(st.Shared, func(rec *abi.CallRecord) {
			put(i, rec)
			i++
		})
	}
	ctx.ExitKind, ctx.ExitPC, ctx.ExitDepth, ctx.ExitSite = abi.ExitHost, uint64(st.PC), uint64(st.Depth), uint64(int64(st.Site))
	dst := dstStack(st.Frame, ctx.Locals, ctx.Stack)
	clearCompact(ctx, st.Frame, ctx.Locals, ctx.Stack, dst)
	// A call made from an inlined frame: the frames it is in, as an exit
	// inside them has them described, the innermost left at the call
	// (abi.ExitCalled).
	setInlines(ctx, st.Frame, st.InlineAt, st.InlineN, dst)
}

// clearCompact clears the slots between a compact frame's stack pointer and
// its expanded frame (and through d.SnapAt past stack) before Go writes the
// live frame slots, so stale spill/keep/header/record words (e.g. a header
// holding an *Object pointer beside a stale template tag) never remain in dead
// register or operand slots of the expanded frame. A captured register is
// in none of them: its cell is closed while the frame is compact, and opened
// on its slot once the frame is written (the VM's jitRegReopenCells), as no
// description names a captured register. CompactCheck holds that.
func clearCompact(ctx *abi.Context, d *abi.ExitFrame, locals, stack, dst unsafe.Pointer) {
	if dst == stack {
		return
	}
	size := uintptr(d.Enc.ValueSize)
	from := stack
	if d.Header[abi.LevelArgc] < 0 && d.Scratch > 0 && d.CallRegs < d.FrameLocals {
		from = unsafe.Add(locals, int(uintptr(d.CallRegs)*size))
	}
	end := unsafe.Add(stack, int(uintptr(d.SnapAt)*size))
	if uintptr(dst) > uintptr(end) {
		end = dst
	}
	if uintptr(end) <= uintptr(from) {
		return
	}
	if CompactCheck != nil {
		CompactCheck(ctx, from, end)
	}
	n := int((uintptr(end) - uintptr(from)) / size)
	for i := range n {
		p := unsafe.Add(from, i*int(size))
		*(*uint64)(unsafe.Add(p, int(d.Enc.NumOffset))) = d.Enc.Undefined
		*(*unsafe.Pointer)(unsafe.Add(p, int(d.Enc.RefOffset))) = nil
	}
}

// CompactCheck, which the VM's tests and its verifier's build set, is told
// of the slots of each compact frame Go is about to clear and write, from
// and up to end: none may hold a value a cell is open on.
var CompactCheck func(ctx *abi.Context, from, end unsafe.Pointer)

// Compact reports whether an exit takes the frame d lays out, its window at
// locals and its operands at stack, for one a native call entered with its
// parameters alone (dstStack), whose registers past them it clears and
// writes.
func Compact(d *abi.ExitFrame, locals, stack unsafe.Pointer) bool {
	return d != nil && dstStack(d, locals, stack) != stack
}

// setInlines says in ctx which inlined frames the exit or the call
// describes (abi.Context's ExitInlines): the run of n from at in the
// Inlines of the code whose frame layout is d, and where the first of the
// level's frame's slots is in the VM's stack, the operands being at stack.
func setInlines(ctx *abi.Context, d *abi.ExitFrame, at uint32, n uint16, stack unsafe.Pointer) {
	ctx.ExitInlines = uint64(at)<<16 | uint64(n)
	if n != 0 {
		ctx.ExitInlineFirst = uint64((uintptr(stack)-uintptr(ctx.StackBase))/uintptr(d.Enc.ValueSize)) - uint64(d.Locals)
	}
}

// ExitInlines is the inlined frames the level in ctx, whose code's frame
// layout is d, left in as its exit or its call's expansion describes them
// (abi.Context's ExitInlines), the outermost first, and where the first of
// its frame's slots is in the VM's stack, which each frame's Base counts
// from; none where it describes none.
func ExitInlines(ctx *abi.Context, d *abi.ExitFrame) (ins []abi.ExitInline, first int) {
	w := ctx.ExitInlines
	n := int(w & 0xFFFF)
	if n == 0 || d == nil {
		return nil, 0
	}
	at := int(w >> 16)
	if at+n > len(d.Inlines) {
		panic(fmt.Sprintf("jit: an exit's inlined frames %d..%d past its code's %d", at, at+n, len(d.Inlines)))
	}
	return d.Inlines[at : at+n], int(int64(ctx.ExitInlineFirst))
}

// CallInlines is the inlined frames the native call ctx's code is making
// is made from (abi.CallState's Inlines), the outermost first, and where
// the first of its frame's slots is in the VM's stack, which each frame's
// Base counts from: none for a call of the code's own frame. The state is
// its description's, or, expanded, the one it kept (CallLast).
func CallInlines(ctx *abi.Context) (ins []abi.ExitInline, first int) {
	at := &ctx.CallState
	if *at == 0 {
		at = &ctx.CallLast
	}
	if *at == 0 {
		return nil, 0
	}
	st := (*abi.CallState)(asPointer((*uint64)(unsafe.Pointer(at))))
	return CallInlinesOf(st, uintptr(ctx.Stack), uintptr(ctx.StackBase))
}

// CallInlinesOf is CallInlines of the native call whose state is st, made
// by a level whose operands' first is stack, in the VM's stack from base:
// what a frame record of the call's callee names (the VM's jitRegWalk),
// with no context of the level's.
func CallInlinesOf(st *abi.CallState, stack, base uintptr) (ins []abi.ExitInline, first int) {
	if st == nil || st.InlineN == 0 {
		return nil, 0
	}
	first = int((stack-base)/uintptr(st.Frame.Enc.ValueSize)) - int(st.Frame.Locals)
	return st.Inlines(), first
}

// CallSlots calls fn with each slot from from on of the state of the
// native call ctx's code is making that the frame does not hold as it is
// -- its number and pointer words, as ExpandCall would record them --
// without expanding it: the inlined frames' windows a call made from them
// describes, which Go makes their frames of while the call is under way.
func CallSlots(ctx *abi.Context, from int, fn func(slot int, num uint64, ref unsafe.Pointer)) {
	if ctx.CallState == 0 {
		return
	}
	st := (*abi.CallState)(asPointer((*uint64)(unsafe.Pointer(&ctx.CallState))))
	CallSlotsOf(ctx, st, ctx.Locals, ctx.Stack, from, fn)
}

// CallSlotsOf is CallSlots of the native call whose state is st, made by a
// level whose window is locals and whose operands' first is stack, as a
// frame record of its callee names them: run is the context the level's
// run runs in, whose words the call's records may read -- its constants,
// the VM's stack's bounds -- which are every level's.
func CallSlotsOf(run *abi.Context, st *abi.CallState, locals, stack unsafe.Pointer, from int, fn func(slot int, num uint64, ref unsafe.Pointer)) {
	f := exitFrame{ctx: run, d: st.Frame, enc: st.Frame.Enc, locals: locals, stack: stack}
	f.record, f.recorded = recordAt(st)
	each := func(rec *abi.CallRecord) {
		if int(rec.Slot) >= from {
			n, r := f.callRecord(rec)
			fn(int(rec.Slot), n, r)
		}
	}
	for i := range st.Records {
		each(&st.Records[i])
	}
	if st.Shared != 0 {
		st.Frame.EachCall(st.Shared, each)
	}
}

// callRecord is the words of native call record rec (abi.CallRecord):
// both of the BigInt Num finds unboxed; else its number word where Num
// says, or of the frame's slot the call wrote it to (At); its pointer word of that slot if Ref, else from its
// shadow's source, else its origin's.
func (f *exitFrame) callRecord(rec *abi.CallRecord) (n uint64, r unsafe.Pointer) {
	if big, _ := rec.Num.IsBig(); big {
		num, ref := f.big(rec.Num)
		return num, *(*unsafe.Pointer)(unsafe.Pointer(&ref))
	}
	if rec.Num.Kind != abi.ExitNone {
		n = f.word(rec.Num)
	} else {
		n = f.num(unsafe.Pointer(abi.CallRecordAt(f.stack, rec)))
	}
	switch {
	case rec.Ref:
		r = f.ref(unsafe.Pointer(abi.CallRecordAt(f.stack, rec)))
	case rec.Shadow.Kind != abi.ExitNone:
		fw := f.word(rec.Shadow)
		if from := asPointer(&fw); from != nil {
			r = f.ref(from)
		}
	case rec.Origin >= 0:
		o := f.slot(rec.Origin)
		if p := f.ref(o); p != nil && (rec.Load || n == f.num(o)) {
			r = p
		}
	}
	return n, r
}

// rehomeEntry is a slot of a poll's state (Rehome): where it is (at),
// its value's number word, where its reference is read from (src, nil for
// none), and where that is kept, if the code holds it in a register or a
// spill slot (shadow); same if the slot holds the value already. num and
// ref are the words written, read from src only for a slot Rehome writes
// (loaded): a source is a cell anywhere in the heap, and reading each
// state value's at every poll had cost more than the rest.
type rehomeEntry struct {
	slot int32
	// at is where the code keeps the slot: a register's home where it
	// has one (abi.ExitFrame's RegHomes), which is what the code reads
	// and what a value's source names; win, for such a register, its
	// place in the window too, which Go reads the frame at.
	at, win, src unsafe.Pointer
	num          uint64
	ref          unsafe.Pointer
	shadow       abi.ExitLoc
	mark         uint8
	same, loaded bool
	// Not comparable: no equality function made for it, which would
	// move the code after it (the layout lock).
	_ [0]func()
}

// emptyKeeps empties, of the keep cells the compile found no value live
// at the poll reads unless a value of the header's state does (h's Keeps
// but its LiveKeeps), those no slot of the state takes its reference from
// now -- a loop-carried result not made yet names, through its shadow phi,
// a cell another keep was given before, which still holds what that keep
// put there -- with Go's write barrier, and returns how many it emptied.
// Without the state's description, none.
func (s *ExitScratch) emptyKeeps(ctx *abi.Context, h *abi.Rehome) (emptied int) {
	d := h.Desc
	if int(h.Keeps) <= len(h.LiveKeeps) || d == nil || d.InlineN != 0 {
		return 0
	}
	f := exitFrame{ctx: ctx, d: d.Frame, enc: d.Frame.Enc, locals: ctx.Locals, stack: ctx.Stack, snap: true}
	srcs := s.keepSources[:0]
	d.Slots(func(e *abi.ExitSlot) {
		if e.Shadow.Kind != abi.ExitNone {
			srcs = append(srcs, uintptr(f.word(e.Shadow)))
		}
	})
	slices.Sort(srcs)
	s.keepSources = srcs
	live := h.LiveKeeps
	for k := range int(h.Keeps) {
		if len(live) != 0 && int(live[0]) == k {
			live = live[1:]
			continue
		}
		cell := ctx.KeepAt(int(d.Frame.KeepBase) + k)
		if cell.Ref == nil {
			continue
		}
		if _, read := slices.BinarySearch(srcs, uintptr(unsafe.Pointer(cell))); read {
			continue
		}
		*cell = abi.Slot{}
		emptied++
	}
	return emptied
}

// Rehome brings ctx's frame up to date at a poll of a loop's back edge
// after which its code goes on (abi.GoCallState's Rehome, h), as an exit
// to the loop's header would write it, but only where native code reads
// nothing of what it overwrites: it writes a frame register the header's
// value of, unless that is the slot's own -- unchanged since the code was
// entered -- or another of the state's values reads its reference from
// the slot, or the slot is pinned (h's Marks): a value live there reads
// through it, or another register holds its value from entry. For a register marked to be rewired, whose value's
// source is known only at run time, the code's word for the source -- in
// a register its call saved, or a spill slot -- is made the register's
// own address once the register is written, so that the cell it came from,
// which may be an object's nothing else reaches, is read no more; where
// such a register cannot be written and its source is no slot of the VM's
// stack nor a cell of the context, nothing is written at all. It empties
// the keep cells the compile found no value live at the poll reads
// (emptyKeeps) first, whatever else it writes. It returns how many
// registers and cells it wrote.
//
// Native code keeps a reference in the slot that held it when the code was
// entered and writes the frame only at its exits: a loop that reassigns a
// register kept the entry's object there, which nothing it reads reaches,
// for as long as it ran natively. Go writes the frame here, with Go's
// stores and their write barrier; what native code reads after it --
// each reference through its source -- is the same value it read before.
func (s *ExitScratch) Rehome(ctx *abi.Context, h *abi.Rehome) (written int) {
	written += s.emptyKeeps(ctx, h)
	d := h.Desc
	if d == nil || d.InlineN != 0 || d.Frame.Kinds != nil || len(h.Marks) != len(h.Slots) {
		return 0
	}
	f := exitFrame{ctx: ctx, d: d.Frame, enc: d.Frame.Enc, locals: ctx.Locals, stack: ctx.Stack, snap: true}
	// Every slot's source found before any slot is written: a slot may be
	// another's source.
	es, srcs := s.rehomes[:0], s.sources[:0]
	some := false
	for i := range h.Slots {
		x := f.rehomeOf(&h.Slots[i], h.Marks[i])
		if x.src == nil && x.ref == nil && f.num(x.at) == x.num && f.ref(x.at) == nil {
			// A primitive the slot holds already, as after the poll
			// before: nothing to write, every poll of a loop whose
			// registers hold numbers.
			x.same = true
		}
		es = append(es, x)
		if x.src != nil && !x.same {
			srcs = append(srcs, uintptr(x.src))
		}
		some = some || x.mark&abi.RehomePinned == 0 && !x.same && x.slot < d.Frame.FrameLocals
	}
	s.rehomes, s.sources = es, srcs
	if some {
		slices.Sort(srcs)
		if s.rehomeChecked(&f) {
			for i := range es {
				x := &es[i]
				if !s.rehomeWritable(&f, x) {
					continue
				}
				f.rehomeLoad(x)
				if f.num(x.at) != x.num || f.ref(x.at) != x.ref {
					f.write(x.at, x.num, x.ref)
					written++
				}
				if x.win != nil && (f.num(x.win) != x.num || f.ref(x.win) != x.ref) {
					f.write(x.win, x.num, x.ref)
				}
				if x.shadow.Kind != abi.ExitNone {
					w := uint64(uintptr(x.at))
					if x.shadow.Kind == abi.ExitReg {
						*f.reg(x.shadow.N) = w
					} else {
						*f.spill(x.shadow.N) = w
					}
				}
			}
		}
	}
	// The scratch keeps no pointer past the poll.
	clear(es)
	s.rehomes, s.sources = es[:0], srcs[:0]
	return written
}

// rehomeWritable reports whether Rehome writes x's slot: a frame register
// whose value is not its own, nor an object the code does not make, from
// which no value's reference is read (s.sources, in order), and not
// pinned.
func (s *ExitScratch) rehomeWritable(f *exitFrame, x *rehomeEntry) bool {
	if x.same || x.slot < 0 || x.slot >= f.d.FrameLocals || x.mark&abi.RehomePinned != 0 {
		return false
	}
	if _, _, virtual := abi.IsVirtualWord(x.num); virtual {
		// An object the code does not make, which an exit makes.
		return false
	}
	if len(s.sources) == 0 {
		return true
	}
	_, read := slices.BinarySearch(s.sources, uintptr(x.at))
	return !read
}

// rehomeChecked keeps, of Rehome's slots, the sources' words it makes the
// slots' own -- those marked RehomeRewire whose source is in a register
// or a spill slot -- and reports whether Rehome may write: not where a
// value rewired stays where it is, its source no place that holds what it
// held whatever Rehome writes (kept), which may be a cell of an object
// only the slots written hold; nor where two values whose source is one
// word are not the same value's words.
func (s *ExitScratch) rehomeChecked(f *exitFrame) bool {
	es := s.rehomes
	vs := uintptr(f.enc.ValueSize)
	locals := uintptr(f.locals)
	frameEnd := locals + uintptr(f.d.FrameLocals)*vs
	keys := s.keys[:0]
	ok := true
	for i := range es {
		x := &es[i]
		if x.mark&abi.RehomeRewire == 0 || x.src == nil || x.same ||
			x.shadow.Kind != abi.ExitReg && x.shadow.Kind != abi.ExitSpill {
			x.shadow = abi.ExitLoc{}
			continue
		}
		if !s.rehomeWritable(f, x) && !f.kept(x.src, locals, frameEnd) {
			ok = false
			break
		}
		keys = append(keys, uint64(x.shadow.Kind)<<56|uint64(uint32(x.shadow.N))<<24|uint64(i))
	}
	if ok && len(keys) > 1 {
		// By the word's place, then the slot: alike places side by side.
		slices.Sort(keys)
		for k := 1; k < len(keys); k++ {
			if keys[k]>>24 != keys[k-1]>>24 {
				continue
			}
			x, y := &es[keys[k]&(1<<24-1)], &es[keys[k-1]&(1<<24-1)]
			f.rehomeLoad(x)
			f.rehomeLoad(y)
			if x.num != y.num || x.ref != y.ref {
				ok = false
				break
			}
		}
	}
	s.keys = keys[:0]
	return ok
}

// rehomeOf is what Rehome finds of state slot e, as value finds it but
// for the words at its source (rehomeLoad). A register is written where
// the code keeps it, its home if it has one (abi.ExitFrame's RegHomes),
// which holds the reference the entry copied from the window, and then in
// the window too, which Go reads the frame at: the frame is one Go
// entered, with every register (the VM's jitRegRehome).
func (f *exitFrame) rehomeOf(e *abi.ExitSlot, mark uint8) rehomeEntry {
	x := rehomeEntry{slot: e.Slot, at: f.slot(e.Slot), mark: mark, loaded: true}
	if i := e.Slot; i >= 0 && i < f.d.FrameLocals && int(i) < len(f.d.RegHomes) && f.d.RegHomes[i] >= 0 {
		x.win = f.dstSlot(i)
	}
	if big, _ := e.Value.IsBig(); big {
		num, ref := f.big(e.Value)
		x.num, x.ref = num, *(*unsafe.Pointer)(unsafe.Pointer(&ref))
		return x
	}
	w := f.word(e.Value)
	x.num = w
	switch {
	case e.Shadow.Kind != abi.ExitNone:
		fw := f.word(e.Shadow)
		from := asPointer(&fw)
		x.src, x.shadow = from, e.Shadow
		x.same = from == x.at
		x.loaded = from == nil
	case e.Origin >= 0:
		o := f.slot(e.Origin)
		if p := f.ref(o); p != nil && (e.Load || w == f.num(o)) {
			x.src, x.num, x.ref = o, f.num(o), p
			x.same = o == x.at
		}
	}
	return x
}

// rehomeLoad reads the words x's value is where its source is, if it has
// not: the reference there, if any, with its number word.
func (f *exitFrame) rehomeLoad(x *rehomeEntry) {
	if x.loaded {
		return
	}
	x.loaded = true
	if p := f.ref(x.src); p != nil {
		x.num, x.ref = f.num(x.src), p
	}
}

// kept reports whether p, a value's source, is where the collector keeps
// what it holds whatever Rehome writes: a register of the frame, a slot
// of the VM's stack, a cell of the context.
func (f *exitFrame) kept(p unsafe.Pointer, locals, frameEnd uintptr) bool {
	a := uintptr(p)
	if a >= locals && a < frameEnd {
		return true
	}
	if base := uintptr(f.ctx.StackBase); base != 0 && a >= base && a < base+uintptr(f.ctx.StackEnd)*uintptr(f.enc.ValueSize) {
		return true
	}
	c := uintptr(unsafe.Pointer(f.ctx))
	return a >= c && a < c+unsafe.Sizeof(*f.ctx)
}

// CallPC is the PC and depth of the native call ctx's code is making: its
// description's (abi.Context's CallState), or, expanded, ctx's.
func CallPC(ctx *abi.Context) (pc, depth uint64) {
	if ctx.CallState != 0 {
		st := (*abi.CallState)(asPointer((*uint64)(unsafe.Pointer(&ctx.CallState))))
		return uint64(st.PC), uint64(st.Depth)
	}
	return ctx.ExitPC, ctx.ExitDepth
}

// CalledFunction is the function object that the native call ctx's code is
// making found its callee to be, where the call left it out of the
// callee's window (abi.CallState's Callees): its site's, held, which the
// caller's code keeps alive, or the address of one checked by its code,
// word, which its checks kept (abi.LevelCallCallee). Neither where the call
// wrote it there, or none was found.
//
// The address is no pointer. The callee's closure, which its level keeps,
// keeps its object -- until the callee gives its frame to another function
// by a call in tail position, from when on nothing need: the object may be
// gone, and its memory be anything's. It is to be compared with the address
// of an object known to live, and read as no other.
func CalledFunction(ctx *abi.Context) (held unsafe.Pointer, word uintptr) {
	at := &ctx.CallState
	if *at == 0 {
		at = &ctx.CallLast
	}
	if *at == 0 {
		return nil, 0
	}
	st := (*abi.CallState)(asPointer((*uint64)(unsafe.Pointer(at))))
	return CalledFunctionOf(st, ctx.Stack)
}

// CalledFunctionOf is CalledFunction of the native call whose state is
// st, made by a level whose operands' first is stack, whose header holds
// what the call's checks kept (abi.HeaderWord): what a frame record of
// the call's callee names, with no context of the level's.
//
// Of a construction with a class that has no constructor of its own, whose
// callee runs the code of the class it extends (ssa.CallSite's Parent), it
// is that class: the function the callee runs. ConstructedOf is the other.
func CalledFunctionOf(st *abi.CallState, stack unsafe.Pointer) (held unsafe.Pointer, word uintptr) {
	k, ok := calleeOf(st, stack)
	if !ok {
		return nil, 0
	}
	if w := st.Callees[k]; w&abi.CalleePair != 0 {
		k = uint64(w>>1) + 1
	} else if w == 0 {
		return nil, uintptr(*abi.HeaderWord(stack, st.Frame, abi.LevelCallCallee))
	}
	return *(*unsafe.Pointer)(unsafe.Pointer(&st.Callees[k])), 0
}

// ConstructedOf is the class that the construction whose state is st, made
// by a level whose operands' first is stack, constructs with, where its
// callee runs another's code -- the class it extends, it having no
// constructor of its own (CalledFunctionOf) -- and nil for any other call.
func ConstructedOf(st *abi.CallState, stack unsafe.Pointer) unsafe.Pointer {
	k, ok := calleeOf(st, stack)
	if !ok || st.Callees[k]&abi.CalleePair == 0 {
		return nil
	}
	return *(*unsafe.Pointer)(unsafe.Pointer(&st.Callees[st.Callees[k]>>1]))
}

// Constructed is ConstructedOf of the native call ctx's code is making, as
// CalledFunction is CalledFunctionOf.
func Constructed(ctx *abi.Context) unsafe.Pointer {
	at := &ctx.CallState
	if *at == 0 {
		at = &ctx.CallLast
	}
	if *at == 0 {
		return nil
	}
	return ConstructedOf((*abi.CallState)(asPointer((*uint64)(unsafe.Pointer(at)))), ctx.Stack)
}

// calleeOf is which of st's Callees the call's checks found, false where
// it has none or found a function that is none of them.
func calleeOf(st *abi.CallState, stack unsafe.Pointer) (k uint64, ok bool) {
	if st == nil || st.Callees == nil {
		return 0, false
	}
	if st.Which {
		k = *abi.HeaderWord(stack, st.Frame, abi.LevelCallTarget)
	}
	return k, k < uint64(len(st.Callees))
}

// ResumeGoCall restores the call site and result location from GoState
// and returns its description, or nil for a call without one. A callee
// that has already run needs no reconstruction of its operands.
func ResumeGoCall(ctx *abi.Context) *abi.GoCallState {
	if ctx.GoState == 0 {
		ctx.GoLast = 0
		return nil
	}
	// The description, which the code keeps alive (Code.GoCalls), by its
	// address.
	st := (*abi.GoCallState)(asPointer((*uint64)(unsafe.Pointer(&ctx.GoState))))
	ctx.GoLast, ctx.GoState = ctx.GoState, 0
	ctx.GoOp, ctx.GoKeep = st.Op, st.Keep
	if st.SetsPC {
		ctx.ExitPC, ctx.ExitDepth = uint64(st.PC), uint64(st.Depth)
	}
	return st
}

// ExpandGoCall reads into ctx the call of Go its code is making, if it
// described it (abi.Context's GoState), as the call's code had written it
// -- GoOp, GoKeep, a call's exit PC and depth, the operands -- from where
// the code keeps them as the call starts: the registers its routine saved,
// spill slots, constants, the frame, the sources of pointer words, which
// nothing has changed since. It returns how far past where it goes on
// (GoSite) the call goes on if Go does nothing (abi.GoCallState's Fail),
// or 0. It reads what the description's operands say, offsets into ctx and
// the frame, and no more: every call of Go from native code makes it.
func ExpandGoCall(ctx *abi.Context) int32 {
	st := ResumeGoCall(ctx)
	if st == nil {
		return 0
	}
	// The encoding, read once: a field of st, read at each use, would be
	// a load more for every operand, the call's state having been kept
	// apart from it.
	enc := st.Enc
	for i := range st.Args {
		a := &st.Args[i]
		var n uint64
		switch a.Kind {
		case abi.GoArgNone:
			continue
		case abi.GoArgConst:
			n = a.Word
		case abi.GoArgWord:
			n = *(*uint64)(ctx.Word(a.At))
		case abi.GoArgF64:
			n = *(*uint64)(ctx.Word(a.At))
			if f := math.Float64frombits(n); f != f {
				n = enc.CanonicalNaN
			}
		case abi.GoArgBool:
			n = enc.False
			if *(*uint32)(ctx.Word(a.At)) != 0 {
				n = enc.True
			}
		}
		var r unsafe.Pointer
		if a.Ref != abi.GoRefNone && !(a.Number && n < abi.NumberLimit) {
			switch a.Ref {
			case abi.GoRefSource:
				if from := *(*unsafe.Pointer)(ctx.Word(a.From)); from != nil {
					r = *(*unsafe.Pointer)(unsafe.Add(from, enc.RefOffset))
				}
			case abi.GoRefSlotSource:
				r = *(*unsafe.Pointer)(unsafe.Add(goSlot(ctx, enc, st.Frame, a), enc.RefOffset))
			case abi.GoRefKeep:
				r = ctx.KeepAt(int(a.From)).Ref
			case abi.GoRefOrigin:
				o := goSlot(ctx, enc, st.Frame, a)
				if p := *(*unsafe.Pointer)(unsafe.Add(o, enc.RefOffset)); p != nil && (a.Load || n == *(*uint64)(unsafe.Add(o, enc.NumOffset))) {
					r = p
				}
			}
		}
		ctx.GoArgs[i] = abi.GoArg{Num: n, Ref: uintptr(r)}
	}
	return st.Fail
}

// goSlot is the address of the frame's slot operand a names (abi.GoCallArg's
// Base and From), as an exit's frame finds it (exitFrame's addr).
func goSlot(ctx *abi.Context, enc *abi.Encoding, frame *abi.ExitFrame, a *abi.GoCallArg) unsafe.Pointer {
	switch a.Base {
	case abi.ExitInLocals:
		return unsafe.Add(ctx.Locals, int(a.From))
	case abi.ExitInStack:
		return unsafe.Add(ctx.Stack, int(a.From))
	case abi.ExitInThis:
		// A derived constructor's this binding, its header's.
		if p := abi.HeaderWord(ctx.Stack, frame, abi.LevelThisNum); p != nil {
			return unsafe.Add(unsafe.Pointer(p), -int(enc.NumOffset))
		}
		return unsafe.Add(unsafe.Pointer(&ctx.This), -int(enc.NumOffset))
	}
	cell := *(*unsafe.Pointer)(unsafe.Add(upvalues(ctx.Stack, frame), int(a.From)*8))
	return *(*unsafe.Pointer)(unsafe.Add(cell, int(enc.UpvalueSlot)))
}

// upvalues is the captured bindings' cells of the level whose operands'
// first is stack and whose code's frame layout is f: its header's
// Upvalues (abi.LevelUpvalues).
func upvalues(stack unsafe.Pointer, f *abi.ExitFrame) unsafe.Pointer {
	return *(*unsafe.Pointer)(unsafe.Pointer(abi.HeaderWord(stack, f, abi.LevelUpvalues)))
}
