// Package regcomp is the register form's backend: it compiles a function's
// AST into register code (docs/register-interpreter.md). The compiler's walk
// of the AST, which emits no code, resolves the function's scopes and hands
// them to it as a Record of what each identifier of the function resolved
// to; regcomp does the code generation and register allocation.
package regcomp

import (
	"fmt"
	"iter"
	"os"
	"unsafe"

	"github.com/go-quickjs/go-quickjs/internal/ast"
	"github.com/go-quickjs/go-quickjs/internal/bytecode"
)

// ResKind is what an identifier resolved to.
type ResKind uint8

const (
	// ResNone is an identifier the walk resolved some way the backend does
	// not compile.
	ResNone ResKind = iota
	// ResLocal is a binding of the function's, in slot Index, whose
	// reads need no dead-zone check.
	ResLocal
	// ResLocalCheck is one whose reads, or writes, check the dead zone.
	ResLocalCheck
	// ResLocalInit is a declaration's store, which initializes the binding.
	ResLocalInit
	// ResUpval is upvalue Index, read or written without a check.
	ResUpval
	// ResGlobal is a global read or a sloppy global write.
	ResGlobal
	// ResGlobalStrict is a strict global write.
	ResGlobalStrict
	// ResCallee is a named function expression's own name, read.
	ResCallee
	// ResLiteral is a name the walk resolved to the literal Lit:
	// undefined, or a constant initialized with a literal.
	ResLiteral
	// ResConstAssign is a write that throws, to a constant.
	ResConstAssign
	// ResIgnore is a sloppy write to a function expression's own name,
	// which does nothing.
	ResIgnore
	// ResLazyArgs is arguments read as arguments.length or arguments[i] in
	// a function whose arguments object is made only on demand, into local
	// Index.
	ResLazyArgs
	// ResGlobalVar is a var declaration's store to a global, which top-level
	// code makes with set_global whatever its strictness: the var exists.
	ResGlobalVar
	// ResGlobalLexInit is the initialization of a script's top-level let,
	// const or class binding (init_global_lex).
	ResGlobalLexInit
	// ResModuleLexInit is the initialization of a module's top-level let,
	// const or class binding (init_module_lex).
	ResModuleLexInit
	// ResUpvalCheck is upvalue Index, read or written with a check of its
	// dead zone.
	ResUpvalCheck
	// ResWith is a name a with object or an eval's variable may answer:
	// a probe of them (Record.NoteWith) before its static access, whose
	// resolution the backend keeps aside (gen.withs).
	ResWith
)

// Res is an identifier's resolution.
type Res struct {
	Kind  ResKind
	Index uint32
	Lit   ast.Expr
}

// Record is the walk's resolution of one function's
// identifiers: of its reads, of its writes (ReadOf, WriteOf), and of the
// bindings its hoisted function declarations are stored in.
type Record struct {
	// slots is each identifier's resolutions, read and written, at the
	// number the parser gave it in its function (ast.Ident.ID), and more
	// is those of an identifier whose slot another has: an arrow's
	// parameter, numbered in the code around the arrow, or a name the
	// compiler made, which has no number.
	//
	// The record keeps no node of the function's AST as a key: each is
	// keyed by its position in the script (identKey for an identifier,
	// with its name; a node's start, or a call's opening parenthesis and a
	// tagged template's backtick, for the others), which a parse of the
	// same text gives again.
	slots []identSlot
	more  map[identKey]*identSlot
	// lits is the literal of each read the walk resolved to one
	// (Res.Lit).
	lits  map[identKey]ast.Expr
	Funcs map[int32]uint32
	// Reused are the function expressions a var declaration in a loop
	// makes only the first time (the compiler's reusedClosures).
	Reused map[int32]bool
	// tail is the first call in tail position (NoteTail), by its key
	// (callKey), or 0; later ones are rare.tails.
	tail int32
	// Completion is the slot of top-level code's completion value,
	// which an expression statement sets, or -1 for a function.
	Completion int32
	// arrowParams is, for an arrow, where its parameters end (num).
	arrowParams int32
	// ThisRef says top-level code's this is the call site's, which may be
	// a derived constructor's binding, unbound until super() binds it:
	// eval code's, and a debugger's at a frame (the walk's thisIsValue).
	ThisRef bool
	// Bail says the record saw one name resolved, or probed, two ways,
	// which it cannot express.
	Bail bool
	// rare is what few functions have, apart, so that every function's
	// record stays in its size class.
	rare *recordRare
	// checked is, where QJS_RECORDCHECK is set, the node each key was
	// noted for (check).
	checked map[checkKey]unsafe.Pointer
}

// NoteFunc records that hoisted function declaration fd is stored in
// slot.
func (r *Record) NoteFunc(fd *ast.FuncDecl, slot uint32) {
	if r == nil {
		return
	}
	if r.checked != nil {
		r.check(kFunc, identKey{start: int32(fd.Start)}, unsafe.Pointer(fd))
	}
	if r.Funcs == nil {
		r.Funcs = map[int32]uint32{}
	}
	r.Funcs[int32(fd.Start)] = slot
}

