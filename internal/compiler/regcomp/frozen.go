package regcomp

import (
	"bytes"
	"encoding/binary"
	"math"
	"unsafe"

	"github.com/go-quickjs/go-quickjs/internal/ast"
	"github.com/go-quickjs/go-quickjs/internal/bytecode"
)

// Functions no call has run, frozen: what they are compiled from written as
// bytes, which hold no pointer for the collector to follow, and read back
// (thaw) at the first call.
//
// A program's functions are mostly never called, and until they are each
// keeps its locals, its constants and the record of its scopes, some ten
// objects of pointers. A block holds many functions' in one: a function's
// body, and in its maker's body its head, which is the Function itself, all
// that making a closure of it reads. So a function that is thawed gives the
// functions it makes their Functions, and their bodies stay in the block. A
// name is where it is in the script's text, as nearly every one is a slice
// of it. V8 keeps as much of a function it has only preparsed, in a
// PreparseData, bytes that say how its scopes' variables are allocated.

// frozenBlock is the bytes of some of a script's frozen functions, and the
// few things of theirs that are not bytes.
type frozenBlock struct {
	block bytecode.Block
	b     []byte
	text  string
	// names are the names that are no slice of text, lits the literals of
	// constants (Record.lits), and fns the functions made by a frozen one
	// that are not frozen (freezable).
	names []string
	lits  []ast.Expr
	fns   []*bytecode.Function
	// fields are the fields constructors make (Record.InstanceFields).
	fields [][]ast.Stmt
}

// freezable is the body of f, a function's that freezing gives back whole,
// or nil: of a function whose register code is not compiled and whose text
// can be parsed again, and that holds nothing few functions have and bytes
// do not tell -- a direct eval's scopes, a tagged template's strings, a
// node of the AST (Record.keepsAST) or a debugger's code.
func freezable(f *bytecode.Function) *later {
	if f == nil || f.Reg == nil || f.Reg.HasTyped() || f.EvalScopes != nil || f.Templates != nil || f.Debug != nil ||
		f.TopLevel || f.Anonymous || f.HasDirectEval || f.Script == nil {
		return nil
	}
	b := f.Reg.Body()
	if b == nil || !b.Apart {
		return nil
	}
	x, ok := b.Lazy.(*later)
	if !ok || !x.reparse || x.rec == nil || x.rec.checked != nil || x.rec.Bail {
		return nil
	}
	if r := x.rec.rare; r != nil && (r.forInInits != nil || r.evals != nil || r.templates != nil || r.top != nil || r.debugs != nil || r.unmarked != nil) {
		return nil
	}
	return x
}

// packFlags is flags as bits, the first the lowest.
func packFlags(flags ...bool) uint64 {
	v := uint64(0)
	for i, on := range flags {
		if on {
			v |= 1 << i
		}
	}
	return v
}

// functionFlags are f's facts that are true or false, as a head holds them,
// and setFunctionFlags sets them.
func functionFlags(f *bytecode.Function) uint64 {
	return packFlags(f.Strict, f.Async, f.Generator, f.HasRest, f.HasSimpleParams, f.UsesArguments, f.MappedArguments,
		f.ForwardsArguments, f.ParamsAreLexical, f.CapturesByValue, f.UsesThis, f.UsesNewTarget,
		f.CoerceThis, f.DirectCall, f.ReturnsReceiver, f.HasTailCall, f.IsExprBody, f.IsModule,
		f.AssignsParams, f.MakesArguments, f.SuperForwards, f.ArrowThisValue, f.FrameCallee, f.ReadsMaker,
		f.HasYieldStar, f.NeedsScopes)
}

