package ssa

import "github.com/go-quickjs/go-quickjs/internal/jit/ir"

// accessor is the accessor the property read or write at pc of the frame
// being translated calls (AccessorFeedback), if any. The plan asks it of
// each instruction more than once, and each answer is a search of the VM's
// caches, so the frame keeps its answers.
func (b *builder) accessor(pc int) (*AccessorSite, bool) {
	in := b.p.Code[pc]
	if in.Op == ir.ArrayRead {
		return b.keyedAccessor(pc)
	}
	if in.Op != ir.PropertyRead && in.Op != ir.PropertyWrite && in.Op != ir.ReferenceRead || in.Define || b.fb == nil {
		return nil, false
	}
	if in.Op == ir.ReferenceRead && in.Dest != in.Left.Slot && b.p.Origin == nil {
		// A slot program's method read, which keeps its receiver below the
		// value (get_prop_this): an accessor is a read's that replaces it.
		// Register code's reads, a plain one whose value no number
		// operation takes among them (compile's selectNumericProperties),
		// write their own register, the receiver's left as it is.
		return nil, false
	}
	fr := b.cur
	if fr.asked == nil {
		fr.asked = b.f.bytes(len(b.p.Code))
	}
	switch fr.asked[pc] {
	case 1:
		return nil, false
	case 2:
		return fr.accessors[pc], true
	}
	fr.asked[pc] = 1
	var a *AccessorSite
	if af := b.accessorFB(); af != nil && !(in.Private && b.fb.Generic(pc)) {
		if s, ok := af.Accessor(pc); ok && s.Function != 0 && s.Property.Shape != 0 &&
			s.Setter == (in.Op == ir.PropertyWrite) && !(!s.Setter && b.megamorphicByGo(pc)) {
			if _, str := b.stringPropertyAt(pc); !str {
				a = b.f.accessorSite(s)
			}
		}
	}
	if a == nil {
		return nil, false
	}
	if fr.accessors == nil {
		fr.accessors = map[int]*AccessorSite{}
	}
	fr.accessors[pc], fr.asked[pc] = a, 2
	return a, true
}

// keyedAccessor is the accessor an element read by a key at pc calls
// (AccessorFeedback's answer at it): the getter of the one key its site
// met, a named read's of that key's atom, made behind a test of the key.
// The read is the root frame's, whose block it splits on the key
// (keyedAccessorOp), and the VM's table of key strings the code's to read,
// as for a keyed store (keyedStore).
func (b *builder) keyedAccessor(pc int) (*AccessorSite, bool) {
	in := b.p.Code[pc]
	if in.Op != ir.ArrayRead || !in.Reference || b.fb == nil || b.cur != b.root || b.f.KeyAtoms == 0 {
		return nil, false
	}
	fr := b.cur
	if fr.asked == nil {
		fr.asked = b.f.bytes(len(b.p.Code))
	}
	switch fr.asked[pc] {
	case 1:
		return nil, false
	case 2:
		return fr.accessors[pc], true
	}
	fr.asked[pc] = 1
	af := b.accessorFB()
	if af == nil {
		return nil, false
	}
	s, ok := af.Accessor(pc)
	if !ok || s.Function == 0 || s.Property.Shape == 0 || s.Setter {
		return nil, false
	}
	// Called, not inlined: its block is made as a call's (keyedAccessorOp).
	s.Inline = nil
	a := b.f.accessorSite(s)
	if fr.accessors == nil {
		fr.accessors = map[int]*AccessorSite{}
	}
	fr.accessors[pc], fr.asked[pc] = a, 2
	return a, true
}

// keyedAccessorOp is the read of a's getter at pc, an element read by a
// key, where the key is a string naming a's key (OpKeyIs, its first test
// having Go fill the VM's table where it has no entry for the string), as
// a named read's accessor site makes it (accessorOp); and the block the
// instruction's read by any other key goes on in, as it would have. The
// instructions after go on where both meet.
func (b *builder) keyedAccessorOp(blk *Block, pc int, in ir.Instruction, a *AccessorSite, state func() *FrameState) *Block {
	f := b.f
	key := b.read(in.Right.Slot, blk)
	if in.Right.Slot < 0 {
		key = f.newValue(blk, OpConst, Tagged)
		key.Const = in.Right.Literal
	}
	is := f.newValue(blk, OpKeyIs, Bool, key)
	is.Const, is.Index = ir.Value{Bits: uint64(a.Property.Key)}, KeyIsFill
	yes, no, _ := b.split(blk, is, true)
	operand := func(o ir.Operand) *Value {
		if o.Slot < 0 {
			v := f.newValue(yes, OpConst, Tagged)
			v.Const = o.Literal
			return v
		}
		return b.read(o.Slot, yes)
	}
	b.readCalled(pc)
	b.accessorOp(yes, pc, in, a, operand, state)
	return no
}