// NoteReused records the function expressions of reused, a var
// declaration in a loop makes only the first time (Reused).
func (r *Record) NoteReused(reused map[*ast.FuncLit]bool) {
	if r == nil || len(reused) == 0 {
		return
	}
	r.Reused = make(map[int32]bool, len(reused))
	for fn, ok := range reused {
		if r.checked != nil {
			r.check(kReused, identKey{start: int32(fn.Start)}, unsafe.Pointer(fn))
		}
		r.Reused[int32(fn.Start)] = ok
	}
}

// FuncOf is the slot hoisted function declaration fd is stored in
// (NoteFunc), and whether the record has one.
func (r *Record) FuncOf(fd *ast.FuncDecl) (uint32, bool) {
	slot, ok := r.Funcs[int32(fd.Start)]
	return slot, ok
}

// recordRare is the part of a Record few functions have.
type recordRare struct {
	// paramCopies are the body's vars that shadow a binding of the
	// parameter list's, each with that binding's slot first: the body's
	// starts with its value, copied at the end of the prologue (the
	// walk's bodyVar).
	paramCopies [][2]uint32
	// self is, where a function expression has a binding for its own name,
	// that binding's slot, which holds the function from the start.
	self []uint32
	// arguments holds the walk's notes of possible arguments aliases, for
	// a function with a candidate declaration (NoteArgumentsAliases).
	arguments *argumentsNotes
	// bodyScope says the body has a scope of its own for what a direct
	// eval in it declares (the walk's bodyEvalScope).
	bodyScope bool
	// forInInits are the Annex B initializers, for (var a = 0 in o), of
	// a name a with object or an eval's variable may answer, each the
	// declaration of an identifier of its own that the walk walked in
	// its place (ForInInit).
	forInInits map[int32]*ast.VarDecl
	// appends are the additions the walk found appends to a local
	// (localAppend) or to an upvalue (ownedAppend), and freezes the reads
	// of a binding an append grows that a str_freeze follows: what reads
	// one and may keep it must not see it grow after.
	appends map[int32]appendSide
	freezes map[identKey]bool
	// catches is the slot of each catch clause's binding, where it is an
	// identifier.
	catches map[int32]uint32
	// heads is, for a for-of or for-in loop's lexical declaration, the
	// slots of the bindings its head's expression sees in their dead zone
	// (ForIn/OfHeadEvaluation's TDZ environment).
	heads map[int32][]uint32
	// tails is each call in tail position, where tail calls are allowed
	// (the walk's compileTailExpr), but the first (Record.tail).
	tails map[int32]bool
	// evals is each call that is a direct eval, with the index of its
	// scope in the function's EvalScopes.
	evals map[int32]uint32
	// withs is each name that probes the with objects and the eval's
	// variables in scope before its static access.
	withs map[identKey]withNote
	// templates is each tagged template's index in the function's
	// Templates, its site, whose object every evaluation of it gives.
	templates map[int32]uint32
	// top is what top-level code does before its first statement, in
	// order: the checks and declarations of the names it binds in the
	// global object and the global lexical environment, and its function
	// declarations' definitions.
	top []TopOp
	// classes is each class the function defines, as the walk laid it
	// out (ClassRec).
	classes map[int32]*ClassRec
	// privates is where each private name's key is, as the walk resolved
	// it: a binding of the function's (ResLocal) or an upvalue
	// (ResUpval).
	privates map[int32]Res
	// debugs is, in code compiled for a debugger, each place it can stop
	// -- a statement, a loop's test or update, a for-in or for-of head --
	// by its position: the index of the first statement there in the
	// function's Debug.Statements, and whether it is a debugger statement
	// (DebugMark).
	debugs map[int32]DebugMark
	// unmarked are the lexical bindings the walk leaves out of their dead
	// zone, nothing being able to see them there (its
	// declareLexicalNameMarked). In a debugger's code, where every binding
	// is captured for the debugger, the register form leaves them so too.
	unmarked map[uint32]bool
	// instanceInit is one more than the upvalue that holds the instance
	// initializer the function calls (NoteInstanceInit), 0 for none.
	instanceInit uint32
	// instanceFields are the fields a base constructor makes itself
	// (NoteInstanceFields).
	instanceFields []ast.Stmt
}

// noRare is the rare part of a record that has none, read and never
// written (read).
var noRare recordRare

// read is r's rare part to read from: noRare, empty, where r has none.
func (r *Record) read() *recordRare {
	if r.rare == nil {
		return &noRare
	}
	return r.rare
}

// keepsAST reports whether r keeps nodes of its function's AST, which a
// parse of the text again would not give: the declarations the walk made
// in place of Annex B's for-in initializers (forInInits).
func (r *Record) keepsAST() bool {
	return r != nil && r.rare != nil && r.rare.forInInits != nil
}

// hasEvals reports whether the function makes a direct eval (NoteEval).
func (r *Record) hasEvals() bool { return len(r.read().evals) != 0 }

// hasWiths reports whether a name of the function probes the with objects
// and an eval's variables (NoteWith).
func (r *Record) hasWiths() bool { return len(r.read().withs) != 0 }

// topOps is what top-level code does before its first statement
// (NoteTop).
func (r *Record) topOps() []TopOp { return r.read().top }

// classes is each class the function defines (NoteClass).
func (r *Record) classes() map[int32]*ClassRec { return r.read().classes }