// setFunctionFlags sets what functionFlags reads, in its order.
func setFunctionFlags(f *bytecode.Function, on uint64) {
	f.Strict, f.Async, f.Generator, f.HasRest = on&(1<<0) != 0, on&(1<<1) != 0, on&(1<<2) != 0, on&(1<<3) != 0
	f.HasSimpleParams, f.UsesArguments, f.MappedArguments, f.ForwardsArguments = on&(1<<4) != 0, on&(1<<5) != 0, on&(1<<6) != 0, on&(1<<7) != 0
	f.ParamsAreLexical, f.CapturesByValue, f.UsesThis, f.UsesNewTarget = on&(1<<8) != 0, on&(1<<9) != 0, on&(1<<10) != 0, on&(1<<11) != 0
	f.CoerceThis, f.DirectCall, f.ReturnsReceiver, f.HasTailCall = on&(1<<12) != 0, on&(1<<13) != 0, on&(1<<14) != 0, on&(1<<15) != 0
	f.IsExprBody, f.IsModule, f.AssignsParams, f.MakesArguments = on&(1<<16) != 0, on&(1<<17) != 0, on&(1<<18) != 0, on&(1<<19) != 0
	f.SuperForwards, f.ArrowThisValue, f.FrameCallee, f.ReadsMaker = on&(1<<20) != 0, on&(1<<21) != 0, on&(1<<22) != 0, on&(1<<23) != 0
	f.HasYieldStar, f.NeedsScopes = on&(1<<24) != 0, on&(1<<25) != 0
}

// upvalueFlags are u's facts that are true or false, upvalueBits of them,
// and setUpvalueFlags sets them.
func upvalueFlags(u *bytecode.UpvalueDesc) uint64 {
	return packFlags(u.FromParent, u.Mutable, u.TDZ, u.FuncSelf, u.ByValue, u.Assigned)
}

// setUpvalueFlags sets what upvalueFlags reads, in its order.
func setUpvalueFlags(u *bytecode.UpvalueDesc, on uint64) {
	u.FromParent, u.Mutable, u.TDZ, u.FuncSelf = on&(1<<0) != 0, on&(1<<1) != 0, on&(1<<2) != 0, on&(1<<3) != 0
	u.ByValue, u.Assigned = on&(1<<4) != 0, on&(1<<5) != 0
}

const upvalueBits = 6

// How a body's constant is written: by its bytecode.ConstKind, or, for a
// function, frozenHead before its head, where it is frozen with its maker,
// or frozenKept before its index in the block's fns.
const (
	frozenHead = 0xff
	frozenKept = 0xfe
)

// freezer writes functions' bodies into a block.
type freezer struct {
	*frozenBlock
	// base is where the text's bytes are, by which a name's place in it is
	// found.
	base uintptr
	n    int
	// wait says that body waits for a function's lock (FreezeNow), rather
	// than leave a function whose lock is held as it is.
	wait bool
}

func newFreezer(text string) *freezer {
	return &freezer{frozenBlock: &frozenBlock{text: text}, base: uintptr(unsafe.Pointer(unsafe.StringData(text)))}
}

// seal is the block z has written, which is written no more, at its size.
func (z *freezer) seal() *bytecode.Block {
	z.b = bytes.Clone(z.b)
	z.block.Thaw = z.frozenBlock.thaw
	z.block.Bytes = int(unsafe.Sizeof(*z.frozenBlock)) + len(z.b) + cap(z.names)*int(unsafe.Sizeof("")) + cap(z.fns)*int(unsafe.Sizeof(z))
	for _, s := range z.names {
		z.block.Bytes += len(s)
	}
	z.block.Kept = z.fns
	return &z.block
}

// thaw is the body at at, f's (bytecode.Block).
func (b *frozenBlock) thaw(f *bytecode.Function, at uint32) *bytecode.Body {
	d := &thawer{frozenBlock: b, in: b.b, p: int(at)}
	return &d.body(f).body
}

func (z *freezer) uint(v uint64) { z.b = binary.AppendUvarint(z.b, v) }
func (z *freezer) int(v int64)   { z.b = binary.AppendVarint(z.b, v) }

// table writes a table's length, or that it is nil, which one of no entries
// is told from (thawer.table).
func (z *freezer) table(n int, none bool) {
	if none {
		z.uint(0)
		return
	}
	z.uint(uint64(n) + 1)
}

// string writes s, a name found in the text by its distance from near.
func (z *freezer) string(s string, near int32) {
	if len(s) == 0 {
		z.uint(0)
		return
	}
	if p := uintptr(unsafe.Pointer(unsafe.StringData(s))); p >= z.base && p-z.base < uintptr(len(z.text)) {
		z.uint(uint64(len(s)) << 1)
		z.int(int64(p-z.base) - int64(near))
		return
	}
	z.uint(uint64(len(s))<<1 | 1)
	z.uint(uint64(len(z.names)))
	z.names = append(z.names, s)
}

