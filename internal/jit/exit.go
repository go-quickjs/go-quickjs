package jit

import (
	"fmt"
	"math"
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
		case w.GoRef():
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

// ExitScratch is the memory ApplyExit reads an exit's values into before
// it writes them, kept from exit to exit: an array on the stack, cleared at
// each exit as Go clears any memory that holds pointers, cost more than the
// rest of the exit. A runtime keeps one.
type ExitScratch struct {
	writes []exitWrite
}

// exitWrite is a slot an exit writes, and the word it writes; virtual
// says num is an unmade object's word its description gives
// (describedVirtual), value that the slot is one of values, not a typed
// slot's raw word. heapBig marks an unboxed 64-bit BigInt that exceeds the
// 50-bit ShortBigInt range and must be materialized on the engine heap by
// the VM after Apply returns.
type exitWrite struct {
	at             unsafe.Pointer
	num            uint64
	virtual, value bool
	heapBig        bool
	bigUnsigned    bool
}

// ExitBigInt describes a slot holding an unboxed 64-bit BigInt that exceeded
// the 50-bit ShortBigInt range during an EngineHeap exit and needs heap
// allocation by the VM's exit materializer.
type ExitBigInt struct {
	At       unsafe.Pointer
	Bits     uint64
	Unsigned bool
}

// ExitNotes is what applying exits and call states tells Go of the
// slots it wrote: Virtual, those written with an object escape analysis
// left unmade, as their descriptions name one (describedVirtual), the
// slots Go makes those objects of (the VM's jitRegMaterialize); BigInts,
// those whose unboxed 64-bit BigInt overflows ShortBigInt under EngineHeap;
// and Unnamed, how many slots of values were written with a word that looks
// like such an object's but that no description named so -- a way of
// writing one Go is not told of, which the VM's tests hold to none.
type ExitNotes struct {
	Virtual []unsafe.Pointer
	BigInts []ExitBigInt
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
		if x.heapBig {
			refs += f.write(x.at, f.enc.Undefined)
			if notes != nil {
				notes.BigInts = append(notes.BigInts, ExitBigInt{At: x.at, Bits: x.num, Unsigned: x.bigUnsigned})
			}
			continue
		}
		refs += f.write(x.at, x.num)
		switch {
		case notes == nil:
		case x.virtual:
			notes.Virtual = append(notes.Virtual, x.at)
		case x.value && isVirtualBits(x.num):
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
		} else if at, n, heapBig, bigUnsigned, ok := f.value(&f.d.Slots[k]); ok {
			sl := &f.d.Slots[k]
			writes = append(writes, exitWrite{at, n, !heapBig && describedVirtual(f.d, sl, n), valueSlot(f.d, sl.Slot), heapBig, bigUnsigned})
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
	// snapWord holds a reconstructed 64-bit register value from EngineHeap's
	// split 32-bit half snapshot slots so reg/xreg can return a *uint64.
	snapWord uint64
}

// reg is the word of general register n as the frame's code left it: in the
// snapshot past the frame's end for a frame in a call of Go (snap), else in
// the context's exit record.
func (f *exitFrame) reg(n int32) *uint64 {
	if f.snap {
		v, _ := abi.SnapshotRead(f.stack, f.d, int(n), false)
		f.snapWord = v
		return &f.snapWord
	}
	return &f.ctx.Regs[n]
}

// xreg is reg's for float register n.
func (f *exitFrame) xreg(n int32) *uint64 {
	if f.snap {
		v, _ := abi.SnapshotRead(f.stack, f.d, int(n), true)
		f.snapWord = v
		return &f.snapWord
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
		// (abi.LevelThisNum).
		if p := abi.HeaderWord(f.stack, f.d, abi.LevelThisNum); p != nil {
			return unsafe.Add(unsafe.Pointer(p), -int(f.enc.NumOffset))
		}
		return unsafe.Add(unsafe.Pointer(&f.ctx.This), -int(f.enc.NumOffset))
	}
	cellRef := *(*uint32)(unsafe.Add(upvalues(f.stack, f.d), int(a.Off)*4))
	cellPtr := cagePtr(&f.ctx.CageBase, cellRef)
	slotRef := *(*uint32)(unsafe.Add(cellPtr, int(f.enc.HeaderAux32)))
	return cagePtr(&f.ctx.CageBase, slotRef)
}

// unrecorded is p, a slot of the frame a native call's state reads,
// checked not to be one of the four its frame record lies in: they lie past
// every value's slot (mir's recordBase), which this check holds to what
// the states read.
func (f *exitFrame) unrecorded(p unsafe.Pointer) unsafe.Pointer {
	if f.recorded {
		at := int64(uintptr(p)) - int64(uintptr(f.stack))
		const recBytes = 32
		if at >= int64(f.record) && at < int64(f.record)+recBytes {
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

// spill is the address of spill slot n's word: in the frame, past its
// values (ExitFrame's SpillBase), from its operands' first.
func (f *exitFrame) spill(n int32) *uint64 {
	return (*uint64)(unsafe.Add(f.stack, int((f.d.SpillBase+n)*f.enc.ValueSize+f.enc.NumOffset)))
}

// spill64 reads a raw 64-bit integer split across two zero-extended 32-bit
// half spill slots n (low) and n+1 (high) so raw 64-bit integers never decode
// as heap references on the ValueStack.
func (f *exitFrame) spill64(n int32) uint64 {
	lo := uint64(uint32(*f.spill(n)))
	hi := uint64(uint32(*f.spill(n + 1)))
	return lo | hi<<32
}

// word is the word l says where to find.
func (f *exitFrame) word(l abi.ExitLoc) uint64 {
	enc := f.enc
	switch l.Kind {
	case abi.ExitObjectReg:
		return enc.TagObject | uint64(abi.UntagRef(*f.reg(l.N), uint64(f.ctx.CageBase)))
	case abi.ExitObjectSpill:
		return enc.TagObject | uint64(abi.UntagRef(*f.spill(l.N), uint64(f.ctx.CageBase)))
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
	case abi.ExitKeepWord:
		return f.num(f.keep(l.N))
	}
	return 0
}

// value is where slot s is and what is written there (its 8-byte NaN-boxed
// word), or false where nothing is: it holds its value already. heapBig is
// true when an unboxed 64-bit BigInt exceeds the 50-bit ShortBigInt range
// (n then holds the raw 64-bit bits and bigUnsigned says whether it is uint64).
func (f *exitFrame) value(s *abi.ExitSlot) (at unsafe.Pointer, n uint64, heapBig, bigUnsigned, ok bool) {
	at = f.dstSlot(s.Slot)
	switch s.Value.Kind {
	case abi.ExitObjectReg:
		return at, f.enc.TagObject | uint64(abi.UntagRef(*f.reg(s.Value.N), uint64(f.ctx.CageBase))), false, false, true
	case abi.ExitObjectSpill:
		return at, f.enc.TagObject | uint64(abi.UntagRef(*f.spill(s.Value.N), uint64(f.ctx.CageBase))), false, false, true
	}
	if big, unsigned := s.Value.IsBig(); big {
		var bits uint64
		if s.Value.Kind != abi.ExitI64Spill && s.Value.Kind != abi.ExitU64Spill {
			bits = *f.reg(s.Value.N & 31)
		} else {
			bits = f.spill64(s.Value.N)
		}
		if v, fits := f.enc.ShortBigIntValue(bits, unsigned); fits {
			return at, v, false, false, true
		}
		return at, bits, true, unsigned, true
	}
	w := f.word(s.Value)
	if k := f.d.Kinds; int(s.Slot) < len(k) && s.Slot >= 0 && k[s.Slot] != abi.SlotValue {
		// Typed code's raw slot: its word raw, no reference.
		return at, abi.RawWord(k[s.Slot], w), false, false, true
	}
	return at, w, false, false, true
}

// write writes a slot's 8-byte NaN-boxed value, and reports 1 if it held a
// heap reference or holds one now.
func (f *exitFrame) write(at unsafe.Pointer, n uint64) (refs int) {
	prev := *(*uint64)(at)
	if (n>>48) == f.enc.HeapRefPrefix || (prev>>48) == f.enc.HeapRefPrefix {
		refs = 1
	}
	*(*uint64)(at) = n
	return refs
}

// asPointer is the address a word holds, as a pointer: native code's words
// are addresses Go's memory holds still (ssa's origin.go).
func asPointer(w *uint64) unsafe.Pointer { return *(*unsafe.Pointer)(unsafe.Pointer(w)) }

// cagePtr resolves compressed engine-heap reference ref against *cageBase
// using unsafe.Add so checkptr=2 sees pointer provenance from the cage base.
func cagePtr(cageBase *uintptr, ref uint32) unsafe.Pointer {
	base := *(*unsafe.Pointer)(unsafe.Pointer(cageBase))
	return unsafe.Add(base, uintptr(ref)<<3)
}

// ExpandCall writes the state of the native call ctx's code is making, if
// it described it (abi.Context's CallState), into ctx as the call's code had
// written it: the abi.RecordDirect records Go makes the caller's frame from
// if the callee leaves native code -- each value's words where the
// description finds them, the frame and the spill slots as the call left
// them -- and the exit's kind (abi.ExitHost), PC, depth and site. Go
// expands every context below the one native code left from before it
// reads any of them. It does nothing for a context already expanded.
//
// A frame a native call entered with its parameters alone has its other
// registers written past them, where its callee's window lay (clearCompact):
// what Go reads of the window of a callee that ended -- a construction's
// receiver (the VM's jitLazyLeft) -- it reads before.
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
	records := ctx.MakeCallRecords(n)
	put := func(i int, rec *abi.CallRecord) {
		n, big := f.callRecord(rec)
		slot := uint64(rec.Slot) | abi.RecordDirect
		if big != 0 {
			slot = uint64(rec.Slot) | big
		} else if _, _, ok := abi.IsVirtualWord(n); ok && rec.Num.Kind == abi.ExitConst {
			// An object escape analysis left unmade, as the description
			// names it (describedVirtual).
			slot |= abi.RecordVirtual
		}
		records[i] = abi.Record{Slot: slot, Word: n}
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
// live frame slots, so that no stale word of a spill slot, a keep cell, the
// header or a record -- a reference whose object is gone -- remains in a dead
// register or operand slot of the expanded frame. A captured register is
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
// -- its word, as ExpandCall would record it, and the flag that says it is
// an unboxed BigInt's bits (abi.RecordBigI64, RecordBigU64) or 0 --
// without expanding it: the inlined frames' windows a call made from them
// describes, which Go makes their frames of while the call is under way.
func CallSlots(ctx *abi.Context, from int, fn func(slot int, word, big uint64)) {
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
func CallSlotsOf(run *abi.Context, st *abi.CallState, locals, stack unsafe.Pointer, from int, fn func(slot int, word, big uint64)) {
	f := exitFrame{ctx: run, d: st.Frame, enc: st.Frame.Enc, locals: locals, stack: stack}
	f.record, f.recorded = recordAt(st)
	each := func(rec *abi.CallRecord) {
		if int(rec.Slot) >= from {
			n, big := f.callRecord(rec)
			fn(int(rec.Slot), n, big)
		}
	}
	for i := range st.Records {
		each(&st.Records[i])
	}
	if st.Shared != 0 {
		st.Frame.EachCall(st.Shared, each)
	}
}

// CallSlot is the word that slot past, counted from the frame's operands'
// first, has in the state of the native call ctx's code is making
// (CallSlots), or, expanded, in the one it kept (CallLast), whose spill
// slots the code below leaves as they are; not ok where the state does not
// say, the frame holding it as it is, or it is an unboxed BigInt's bits.
func CallSlot(ctx *abi.Context, past int) (word uint64, ok bool) {
	at := &ctx.CallState
	if *at == 0 {
		at = &ctx.CallLast
	}
	if *at == 0 {
		return 0, false
	}
	st := (*abi.CallState)(asPointer((*uint64)(unsafe.Pointer(at))))
	return CallSlotOf(ctx, st, ctx.Locals, ctx.Stack, past)
}

// CallSlotOf is CallSlot of the native call whose state is st, as
// CallSlotsOf is CallSlots.
func CallSlotOf(run *abi.Context, st *abi.CallState, locals, stack unsafe.Pointer, past int) (word uint64, ok bool) {
	want := int(st.Frame.Locals) + past
	CallSlotsOf(run, st, locals, stack, want, func(slot int, w, big uint64) {
		if slot == want && big == 0 {
			word, ok = w, true
		}
	})
	return word, ok
}

// callRecord is the 8-byte NaN-boxed word of native call record rec
// (abi.CallRecord): where Num says, or of the frame's slot the call wrote it
// to (At). Of an unboxed BigInt past a ShortBigInt's range it is the BigInt's
// bits, and big the record flag that says so (abi.RecordBigI64,
// RecordBigU64), 0 for any other: Go boxes it.
func (f *exitFrame) callRecord(rec *abi.CallRecord) (n, big uint64) {
	if is, unsigned := rec.Num.IsBig(); is {
		bits := f.spill64(rec.Num.N)
		if v, fits := f.enc.ShortBigIntValue(bits, unsigned); fits {
			return v, 0
		}
		if unsigned {
			return bits, abi.RecordBigU64
		}
		return bits, abi.RecordBigI64
	}
	if rec.Num.Kind != abi.ExitNone {
		return f.word(rec.Num), 0
	}
	return *abi.CallRecordWordAt(f.stack, rec, f.enc), 0
}

// Rehome brings ctx's frame up to date at a poll of a loop's back edge
// after which its code goes on (abi.GoCallState's Rehome, h), as an exit
// to the loop's header would write it, but only where native code reads
// nothing of what it overwrites: it writes a frame register the header's
// value of, unless that is the slot's own -- unchanged since the code was
// entered -- or the slot is pinned (h's Marks): a value live there reads
// it, another register holds its value from entry, or the code writes it
// where the loop assigns it. It returns how many registers it wrote.
//
// Native code writes the frame only at its exits: a loop that reassigns a
// register kept the entry's object in its slot, which nothing it reads
// reaches, for as long as it ran natively. What native code reads after the
// poll is what it read before: its values are words of its own.
func Rehome(ctx *abi.Context, h *abi.Rehome) (written int) {
	d := h.Desc
	if d == nil || d.InlineN != 0 || d.Frame.Kinds != nil || len(h.Marks) != len(h.Slots) {
		return 0
	}
	f := exitFrame{ctx: ctx, d: d.Frame, enc: d.Frame.Enc, locals: ctx.Locals, stack: ctx.Stack, snap: true}
	// What a value is read from -- a register, a spill slot, a constant --
	// no slot written here holds.
	for i := range h.Slots {
		if h.Marks[i]&abi.RehomePinned != 0 {
			continue
		}
		at, win, num, ok := f.rehomeOf(&h.Slots[i])
		if !ok || f.num(at) == num {
			continue
		}
		if h.Marks[i]&abi.RehomeStored != 0 {
			panic("jit: a poll writes a register the code writes")
		}
		f.write(at, num)
		written++
		if win != nil {
			f.write(win, num)
		}
	}
	return written
}

// rehomeOf is where Rehome writes state slot e, a register of the frame's,
// and its value's word. A register is written where the code keeps it, its
// home if it has one (abi.ExitFrame's RegHomes), and then in the window
// too (win), which Go reads the frame at: the frame is one Go entered, with
// every register (the VM's jitRegRehome). Not ok: an object the code does
// not make, or a BigInt too wide for its word, which an exit makes.
func (f *exitFrame) rehomeOf(e *abi.ExitSlot) (at, win unsafe.Pointer, num uint64, ok bool) {
	at = f.slot(e.Slot)
	if i := e.Slot; int(i) < len(f.d.RegHomes) && f.d.RegHomes[i] >= 0 {
		win = f.dstSlot(i)
	}
	if big, unsigned := e.Value.IsBig(); big {
		var bits uint64
		if e.Value.Kind != abi.ExitI64Spill && e.Value.Kind != abi.ExitU64Spill {
			bits = *f.reg(e.Value.N & 31)
		} else {
			bits = f.spill64(e.Value.N)
		}
		num, ok = f.enc.ShortBigIntValue(bits, unsigned)
		return at, win, num, ok
	}
	num = f.word(e.Value)
	_, _, virtual := abi.IsVirtualWord(num)
	return at, win, num, !virtual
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
		k = uint64(w&^abi.CalleePair) + 1
	} else if w == 0 {
		return nil, uintptr(*abi.HeaderWord(stack, st.Frame, abi.LevelCallCallee))
	}
	return nil, st.Callees[k]
}

// CalledThrough reports whether the native call ctx's code is making calls
// its function through Function.prototype.call (abi.CallState's Through).
func CalledThrough(ctx *abi.Context) bool {
	at := &ctx.CallState
	if *at == 0 {
		at = &ctx.CallLast
	}
	return *at != 0 && (*abi.CallState)(asPointer((*uint64)(unsafe.Pointer(at)))).Through
}

// ConstructedOf is the class that the construction whose state is st, made
// by a level whose operands' first is stack, constructs with, where its
// callee runs another's code -- the class it extends, it having no
// constructor of its own (CalledFunctionOf) -- and 0 for any other call.
func ConstructedOf(st *abi.CallState, stack unsafe.Pointer) uintptr {
	k, ok := calleeOf(st, stack)
	if !ok || st.Callees[k]&abi.CalleePair == 0 {
		return 0
	}
	return st.Callees[st.Callees[k]&^abi.CalleePair]
}

// Constructed is ConstructedOf of the native call ctx's code is making, as
// CalledFunction is CalledFunctionOf.
func Constructed(ctx *abi.Context) uintptr {
	at := &ctx.CallState
	if *at == 0 {
		at = &ctx.CallLast
	}
	if *at == 0 {
		return 0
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
// spill slots, constants, the frame, which nothing has changed since. It
// returns how far past where it goes on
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
			if uint32(*(*uint64)(ctx.Word(a.At))) != 0 {
				n = enc.True
			}
		}
		ctx.GoArgs[i] = abi.GoArg{Num: n}
	}
	return st.Fail
}

// upvalues is the captured bindings' cells of the level whose operands'
// first is stack and whose code's frame layout is f: its header's
// Upvalues (abi.LevelUpvalues).
func upvalues(stack unsafe.Pointer, f *abi.ExitFrame) unsafe.Pointer {
	return *(*unsafe.Pointer)(unsafe.Pointer(abi.HeaderWord(stack, f, abi.LevelUpvalues)))
}