// privates is where each private name's key is (NotePrivate).
func (r *Record) privates() map[int32]Res { return r.read().privates }

// catches is the slot of each catch clause's binding (NoteCatch).
func (r *Record) catches() map[int32]uint32 { return r.read().catches }

// withs is each name that probes the with objects and an eval's
// variables (NoteWith).
func (r *Record) withs() map[identKey]withNote { return r.read().withs }

// unmarked reports whether the walk leaves the lexical binding of slot
// out of its dead zone (NoteUnmarked).
func (r *Record) unmarked(slot uint32) bool { return r.read().unmarked[slot] }

// debugAt is the debugger's stop at pos (NoteDebug), and whether there is
// one.
func (r *Record) debugAt(pos int32) (DebugMark, bool) {
	m, ok := r.read().debugs[pos]
	return m, ok
}

// rareOf is r's rare part, made on its first use.
func (r *Record) rareOf() *recordRare {
	if r.rare == nil {
		r.rare = &recordRare{}
	}
	return r.rare
}

// ParamCopies are the body's vars that shadow a binding of the parameter
// list's (recordRare's paramCopies).
func (r *Record) ParamCopies() [][2]uint32 {
	if r.rare == nil {
		return nil
	}
	return r.rare.paramCopies
}

// Self is the binding a function expression has for its own name, if it
// has one (recordRare's self).
func (r *Record) Self() []uint32 {
	if r.rare == nil {
		return nil
	}
	return r.rare.self
}

// NoteForInInit records that the walk walked init, a declaration of an
// identifier of its own, in place of for-in head d's Annex B
// initializer: the initializer resolves its name before its value is
// made and writes through that reference once, each turn's store
// resolves the name anew, and a probed name's two writes, the same
// identifier's, would be one name probed two ways.
func (r *Record) NoteForInInit(d, init *ast.VarDecl) {
	if r == nil {
		return
	}
	rare := r.rareOf()
	if rare.forInInits == nil {
		rare.forInInits = map[int32]*ast.VarDecl{}
	}
	if r.checked != nil {
		r.check(kForIn, identKey{start: int32(d.Start)}, unsafe.Pointer(d))
	}
	rare.forInInits[int32(d.Start)] = init
}

// ForInInit is the declaration the walk walked in place of for-in head
// d's initializer (NoteForInInit), or d where it walked d's own.
func (r *Record) ForInInit(d *ast.VarDecl) *ast.VarDecl {
	if r.rare != nil {
		if init := r.rare.forInInits[int32(d.Start)]; init != nil {
			return init
		}
	}
	return d
}

// NoteParamCopy records that the body's var in slot to starts with the
// value of the parameter list's binding in slot from (ParamCopies).
func (r *Record) NoteParamCopy(from, to uint32) {
	if r == nil {
		return
	}
	x := r.rareOf()
	x.paramCopies = append(x.paramCopies, [2]uint32{from, to})
}

// BodyScope says the body has a scope of its own for what a direct eval
// in it declares, pushed at the end of the prologue (recordRare's
// bodyScope).
func (r *Record) BodyScope() bool {
	return r.rare != nil && r.rare.bodyScope
}

// NoteBodyScope records that the body has a scope of its own for what a
// direct eval in it declares (BodyScope).
func (r *Record) NoteBodyScope() {
	if r == nil {
		return
	}
	r.rareOf().bodyScope = true
}

// NoteSelf records slot as the binding of the function expression's own
// name (Self): the walk alone decides whether there is one.
func (r *Record) NoteSelf(slot uint32) {
	if r == nil {
		return
	}
	x := r.rareOf()
	x.self = append(x.self, slot)
}

// NewRecord makes an empty record of a function with idents identifiers
// (ast.FuncLit.Idents). Small slot tables are allocated inline with Record
// in a single heap object.
func NewRecord(idents uint32) *Record {
	r := newRecord(idents)
	if recordCheck {
		r.checked = map[checkKey]unsafe.Pointer{}
	}
	return r
}

// newRecord makes NewRecord's record, in one allocation with its slots
// where they are few.
func newRecord(idents uint32) *Record {
	switch {
	case idents == 0:
		return &Record{Completion: -1}
	case idents <= 2:
		x := &struct {
			r Record
			s [2]identSlot
		}{r: Record{Completion: -1}}
		x.r.slots = x.s[:idents]
		return &x.r
	case idents <= 4:
		x := &struct {
			r Record
			s [4]identSlot
		}{r: Record{Completion: -1}}
		x.r.slots = x.s[:idents]
		return &x.r
	case idents <= 8:
		x := &struct {
			r Record
			s [8]identSlot
		}{r: Record{Completion: -1}}
		x.r.slots = x.s[:idents]
		return &x.r
	case idents <= 12:
		x := &struct {
			r Record
			s [12]identSlot
		}{r: Record{Completion: -1}}
		x.r.slots = x.s[:idents]
		return &x.r
	case idents <= 16:
		x := &struct {
			r Record
			s [16]identSlot
		}{r: Record{Completion: -1}}
		x.r.slots = x.s[:idents]
		return &x.r
	case idents <= 24:
		x := &struct {
			r Record
			s [24]identSlot
		}{r: Record{Completion: -1}}
		x.r.slots = x.s[:idents]
		return &x.r
	case idents <= 32:
		x := &struct {
			r Record
			s [32]identSlot
		}{r: Record{Completion: -1}}
		x.r.slots = x.s[:idents]
		return &x.r
	default:
		return &Record{slots: make([]identSlot, idents), Completion: -1}
	}
}