// body writes the body of f, x, after those of the functions it makes that
// are frozen with it, and is where it begins, or false where another
// goroutine is running f for the first time. Each function's own part is
// written with its RegLater's lock held, which a first call elsewhere waits
// for, and no longer.
func (z *freezer) body(f *bytecode.Function, x *later) (at uint32, ok bool) {
	consts := x.body.Constants
	var buf [16]uint32
	bodies := buf[:0]
	heads, upvalues := 0, 0
	for i := range consts {
		c, body := &consts[i], uint32(0)
		if y := freezable(c.Fn); y != nil && c.Fn.Script == f.Script && c.Fn.Source == f.Source {
			if at, ok := z.body(c.Fn, y); ok {
				body = at + 1
				heads++
				upvalues += len(c.Fn.Upvalues)
			}
		}
		bodies = append(bodies, body)
	}
	// Two calls, not one of a method chosen above: own, given to a function
	// the compiler does not know, would be made on the heap, and with it
	// what it writes and buf, for each function frozen.
	own := func() {
		at = z.own(f, x, bodies, heads, upvalues)
		x.group = nil
	}
	if z.wait {
		ok = f.Reg.HoldWaiting(&x.body, own)
	} else {
		ok = f.Reg.Hold(&x.body, own)
	}
	return at, ok
}

// own writes f's own part of its body, the functions it makes frozen where
// bodies says, but for those it says none of.
func (z *freezer) own(f *bytecode.Function, x *later, bodies []uint32, heads, upvalues int) uint32 {
	consts := x.body.Constants
	z.n++
	at := uint32(len(z.b))
	z.b = append(z.b, byte(x.opts))
	z.uint(uint64(x.params))
	z.table(len(x.body.Locals), x.body.Locals == nil)
	for i := range x.body.Locals {
		l := &x.body.Locals[i]
		z.b = append(z.b, byte(packFlags(l.Mutable, l.TDZ, l.Captured)))
		z.string(l.Name, f.Start)
	}
	z.table(len(consts), consts == nil)
	z.uint(uint64(heads))
	z.uint(uint64(upvalues))
	for i := range consts {
		c := &consts[i]
		switch {
		case bodies[i] != 0:
			z.b = append(z.b, frozenHead)
			z.head(c.Fn, bodies[i]-1, f.Start)
		case c.Kind == bytecode.ConstFunction:
			z.b = append(z.b, frozenKept)
			z.uint(uint64(len(z.fns)))
			z.fns = append(z.fns, c.Fn)
		default:
			z.b = append(z.b, byte(c.Kind))
			z.uint(math.Float64bits(c.Num))
			z.string(c.Str, f.Start)
			z.string(c.Flags, f.Start)
		}
	}
	z.record(x.rec, f.Start)
	return at
}

// head writes what f, whose body is at body, is but for its body, near the
// start of its maker.
func (z *freezer) head(f *bytecode.Function, body uint32, near int32) {
	z.int(int64(f.Start) - int64(near))
	z.string(f.Text, f.Start)
	z.string(f.Name, f.Start)
	z.string(f.TraceName, f.Start)
	z.b = append(z.b, byte(f.Kind), f.ThisProps)
	z.uint(uint64(f.ParamCount))
	z.uint(uint64(f.Length))
	z.uint(uint64(f.LocalCount))
	z.uint(uint64(f.PropSites))
	z.uint(uint64(len(f.Names)))
	for _, name := range f.Names {
		z.string(name, f.Start)
	}
	z.uint(functionFlags(f))
	z.uint(uint64(body))
	z.uint(uint64(len(f.Upvalues)))
	for i := range f.Upvalues {
		u := &f.Upvalues[i]
		z.uint(uint64(u.WithDepth)<<upvalueBits | upvalueFlags(u))
		z.uint(uint64(u.Index))
		z.string(u.Name, f.Start)
	}
}

func (z *freezer) slot(s *identSlot, near int32) {
	z.int(int64(s.at) - int64(near))
	z.uint(uint64(s.read.index())<<6 | uint64(s.read>>slotKindSh))
	z.uint(uint64(s.write.index())<<6 | uint64(s.write>>slotKindSh))
}

