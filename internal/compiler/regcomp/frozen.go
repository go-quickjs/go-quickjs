package regcomp

import (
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
	b    []byte
	text string
	// names are the names that are no slice of text, lits the literals of
	// constants (Record.lits), and fns the functions made by a frozen one
	// that are not frozen (freezable).
	names []string
	lits  []ast.Expr
	fns   []*bytecode.Function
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
	if !ok || !x.reparse || x.rec == nil || x.rec.checked != nil || x.rec.Bail || x.rec.quiet != 0 {
		return nil
	}
	if r := x.rec.rare; r != nil && (r.forInInits != nil || r.evals != nil || r.templates != nil || r.top != nil || r.debugs != nil || r.unmarked != nil) {
		return nil
	}
	return x
}

// flagsOf are f's facts that are true or false, in the order a head holds
// them.
func flagsOf(f *bytecode.Function) [25]*bool {
	return [...]*bool{&f.Strict, &f.Async, &f.Generator, &f.HasRest, &f.HasSimpleParams, &f.UsesArguments, &f.MappedArguments,
		&f.ForwardsArguments, &f.ParamsAreLexical, &f.CapturesByValue, &f.UsesThis, &f.UsesNewTarget, &f.CoerceThis, &f.DirectCall,
		&f.ReturnsReceiver, &f.HasTailCall, &f.IsExprBody, &f.IsModule, &f.AssignsParams, &f.MakesArguments, &f.SuperForwards,
		&f.ArrowThisValue, &f.FrameCallee, &f.ReadsMaker, &f.HasYieldStar}
}

// upvalueFlags are u's facts that are true or false.
func upvalueFlags(u *bytecode.UpvalueDesc) [6]*bool {
	return [...]*bool{&u.FromParent, &u.Mutable, &u.TDZ, &u.FuncSelf, &u.ByValue, &u.Assigned}
}

func packFlags(flags []*bool) uint64 {
	v := uint64(0)
	for i, on := range flags {
		if *on {
			v |= 1 << i
		}
	}
	return v
}

func unpackFlags(flags []*bool, v uint64) {
	for i, on := range flags {
		*on = v>>i&1 != 0
	}
}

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
}

func newFreezer(text string) *freezer {
	return &freezer{frozenBlock: &frozenBlock{text: text}, base: uintptr(unsafe.Pointer(unsafe.StringData(text)))}
}