// identSlot is an identifier's resolutions, read and written.
type identSlot struct {
	_ [0]func()
	// at is the identifier's position plus one, 0 in a slot no identifier
	// has taken: the identifier is the slot's number's whose position it
	// is, as a slot of more is its key's.
	at          int32
	read, write slotRes
}

// pos is the position of the slot's identifier.
func (s *identSlot) pos() int32 { return s.at - 1 }

// identKey is an identifier's key in a record: its position, its number
// (ast.Ident.ID) and its name. The number and the name tell apart the
// names the walk makes, of no number, at a node's position: an Annex B
// for-in initializer's binding at its declaration's identifier, a class
// field's key and its undefined value at the field.
type identKey struct {
	start int32
	num   uint32
	name  uint32
}

// keyOf is id's key. An identifier with a number is the only one of its
// number at its position, and is keyed with no name.
func (r *Record) keyOf(id *ast.Ident) identKey {
	if n := r.num(id); n > 0 {
		return identKey{start: id.Start, num: n}
	}
	return identKey{start: id.Start, name: nameHash(id.Name)}
}

// num is id's number in the function (ast.Ident.ID), or none, 0, for an
// identifier of an arrow's parameters, numbered as the code around the
// arrow (ast.FuncLit.ParamsEnd): a parse of the arrow's text alone
// numbers them otherwise, and the record keys them by position and name.
func (r *Record) num(id *ast.Ident) uint32 {
	if id.Start < r.arrowParams {
		return 0
	}
	return id.ID()
}

// SetArrowParams records that the function is an arrow whose parameters
// end at end, its => (ast.FuncLit.ParamsEnd).
func (r *Record) SetArrowParams(end int32) {
	if r != nil {
		r.arrowParams = end
	}
}

// nameHash is name's FNV-1a hash, which stands for it in a key: a key of
// words alone is compared as memory, with no equality function of its
// own. Names a hash cannot tell apart would have to be the walk's, of no
// number, at one position; QJS_RECORDCHECK finds any.
func nameHash(name string) uint32 {
	h := uint32(2166136261)
	for i := 0; i < len(name); i++ {
		h = (h ^ uint32(name[i])) * 16777619
	}
	return h
}

// withNote is a name's probe (Withs), with the name's number (ast.Ident.ID),
// which its slot is found by.
type withNote struct {
	_     [0]func()
	probe WithProbe
	num   uint32
}

// slotRes is a Res in a slot, but for its Lit (Record.lits), and whether
// there is one, in a word: the top bit says there is one, the next five
// are its kind, and the rest its index (packSlotRes).
type slotRes uint32

const (
	slotSetBit  = 1 << 31
	slotKindSh  = 26
	slotIdxMask = 1<<slotKindSh - 1
	// Every ResKind fits in the five bits below the set bit.
	_ = uint(31 - ResWith)
)

// packSlotRes is the slotRes of a resolution of kind and index, and
// whether index fits in its bits.
func packSlotRes(kind ResKind, index uint32) (slotRes, bool) {
	if index > slotIdxMask {
		return 0, false
	}
	return slotRes(slotSetBit | uint32(kind)<<slotKindSh | index), true
}

// isSet reports whether v holds a resolution.
func (v slotRes) isSet() bool { return v&slotSetBit != 0 }

// kind is v's resolution's kind.
func (v slotRes) kind() ResKind { return ResKind(uint32(v) >> slotKindSh & 31) }

// index is v's resolution's index.
func (v slotRes) index() uint32 { return uint32(v) & slotIdxMask }

// slot is id's slot, or nil where it has none and add is false.
func (r *Record) slot(id *ast.Ident, add bool) *identSlot {
	if n := r.num(id); n > 0 && int(n) <= len(r.slots) {
		s := &r.slots[n-1]
		switch s.at {
		case id.Start + 1:
			return s
		case 0:
			if !add {
				return nil
			}
			s.at = id.Start + 1
			return s
		}
	}
	return r.moreOf(r.keyOf(id), add)
}

// slotOf is the slot of the identifier of key k and number n (ast.Ident.ID),
// or nil where it has none and add is false.
func (r *Record) slotOf(k identKey, n uint32, add bool) *identSlot {
	if n > 0 && int(n) <= len(r.slots) {
		s := &r.slots[n-1]
		switch s.at {
		case k.start + 1:
			return s
		case 0:
			// An identifier takes its slot as it is first noted, so one
			// in more has found its slot taken.
			if !add {
				return nil
			}
			s.at = k.start + 1
			return s
		}
	}
	return r.moreOf(k, add)
}

// moreOf is the slot in more of the identifier of key k, or nil where it
// has none and add is false.
func (r *Record) moreOf(k identKey, add bool) *identSlot {
	if s := r.more[k]; s != nil || !add {
		return s
	}
	if r.more == nil {
		r.more = map[identKey]*identSlot{}
	}
	s := &identSlot{at: k.start + 1}
	r.more[k] = s
	return s
}