func (z *freezer) key(k identKey, near int32) {
	z.int(int64(k.start) - int64(near))
	z.uint(uint64(k.num))
	z.uint(uint64(k.name))
}

func (z *freezer) noted(n notedIdent, near int32) {
	z.key(n.key, near)
	z.uint(uint64(n.num))
	z.string(n.name, near)
}

func (z *freezer) uints(s []uint32) {
	z.uint(uint64(len(s)))
	for _, v := range s {
		z.uint(uint64(v))
	}
}

func (z *freezer) ints(s []int32) {
	z.uint(uint64(len(s)))
	for _, v := range s {
		z.int(int64(v))
	}
}

// The parts of a record it may lack, by the bits that say it has them.
const (
	hasMore = 1 << iota
	hasLits
	hasFuncs
	hasReused
	hasThisRef
	hasRare
	hasBodyScope
	hasParamCopies
	hasSelf
	hasArguments
	hasAppends
	hasFreezes
	hasCatches
	hasHeads
	hasTails
	hasWiths
	hasClasses
	hasPrivates
	hasInstanceInit
	hasInstanceFields
)

// freezeMap writes m, its keys by their distance from near.
func freezeMap[V any](z *freezer, m map[int32]V, near int32, value func(V)) {
	z.uint(uint64(len(m)))
	for k, v := range m {
		z.int(int64(k) - int64(near))
		value(v)
	}
}

func (z *freezer) record(r *Record, near int32) {
	x := r.rare
	has := uint64(0)
	bit := func(b uint64, on bool) {
		if on {
			has |= b
		}
	}
	bit(hasMore, r.more != nil)
	bit(hasLits, r.lits != nil)
	bit(hasFuncs, r.Funcs != nil)
	bit(hasReused, r.Reused != nil)
	bit(hasThisRef, r.ThisRef)
	if x != nil {
		has |= hasRare
		bit(hasBodyScope, x.bodyScope)
		bit(hasParamCopies, x.paramCopies != nil)
		bit(hasSelf, x.self != nil)
		bit(hasArguments, x.arguments != nil)
		bit(hasAppends, x.appends != nil)
		bit(hasFreezes, x.freezes != nil)
		bit(hasCatches, x.catches != nil)
		bit(hasHeads, x.heads != nil)
		bit(hasTails, x.tails != nil)
		bit(hasWiths, x.withs != nil)
		bit(hasClasses, x.classes != nil)
		bit(hasPrivates, x.privates != nil)
		bit(hasInstanceInit, x.instanceInit != 0)
		bit(hasInstanceFields, x.instanceFields != nil)
	}
	z.uint(has)
	z.int(int64(r.Completion))
	z.uint(uint64(uint32(r.tail)))
	z.uint(uint64(uint32(r.arrowParams)))
	z.uint(uint64(len(r.slots)))
	at := near
	for i := range r.slots {
		z.slot(&r.slots[i], at)
		at = r.slots[i].at
	}
	if r.more != nil {
		z.uint(uint64(len(r.more)))
		for k, s := range r.more {
			z.key(k, near)
			z.slot(s, near)
		}
	}
	if r.lits != nil {
		z.uint(uint64(len(r.lits)))
		for k, l := range r.lits {
			z.key(k, near)
			z.uint(uint64(len(z.lits)))
			z.lits = append(z.lits, l)
		}
	}
	truth := func(on bool) { z.uint(packFlags(on)) }
	index := func(v uint32) { z.uint(uint64(v)) }
	if r.Funcs != nil {
		freezeMap(z, r.Funcs, near, index)
	}
	if r.Reused != nil {
		freezeMap(z, r.Reused, near, truth)
	}
	if x == nil {
		return
	}
	if x.paramCopies != nil {
		z.uint(uint64(len(x.paramCopies)))
		for _, c := range x.paramCopies {
			z.uint(uint64(c[0]))
			z.uint(uint64(c[1]))
		}
	}
	if x.self != nil {
		z.uints(x.self)
	}
	if n := x.arguments; n != nil {
		z.uint(uint64(len(n.aliases)))
		for _, a := range n.aliases {
			z.noted(a[0], near)
			z.noted(a[1], near)
		}
		z.uint(uint64(len(n.reads)))
		for _, id := range n.reads {
			z.noted(id, near)
		}
	}
	if x.appends != nil {
		freezeMap(z, x.appends, near, func(s appendSide) { z.uint(uint64(s)) })
	}
	if x.freezes != nil {
		z.uint(uint64(len(x.freezes)))
		for k, on := range x.freezes {
			z.key(k, near)
			truth(on)
		}
	}
	if x.catches != nil {
		freezeMap(z, x.catches, near, index)
	}
	if x.heads != nil {
		freezeMap(z, x.heads, near, z.uints)
	}
	if x.tails != nil {
		freezeMap(z, x.tails, near, truth)
	}
	if x.withs != nil {
		z.uint(uint64(len(x.withs)))
		for k, w := range x.withs {
			z.key(k, near)
			z.uint(uint64(w.probe.Op))
			z.uint(uint64(w.probe.Limit))
			z.uint(uint64(w.num))
		}
	}
	if x.classes != nil {
		freezeMap(z, x.classes, near, func(c *ClassRec) {
			z.int(int64(c.Self))
			z.int(int64(c.Install))
			z.int(int64(c.Ctor))
			z.int(int64(c.Init))
			var late uint64
			if c.LateSelf {
				late |= 1
			}
			if c.LateParent {
				late |= 2
			}
			z.uint(late)
			z.int(int64(c.InitSlot))
			z.uint(uint64(len(c.Privates)))
			for _, p := range c.Privates {
				z.uint(uint64(p.Slot))
				z.string(p.Name, near)
			}
			z.ints(c.Keys)
			z.ints(c.Members)
			z.uint(uint64(len(c.Statics)))
			for _, s := range c.Statics {
				z.uint(uint64(s.Const))
				z.int(int64(s.Field))
			}
		})
	}
	if x.privates != nil {
		freezeMap(z, x.privates, near, func(r Res) {
			z.uint(uint64(r.Index)<<8 | uint64(r.Kind))
		})
	}
	if x.instanceInit != 0 {
		index(x.instanceInit)
	}
	if x.instanceFields != nil {
		z.uint(uint64(len(z.fields)))
		z.fields = append(z.fields, x.instanceFields)
	}
}