func (z *freezer) uint(v uint64) { z.b = binary.AppendUvarint(z.b, v) }
func (z *freezer) int(v int64)   { z.b = binary.AppendVarint(z.b, v) }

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
// are frozen with it, and is where it begins.
func (z *freezer) body(f *bytecode.Function, x *later) uint32 {
	z.n++
	consts := x.body.Constants
	var buf [16]uint32
	bodies := buf[:0]
	heads, upvalues := 0, 0
	for i := range consts {
		c := &consts[i]
		if y := freezable(c.Fn); y != nil && c.Fn.Script == f.Script && c.Fn.Source == f.Source {
			bodies = append(bodies, z.body(c.Fn, y)+1)
			heads++
			upvalues += len(c.Fn.Upvalues)
			continue
		}
		bodies = append(bodies, 0)
	}
	at := uint32(len(z.b))
	z.uint(uint64(len(x.body.Locals)))
	for i := range x.body.Locals {
		l := &x.body.Locals[i]
		z.b = append(z.b, byte(packFlags([]*bool{&l.Mutable, &l.TDZ, &l.Captured})))
		z.string(l.Name, f.Start)
	}
	z.uint(uint64(len(consts)))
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
	x := f.Reg.Body().Lazy.(*later)
	z.int(int64(f.Start) - int64(near))
	z.string(f.Text, f.Start)
	z.string(f.Name, f.Start)
	z.string(f.TraceName, f.Start)
	z.b = append(z.b, byte(f.Kind), f.ThisProps, byte(x.opts))
	z.uint(uint64(f.ParamCount))
	z.uint(uint64(f.Length))
	z.uint(uint64(f.LocalCount))
	z.uint(uint64(f.PropSites))
	z.uint(uint64(len(f.Names)))
	for _, name := range f.Names {
		z.string(name, f.Start)
	}
	flags := flagsOf(f)
	z.uint(packFlags(flags[:]))
	z.uint(uint64(body))
	z.uint(uint64(len(f.Upvalues)))
	for i := range f.Upvalues {
		u := &f.Upvalues[i]
		flags := upvalueFlags(u)
		z.uint(uint64(u.WithDepth)<<len(flags) | packFlags(flags[:]))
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
	hasFinallies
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
		bit(hasFinallies, x.finallies != nil)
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
	truth := func(on bool) { z.uint(packFlags([]*bool{&on})) }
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
	if x.finallies != nil {
		freezeMap(z, x.finallies, near, truth)
	}
}

// thawer reads a block from p on.
type thawer struct {
	*frozenBlock
	p int
}

func (d *thawer) byte() byte {
	c := d.b[d.p]
	d.p++
	return c
}

func (d *thawer) uint() uint64 {
	if c := d.b[d.p]; c < 0x80 {
		d.p++
		return uint64(c)
	}
	return d.longUint()
}

func (d *thawer) longUint() uint64 {
	v, n := binary.Uvarint(d.b[d.p:])
	d.p += n
	return v
}

func (d *thawer) int() int64 {
	u := d.uint()
	return int64(u>>1) ^ -int64(u&1)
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

// body reads the body at at, f's. frozen makes the RegLater of a function it
// makes, whose body is at its argument.
func (d *thawer) body(f *bytecode.Function, opts reparseOpts, frozen func(l *bytecode.RegLater, at uint32, opts reparseOpts)) *later {
	x := &later{opts: opts, reparse: true}
	x.body.Lazy, x.body.Apart = x, true
	if n := d.uint(); n > 0 {
		x.body.Locals = make([]bytecode.LocalDesc, n)
		for i := range x.body.Locals {
			l := &x.body.Locals[i]
			unpackFlags([]*bool{&l.Mutable, &l.TDZ, &l.Captured}, uint64(d.byte()))
			l.Name = d.string(f.Start)
		}
	}
	n, heads, upvalues := d.uint(), d.uint(), d.uint()
	if n > 0 {
		consts := make([]bytecode.Constant, n)
		made := make([]thawed, heads)
		ups := make([]bytecode.UpvalueDesc, upvalues)
		for i := range consts {
			c := &consts[i]
			switch k := d.byte(); k {
			case frozenHead:
				m := &made[0]
				made = made[1:]
				at, opts, n := d.head(&m.fn, f, ups)
				ups = ups[n:]
				frozen(&m.later, at, opts)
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
// its upvalues at the start of ups, and is where its body is, how its text is
// parsed again and how many upvalues it has.
func (d *thawer) head(f, maker *bytecode.Function, ups []bytecode.UpvalueDesc) (at uint32, opts reparseOpts, n int) {
	f.Script, f.Source = maker.Script, maker.Source
	f.Start = d.near(maker.Start)
	f.Text = d.string(f.Start)
	f.Name = d.string(f.Start)
	f.TraceName = d.string(f.Start)
	f.Kind, f.ThisProps, opts = bytecode.FuncKind(d.byte()), d.byte(), reparseOpts(d.byte())
	f.ParamCount, f.Length, f.LocalCount, f.PropSites = int(d.uint()), int(d.uint()), int(d.uint()), uint32(d.uint())
	if n := d.uint(); n > 0 {
		f.Names = make([]string, n)
		for i := range f.Names {
			f.Names[i] = d.string(f.Start)
		}
	}
	flags := flagsOf(f)
	unpackFlags(flags[:], d.uint())
	at = uint32(d.uint())
	n = int(d.uint())
	if n == 0 {
		return at, opts, 0
	}
	f.Upvalues = ups[:n:n]
	for i := range f.Upvalues {
		u := &f.Upvalues[i]
		flags := upvalueFlags(u)
		v := d.uint()
		unpackFlags(flags[:], v)
		u.WithDepth = int(v >> len(flags))
		u.Index = uint32(d.uint())
		u.Name = d.string(f.Start)
	}
	return at, opts, n
}

func (d *thawer) slot(s *identSlot, near int32) {
	s.at = d.near(near)
	r, w := d.uint(), d.uint()
	s.read, s.write = slotRes(r&0x3f<<slotKindSh|r>>6), slotRes(w&0x3f<<slotKindSh|w>>6)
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
	at := near
	for i := range r.slots {
		d.slot(&r.slots[i], at)
		at = r.slots[i].at
	}
	if has&hasMore != 0 {
		more := make([]identSlot, d.uint())
		r.more = make(map[identKey]*identSlot, len(more))
		for i := range more {
			k := d.key(near)
			d.slot(&more[i], near)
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
	if has&hasFinallies != 0 {
		x.finallies = thawMap(d, near, truth)
	}
	return r
}