// litKey is the key of identifier id, or *kk where kk is not nil: made
// only where a literal is looked up, so that a resolution noted or read
// hashes no name.
func (r *Record) litKey(id *ast.Ident, kk *identKey) identKey {
	if kk != nil {
		return *kk
	}
	return r.keyOf(id)
}

// res is the Res in v, of identifier id or of key *kk: its read's, with
// its literal, where read is true.
func (r *Record) res(id *ast.Ident, kk *identKey, v slotRes, read bool) Res {
	res := Res{Kind: v.kind(), Index: v.index()}
	if read && res.Kind == ResLiteral && r.lits != nil {
		res.Lit = r.lits[r.litKey(id, kk)]
	}
	return res
}

// put puts res in v, of identifier id or of key *kk, its read's where
// read is true, whose literal goes to lits: a write has none.
func (r *Record) put(id *ast.Ident, kk *identKey, v *slotRes, res Res, read bool) {
	pv, ok := packSlotRes(res.Kind, res.Index)
	if !ok {
		// An index past a slot's bits, which no function that fits in
		// memory has, is one the record cannot express.
		r.Bail = true
	}
	*v = pv
	if !read {
		return
	}
	switch {
	case res.Lit != nil:
		if r.lits == nil {
			r.lits = map[identKey]ast.Expr{}
		}
		r.lits[r.litKey(id, kk)] = res.Lit
	case r.lits != nil:
		delete(r.lits, r.litKey(id, kk))
	}
}

// ReadOf is the resolution of read id, and whether the record has one.
func (r *Record) ReadOf(id *ast.Ident) (Res, bool) {
	if s := r.slot(id, false); s != nil && s.read.isSet() {
		return r.res(id, nil, s.read, true), true
	}
	return Res{}, false
}

// readOf is ReadOf of the identifier of key k and number n.
func (r *Record) readOf(k identKey, n uint32) (Res, bool) {
	if s := r.slotOf(k, n, false); s != nil && s.read.isSet() {
		return r.res(nil, &k, s.read, true), true
	}
	return Res{}, false
}

// WriteOf is the resolution of write id, and whether the record has one.
func (r *Record) WriteOf(id *ast.Ident) (Res, bool) {
	if s := r.slot(id, false); s != nil && s.write.isSet() {
		return r.res(id, nil, s.write, false), true
	}
	return Res{}, false
}

// writeOf is WriteOf of the identifier of key k and number n.
func (r *Record) writeOf(k identKey, n uint32) (Res, bool) {
	if s := r.slotOf(k, n, false); s != nil && s.write.isSet() {
		return r.res(nil, &k, s.write, false), true
	}
	return Res{}, false
}

// readRes is ReadOf's Res alone.
func (r *Record) readRes(id *ast.Ident) Res {
	res, _ := r.ReadOf(id)
	return res
}

// writeRes is WriteOf's Res alone.
func (r *Record) writeRes(id *ast.Ident) Res {
	res, _ := r.WriteOf(id)
	return res
}

// setRead makes res the resolution of read id, or drops it where has is
// false.
func (r *Record) setRead(id *ast.Ident, res Res, has bool) {
	s := r.slot(id, has)
	switch {
	case has:
		r.put(id, nil, &s.read, res, true)
	case s != nil:
		s.read = 0
	}
}

// setReadOf is setRead of the identifier of key k and number n.
func (r *Record) setReadOf(k identKey, n uint32, res Res, has bool) {
	s := r.slotOf(k, n, has)
	switch {
	case has:
		r.put(nil, &k, &s.read, res, true)
	case s != nil:
		s.read = 0
	}
}

// setWrite makes res the resolution of write id, or drops it where has is
// false.
func (r *Record) setWrite(id *ast.Ident, res Res, has bool) {
	s := r.slot(id, has)
	switch {
	case has:
		r.put(id, nil, &s.write, res, false)
	case s != nil:
		s.write = 0
	}
}

// setWriteOf is setWrite of the identifier of key k and number n.
func (r *Record) setWriteOf(k identKey, n uint32, res Res, has bool) {
	s := r.slotOf(k, n, has)
	switch {
	case has:
		r.put(nil, &k, &s.write, res, false)
	case s != nil:
		s.write = 0
	}
}

// Reads is the resolutions of the reads the record has, in no order,
// without their literals (Res.Lit).
func (r *Record) Reads() iter.Seq[Res] {
	return func(yield func(Res) bool) {
		r.each(func(s *identSlot) bool {
			return !s.read.isSet() || yield(Res{Kind: s.read.kind(), Index: s.read.index()})
		})
	}
}

// Writes is the resolutions of the writes the record has, in no order.
func (r *Record) Writes() iter.Seq[Res] {
	return func(yield func(Res) bool) {
		r.each(func(s *identSlot) bool {
			return !s.write.isSet() || yield(Res{Kind: s.write.kind(), Index: s.write.index()})
		})
	}
}

// each calls f with each slot that is an identifier's, until f returns
// false.
func (r *Record) each(f func(*identSlot) bool) {
	for i := range r.slots {
		if s := &r.slots[i]; s.at != 0 && !f(s) {
			return
		}
	}
	for _, s := range r.more {
		if !f(s) {
			return
		}
	}
}