// thawer reads a block from p on. in is the block's bytes, a load nearer.
type thawer struct {
	*frozenBlock
	in []byte
	p  int
}

func (d *thawer) byte() byte {
	c := d.in[d.p]
	d.p++
	return c
}

func (d *thawer) uint() uint64 {
	v, p := uvarint(d.in, d.p)
	d.p = p
	return v
}

// uvarint is the uint of b at p, and where the next begins.
func uvarint(b []byte, p int) (uint64, int) {
	c := b[p]
	p++
	v := uint64(c)
	if c < 0x80 {
		return v, p
	}
	v &= 0x7f
	for s := uint(7); ; s += 7 {
		c := b[p]
		p++
		v |= uint64(c&0x7f) << s
		if c < 0x80 {
			return v, p
		}
	}
}

func (d *thawer) int() int64 {
	u := d.uint()
	return int64(u>>1) ^ -int64(u&1)
}

// table is a table's length, and whether there is one (freezer.table).
func (d *thawer) table() (n uint64, some bool) {
	n = d.uint()
	if n == 0 {
		return 0, false
	}
	return n - 1, true
}

func (d *thawer) near(at int32) int32 { return int32(int64(at) + d.int()) }

func (d *thawer) string(near int32) string {
	n := d.uint()
	if n == 0 {
		return ""
	}
	if n&1 != 0 {
		return d.names[d.uint()]
	}
	at := int64(near) + d.int()
	return d.text[at : at+int64(n>>1)]
}

// thawed is a function read from its head and its register code's RegLater,
// which finds its body in the block.
type thawed struct {
	fn    bytecode.Function
	later bytecode.RegLater
}