// megamorphicByGo reports whether the read at pc is a megamorphic site's
// whose misses Go reads from native code, on a branch of the read's own
// (build's split, GoCall): a getter its receivers' prototypes have is
// then Go's too, called there as the interpreter calls it, as V8's
// megamorphic loads call the runtime for an accessor they meet. Compiled
// for the one getter, the read had checked its receivers against the
// shapes the getter was found for, and every other receiver -- most, at
// a megamorphic site -- had left native code there.
func (b *builder) megamorphicByGo(pc int) bool {
	in := b.p.Code[pc]
	if in.Op != ir.PropertyRead && in.Op != ir.ReferenceRead || in.Private || b.cur != b.root || !b.goCalls() || b.originGoesOn(pc) {
		return false
	}
	site, ok := b.propertyAt(pc)
	return ok && site.Megamorphic
}

// accessorCalls are the calls an accessor's read or write makes where it
// is not inlined: its getter or setter natively (AccessorSite's Call), or
// the read or write by Go, called from native code, where the code may
// call Go -- what Go then finds it does, whatever the receiver; or, of a
// getter that is a leaf, the leaf's call.
func (b *builder) accessorCalls(a *AccessorSite) []*CallSite {
	kind := AccessorGet
	if a.Setter {
		kind = AccessorSet
	}
	if len(a.Calls) != 0 && b.goCalls() {
		out := make([]*CallSite, 0, len(a.Calls))
		for _, c := range a.Calls {
			c.Accessor, c.Key, c.Method, c.Argc, c.FromPair = kind, a.Property.Key, true, b2i(a.Setter), true
			out = append(out, b.f.callSite(c))
		}
		return out
	}
	if a.Call != nil {
		c := *a.Call
		c.Accessor, c.Key, c.Method, c.Argc = kind, a.Property.Key, true, b2i(a.Setter)
		return b.f.oneSite(c)
	}
	if !b.goCalls() {
		return nil
	}
	if a.Leaf {
		_, writes := b.leafKind(a.Function)
		return b.f.oneSite(CallSite{Go: GoLeaf, Method: true, ThisSlot: -1, Leaf: a.Function, LeafWrites: writes})
	}
	return b.f.oneSite(CallSite{Go: GoCall, Accessor: kind, Key: a.Property.Key, Argc: b2i(a.Setter), ThisSlot: -1})
}

// accessorOp is a property read or write whose site found an accessor
// (AccessorSite): the receiver checked, as a read of a property its cache
// found on a prototype checks it, and the accessor there checked to be the
// one compiled for -- or, of a site that met several, its function read
// for the call to check (OpAccessorFn); then the getter or setter inlined, or called -- or,
// where Go makes the read or write, nothing checked. A call's result is a
// read's; a setter's is dropped. A private member's key is checked first.
func (b *builder) accessorOp(blk *Block, pc int, in ir.Instruction, a *AccessorSite, operand func(ir.Operand) *Value,
	state func() *FrameState) {
	f := b.f
	var calls []*CallSite
	if b.cur == b.root {
		calls = b.callsAt(pc)
	}
	fr := b.inlinedAt(blk, pc)
	recv := operand(in.Left)
	var value *Value
	if a.Setter {
		value = operand(in.Right)
	}
	result := func(call *Value) {
		cell := f.newValue(blk, OpCallCell, Source, call)
		r := f.newValue(blk, OpKept, Tagged, cell, call)
		r.Shadow = cell
		if !a.Setter {
			b.assign(in.Dest, blk, r)
		}
		// The callee may have assigned a captured binding (ir.Host's
		// calls).
		if b.hasCells() {
			b.reloadAfterCall(blk)
		}
	}
	// On the stack: guardOf copies its operands, as newValue does.
	var argv [2]*Value
	args := append(argv[:0], recv)
	if value != nil {
		args = append(args, value)
	}
	if fr == nil && len(calls) == 1 && calls[0].Go == GoCall {
		// Go reads or writes it as the interpreter would.
		call := b.guardOf(blk, state, OpCall, Tagged, ir.HostExit, args...)
		f.cache(call).Calls, call.Index = calls, b.callKeepAt(pc)
		result(call)
		return
	}
	if fr == nil && len(calls) == 0 {
		blk.ExitKind = ir.HostExit
		blk.State = state()
		blk.State.addUse()
		return
	}
	site := a.Property
	if in.Private {
		// The key the class's evaluation minted, the one the site's
		// shapes have, as for a private field's read.
		k := b.guardOf(blk, state, OpSameSymbol, None, ir.HostExit, operand(in.Third))
		k.Const = ir.Value{Bits: uint64(site.Private)}
	}
	object := b.guardOf(blk, state, OpObjectOf, Ptr, ir.HostExit, recv)
	var holders *HolderChain
	if site.Holders[0].Object != 0 {
		holders = b.f.holderChain(HolderChain{Holders: site.Holders, More: site.More})
	}
	cell := b.guardOf(blk, state, OpPropCell, Source, ir.HostExit, object)
	cell.Const, cell.Index, cell.Key = ir.Value{Bits: uint64(site.Shape)}, int(site.Index), site.Key
	f.setProperty(cell, holders, site.Cases, nil, nil)
	if len(calls) != 0 && calls[0].FromPair {
		fn := f.newValue(blk, OpAccessorFn, None, cell)
		fn.Index = b2i(a.Setter)
	} else {
		is := b.guardOf(blk, state, OpAccessorIs, None, ir.HostExit, cell)
		is.Const, is.Index = ir.Value{Bits: uint64(a.Function)}, b2i(a.Setter)
	}
	if fr != nil {
		b.accessorInline(blk, fr, recv, value, state)
		return
	}
	if len(calls) == 1 && calls[0].Go == GoLeaf {
		// Its operands as a leaf's are, a function's place first, which
		// nothing reads: the call's description has the function.
		args = append(args, recv)
	}
	call := b.guardOf(blk, state, OpCall, Tagged, ir.HostExit, args...)
	f.cache(call).Calls, call.Index = calls, b.callKeepAt(pc)
	result(call)
}