// TopOp is one of top-level code's declarations: Op of name Name and flag
// Flag, at source position Pos, and
// for define_global_func the function, Fn, whose closure it defines.
// OpSetUpvalue is eval code's function declaration of a name its caller
// binds as a var: Fn's closure stored as the record resolves the write of
// Id, the declaration's name.
type TopOp struct {
	Op   bytecode.Op
	Name string
	Flag uint32
	Pos  int32
	Fn   *ast.FuncLit
	Id   *ast.Ident
}

// NoteTop records top-level code's declaration op.
func (r *Record) NoteTop(op TopOp) {
	if r != nil {
		rare := r.rareOf()
		rare.top = append(rare.top, op)
	}
}

// appendSide is which of an assignment's expressions is the operand it
// appends (NoteAppend): its value, or the left or the right operand of
// the sum it assigns. The record keeps the side, not the node, which a
// parse of the same text gives again.
type appendSide uint8

const (
	appendNone appendSide = iota
	appendValue
	appendLeft
	appendRight
)

// NoteAppend records the operand n appends to a local or an upvalue.
func (r *Record) NoteAppend(n *ast.Assign, operand ast.Expr) {
	if r == nil {
		return
	}
	rare := r.rareOf()
	if rare.appends == nil {
		rare.appends = map[int32]appendSide{}
	}
	if r.checked != nil {
		r.check(kAppend, identKey{start: n.Start}, unsafe.Pointer(n))
	}
	side := appendValue
	if sum, ok := n.Value.(*ast.Binary); ok && operand != n.Value {
		switch operand {
		case sum.Left:
			side = appendLeft
		case sum.Right:
			side = appendRight
		}
	}
	rare.appends[n.Start] = side
}

// AppendOf is the operand assignment n appends (NoteAppend), or nil.
func (r *Record) AppendOf(n *ast.Assign) ast.Expr {
	switch r.read().appends[n.Start] {
	case appendValue:
		return n.Value
	case appendLeft:
		return n.Value.(*ast.Binary).Left
	case appendRight:
		return n.Value.(*ast.Binary).Right
	}
	return nil
}

// NoteTail records that call n is in tail position.
func (r *Record) NoteTail(n ast.Expr) {
	if r == nil {
		return
	}
	k := callKey(n)
	if r.checked != nil {
		r.check(kTail, identKey{start: k}, exprPtr(n))
	}
	if r.tail == 0 && k != 0 {
		r.tail = k
		return
	}
	if k == r.tail {
		return
	}
	rare := r.rareOf()
	if rare.tails == nil {
		rare.tails = map[int32]bool{}
	}
	rare.tails[k] = true
}

// Tail reports whether call n is in tail position (NoteTail).
func (r *Record) Tail(n ast.Expr) bool {
	k := callKey(n)
	return k != 0 && k == r.tail || r.read().tails[k]
}

// callKey is the key of a call, a call's opening parenthesis or a tagged
// template's backtick, which no other call shares: f()() is two calls
// that start at f.
func callKey(n ast.Expr) int32 {
	switch n := n.(type) {
	case *ast.Call:
		return n.Open
	case *ast.TaggedTemplate:
		return int32(n.Quasi.Start)
	}
	panic("regcomp: a tail call that is not a call")
}

// NoteEval records that call n is a direct eval whose scope is the
// function's EvalScopes[idx].
func (r *Record) NoteEval(n *ast.Call, idx uint32) {
	if r == nil {
		return
	}
	rare := r.rareOf()
	if rare.evals == nil {
		rare.evals = map[int32]uint32{}
	}
	if r.checked != nil {
		r.check(kEval, identKey{start: n.Open}, unsafe.Pointer(n))
	}
	rare.evals[n.Open] = idx
}

// EvalOf is the eval scope of direct eval n (NoteEval), and whether n is
// one.
func (r *Record) EvalOf(n *ast.Call) (uint32, bool) {
	idx, ok := r.read().evals[n.Open]
	return idx, ok
}

// WithProbe is a name's probe (NoteWith): Op, with_get, with_get_this, with_typeof, with_delete, with_set,
// with_get_under or with_resolve, of the innermost Limit scopes.
type WithProbe struct {
	Op    bytecode.Op
	Limit uint16
}

// NoteWith records that name id probes as p says.
func (r *Record) NoteWith(id *ast.Ident, p WithProbe) {
	if r == nil {
		return
	}
	rare := r.rareOf()
	if rare.withs == nil {
		rare.withs = map[identKey]withNote{}
	}
	k := r.keyOf(id)
	if r.checked != nil {
		r.check(kWith, k, unsafe.Pointer(id))
	}
	if old, ok := rare.withs[k]; ok && old.probe != p {
		r.Bail = true
	}
	rare.withs[k] = withNote{probe: p, num: r.num(id)}
}