// body reads the body d is at, f's.
func (d *thawer) body(f *bytecode.Function) *later {
	x := &later{opts: reparseOpts(d.byte()), reparse: true, params: int32(d.uint())}
	x.body.Lazy, x.body.Apart = x, true
	if n, some := d.table(); some {
		x.body.Locals = make([]bytecode.LocalDesc, n)
		for i := range x.body.Locals {
			l := &x.body.Locals[i]
			on := d.byte()
			l.Mutable, l.TDZ, l.Captured = on&1 != 0, on&2 != 0, on&4 != 0
			l.Name = d.string(f.Start)
		}
	}
	n, some := d.table()
	heads, upvalues := d.uint(), d.uint()
	if some {
		consts := make([]bytecode.Constant, n)
		made := make([]thawed, heads)
		ups := make([]bytecode.UpvalueDesc, upvalues)
		for i := range consts {
			c := &consts[i]
			switch k := d.byte(); k {
			case frozenHead:
				m := &made[0]
				made = made[1:]
				at := d.head(&m.fn, f, ups)
				ups = ups[len(m.fn.Upvalues):]
				m.later.SetFrozen(&d.block, at)
				m.fn.Reg = &m.later
				c.Kind, c.Fn = bytecode.ConstFunction, &m.fn
			case frozenKept:
				c.Kind, c.Fn = bytecode.ConstFunction, d.fns[d.uint()]
			default:
				c.Kind, c.Num = bytecode.ConstKind(k), math.Float64frombits(d.uint())
				c.Str, c.Flags = d.string(f.Start), d.string(f.Start)
			}
		}
		x.body.Constants = consts
	}
	x.rec = d.record(f.Start)
	return x
}

// head reads into f, a function maker makes, what it is but for its body,
// its upvalues at the start of ups, and is where its body is.
func (d *thawer) head(f, maker *bytecode.Function, ups []bytecode.UpvalueDesc) uint32 {
	f.Script, f.Source = maker.Script, maker.Source
	f.Start = d.near(maker.Start)
	f.Text = d.string(f.Start)
	f.Name = d.string(f.Start)
	f.TraceName = d.string(f.Start)
	f.Kind, f.ThisProps = bytecode.FuncKind(d.byte()), d.byte()
	f.ParamCount, f.Length, f.LocalCount, f.PropSites = int(d.uint()), int(d.uint()), int(d.uint()), uint32(d.uint())
	if n := d.uint(); n > 0 {
		f.Names = make([]string, n)
		for i := range f.Names {
			f.Names[i] = d.string(f.Start)
		}
	}
	setFunctionFlags(f, d.uint())
	at := uint32(d.uint())
	n := int(d.uint())
	if n == 0 {
		return at
	}
	f.Upvalues = ups[:n:n]
	for i := range f.Upvalues {
		u := &f.Upvalues[i]
		v := d.uint()
		setUpvalueFlags(u, v)
		u.WithDepth = int(v >> upvalueBits)
		u.Index = uint32(d.uint())
		u.Name = d.string(f.Start)
	}
	return at
}

// slots reads slots, most of what a body has, each near the one before it,
// the first near near.
func (d *thawer) slots(slots []identSlot, near int32) {
	in, p := d.in, d.p
	at := int64(near)
	for i := range slots {
		var u, r, w uint64
		u, p = uvarint(in, p)
		r, p = uvarint(in, p)
		w, p = uvarint(in, p)
		at += int64(u>>1) ^ -int64(u&1)
		slots[i] = identSlot{
			at:    int32(at),
			read:  slotRes(r&0x3f<<slotKindSh | r>>6),
			write: slotRes(w&0x3f<<slotKindSh | w>>6),
		}
	}
	d.p = p
}

func (d *thawer) key(near int32) identKey {
	return identKey{start: d.near(near), num: uint32(d.uint()), name: uint32(d.uint())}
}

func (d *thawer) noted(near int32) notedIdent {
	return notedIdent{key: d.key(near), num: uint32(d.uint()), name: d.string(near)}
}

func (d *thawer) uints() []uint32 {
	s := make([]uint32, d.uint())
	for i := range s {
		s[i] = uint32(d.uint())
	}
	return s
}

func (d *thawer) ints() []int32 {
	s := make([]int32, d.uint())
	for i := range s {
		s[i] = int32(d.int())
	}
	return s
}

func thawMap[V any](d *thawer, near int32, value func() V) map[int32]V {
	n := int(d.uint())
	m := make(map[int32]V, n)
	for range n {
		k := d.near(near)
		m[k] = value()
	}
	return m
}