// accessorInline gives an inlined getter's or setter's start its slots,
// once its accessor is checked: the value, a setter's argument, past
// which undefined, the receiver, and undefined in every other.
func (b *builder) accessorInline(blk *Block, fr *frame, recv, value *Value, state func() *FrameState) {
	site := fr.site
	// Room past the operands for the callee's frame, as for a call's
	// (inlineCall).
	room := b.guardOf(blk, state, OpFrameRoom, None, ir.HostExit)
	room.Index = fr.end() - b.root.p.Locals
	room.Const = ir.Value{Bits: uint64(fr.depth)}
	fr.call = state()
	undefined := b.f.newValue(blk, OpConst, Tagged)
	undefined.Const = ir.Value{Kind: ir.Undefined}
	fr.init = b.f.refsOf(fr.p.Locals + fr.p.StackSize)
	for s := range fr.init {
		fr.init[s] = undefined
	}
	fr.args = nil
	if value != nil {
		fr.args = b.f.refsOf(1)
		fr.args[0] = value
	}
	if site.Window {
		// A register callee's window (InlineSite's Window): its function,
		// from its cell, the receiver, a setter's value.
		cell := b.f.newValue(blk, OpConstCell, Source)
		cell.Const = ir.Value{Bits: uint64(site.FunctionCell)}
		fn := b.f.newValue(blk, OpLoadCell, Tagged, cell)
		fn.Shadow = cell
		fr.init[0], fr.init[1] = fn, recv
		if value != nil && site.Params > 2 {
			fr.init[2] = value
		}
		return
	}
	for i := 0; i < site.Params && i < len(fr.args); i++ {
		fr.init[i] = fr.args[i]
	}
	if site.ThisSlot >= 0 {
		fr.init[site.ThisSlot] = recv
	}
}

// inlineAccessors inlines in fr, an inlined callee, the getters and
// setters its reads and writes call where they may be (AccessorSite): one
// that is not stays a read or write Go makes, at an exit.
func (b *builder) inlineAccessors(fr *frame, total *inlineBudget) {
	cur := b.cur
	b.enter(fr)
	defer b.enter(cur)
	for pc, in := range fr.p.Code {
		if in.Op != ir.PropertyRead && in.Op != ir.PropertyWrite && in.Op != ir.ReferenceRead || !reachable(fr.p, pc) || fr.inlined[pc] != nil {
			continue
		}
		if a, ok := b.accessor(pc); !ok || a.Inline == nil {
			continue
		}
		if child, ok := b.inlineAt(pc, total); ok {
			if fr.inlined == nil {
				fr.inlined = map[int]*frame{}
			}
			fr.inlined[pc] = child
		}
	}
}

// b2i is 1 for true, 0 for false.
func b2i(b bool) int {
	if b {
		return 1
	}
	return 0
}

// guardOf is the guard of op on args a translation makes (translate's
// guard), as a method: called through a function value its operands were
// a slice made on the heap at every guard.
func (b *builder) guardOf(blk *Block, state func() *FrameState, op Op, t Type, kind ir.ExitKind, args ...*Value) *Value {
	if b.cur != b.root {
		// Inside an inlined callee Go does the operation, in the callee's
		// frame, and native code goes on where it can.
		kind = ir.HostExit
	}
	v := b.f.newValue(blk, op, t, args...)
	v.Aux = int(kind)
	v.State = state()
	v.State.addUse()
	return v
}

// accessorSite is s where the build keeps its sites: in the workspace,
// if the Func has one.
func (f *Func) accessorSite(s AccessorSite) *AccessorSite {
	var p *AccessorSite
	if f.ws != nil {
		p = &f.ws.accessors.Make(1)[0]
	} else {
		p = new(AccessorSite)
	}
	*p = s
	return p
}