// NoteCatch records that the binding of catch clause c is in slot.
// NoteHead records slot as a binding of the dead-zone environment a for-of
// or for-in loop's head d makes for its expression.
func (r *Record) NoteHead(d *ast.VarDecl, slot uint32) {
	if r == nil {
		return
	}
	rare := r.rareOf()
	if rare.heads == nil {
		rare.heads = map[int32][]uint32{}
	}
	if r.checked != nil {
		r.check(kHead, identKey{start: int32(d.Start)}, unsafe.Pointer(d))
	}
	rare.heads[int32(d.Start)] = append(rare.heads[int32(d.Start)], slot)
}

// HeadsOf is the bindings of for-of or for-in head d's dead-zone
// environment (NoteHead).
func (r *Record) HeadsOf(d *ast.VarDecl) []uint32 {
	return r.read().heads[int32(d.Start)]
}

func (r *Record) NoteCatch(c *ast.CatchClause, slot uint32) {
	if r == nil {
		return
	}
	rare := r.rareOf()
	if rare.catches == nil {
		rare.catches = map[int32]uint32{}
	}
	if r.checked != nil {
		r.check(kCatch, identKey{start: int32(c.Start)}, unsafe.Pointer(c))
	}
	rare.catches[int32(c.Start)] = slot
}

// CatchOf is the slot of catch clause c's binding (NoteCatch), and whether
// the record has one.
func (r *Record) CatchOf(c *ast.CatchClause) (uint32, bool) {
	slot, ok := r.read().catches[int32(c.Start)]
	return slot, ok
}

// NoteFreeze records that the read id is followed by a str_freeze.
func (r *Record) NoteFreeze(id *ast.Ident) {
	if r == nil {
		return
	}
	rare := r.rareOf()
	if rare.freezes == nil {
		rare.freezes = map[identKey]bool{}
	}
	k := r.keyOf(id)
	if r.checked != nil {
		r.check(kFreeze, k, unsafe.Pointer(id))
	}
	rare.freezes[k] = true
}

// Frozen reports whether read id is followed by a str_freeze (NoteFreeze).
func (r *Record) Frozen(id *ast.Ident) bool {
	// Most functions have no freezes: the key, whose name may be hashed,
	// is made only for one that has.
	f := r.read().freezes
	return len(f) != 0 && f[r.keyOf(id)]
}

// NoteRead records a read of id.
func (r *Record) NoteRead(id *ast.Ident, res Res) {
	if r == nil {
		return
	}
	if r.checked != nil {
		r.check(kIdent, r.keyOf(id), unsafe.Pointer(id))
	}
	s := r.slot(id, true)
	if s.read.isSet() && r.res(id, nil, s.read, true) != res {
		r.Bail = true
	}
	r.put(id, nil, &s.read, res, true)
}

// NoteWrite records a write of id.
func (r *Record) NoteWrite(id *ast.Ident, res Res) {
	if r == nil {
		return
	}
	if r.checked != nil {
		r.check(kIdent, r.keyOf(id), unsafe.Pointer(id))
	}
	s := r.slot(id, true)
	if s.write.isSet() && r.res(id, nil, s.write, false) != res {
		r.Bail = true
	}
	r.put(id, nil, &s.write, res, false)
}

// DebugMark is a place code compiled for a debugger can stop: its index
// in the function's Debug.Statements, and whether it is a debugger
// statement.
type DebugMark struct {
	Index    uint32
	Debugger bool
}

// NoteDebug records the debugger's statement of index idx at pos, the
// first there.
func (r *Record) NoteDebug(pos int32, idx uint32, debugger bool) {
	if r == nil {
		return
	}
	rare := r.rareOf()
	if rare.debugs == nil {
		rare.debugs = map[int32]DebugMark{}
	}
	if _, ok := rare.debugs[pos]; !ok {
		rare.debugs[pos] = DebugMark{idx, debugger}
	}
}

// NoteUnmarked records that the walk leaves the lexical binding of slot
// out of its dead zone.
func (r *Record) NoteUnmarked(slot uint32) {
	if r == nil {
		return
	}
	rare := r.rareOf()
	if rare.unmarked == nil {
		rare.unmarked = map[uint32]bool{}
	}
	rare.unmarked[slot] = true
}

// NoteTemplate records that tagged template q's site is idx.
func (r *Record) NoteTemplate(q *ast.TemplateLit, idx uint32) {
	if r == nil {
		return
	}
	rare := r.rareOf()
	if rare.templates == nil {
		rare.templates = map[int32]uint32{}
	}
	if r.checked != nil {
		r.check(kTemplate, identKey{start: int32(q.Start)}, unsafe.Pointer(q))
	}
	rare.templates[int32(q.Start)] = idx
}

// TemplateOf is tagged template q's site (NoteTemplate), and whether the
// record has one.
func (r *Record) TemplateOf(q *ast.TemplateLit) (uint32, bool) {
	idx, ok := r.read().templates[int32(q.Start)]
	return idx, ok
}