func (d *thawer) record(near int32) *Record {
	has := d.uint()
	completion, tail, arrow, slots := int32(d.int()), int32(d.uint()), int32(d.uint()), d.uint()
	r := newRecord(uint32(slots))
	r.Completion, r.tail, r.arrowParams, r.ThisRef = completion, tail, arrow, has&hasThisRef != 0
	d.slots(r.slots, near)
	if has&hasMore != 0 {
		more := make([]identSlot, d.uint())
		r.more = make(map[identKey]*identSlot, len(more))
		for i := range more {
			k := d.key(near)
			d.slots(more[i:i+1], near)
			r.more[k] = &more[i]
		}
	}
	if has&hasLits != 0 {
		n := int(d.uint())
		r.lits = make(map[identKey]ast.Expr, n)
		for range n {
			k := d.key(near)
			r.lits[k] = d.lits[d.uint()]
		}
	}
	truth := func() bool { return d.uint() != 0 }
	index := func() uint32 { return uint32(d.uint()) }
	if has&hasFuncs != 0 {
		r.Funcs = thawMap(d, near, index)
	}
	if has&hasReused != 0 {
		r.Reused = thawMap(d, near, truth)
	}
	if has&hasRare == 0 {
		return r
	}
	x := &recordRare{bodyScope: has&hasBodyScope != 0}
	r.rare = x
	if has&hasParamCopies != 0 {
		x.paramCopies = make([][2]uint32, d.uint())
		for i := range x.paramCopies {
			x.paramCopies[i] = [2]uint32{index(), index()}
		}
	}
	if has&hasSelf != 0 {
		x.self = d.uints()
	}
	if has&hasArguments != 0 {
		x.arguments = &argumentsNotes{}
		for range d.uint() {
			x.arguments.aliases = append(x.arguments.aliases, [2]notedIdent{d.noted(near), d.noted(near)})
		}
		for range d.uint() {
			x.arguments.reads = append(x.arguments.reads, d.noted(near))
		}
	}
	if has&hasAppends != 0 {
		x.appends = thawMap(d, near, func() appendSide { return appendSide(d.uint()) })
	}
	if has&hasFreezes != 0 {
		n := int(d.uint())
		x.freezes = make(map[identKey]bool, n)
		for range n {
			k := d.key(near)
			x.freezes[k] = truth()
		}
	}
	if has&hasCatches != 0 {
		x.catches = thawMap(d, near, index)
	}
	if has&hasHeads != 0 {
		x.heads = thawMap(d, near, d.uints)
	}
	if has&hasTails != 0 {
		x.tails = thawMap(d, near, truth)
	}
	if has&hasWiths != 0 {
		n := int(d.uint())
		x.withs = make(map[identKey]withNote, n)
		for range n {
			k := d.key(near)
			x.withs[k] = withNote{probe: WithProbe{Op: bytecode.Op(d.uint()), Limit: uint16(d.uint())}, num: index()}
		}
	}
	if has&hasClasses != 0 {
		x.classes = thawMap(d, near, func() *ClassRec {
			c := &ClassRec{Self: int32(d.int()), Install: int32(d.int()), Ctor: int32(d.int()), Init: int32(d.int())}
			late := d.uint()
			c.LateSelf, c.LateParent = late&1 != 0, late&2 != 0
			c.InitSlot = int32(d.int())
			for range d.uint() {
				c.Privates = append(c.Privates, ClassPrivate{Slot: index(), Name: d.string(near)})
			}
			c.Keys, c.Members = d.ints(), d.ints()
			for range d.uint() {
				c.Statics = append(c.Statics, ClassStatic{Const: index(), Field: int32(d.int())})
			}
			return c
		})
	}
	if has&hasPrivates != 0 {
		x.privates = thawMap(d, near, func() Res {
			v := d.uint()
			return Res{Kind: ResKind(v), Index: uint32(v >> 8)}
		})
	}
	if has&hasInstanceInit != 0 {
		x.instanceInit = index()
	}
	if has&hasInstanceFields != 0 {
		x.instanceFields = d.fields[d.uint()]
	}
	return r
}