// ClassRec is what the walk made of one class the function defines:
// the slots of the class scope's bindings and the constants of the
// functions it made, which the register form makes in the same order.
type ClassRec struct {
	// Self is the slot of the class's inner name, or -1 for a class
	// without a name of its own.
	Self int32
	// LateSelf says the name may be read while the computed keys are
	// evaluated: it is given the class after them, not as soon as it is made.
	LateSelf bool
	// LateParent says the class is made to extend its heritage's value, which
	// checks it and reads its prototype, after the computed keys are
	// evaluated, not before (NodeQuirks).
	LateParent bool
	// Privates are the class's private names, each minted into its slot.
	Privates []ClassPrivate
	// Install is the slot of the list of the private methods each instance
	// is given, or -1.
	Install int32
	// Keys is, for each of the class's fields, the slot its computed key
	// is kept in, or -1.
	Keys []int32
	// Ctor is the constant of the constructor's function, and Init that of
	// the instances' initializer, or -1, which slot InitSlot holds for the
	// constructor to call.
	Ctor, Init, InitSlot int32
	// Members is, for each of the class's members, the constant of its
	// function, or -1 for the constructor.
	Members []int32
	// Statics are the static fields' and blocks' functions, in the order
	// they run.
	Statics []ClassStatic
}

// ClassPrivate is one of a class's private names: its key's slot and its
// name, with its #.
type ClassPrivate struct {
	Slot uint32
	Name string
}

// ClassStatic is a static field's or block's function, the constant
// Const: the field Field of the class's fields, or a block for -1.
type ClassStatic struct {
	Const uint32
	Field int32
}

// NoteClass records what the walk made of class cls.
func (r *Record) NoteClass(cls *ast.ClassLit, cr *ClassRec) {
	if r == nil {
		return
	}
	rare := r.rareOf()
	if rare.classes == nil {
		rare.classes = map[int32]*ClassRec{}
	}
	if r.checked != nil {
		r.check(kClass, identKey{start: int32(cls.Start)}, unsafe.Pointer(cls))
	}
	rare.classes[int32(cls.Start)] = cr
}

// ClassOf is what the walk made of class cls (NoteClass), or nil.
func (r *Record) ClassOf(cls *ast.ClassLit) *ClassRec {
	return r.read().classes[int32(cls.Start)]
}

// NoteInstanceInit records that the function, a class's constructor, or an
// arrow or eval code within a derived one's, calls the class's instance
// initializer, which its upvalue idx holds: a base constructor as it
// starts, any other after each super() of its own. It is one binding at
// every such place.
func (r *Record) NoteInstanceInit(idx uint32) {
	if r != nil {
		r.rareOf().instanceInit = idx + 1
	}
}

// InstanceInit is the upvalue of the instance initializer the function
// calls (NoteInstanceInit), and whether it calls one.
func (r *Record) InstanceInit() (uint32, bool) {
	n := r.read().instanceInit
	return n - 1, n != 0
}

// NoteInstanceFields records that the function, a base class's constructor,
// starts with fields, *ast.FieldInit each: its class's, whose text is not
// the constructor's.
func (r *Record) NoteInstanceFields(fields []ast.Stmt) {
	if r != nil {
		r.rareOf().instanceFields = fields
	}
}

// InstanceFields is what NoteInstanceFields recorded.
func (r *Record) InstanceFields() []ast.Stmt { return r.read().instanceFields }

// NotePrivate records where private name pn's key is.
func (r *Record) NotePrivate(pn *ast.PrivateName, res Res) {
	if r == nil {
		return
	}
	rare := r.rareOf()
	if rare.privates == nil {
		rare.privates = map[int32]Res{}
	}
	if r.checked != nil {
		r.check(kPrivate, identKey{start: int32(pn.Start)}, unsafe.Pointer(pn))
	}
	if old, ok := rare.privates[int32(pn.Start)]; ok && old != res {
		r.Bail = true
	}
	rare.privates[int32(pn.Start)] = res
}

// PrivateOf is where private name pn's key is (NotePrivate), and whether
// the record has it.
func (r *Record) PrivateOf(pn *ast.PrivateName) (Res, bool) {
	res, ok := r.read().privates[int32(pn.Start)]
	return res, ok
}

// recordCheck, QJS_RECORDCHECK set in the environment, has every record
// check that no two of a function's nodes share a key (check): a tool's
// switch, read once, for runs over a corpus.
var recordCheck = os.Getenv("QJS_RECORDCHECK") != ""

// The kinds of nodes a record keys, apart, as their keys may meet.
const (
	kIdent uint32 = iota
	kFunc
	kForIn
	kAppend
	kTail
	kEval
	kWith
	kHead
	kCatch
	kFreeze
	kTemplate
	kClass
	kPrivate
	kReused
)

// checkKey is a key of one kind of node.
type checkKey struct {
	kind uint32
	key  identKey
}

// exprPtr is the node of call n, for the check.
func exprPtr(n ast.Expr) unsafe.Pointer {
	switch n := n.(type) {
	case *ast.Call:
		return unsafe.Pointer(n)
	case *ast.TaggedTemplate:
		return unsafe.Pointer(n)
	}
	return nil
}

// check panics, where recordCheck is set, if key k of kind is noted for a
// node other than n: a key two of the function's nodes share, which the
// record would take for one.
func (r *Record) check(kind uint32, k identKey, n unsafe.Pointer) {
	if r.checked == nil {
		return
	}
	ck := checkKey{kind, k}
	if old, ok := r.checked[ck]; ok && old != n {
		panic(fmt.Sprintf("regcomp: two nodes of one function share the record key %+v of kind %d", k, kind))
	}
	r.checked[ck] = n
}
