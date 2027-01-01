package regcomp

import (
	"fmt"
	"math"
	"os"
	"slices"
	"sort"
	"sync"
	"sync/atomic"
	"unsafe"

	"github.com/go-quickjs/go-quickjs/internal/ast"
	"github.com/go-quickjs/go-quickjs/internal/bytecode"
	"github.com/go-quickjs/go-quickjs/internal/fold"
)

// The register form's frame: r0 the function, r1 its this, the parameters
// from r2, then the function's bindings, then the temporaries
// (docs/register-interpreter.md, "The frame").
const (
	regCallee = 0
	regThis   = 1
	regParams = 2
)

// limit16 is where a 16-bit operand ends.
const limit16 = 1 << 16

// farReg is where slotReg's far bindings start: a slotReg of farReg+k is
// the k-th far binding, whose register is past every near one, reached by
// mov_far and mov_to_far alone (farOf). It is far past any temporary a
// compile that runs out of registers numbers (errRegs), which r16 lets
// through: that compile is made again.
const farReg = 1 << 30

// errRegs is the failure of a function that needs more than 16 bits of
// near registers: compiled again with fewer of its bindings near
// (nearCap).
const errRegs = "more than 65,536 registers"

var (
	emptyNames   = []string{}
	emptyConsts  = []bytecode.Constant{}
	emptyCaps    = []uint16{}
	zeroSiteName = []uint32{0}
)

// Later is lit's register code -- lit's, whose tables the walk made in fn
// and whose identifiers' resolution is rec -- compiled when it is first
// asked for (bytecode.Function.RegCode), or nil where fn's kind
// refuses it at once. The record, the AST and fn's locals and constants are
// kept until then in a body (later). The code compiled so adds nothing to
// fn's tables, which are shared by the runtimes running it by then: its
// names, constants and sites are the RegCode's (RegCode.Names).
//
// Where the function's text can be parsed again (src, reparseable), the
// AST is let go of at DropAST, and the text is parsed again at the first
// call: the record finds the new parse's nodes by their positions.
func Later(lit *ast.FuncLit, fn *bytecode.Function, rec *Record, src Source) *bytecode.RegLater {
	if w := why(fn); w != "" && !(w == "arguments" && simpleArguments(fn)) {
		Refuse(fn, w)
		return nil
	}
	x := &later{lit: lit, rec: rec, opts: optsOf(src.Opts)}
	if src.Group != nil && src.Group.Whole {
		x.tree.Store(uint32(min(astBytes+identBytes*uint64(lit.TreeIdents), math.MaxUint32)))
	}
	x.body.Lazy = x
	l := bytecode.NewRegLaterBody(&x.body)
	if fn.Debug == nil {
		x.body.Locals, x.body.Constants, x.body.Apart = fn.Locals, fn.Constants, true
		fn.Locals, fn.Constants = nil, nil
	}
	if !reparseable(lit, fn, src) || rec.keepsAST() {
		return l
	}
	x.reparse, x.params = true, lit.ParamsStart
	if ReparseAlways {
		l.DropAST()
	} else if src.Group != nil {
		x.group = src.Group
		src.Group.fns = append(src.Group.fns, fn)
	}
	return l
}

// later is a function's body, and what compiles it at its first call: one
// object, as a program has one for each of its functions that has not been
// called, most of them.
type later struct {
	body bytecode.Body
	// lit is the function's AST, nil once let go of, where reparse says its
	// text can be parsed again (DropAST).
	lit *ast.FuncLit
	// group is the compile's functions whose ASTs are let go of together
	// (AgeASTs), which each keeps until it is compiled or frozen.
	group   *ASTGroup
	rec     *Record
	opts    reparseOpts
	reparse bool
	// params is where a method's, an accessor's or a constructor's
	// parameters begin, from which it is parsed again
	// (ast.FuncLit.ParamsStart), or 0.
	params int32
	// tree is EvalAST's answer, 0 but for evaluated code's function
	// (ASTGroup.Whole) and once lit is let go of.
	tree atomic.Uint32
}

// reparseOpts is what a function's text is parsed again under
// (ast.FunctionOptions, but for its Skip).
type reparseOpts uint8

const (
	optStrict reparseOpts = 1 << iota
	optModule
	optNodeQuirks
	optAwait
	optYield
)

func optsOf(o ast.FunctionOptions) reparseOpts {
	var x reparseOpts
	for i, on := range [...]bool{o.Strict, o.Module, o.NodeQuirks, o.Await, o.Yield} {
		if on {
			x |= 1 << i
		}
	}
	return x
}

func (x reparseOpts) options() ast.FunctionOptions {
	return ast.FunctionOptions{Strict: x&optStrict != 0, Module: x&optModule != 0, NodeQuirks: x&optNodeQuirks != 0, Await: x&optAwait != 0, Yield: x&optYield != 0}
}

// astBytes and identBytes are what an AST takes at the least, for its
// function's node and for each identifier it has, the other nodes counted with
// them. The programs of the benchmark suites and a bundle of 31 MB take from
// 116 bytes an identifier (compiled asm.js) to 390, the bundle 139.
const (
	astBytes   = 256
	identBytes = 112
)

// DropAST lets go of x's AST, where its text can be parsed again.
func (x *later) DropAST() uint64 {
	if !x.reparse || x.lit == nil {
		return 0
	}
	n := astBytes + identBytes*uint64(x.lit.Idents)
	x.lit = nil
	x.tree.Store(0)
	return n
}

// EvalAST is about what x's AST takes, where it is evaluated code's.
func (x *later) EvalAST() uint64 { return uint64(x.tree.Load()) }

// EvalGroup is what lets go of the ASTs of x's group, where it is evaluated code's.
func (x *later) EvalGroup() func() uint64 {
	if x.group == nil || !x.group.Whole || x.lit == nil {
		return nil
	}
	return x.group.dropASTs
}

// KeepAST has x keep its AST until it is compiled.
func (x *later) KeepAST() { x.reparse = false }

// Compile is fn's register code, of body b, x's.
func (x *later) Compile(fn *bytecode.Function, b *bytecode.Body) *bytecode.RegCode {
	sc := getScratch()
	defer putScratch(sc)
	return x.compileIn(fn, b, sc)
}

// compileIn is Compile in scratch sc.
func (x *later) compileIn(fn *bytecode.Function, b *bytecode.Body, sc *scratch) *bytecode.RegCode {
	names, consts, locals := fn.Names, fn.Constants, fn.Locals
	if b.Apart {
		consts, locals = b.Constants, b.Locals
	}
	lit := x.lit
	if lit == nil {
		if lit = reparse(fn, consts, x.options(fn)); lit == nil {
			Refuse(fn, "its text, parsed again")
			return nil
		}
	}
	// The view is the scratch's, which nothing compiled keeps.
	sc.view = *fn
	view := &sc.view
	// Its names and constants, which the code's additions grow, in the
	// scratch's: what the code is given is a copy of them where it
	// added to them, and fn's own where it did not.
	sc.viewNames = append(sc.viewNames[:0], names...)
	sc.viewConsts = append(sc.viewConsts[:0], consts...)
	view.Names, view.Constants, view.Locals = sc.viewNames, sc.viewConsts, locals
	rc := compile(lit, view, x.rec, fn, sc)
	if rc != nil {
		// Never nil, which says the code was compiled with its
		// function (RegCode.Names). The code only appends to its view's
		// tables, so a table of fn's length is fn's: shared, at no more
		// capacity than its length, so that what appends to it copies it.
		rc.Names = sharedOrCopy(names, view.Names, emptyNames)
		rc.Constants = sharedOrCopy(consts, view.Constants, emptyConsts)
		rc.PropSites = view.PropSites
	}
	sc.viewNames, sc.viewConsts = view.Names, view.Constants
	return rc
}

// sharedOrCopy is the table the register code is given of fn's table own,
// which the code's view of it, grown, is: own, where the view did not grow,
// or empty for none; else a copy of the view.
func sharedOrCopy[T any](own, view, empty []T) []T {
	switch {
	case len(view) != len(own):
		return slices.Clone(view)
	case own == nil:
		return empty
	}
	return own[:len(own):len(own)]
}

// appendSkips appends to skip the spans of the functions consts makes, a
// function's constants, that are written in its text as functions. In place of
// one that is not -- a class's constructor, whose text is the class's, and
// what the compiler makes of a class's fields and static blocks, which has
// none -- it appends those of the functions it makes, which a parse of the
// text comes to.
func appendSkips(skip []ast.Span, consts []bytecode.Constant) []ast.Span {
	for _, c := range consts {
		if c.Kind != bytecode.ConstFunction || c.Fn == nil {
			continue
		}
		switch fn := c.Fn; {
		case fn.Text == "" || fn.Kind == bytecode.KindConstructor || fn.Kind == bytecode.KindDerivedConstructor:
			skip = appendSkips(skip, fn.Pool())
		default:
			skip = append(skip, ast.Span{Start: fn.Start, End: fn.Start + int32(len(fn.Text))})
		}
	}
	return skip
}

// ReparseAlways, a tool's switch (compilediff -reparse), has every function
// whose text can be parsed again let go of its AST as it is given its
// lazy code, so that its code is compiled from its text parsed again.
var ReparseAlways bool

// Source is what parsing a function's text again needs: the text it was
// parsed from, and what it takes from the code around it; and the group of
// its compile's functions it lets go of its AST with (AgeASTs).
type Source struct {
	Text  string
	Opts  ast.FunctionOptions
	Group *ASTGroup
}

// options is what fn's text is parsed again under.
func (x *later) options(fn *bytecode.Function) ast.FunctionOptions {
	o := x.opts.options()
	if x.params > 0 {
		// A class's code is strict whatever is around it; a body that says
		// it is strict itself has parameters that read alike either way.
		o.ParamsStart, o.Strict = x.params, fn.Strict
		o.Async, o.Generator = fn.Async, fn.Generator
		switch fn.Kind {
		case bytecode.KindGetter:
			o.Kind = ast.FuncGetter
		case bytecode.KindSetter:
			o.Kind = ast.FuncSetter
		case bytecode.KindConstructor:
			o.Kind = ast.FuncConstructor
		case bytecode.KindDerivedConstructor:
			o.Kind = ast.FuncDerivedConstructor
		default:
			o.Kind = ast.FuncMethod
		}
	}
	return o
}

// reparseable reports whether lit, fn's AST, can be let go of and fn's
// text parsed again in its place: a function declaration or expression,
// an arrow, or a method, an accessor or a class's constructor, that the
// parser made from the text, not the walk (a class's default constructor,
// field initializers and static blocks are the walk's), in code not compiled
// for a debugger.
func reparseable(lit *ast.FuncLit, fn *bytecode.Function, src Source) bool {
	if src.Text == "" || fn.Debug != nil || lit.Kind != ast.FuncNormal && lit.Kind != ast.FuncArrow && lit.ParamsStart == 0 {
		return false
	}
	if lit.Start < 0 || lit.End > len(src.Text) || lit.Start >= lit.End {
		return false
	}
	return src.Text[lit.Start:lit.End] == fn.Text && int(fn.Start) == lit.Start
}

// reparse parses the text of fn, whose constants are consts, again, nil
// where it cannot. The functions
// written in it are compiled already, and their bodies are not parsed
// (ast.FunctionOptions.Skip): the code compiled here makes their
// closures and reads nothing else of them.
func reparse(fn *bytecode.Function, consts []bytecode.Constant, opts ast.FunctionOptions) *ast.FuncLit {
	opts.Skip = appendSkips(make([]ast.Span, 0, 8), consts)
	slices.SortFunc(opts.Skip, func(a, b ast.Span) int { return int(a.Start) - int(b.Start) })
	if ast.ParseFunction == nil {
		return nil
	}
	lit, err := ast.ParseFunction(fn.Script.Text(), int(fn.Start), int(fn.Start)+len(fn.Text), opts)
	if err != nil {
		return nil
	}
	return lit
}

// compile compiles lit into register code with the tables of fn, which
// are those of orig, the function refusals are recorded for, or a view of
// them that the code's additions go to, in scratch sc.
func compile(lit *ast.FuncLit, fn *bytecode.Function, rec *Record, orig *bytecode.Function, sc *scratch) *bytecode.RegCode {
	g, ok := generate(fn, sc, func(g *gen) {
		*g = gen{lit: lit, fn: fn, rec: rec, orig: orig}
		// A derived constructor's this, and an arrow's written inside
		// one, is the binding super() binds, read through the frame
		// (this_bound).
		g.thisRef = fn.Kind == bytecode.KindDerivedConstructor || fn.Kind == bytecode.KindArrow && !fn.ArrowThisValue
	})
	if !ok {
		Refuse(orig, "its bindings' layout")
		return nil
	}
	if g.err != "" {
		Refuse(orig, g.err)
		return nil
	}
	return g.finish()
}

// scratch is what compiling a function grows as it goes, which finish
// copies out at its size or reads and drops: the code, each instruction's
// position, and the table of positions; and the gen
// itself, and the view of a function compiled at its first call (Later).
// It is kept from one compile for the next (scratchPool), so that each
// does not grow its buffers from nothing, nor make a gen anew.
type (
	pcU8 struct {
		pc int
		v  uint8
	}
	pcU32 struct {
		pc int
		v  uint32
	}
	pcI32 struct {
		pc int
		v  int32
	}
	objKeySpan struct {
		start, n uint32
	}
)

type scratch struct {
	code  []bytecode.RInstr
	pos   []int32
	table []bytecode.SourceLoc
	g     gen
	view  bytecode.Function
	// tries is how often generate compiled the function last given s.
	tries int
	// The gen's tables, which finish copies out of at their sizes or
	// reads and drops (gen's names, consts, marks, auxes, farNames,
	// stores, caps, siteName), and the view's names and constants (Later):
	// made anew at each compile, and the tables grown an entry at a time,
	// they had been most of what a function's register form allocated
	// besides the code.
	names      map[string]uint32
	consts     map[constKey]uint32
	marks      []pcU8
	auxes      []pcU32
	farNames   []pcU32
	stores     []pcI32
	caps       [][]uint16
	siteName   []uint32
	viewNames  []string
	viewConsts []bytecode.Constant
	// Layout work buffers reused across compiles.
	slotReg     []int32
	tdz         []bool
	stored      []bool
	assigned    []bool
	used        []bool
	plain       []bool
	backLive    []uint32
	litElems    []bytecode.LitElem
	trimFlow    []trimFlow
	objKeySpans []objKeySpan
	objKeysFlat []uint32
	objKeysHash []uint64
	loops       []*loop
	funcByStart map[int]int
	// Fixed-size mark and loop storage for the common case; because these are
	// arrays, pointers into them are never invalidated.
	markBuf [64]mark
	loopBuf [8]loop
}

// emptyMap is *m, emptied, made where it is nil: a table of the scratch's
// for a compile's gen.
func emptyMap[K comparable, V any](m *map[K]V) map[K]V {
	if *m == nil {
		*m = map[K]V{}
	} else if len(*m) > 0 {
		clear(*m)
	}
	return *m
}

// clearMap empties *m for reuse when non-empty.
func clearMap[K comparable, V any](m *map[K]V) {
	if len(*m) > 0 {
		clear(*m)
	}
}

// zeroed is the first n of *s, zeroed, grown where it is shorter.
func zeroed[T any](s *[]T, n int) []T {
	*s = slices.Grow((*s)[:0], n)[:n]
	clear(*s)
	return *s
}

// scratchPool holds the scratch no compile has. Separate runtimes compile
// at once, each compile with one of its own.
var scratchPool = sync.Pool{New: func() any { return new(scratch) }}

// getScratch is a scratch for a compile, which putScratch gives back once
// nothing reads it.
func getScratch() *scratch { return scratchPool.Get().(*scratch) }

// putScratch gives sc back, dropping what its gen and its view hold of
// the compile, which the pool would otherwise keep alive.
func putScratch(sc *scratch) {
	sc.g = gen{}
	sc.view = bytecode.Function{}
	// What would keep the compile's strings, constants and closures'
	// captures alive in the pool.
	clearMap(&sc.names)
	clearMap(&sc.consts)
	// Only what this compile used: clearing each table's whole capacity
	// had every compile after a large function's pay for its size.
	clear(sc.caps)
	clear(sc.viewNames)
	clear(sc.viewConsts)
	clear(sc.loops)
	clear(sc.loopBuf[:])
	clearMap(&sc.funcByStart)
	sc.caps, sc.viewNames, sc.viewConsts, sc.loops = sc.caps[:0], sc.viewNames[:0], sc.viewConsts[:0], sc.loops[:0]
	scratchPool.Put(sc)
}

// generate lays out and compiles the gen mk makes, in s, and reports whether
// its bindings had a layout. A function with more cache sites than 16 bits
// number (errSites) is compiled a second time with the sites of one key
// shared, and operations past those without one (site16), what the first
// made of the function's names, constants and sites dropped. One with a
// jump of a 16-bit offset that does not reach (gen.farNew) is compiled again
// with that jump far (gen.farJump), as an assembler relaxes its branches:
// each try makes far those that did not reach in the one before, whose
// longer form may take others out of reach, until every jump reaches.
// Compiled again with every jump far, as one had not reached, a function's
// every conditional had been three instructions.
func generate(fn *bytecode.Function, s *scratch, mk func(*gen)) (*gen, bool) {
	sites, names, consts := fn.PropSites, len(fn.Names), len(fn.Constants)
	var far []bool
	nearCap := 0
	s.tries = 0
	for try := 0; ; try++ {
		s.tries++
		g := &s.g
		mk(g)
		g.s, g.code, g.pos = s, s.code[:0], s.pos[:0]
		g.marks, g.auxes, g.farNames, g.stores = s.marks[:0], s.auxes[:0], s.farNames[:0], s.stores[:0]
		g.backLive, g.loops = s.backLive[:0], s.loops[:0]
		g.objKeySpans, g.objKeysFlat, g.objKeysHash = s.objKeySpans[:0], s.objKeysFlat[:0], s.objKeysHash[:0]
		// No position until the code is at one: what comes before has
		// none (bytecode.RegCode.Lines).
		g.cur = -1
		g.shareSites = try > 0
		g.farJump, g.farNew, g.shortJumps = far, g.farNew[:0], 0
		g.nearCap = nearCap
		if !g.layout() {
			return nil, false
		}
		if g.shareSites {
			// new_object's, which every one shares and none does without.
			g.site16(siteKey{op: bytecode.RNewObject})
		}
		g.body()
		s.code, s.pos = g.code[:0], g.pos[:0]
		s.marks, s.auxes, s.farNames, s.stores = g.marks[:0], g.auxes[:0], g.farNames[:0], g.stores[:0]
		s.backLive, s.loops = g.backLive[:0], g.loops[:0]
		s.objKeySpans, s.objKeysFlat, s.objKeysHash = g.objKeySpans[:0], g.objKeysFlat[:0], g.objKeysHash[:0]
		if g.err == "" && len(g.farNew) > 0 {
			// Compiled again, as it was but with the jumps that did not
			// reach far.
			for _, k := range g.farNew {
				for len(far) <= k {
					far = append(far, false)
				}
				far[k] = true
			}
			try--
			fn.PropSites, fn.Names, fn.Constants = sites, fn.Names[:names], fn.Constants[:consts]
			continue
		}
		if g.err == errRegs && nearCap == 0 {
			// Compiled again with a quarter of the registers for the
			// bindings used most, and the rest of them far, so that the
			// temporaries have the other three.
			nearCap = limit16 / 4
			try--
			fn.PropSites, fn.Names, fn.Constants = sites, fn.Names[:names], fn.Constants[:consts]
			continue
		}
		if g.err != errSites || try == 1 {
			return g, true
		}
		fn.PropSites, fn.Names, fn.Constants = sites, fn.Names[:names], fn.Constants[:consts]
	}
}

// trace prints why a function has no register code (QJS_REGTRACE).
var trace = os.Getenv("QJS_REGTRACE") != ""

type gen struct {
	lit *ast.FuncLit
	fn  *bytecode.Function
	rec *Record
	// orig is the function refusals are recorded for: fn, or the function
	// fn is a view of (Later).
	orig *bytecode.Function

	// shareSites says the function has more cache sites than 16 bits
	// number, and is compiled again with the sites of one key shared
	// (site16).
	shareSites bool
	shared     map[siteKey]uint16
	// auxSites are the entries of auxes whose sites are numbered at the
	// code's end (auxSite).
	auxSites []int
	// sharedCalls is each call operation's site where the sites are
	// shared (sharedCallSite).
	sharedCalls map[bytecode.ROp]uint16
	// noChain is an addition stringChain need not look at (plusChain).
	noChain *ast.Binary
	// farJump is, by the order of the jumps of a 16-bit offset (shortJumps),
	// those to make far (jump): each did not reach as a compile before
	// made it. farNew are those that do not reach as this one makes them.
	farJump []bool
	farNew  []int
	// lastTarget is the last position a jump or a branch of the code goes
	// to, as patch and a far jump's branches over its jmp make them; 0 for
	// none (reach).
	lastTarget int
	shortJumps int
	// nfar is how many bindings have far registers (farReg); farPCs is
	// each instruction whose BC is one's k, which finish makes its
	// register, past every near one. nearCap, where it is not 0, is how
	// many near registers the bindings may take (layout): the function
	// was compiled once and ran out of registers.
	nfar    int
	farPCs  []int
	nearCap int

	code []bytecode.RInstr
	pos  []int32
	cur  int32
	// s is the scratch code and pos are grown in, which finish copies out
	// of, and which holds the gen.
	s *scratch

	// slotReg is the register of each slot the function's bindings
	// are in, or -1.
	slotReg []int32
	// dead is the call whose value the expression being compiled leaves
	// unused but for its truth: a statement's, a condition's.
	dead *ast.Call
	// called is the call being compiled whose value the next calls
	// (windowOf): it leaves it in the first register of its window.
	called *ast.Call
	// marks is the calls' marks, by pc (RegCode.Marks).
	marks []pcU8
	// markUsed and loopUsed count entries taken from s.markBuf and s.loopBuf.
	markUsed int
	loopUsed int
	// reuses says the code has a call_reuse, whose frame's locals the
	// runtime finds by LocalReg.
	reuses bool
	// reuseCands are the calls of exec whose arrays reuseSites asks may
	// be made again.
	reuseCands []reuseCand
	inits      int
	// lexical marks the slots of let and const bindings; tdz those whose
	// dead zone some read checks or a closure may see.
	tdz []bool
	// stored marks the slots an instruction of the function's stores to but
	// to initialize them, as the record has it, and assigned those a closure
	// it makes, or one such a closure makes, may assign (UpvalueDesc's
	// Assigned): what an expression may write (guard). searched is how many
	// expressions the searches for a write have looked at (writes).
	stored, assigned []bool
	searched         int
	// lazyArgs says the arguments object is made only on demand: its
	// local's register is undefined until args_index makes it.
	lazyArgs   bool
	argAliases *argumentsAliases
	top        int
	max        int
	loops      []*loop
	// classes is how many classes' code is being compiled, all of it
	// strict whatever the function's is (strict).
	classes int
	label   labelSet
	// usingCaps are the registers of the scopes with using declarations
	// around the code, innermost last, and disposeCaps each scope's, by its
	// finally clause's statement (usingScope).
	usingCaps   []int
	disposeCaps map[*ast.DisposeStmt]int
	// withs is each name a with object or an eval's variable may answer,
	// whose record says ResWith (with.go), and withRefs the registers of
	// the object and the found flag a reference's read settled, which its
	// store uses.
	withs    map[identKey]*withName
	withRefs map[*ast.Ident]withRef

	consts      map[constKey]uint32
	constsBase  int
	names       map[string]uint32
	funcByStart map[int]int
	caps        [][]uint16
	siteName    []uint32
	auxes       []pcU32
	literals    [][]bytecode.LitElem
	objKeySpans []objKeySpan
	objKeysFlat []uint32
	// ownCands are the operators compiled into a binding's register
	// (markSole).
	ownCands []int
	// objKeysHash is each one's hash (RegCode's ObjKeysHash).
	objKeysHash []uint64
	// farNames is the index of each name past 16 bits an instruction
	// names, by its pc (RNameFar).
	farNames []pcU32
	calls    int
	// arrays is how many empty array literals the code has, each a site
	// that learns its arrays' room.
	arrays int
	// stores is, for an instruction that reads and then stores, the
	// position of its store, which a pc past the code's has, in Aux.
	stores []pcI32
	// switches is each switch instruction's table, its cases' bodies by
	// their marks, bound by the end.
	switches [][]switchEntry
	// prots are the handlers in force where code is compiled, outermost
	// first; handlers the finished ones, innermost first; copies how deep
	// the finally clauses' copies being compiled nest (try.go).
	prots    []*prot
	handlers []*prot
	copies   int
	held     int
	err      string
	// completion is top-level code's completion value's register, or 0
	// (top.go).
	completion int
	// chain is the optional chain being compiled, or nil.
	chain *chainCtx
	// backLive is RegCode.BackLive.
	backLive []uint32
	// thisRef says this is read through the frame's binding
	// (RegCode.ThisRef); forwardsArgs that a super call hands on the
	// frame's arguments (RegCode.KeepsArgs).
	thisRef, forwardsArgs bool
	// thisBound says a derived constructor's super() has certainly bound
	// this, which is then register 1.
	thisBound bool
	// leaves says the statement just compiled always leaves the list it
	// is in (fold.Leaves), which is all the list's compile reads of it.
	leaves bool
}

type loop struct {
	label     labelSet
	brk, cont *mark
	isLoop    bool
	// named says the statement is a labelled one that is no loop or
	// switch: only a break naming it leaves it.
	named bool
}

// mark is a place in the code jumps go to, and the jumps waiting for it.
type mark struct {
	at      int
	nInline uint8
	inline  [2]jumpRef
	refs    []jumpRef
}

// jumpRef is a jump to patch: at its pc, of a 16-bit offset where short
// says so, the ord'th such jump the function compiles (gen.farJump).
type jumpRef struct {
	// Nothing compares jump references, so their type has no equality
	// function (layouteq.txt).
	_     [0]func()
	at    int
	short bool
	ord   int
}

func (g *gen) fail(why string) {
	if g.err == "" {
		g.err = why
	}
}

// layout gives each binding of the function a register: the parameters
// theirs, and every other slot the record, a hoisted function or a closure
// names, in slot order.
func (g *gen) layout() bool {
	fn := g.fn
	n := fn.LocalCount
	g.slotReg = zeroed(&g.s.slotReg, n)
	g.tdz = zeroed(&g.s.tdz, n)
	g.stored, g.assigned = zeroed(&g.s.stored, n), zeroed(&g.s.assigned, n)
	used := zeroed(&g.s.used, n)
	// The arguments object's local, if it is made only on demand, and
	// whether anything reads or writes it as a binding -- which the stack
	// form makes it for first (lazy_arguments); then it is made as the
	// function starts.
	lazySlot, plain := -1, zeroed(&g.s.plain, n)
	g.argAliases = g.argumentsAliases()
	if g.argAliases != nil {
		lazySlot = int(g.argAliases.slot)
	}
	note := func(res Res) bool {
		switch res.Kind {
		case ResLocal, ResLocalCheck, ResLocalInit, ResLazyArgs:
			if int(res.Index) >= n {
				return false
			}
			used[res.Index] = true
			if res.Kind == ResLazyArgs {
				lazySlot = int(res.Index)
			} else {
				plain[res.Index] = true
			}
			if res.Kind == ResLocalCheck {
				g.tdz[res.Index] = true
			}
		}
		return true
	}
	for res := range g.rec.Reads() {
		if !note(res) {
			return false
		}
	}
	for res := range g.rec.Writes() {
		if !note(res) {
			return false
		}
		if res.Kind == ResLocal || res.Kind == ResLocalCheck {
			g.stored[res.Index] = true
		}
	}
	// A body's var copies the parameter list's binding it shadows.
	for _, cp := range g.rec.ParamCopies() {
		if !note(Res{Kind: ResLocal, Index: cp[0]}) || !note(Res{Kind: ResLocal, Index: cp[1]}) {
			return false
		}
	}
	// A direct eval reaches a binding in scope by its slot (LocalReg),
	// whichever it names: each has a register, and the arguments object
	// is made as the function starts. So does a debugger, at any place
	// the code can stop: it shows the bindings in scope there, and
	// evaluates code there as a direct eval.
	evals := g.rec.hasEvals() || g.fn.Debug != nil
	if evals {
		for i := range used {
			used[i] = true
		}
	}
	g.lazyArgs = g.argAliases != nil || lazySlot >= 0 && !plain[lazySlot] && !evals
	defer g.probedNames()
	if c := g.rec.Completion; c >= 0 {
		if int(c) >= n {
			return false
		}
		used[c] = true
	}
	for _, slot := range g.rec.Funcs {
		if int(slot) >= n {
			return false
		}
		used[slot] = true
	}
	// A class's scope: its inner name, its private names' keys, its list
	// of private methods and its computed keys, each a register.
	mark := func(slot int32) bool {
		if slot < 0 {
			return true
		}
		if int(slot) >= n {
			return false
		}
		used[slot] = true
		return true
	}
	for _, cr := range g.rec.classes() {
		ok := mark(cr.Self) && mark(cr.Install) && mark(cr.InitSlot)
		for _, p := range cr.Privates {
			ok = ok && mark(int32(p.Slot))
		}
		for _, k := range cr.Keys {
			ok = ok && mark(k)
		}
		if !ok {
			return false
		}
	}
	for _, res := range g.rec.privates() {
		if res.Kind == ResLocal && !mark(int32(res.Index)) {
			return false
		}
	}
	for _, c := range fn.Constants {
		if c.Kind != bytecode.ConstFunction || c.Fn == nil {
			continue
		}
		for _, u := range c.Fn.Upvalues {
			if u.FromParent {
				if int(u.Index) >= n {
					return false
				}
				used[u.Index] = true
				if u.Assigned {
					g.assigned[u.Index] = true
				}
			}
		}
	}
	params := fn.ParamCount
	if fn.HasRest && params < n {
		// The rest parameter's slot, after the others, is where rest_param
		// makes its array (params): its register is kept for it whether or
		// not anything reads it, or the binding given it would be written.
		params++
	}
	next := regParams + params
	need := next
	for i := params; i < n; i++ {
		if used[i] {
			need++
		}
	}
	var far []bool
	if need >= limit16 || g.nearCap > 0 {
		far = g.farSlots(used, plain, params, lazySlot, evals)
	}
	for i := range g.slotReg {
		switch {
		case i < params:
			g.slotReg[i] = int32(regParams + i)
		case far != nil && far[i]:
			g.slotReg[i] = int32(farReg + g.nfar)
			g.nfar++
		case used[i]:
			g.slotReg[i] = int32(next)
			next++
		default:
			g.slotReg[i] = -1
		}
	}
	g.inits = next - regParams - fn.ParamCount
	if c := g.rec.Completion; c >= 0 {
		g.completion = int(g.slotReg[c])
	}
	g.top, g.max = next, next
	if next >= limit16 {
		return false
	}
	g.consts = nil
	g.constsBase = len(fn.Constants)
	g.names = nil
	g.caps = nil
	g.siteName = zeroed(&g.s.siteName, int(fn.PropSites)+1)
	return true
}

// farSlots is, for a function whose bindings do not fit 16 bits of
// registers (or did not leave its temporaries room, nearCap), which of them
// have far registers, or nil where none can -- too many must be near, or
// all fit. A binding only
// plain reads and writes reach can be far -- one no closure captures, no
// read finds in its dead zone, no direct eval or debugger reaches, nor
// the arguments object, a catch clause's, a class's, a function
// declaration's or the completion value -- and of those the ones used
// least are, in slot order, until the rest fit.
func (g *gen) farSlots(used, plain []bool, params, lazySlot int, evals bool) []bool {
	if evals {
		return nil
	}
	fn := g.fn
	n := len(used)
	can := make([]bool, n)
	for i := params; i < n; i++ {
		can[i] = used[i] && plain[i] && !g.tdz[i] && i != lazySlot && !fn.Locals[i].Captured && fn.Locals[i].Name != "arguments"
	}
	near := func(slot int64) {
		if slot >= 0 && slot < int64(n) {
			can[slot] = false
		}
	}
	near(int64(g.rec.Completion))
	for _, slot := range g.rec.Funcs {
		near(int64(slot))
	}
	for _, cr := range g.rec.classes() {
		near(int64(cr.Self))
		near(int64(cr.Install))
		near(int64(cr.InitSlot))
		for _, p := range cr.Privates {
			near(int64(p.Slot))
		}
		for _, k := range cr.Keys {
			near(int64(k))
		}
	}
	for _, res := range g.rec.privates() {
		near(int64(res.Index))
	}
	for _, slot := range g.rec.catches() {
		near(int64(slot))
	}
	uses := make([]int, n)
	for res := range g.rec.Reads() {
		if int(res.Index) < n {
			uses[res.Index]++
		}
	}
	for res := range g.rec.Writes() {
		if int(res.Index) < n {
			uses[res.Index]++
		}
	}
	room := g.nearCap
	if room == 0 {
		// A quarter of the registers left for the temporaries.
		room = limit16 * 3 / 4
	}
	room -= regParams + params
	var cands []int
	for i := params; i < n; i++ {
		switch {
		case can[i]:
			cands = append(cands, i)
		case used[i]:
			room--
		}
	}
	if room < 0 {
		return nil
	}
	if len(cands) <= room {
		// All fit: nearCap asked for room the bindings do not take.
		return nil
	}
	sort.SliceStable(cands, func(a, b int) bool { return uses[cands[a]] > uses[cands[b]] })
	far := make([]bool, n)
	for _, i := range cands[room:] {
		far[i] = true
	}
	return far
}

// --- emission -------------------------------------------------------------

func (g *gen) emit(w bytecode.RInstr) int {
	g.code = append(g.code, w)
	g.pos = append(g.pos, g.cur)
	return len(g.code) - 1
}

func (g *gen) at(pos int) { g.cur = int32(pos) }

// r16 is register r as an operand. A far binding's register is never
// one: every site that reads or writes a binding copies a far one through
// a near temporary (movFar, movToFar), so one here is regcomp's bug.
func r16(r int) uint16 {
	if r >= farReg {
		panic("regcomp: a far register as an operand")
	}
	return uint16(r)
}

// farOf is the k of slot's binding where it has a far register, and -1
// where it has a near one or none.
func (g *gen) farOf(slot uint32) int {
	if int(slot) < len(g.slotReg) && g.slotReg[slot] >= farReg {
		return int(g.slotReg[slot]) - farReg
	}
	return -1
}

// checkRef throws if register r, slot's binding, is in its dead zone
// (check_ref): B the slot, for the error's name, or RNameFar past 16 bits
// and FarNames the slot.
func (g *gen) checkRef(r int, slot uint32) {
	if slot < bytecode.RNameFar {
		g.emit(bytecode.MakeR(bytecode.RCheckRef, 0, r16(r), uint16(slot), 0))
		return
	}
	pc := g.emit(bytecode.MakeR(bytecode.RCheckRef, 0, r16(r), bytecode.RNameFar, 0))
	g.farNames = append(g.farNames, pcU32{pc: pc, v: slot})
}

// movFar copies the k-th far binding to register d (mov_far).
func (g *gen) movFar(d, k int) {
	g.farPCs = append(g.farPCs, g.emit(bytecode.MakeRBC(bytecode.RMovFar, 0, r16(d), uint32(k))))
}

// copyCallee puts the function itself in the binding in slot, near or
// far, if it has a register.
func (g *gen) copyCallee(slot uint32) {
	if k := g.farOf(slot); k >= 0 {
		g.movToFar(k, regCallee)
	} else if r := g.slotReg[slot]; r >= 0 {
		g.emit(bytecode.MakeR(bytecode.RMove, 0, r16(int(r)), regCallee, 0))
	}
}

// copySlot copies the binding in slot from to the one in slot to, either
// of them near or far.
func (g *gen) copySlot(from, to uint32) {
	src := int(g.slotReg[from])
	if k := g.farOf(from); k >= 0 {
		src = g.alloc()
		g.movFar(src, k)
	}
	if k := g.farOf(to); k >= 0 {
		g.movToFar(k, src)
		return
	}
	g.emit(bytecode.MakeR(bytecode.RMove, 0, r16(int(g.slotReg[to])), r16(src), 0))
}

// movToFar copies register v to the k-th far binding (mov_to_far).
func (g *gen) movToFar(k, v int) {
	g.farPCs = append(g.farPCs, g.emit(bytecode.MakeRBC(bytecode.RMovToFar, 0, r16(v), uint32(k))))
}

func (g *gen) alloc() int {
	r := g.top
	g.top++
	if g.top > g.max {
		g.max = g.top
	}
	if g.top >= limit16 {
		g.fail(errRegs)
	}
	return r
}

func (g *gen) allocN(n int) int {
	r := g.top
	for i := 0; i < n; i++ {
		g.alloc()
	}
	return r
}

// window takes a call's window of n registers, the callee's register
// first, and the bytecode.RFrameRecRegs registers below it, where the call
// writes the callee's frame record: the caller reads and writes none of
// them while it has the window.
func (g *gen) window(n int) int {
	return g.allocN(WindowRecordRegs+n) + WindowRecordRegs
}

// windowOf takes a call's window of n registers that is to have the value of
// e in its register at. Where e is itself a call, it is computed before the
// window is taken, and what it took is given back: the windows of
// f(x)(y)(z)... are not one above another. Its value is in the first
// register of its own window, and the window is taken where that is its
// register at, with nothing to move. For any other e, not computed, it
// reports false.
func (g *gen) windowOf(e ast.Expr, n, at int) (w int, computed bool) {
	switch c := e.(type) {
	case *ast.TaggedTemplate:
	case *ast.Call:
		if _, ok := importPhase(c); ok || isSuper(c.Callee) {
			return g.window(n), false
		}
		if _, ok := g.rec.EvalOf(c); ok {
			return g.window(n), false
		}
		g.called = c
	default:
		return g.window(n), false
	}
	mark := g.top
	g.allocN(at)
	v := g.expr(e, -1)
	g.top = max(mark, v-at-WindowRecordRegs)
	w = g.window(n)
	if v != w+at {
		g.emit(bytecode.MakeR(bytecode.RMove, 0, r16(w+at), r16(v), 0))
	}
	return w, true
}

// WindowRecordRegs is how many registers gen.window reserves below a
// call's window, bytecode.RFrameRecRegs: a tool's switch (compilediff's
// -norecords), set to 0 to show that the reservation is all a change of
// it changes. Code compiled without them runs in no runtime.
var WindowRecordRegs = bytecode.RFrameRecRegs

// freeAbove gives back the registers an expression took from mark on but
// its value's, d: a call's window and what its callee and arguments took,
// dead once the call is made. Kept until the statement's end, a chain of
// calls -- a.f(x).f(y).f(z)..., each call's receiver the one before it --
// took a window for each, the innermost the highest: minified bundles'
// chains of thousands of calls had a register for each instruction.
func (g *gen) freeAbove(mark, d int) int {
	if d >= mark {
		g.top = d + 1
	} else {
		g.top = mark
	}
	return d
}

// result is dst, or, for -1, the first temporary an operation's
// operands took from mark on, the rest given back: what an operation
// writes it writes after it has read its operands, so its value may be
// where one of them was. Each step of a long expression -- a determinant's
// products and sums -- had taken one of its own.
func (g *gen) result(mark, dst int) int {
	if dst >= 0 {
		return dst
	}
	g.top = mark
	return g.alloc()
}

// dest is dst, or a fresh temporary for -1.
func (g *gen) dest(dst int) int {
	if dst >= 0 {
		return dst
	}
	return g.alloc()
}

func (g *gen) newMark() *mark {
	if g.markUsed < len(g.s.markBuf) {
		m := &g.s.markBuf[g.markUsed]
		g.markUsed++
		m.at = -1
		m.nInline = 0
		m.refs = nil
		return m
	}
	return &mark{at: -1}
}

func (g *gen) bind(m *mark) {
	m.at = len(g.code)
	for i := range int(m.nInline) {
		g.patch(m.inline[i], m.at)
	}
	m.nInline = 0
	for _, ref := range m.refs {
		g.patch(ref, m.at)
	}
	m.refs = nil
}

func (g *gen) patch(ref jumpRef, target int) {
	g.lastTarget = max(g.lastTarget, target)
	off := int64(target) - int64(ref.at+1)
	if ref.short {
		if off < -1<<15 || off >= 1<<15 {
			// The compile goes on, so that it finds every jump that does
			// not reach, and is made again once.
			g.farNew = append(g.farNew, ref.ord)
			return
		}
		g.code[ref.at] = g.code[ref.at].WithSC(int32(off))
		return
	}
	g.code[ref.at] = g.code[ref.at].WithBC(uint32(int32(off)))
}

// jump emits w, a jump to m: short says its offset is SC, else BC.
func (g *gen) jump(w bytecode.RInstr, m *mark, short bool) {
	ord := -1
	if short {
		ord = g.shortJumps
		g.shortJumps++
		if ord < len(g.farJump) && g.farJump[ord] {
			// A jump of a 16-bit offset that did not reach: the branch
			// taken to a jmp of 32 bits, past a jmp over it where it is
			// not.
			at := g.emit(w.WithSC(1))
			g.emit(bytecode.MakeR(bytecode.RJmp, 0, 0, 0, 0).WithBC(1))
			g.lastTarget = max(g.lastTarget, at+3)
			g.jump(bytecode.MakeR(bytecode.RJmp, 0, 0, 0, 0), m, false)
			return
		}
	}
	at := g.emit(w)
	ref := jumpRef{at: at, short: short, ord: ord}
	if m.at >= 0 {
		// A loop's backward jump: what is live at its head is the
		// bindings and the registers the statements around it hold.
		g.backLive = append(g.backLive, uint32(at), uint32(g.stmtTop()))
		g.patch(ref, m.at)
		return
	}
	if int(m.nInline) < len(m.inline) {
		m.inline[m.nInline] = ref
		m.nInline++
	} else {
		m.refs = append(m.refs, ref)
	}
}

func (g *gen) site(name uint32) uint32 {
	g.fn.PropSites++
	s := g.fn.PropSites
	g.siteName = append(g.siteName, 0)
	g.siteName[s] = name
	return s
}

// errSites is the failure of a site past 16 bits, which Compile meets
// by compiling the function again with its sites shared (gen.shareSites).
const errSites = "a site past 16 bits"

// siteKey is what a site an instruction's 16-bit operand names is shared
// by, where a function has more sites than 16 bits number: the operation,
// with the operand that says what it does where one does (x), the name it
// answers for, and for a literal its keys or its constants. Two
// instructions of one key keep the same entries -- a shape's answer for
// that operation and name, a literal's final shape for its keys, its
// constants' array -- so that one site serves both, as a polymorphic one.
// Two operations never share a site, whatever they have in common: what
// one leaves in the entry the other need not be allowed, as a private
// method, which may be read, may not be written.
type siteKey struct {
	op   bytecode.ROp
	x    uint8
	name uint32
	keys string
}

// site16 is a cache site for an instruction's 16-bit operand: one of its
// own, or, in a function compiled with its sites shared, the one of its
// key, or 0, no site, where 16 bits number no more: what asks for the site
// then compiles the operation without one -- a named read or write as a
// keyed one (getNamed, setProp), a literal as its parts -- but for a
// global's or a private member's access, which the VM makes with none.
func (g *gen) site16(k siteKey) uint16 {
	if !g.shareSites {
		return g.site16Plain(k.name)
	}
	if s, ok := g.shared[k]; ok {
		return s
	}
	if g.fn.PropSites+1 >= limit16 {
		return 0
	}
	s := uint16(g.site(k.name))
	if g.shared == nil {
		g.shared = map[siteKey]uint16{}
	}
	g.shared[k] = s
	return s
}

func (g *gen) site16Plain(name uint32) uint16 {
	s := g.site(name)
	if s >= limit16 {
		g.fail(errSites)
		return 0
	}
	return uint16(s)
}

// auxSite gives the instruction at pc a cache site of its own, its Aux,
// which any number fits. In a function compiled with its sites shared the
// site is numbered once the code is made (numberAuxSites), after every one
// an instruction's 16-bit operand names.
func (g *gen) auxSite(pc int) {
	if g.shareSites {
		g.auxSites = append(g.auxSites, len(g.auxes))
		g.aux(pc, 0)
		return
	}
	g.aux(pc, g.site(0))
}

// numberAuxSites numbers the sites auxSite left for the code's end.
func (g *gen) numberAuxSites() {
	for _, i := range g.auxSites {
		g.auxes[i].v = g.site(0)
	}
	g.auxSites = g.auxSites[:0]
}

// propSite is the cache site of op, an operation on the property of the
// name with index name; 0 where there is none to be had (site16).
func (g *gen) propSite(op bytecode.ROp, name uint32) uint16 {
	return g.site16(siteKey{op: op, name: name})
}

// sitesOut reports whether op, on the property name, is to be compiled
// without a site: 16 bits number no more of them (site16).
func (g *gen) sitesOut(op bytecode.ROp, name string) bool {
	return g.shareSites && g.propSite(op, g.nameIdx(name)) == 0
}

// getNamed emits op, get_prop, get_method or get_method_w: R[d] = the
// property name of R[o], get_method_w's object put in R[d+1] besides. Where
// there is no site for it the name is a constant and the read a keyed one.
func (g *gen) getNamed(op bytecode.ROp, d, o int, name string) {
	if s := g.propSite(op, g.nameIdx(name)); s != 0 {
		g.emit(bytecode.MakeR(op, 0, r16(d), r16(o), s))
		return
	}
	if op == bytecode.RGetMethodW {
		if o != d+1 {
			g.emit(bytecode.MakeR(bytecode.RMove, 0, r16(d+1), r16(o), 0))
		}
		o = d + 1
	}
	mark := g.top
	k := g.nameConst(name)
	g.emit(bytecode.MakeR(bytecode.RGetIndex, 0, r16(d), r16(o), r16(k)))
	g.top = mark
}

// nameConst is a temporary holding name, a string.
func (g *gen) nameConst(name string) int {
	k := g.alloc()
	g.emit(bytecode.MakeRBC(bytecode.RLoadConst, 0, r16(k), g.constIdx(bytecode.Constant{Kind: bytecode.ConstString, Str: name})))
	return k
}

func (g *gen) nameIdx(name string) uint32 {
	if g.names == nil {
		names := g.fn.Names
		for i, s := range names {
			if s == name {
				return uint32(i)
			}
		}
		if len(names) < 8 {
			i := uint32(len(names))
			g.fn.Names = append(names, name)
			return i
		}
		m := emptyMap(&g.s.names)
		for i, s := range names {
			if _, ok := m[s]; !ok {
				m[s] = uint32(i)
			}
		}
		g.names = m
		i := uint32(len(names))
		g.fn.Names = append(names, name)
		m[name] = i
		return i
	}
	if i, ok := g.names[name]; ok {
		return i
	}
	i := uint32(len(g.fn.Names))
	g.fn.Names = append(g.fn.Names, name)
	g.names[name] = i
	return i
}

// name16 is name's operand: its index in the function's names, or
// RNameFar past 16 bits, where the instruction that has it is given the
// index by far.
func (g *gen) name16(name string) uint16 {
	i := g.nameIdx(name)
	if i >= bytecode.RNameFar {
		return bytecode.RNameFar
	}
	return uint16(i)
}

// far gives the instruction at pc the index of name, its operand
// name16's, where that is past 16 bits (RegCode.FarNames). It returns pc.
func (g *gen) far(pc int, name string) int {
	if i := g.nameIdx(name); i >= bytecode.RNameFar {
		g.farNames = append(g.farNames, pcU32{pc: pc, v: i})
	}
	return pc
}

// constKey is what constIdx shares a constant by: a number by its bits, a
// string by its text, and any other by its index, which no other has.
type constKey struct {
	kind bytecode.ConstKind
	bits uint64
	str  string
}

func (g *gen) constIdx(c bytecode.Constant) uint32 {
	var key constKey
	switch c.Kind {
	case bytecode.ConstNumber:
		key = constKey{kind: c.Kind, bits: math.Float64bits(c.Num)}
	case bytecode.ConstString:
		key = constKey{kind: c.Kind, str: c.Str}
	default:
		// Each its own.
		i := uint32(len(g.fn.Constants))
		g.fn.Constants = append(g.fn.Constants, c)
		return i
	}
	if g.consts == nil {
		consts := g.fn.Constants
		added := consts[g.constsBase:]
		for j, k := range added {
			if k.Kind != c.Kind {
				continue
			}
			if c.Kind == bytecode.ConstNumber && math.Float64bits(k.Num) == key.bits ||
				c.Kind == bytecode.ConstString && k.Str == key.str {
				return uint32(g.constsBase + j)
			}
		}
		if len(added) < 8 {
			i := uint32(len(consts))
			g.fn.Constants = append(consts, c)
			return i
		}
		m := emptyMap(&g.s.consts)
		for j, k := range added {
			var kk constKey
			switch k.Kind {
			case bytecode.ConstNumber:
				kk = constKey{kind: k.Kind, bits: math.Float64bits(k.Num)}
			case bytecode.ConstString:
				kk = constKey{kind: k.Kind, str: k.Str}
			default:
				continue
			}
			if _, ok := m[kk]; !ok {
				m[kk] = uint32(g.constsBase + j)
			}
		}
		g.consts = m
		i := uint32(len(consts))
		g.fn.Constants = append(consts, c)
		m[key] = i
		return i
	}
	if i, ok := g.consts[key]; ok {
		return i
	}
	i := uint32(len(g.fn.Constants))
	g.fn.Constants = append(g.fn.Constants, c)
	g.consts[key] = i
	return i
}

// --- functions and statements ---------------------------------------------

func (g *gen) body() {
	lit := g.lit
	// A list of parameters with a default, a pattern or a rest binds them
	// one at a time: those a read checks or a closure may see are taken
	// aside and put in their dead zone below, until their turn.
	var args []int
	lexical := !g.fn.HasSimpleParams || g.fn.HasRest
	if suspends(g.fn) {
		// A resumption goes on from here where the frame was suspended.
		g.emit(bytecode.MakeR(bytecode.RGenEntry, 0, 0, 0, 0))
	}
	if g.nfar > 0 {
		// The far bindings start undefined, as the near ones the call
		// makes (Inits).
		at := g.emit(bytecode.MakeRBC(bytecode.RFarInit, 0, 0, 0))
		g.farPCs = append(g.farPCs, at)
		g.aux(at, uint32(g.nfar))
	}
	if lexical {
		args = g.paramsAside()
		g.paramNamesDead()
	}
	release := g.hold()
	// The bindings whose dead zone a read checks or a closure may see start
	// in it; a self name a closure captures is the function.
	for slot, need := range g.tdz {
		if need && g.slotReg[slot] >= 0 {
			g.emit(bytecode.MakeR(bytecode.RLoadUninit, 0, r16(int(g.slotReg[slot])), 0, 0))
		}
	}
	if g.completion > 0 {
		release()
		g.topBody()
		// Strict eval code's function declarations are its own bindings,
		// made before its first statement as a function's are.
		for _, s := range lit.Body {
			if fd := hoistable(s); fd != nil {
				if slot, ok := g.rec.FuncOf(fd); ok {
					g.closure(fd.Fn, int(g.slotReg[slot]))
				}
			}
		}
		g.stmts(lit.Body)
		g.retReg(g.completion)
		return
	}
	for _, slot := range g.rec.Self() {
		g.copyCallee(slot)
	}
	// The arguments object, made as the function starts, in its binding.
	if (g.fn.UsesArguments || g.fn.MakesArguments) && !g.fn.ForwardsArguments && !g.lazyArgs {
		named := false
		for slot, l := range g.fn.Locals {
			if l.Name != "arguments" || slot >= len(g.slotReg) {
				continue
			}
			named = true
			// A binding nothing reads has no register, and no object is
			// made for it: a function that names eval without calling it
			// has one, which the walk declares for an eval that never
			// comes.
			if g.slotReg[slot] >= 0 {
				g.emit(bytecode.MakeR(bytecode.RArguments, 0, r16(int(g.slotReg[slot])), 0, 0))
			}
		}
		if !named {
			g.fail("an arguments binding the record does not name")
			return
		}
	}
	if g.fn.Kind == bytecode.KindConstructor {
		if init, ok := g.rec.InstanceInit(); ok {
			g.at(lit.Start)
			g.instanceInit(init, regThis)
		}
		for _, f := range g.rec.InstanceFields() {
			g.stmt(f)
		}
	}
	if lexical {
		g.params(args)
	}
	// The body's vars that shadow the parameter list's bindings start with
	// their values.
	for _, cp := range g.rec.ParamCopies() {
		g.copySlot(cp[0], cp[1])
	}
	if g.rec.BodyScope() {
		// The body's scope for what a direct eval in it declares, past the
		// parameters' (with_push's mark, bytecode.RWithPush).
		g.cold(bytecode.RWithPush, 0, bytecode.WithPushEvalScope, 0)
	}
	release()
	g.top = g.topAfterBindings()
	if g.fn.Generator {
		// A generator's creation binds its parameters and stops here.
		g.cold(bytecode.REndParams, 0, 0, 0)
	}
	// Hoisted function declarations of the body; a block's are made as the
	// block is entered (enterBlock).
	for _, s := range lit.Body {
		if fd := hoistable(s); fd != nil {
			slot, ok := g.rec.FuncOf(fd)
			if !ok {
				g.fail("a function declaration without a binding")
				return
			}
			g.closure(fd.Fn, int(g.slotReg[slot]))
		}
	}
	if g.fn.Kind != bytecode.KindDerivedConstructor {
		g.stmts(lit.Body)
		g.retUndef()
		return
	}
	// A derived constructor's statements: once one of them that always
	// runs is a super() call, this is bound for good, and in register 1,
	// where super_call put it.
	g.enterBlock(lit.Body)
	run := func() {
		for _, s := range lit.Body {
			if g.err != "" {
				return
			}
			g.stmt(s)
			if es, ok := s.(*ast.ExprStmt); ok {
				if c, ok := es.X.(*ast.Call); ok && isSuper(c.Callee) {
					g.thisBound = true
				}
			}
			if g.leaves && fold.On(fold.Unreachable) {
				// Nothing after it is reached (list).
				return
			}
		}
	}
	if has, async := usingKind(lit.Body); has {
		g.usingScope(lit.Body[0].Pos(), async, run)
	} else {
		run()
	}
	g.retUndef()
}

// simpleArguments reports whether fn's use of arguments is the one the
// backend compiles: an object made as the function starts, in the binding
// the walk gives it, of a function with simple parameters.
func simpleArguments(fn *bytecode.Function) bool {
	// A function whose arguments object is only handed on to apply
	// (ForwardsArguments) has no object made: each such call is an
	// apply_args, which hands on the frame's arguments as passed.
	if fn.TopLevel {
		return false
	}
	switch fn.Kind {
	case bytecode.KindNormal, bytecode.KindMethod, bytecode.KindGetter, bytecode.KindSetter,
		bytecode.KindConstructor, bytecode.KindDerivedConstructor:
	default:
		return false
	}
	for _, l := range fn.Locals {
		if l.Name == "arguments" {
			return true
		}
	}
	return false
}

// switchStmt compiles a switch: the discriminant once, each case's test
// with ===, in order, jumping to its body, and default's body where no test
// matched; the bodies in order, each falling into the next.
func (g *gen) switchStmt(n *ast.SwitchStmt, label labelSet) {
	// switch (typeof x) of string cases alone looks x's type up, with no
	// string made or compared.
	op := bytecode.RSwitch
	disc := n.Disc
	if u, ok := n.Disc.(*ast.Unary); ok && u.Op == ast.OpTypeof && g.stringCases(n) {
		global := false
		if id, ok := u.Operand.(*ast.Ident); ok {
			res := g.rec.readRes(id)
			global = res.Kind == ResGlobal || res.Kind == ResNone
		}
		if !global {
			op, disc = bytecode.RSwitchTypeof, u.Operand
		}
	}
	d := g.expr(disc, -1)
	if g.isBinding(d) {
		t := g.alloc()
		g.emit(bytecode.MakeR(bytecode.RMove, 0, r16(t), r16(d), 0))
		d = t
	}
	// The case block is one scope, entered once the discriminant is made.
	g.enterBlockCases(n.Cases)
	l := g.allocLoop(loop{label: label, brk: g.newMark()})
	g.loops = append(g.loops, l)
	var bodiesBuf [16]*mark
	var bodies []*mark
	if len(n.Cases) <= len(bodiesBuf) {
		bodies = bodiesBuf[:len(n.Cases)]
	} else {
		bodies = make([]*mark, len(n.Cases))
	}
	def := -1
	for i := range n.Cases {
		bodies[i] = g.newMark()
	}
	// A run of cases whose selectors are literals, which evaluating does
	// nothing, is one lookup: strings and numbers compared by === one at
	// a time each go to the slow path or cost a dispatch. A case of
	// another selector is compared where it is, between the runs.
	compare := func(i int) {
		mark := g.top
		if imm, ok := imm16(n.Cases[i].Test); ok {
			g.jump(bytecode.MakeR(bytecode.RJSEqI, 0, r16(d), uint16(int16(imm)), 0), bodies[i], true)
		} else {
			v := g.expr(n.Cases[i].Test, -1)
			g.jump(bytecode.MakeR(bytecode.RJSEq, 0, r16(d), r16(v), 0), bodies[i], true)
		}
		g.top = mark
	}
	var tableBuf [16]switchEntry
	table := tableBuf[:0]
	firstRun := -1
	strs := false
	flush := func() {
		if len(table) >= 2 || strs {
			g.emit(bytecode.MakeRBC(op, 0, r16(d), uint32(len(g.switches))))
			g.switches = append(g.switches, slices.Clone(table))
		} else if len(table) == 1 {
			compare(firstRun)
		}
		table, firstRun, strs = tableBuf[:0], -1, false
	}
	for i, c := range n.Cases {
		if c.Test == nil {
			def = i
			continue
		}
		if e, ok := g.switchLit(c.Test); ok {
			e.body = bodies[i]
			if len(table) == 0 {
				firstRun = i
			}
			table = append(table, e)
			strs = strs || e.c.Kind == bytecode.SwitchStr
			continue
		}
		flush()
		compare(i)
	}
	flush()
	if def >= 0 {
		g.jump(bytecode.MakeR(bytecode.RJmp, 0, 0, 0, 0), bodies[def], false)
	} else {
		g.jump(bytecode.MakeR(bytecode.RJmp, 0, 0, 0, 0), l.brk, false)
	}
	for i, c := range n.Cases {
		g.bind(bodies[i])
		g.list(c.Body)
		if g.err != "" {
			return
		}
	}
	g.bind(l.brk)
	g.loops = g.loops[:len(g.loops)-1]
}

// typeNames are the VM's typeofNames, in its order.
var typeNames = [8]string{"undefined", "object", "boolean", "number", "string", "symbol", "bigint", "function"}

// typeofCompare is x and the type's index where n compares typeof x with a
// string literal that names a type, by ===, ==, !== or !=.
func (g *gen) typeofCompare(n *ast.Binary) (ast.Expr, int, bool) {
	switch n.Op {
	case ast.OpStrictEq, ast.OpEq, ast.OpStrictNe, ast.OpNe:
	default:
		return nil, 0, false
	}
	u, isU := n.Left.(*ast.Unary)
	s, isS := n.Right.(*ast.StringLit)
	if !isU || !isS {
		u, isU = n.Right.(*ast.Unary)
		s, isS = n.Left.(*ast.StringLit)
	}
	if !isU || !isS || u.Op != ast.OpTypeof {
		return nil, 0, false
	}
	for i, name := range typeNames {
		if name == s.Value {
			return u.Operand, i, true
		}
	}
	return nil, 0, false
}

// stringCases reports whether every case of n but the default has a
// string literal for its selector.
func (g *gen) stringCases(n *ast.SwitchStmt) bool {
	for _, c := range n.Cases {
		if _, ok := c.Test.(*ast.StringLit); c.Test != nil && !ok {
			return false
		}
	}
	return true
}

// switchEntry is a case of a switch instruction's table, its body's pc
// the mark's.
type switchEntry struct {
	c    bytecode.SwitchCase
	body *mark
}

// switchLit is the table's case of a selector that is a literal.
func (g *gen) switchLit(e ast.Expr) (switchEntry, bool) {
	if v, ok := numberLit(e); ok {
		return switchEntry{c: bytecode.SwitchCase{Kind: bytecode.SwitchNum, Num: v}}, true
	}
	switch n := e.(type) {
	case *ast.StringLit:
		k := g.constIdx(bytecode.Constant{Kind: bytecode.ConstString, Str: n.Value})
		return switchEntry{c: bytecode.SwitchCase{Kind: bytecode.SwitchStr, Str: n.Value, K: k}}, true
	case *ast.BoolLit:
		if n.Value {
			return switchEntry{c: bytecode.SwitchCase{Kind: bytecode.SwitchTrue}}, true
		}
		return switchEntry{c: bytecode.SwitchCase{Kind: bytecode.SwitchFalse}}, true
	case *ast.NullLit:
		return switchEntry{c: bytecode.SwitchCase{Kind: bytecode.SwitchNull}}, true
	}
	return switchEntry{}, false
}

func (g *gen) stmts(list []ast.Stmt) {
	g.enterBlock(list)
	run := func() { g.list(list) }
	if has, async := usingKind(list); has {
		// The scope's resources are disposed of however it is left.
		g.usingScope(list[0].Pos(), async, run)
		return
	}
	run()
}

// list compiles a list's statements in turn, up to one that always leaves
// the list -- a return, a throw, a break, a continue, as its compile notes
// (g.leaves, fold.Leaves): nothing reaches those after it, which the stack
// form compiles for its errors alone and drops (compileDropped), and V8
// drops. It leaves g.leaves saying whether the list is always left so.
func (g *gen) list(list []ast.Stmt) {
	for _, s := range list {
		if g.err != "" {
			return
		}
		g.stmt(s)
		if g.leaves && fold.On(fold.Unreachable) {
			return
		}
	}
	g.leaves = false
}

// enterBlock puts the lexical bindings a block declares that start in their
// dead zone back in it, as each entry of the block makes them anew.
func (g *gen) enterBlock(list []ast.Stmt) {
	g.enterBlockLexicals(list)
	if len(list) == 0 || len(g.lit.Body) > 0 && &list[0] == &g.lit.Body[0] {
		// The body's own functions are made before its first statement.
		return
	}
	// A block's function declarations, made as it is entered, after its
	// lexical bindings, as the walk hoists them
	// (hoistBlockDeclarations). In a loop each entry's bindings are new ones: the captures of
	// the turn before are closed first, all of them, since one function
	// may capture another's binding, which is made after it.
	var funcs []*ast.FuncDecl
	for _, s := range list {
		fd := hoistable(s)
		if fd == nil {
			continue
		}
		slot, ok := g.rec.FuncOf(fd)
		if !ok {
			g.fail("a function declaration without a binding")
			return
		}
		if g.inLoop() && g.fn.Locals[slot].Captured {
			g.cold(bytecode.RCloseRegs, int(g.slotReg[slot]), 1, 0)
		}
		funcs = append(funcs, fd)
	}
	for _, fd := range funcs {
		slot, _ := g.rec.FuncOf(fd)
		r := int(g.slotReg[slot])
		g.closure(fd.Fn, r)
	}
}

func (g *gen) enterBlockCases(cases []ast.SwitchCase) {
	for _, c := range cases {
		g.enterBlockLexicals(c.Body)
	}
	var funcs []*ast.FuncDecl
	for _, c := range cases {
		for _, s := range c.Body {
			fd := hoistable(s)
			if fd == nil {
				continue
			}
			slot, ok := g.rec.FuncOf(fd)
			if !ok {
				g.fail("a function declaration without a binding")
				return
			}
			if g.inLoop() && g.fn.Locals[slot].Captured {
				g.cold(bytecode.RCloseRegs, int(g.slotReg[slot]), 1, 0)
			}
			funcs = append(funcs, fd)
		}
	}
	for _, fd := range funcs {
		slot, _ := g.rec.FuncOf(fd)
		r := int(g.slotReg[slot])
		g.closure(fd.Fn, r)
	}
}

// enterBlockLexicals enters the bindings list's let, const, using and class
// declarations make, as the walk declares them (hoistBlockDeclarations,
// hoistSwitchDeclarations).
func (g *gen) enterBlockLexicals(list []ast.Stmt) {
	for _, s := range list {
		switch s := s.(type) {
		case *ast.ClassDecl:
			if s.Class.Name != nil {
				g.enterBlockIdent(s.Class.Name)
			}
		case *ast.VarDecl:
			if s.Kind == ast.DeclVar {
				continue
			}
			for _, d := range s.Decls {
				if id, ok := d.Target.(*ast.Ident); ok {
					g.enterBlockIdent(id)
					continue
				}
				var buf [8]*ast.Ident
				for _, id := range patternNames(d.Target, buf[:0]) {
					g.enterBlockIdent(id)
				}
			}
		}
	}
}

func (g *gen) enterBlockIdent(id *ast.Ident) {
	res := g.rec.writeRes(id)
	if res.Kind != ResLocalInit {
		return
	}
	slot := int(res.Index)
	if g.inLoop() && g.fn.Locals[slot].Captured {
		// Each turn's binding is a new one a closure keeps: the
		// closures of the turns before keep theirs, closed.
		g.cold(bytecode.RCloseRegs, int(g.slotReg[slot]), 1, 0)
	}
	if g.tdz[slot] || g.fn.Locals[slot].Captured && !(g.fn.Debug != nil && g.rec.unmarked(uint32(slot))) {
		// A closure may read it before its declaration runs. In a
		// debugger's code, which captures every binding, a closure
		// may where the walk says one may (Record.NoteUnmarked).
		g.emit(bytecode.MakeR(bytecode.RLoadUninit, 0, r16(int(g.slotReg[slot])), 0, 0))
	}
}

// hoistable is the function declaration s is, through its labels, or nil:
// the walk's hoistableFunction but for an export.
func hoistable(s ast.Stmt) *ast.FuncDecl {
	for {
		switch n := s.(type) {
		case *ast.FuncDecl:
			if n.Fn.Name != nil {
				return n
			}
			return nil
		case *ast.LabeledStmt:
			s = n.Body
		default:
			return nil
		}
	}
}

func (g *gen) inLoop() bool {
	for _, l := range g.loops {
		if l.isLoop {
			return true
		}
	}
	return false
}

func (g *gen) stmt(s ast.Stmt) {
	mark := g.top
	defer func() {
		g.top = mark
		// What its list needs of it once it is compiled: whether it
		// always leaves the list, which a block's or an if's compile
		// sets.
		g.leaves = fold.Leaves(s, g.leaves)
	}()
	label := g.label
	g.label = nil
	g.debugMark(s.Pos())
	switch n := s.(type) {
	case *ast.ExprStmt:
		g.exprStmt(n.X)
	case *ast.EmptyStmt, *ast.DebuggerStmt:
	case *ast.BlockStmt:
		g.stmts(n.Body)
	case *ast.VarDecl:
		g.varDecl(n)
	case *ast.FuncDecl:
		// Made as its list is entered. Annex B: a sloppy block's function
		// is also assigned to its var as the declaration is evaluated, what
		// the block's binding holds then, where the walk recorded the
		// var's store (emitAnnexBFunctionAlias).
		if _, ok := g.rec.WriteOf(n.Fn.Name); ok {
			g.storeIdent(n.Fn.Name, n.Fn.Name, false)
		}
	case *ast.ReturnStmt:
		if g.fn.Async && g.fn.Generator && n.Arg != nil {
			// An async generator awaits what it returns.
			v := g.expr(n.Arg, -1)
			g.retFrom(g.awaitReg(v, n.Start))
			return
		}
		if g.finallyAround() {
			// The value is taken before the finally clauses run, which
			// may assign what it was read from.
			v := -1
			if n.Arg != nil {
				v = g.alloc()
				g.into(n.Arg, v)
			}
			defer g.hold()()
			g.leave(0, func() {
				if v < 0 {
					g.retUndef()
				} else {
					g.retReg(v)
				}
			})
			return
		}
		if n.Arg == nil {
			g.retUndef()
			return
		}
		g.ret(n.Arg)
	case *ast.IfStmt:
		g.resetCompletion()
		if truthy, ok := fold.Dead(n.Test); ok {
			// A test that folds runs one branch; the other is never
			// reached, and not compiled (fold.Dead). The if is always
			// left where the branch that runs is.
			g.leaves = false
			if truthy {
				g.stmt(n.Cons)
			} else if n.Alt != nil {
				g.stmt(n.Alt)
			}
			return
		}
		els := g.newMark()
		g.cond(n.Test, false, els)
		g.stmt(n.Cons)
		if n.Alt == nil {
			g.bind(els)
			g.leaves = false
			return
		}
		// The if is always left where both branches are.
		leaves := g.leaves
		end := g.newMark()
		g.jump(bytecode.MakeR(bytecode.RJmp, 0, 0, 0, 0), end, false)
		g.bind(els)
		g.stmt(n.Alt)
		g.bind(end)
		g.leaves = leaves && g.leaves
	case *ast.ForStmt:
		g.resetCompletion()
		g.forStmt(n, label)
	case *ast.WhileStmt:
		g.resetCompletion()
		if truthy, ok := fold.Dead(n.Test); ok && !truthy {
			// A loop whose test is false runs nothing (fold.Dead).
			return
		}
		l := g.pushLoop(label)
		test := g.newMark()
		body := g.newMark()
		l.cont = test
		g.jump(bytecode.MakeR(bytecode.RJmp, 0, 0, 0, 0), test, false)
		g.bind(body)
		g.stmt(n.Body)
		g.bind(test)
		g.debugMark(n.Test.Pos())
		g.cond(n.Test, true, body)
		g.bind(l.brk)
		g.popLoop()
	case *ast.DoWhileStmt:
		g.resetCompletion()
		l := g.pushLoop(label)
		body := g.newMark()
		g.bind(body)
		g.stmt(n.Body)
		g.bind(l.cont)
		g.debugMark(n.Test.Pos())
		g.cond(n.Test, true, body)
		g.bind(l.brk)
		g.popLoop()
	case *ast.BreakStmt:
		l := g.findLoop(n.Label, false)
		if l == nil {
			g.fail("a break without its target")
			return
		}
		g.leave(g.protsOutside(l, false), func() { g.jump(bytecode.MakeR(bytecode.RJmp, 0, 0, 0, 0), l.brk, false) })
	case *ast.ContinueStmt:
		l := g.findLoop(n.Label, true)
		if l == nil {
			g.fail("a continue without its loop")
			return
		}
		g.leave(g.protsOutside(l, true), func() { g.jump(bytecode.MakeR(bytecode.RJmp, 0, 0, 0, 0), l.cont, false) })
	case *ast.ThrowStmt:
		if p := g.innerHandler(); p != nil {
			// The handler's register is reserved for the thrown value.
			// Write it there as the expression is evaluated. A throw
			// from the expression itself replaces it at handler entry.
			g.expr(n.Arg, p.reg)
			g.at(n.Start)
			g.jump(bytecode.MakeR(bytecode.RJmp, 0, 0, 0, 0), p.to, false)
			return
		}
		r := g.expr(n.Arg, -1)
		g.at(n.Start)
		g.emit(bytecode.MakeR(bytecode.RThrow, 0, r16(r), 0, 0))
	case *ast.SwitchStmt:
		g.resetCompletion()
		g.switchStmt(n, label)
	case *ast.TryStmt:
		g.resetCompletion()
		g.tryStmt(n)
	case *ast.WithStmt:
		g.withStmt(n)
	case *ast.ForOfStmt:
		g.resetCompletion()
		g.forOfStmt(n.Left, n.Right, n.Body, n.Await, false, label, n.Start)
	case *ast.ForInStmt:
		g.resetCompletion()
		g.forOfStmt(n.Left, n.Right, n.Body, false, true, label, n.Start)
	case *ast.ClassDecl:
		g.storeIdent(n.Class.Name, n.Class, false)
	case *ast.FieldInit:
		g.fieldInit(n)
	case *ast.InstallPrivateMethods:
		g.installPrivate(n)
	case *ast.ImportDecl:
		// The linker made its bindings.
	case *ast.ExportDecl:
		g.exportDecl(n)
	case *ast.DisposeStmt:
		g.disposeOut(n, -1)
	case *ast.LabeledStmt:
		labels := append(label[:len(label):len(label)], n.Label)
		switch n.Body.(type) {
		case *ast.ForStmt, *ast.WhileStmt, *ast.DoWhileStmt, *ast.ForOfStmt, *ast.ForInStmt,
			*ast.SwitchStmt, *ast.LabeledStmt:
			g.label = labels
			g.stmt(n.Body)
		default:
			// Any other statement: a break naming it goes to its end.
			l := &loop{label: labels, brk: g.newMark(), named: true}
			g.loops = append(g.loops, l)
			g.stmt(n.Body)
			g.popLoop()
			g.bind(l.brk)
		}
	default:
		g.fail(fmt.Sprintf("a statement the backend does not compile (%T)", s))
	}
}

// ret returns e: a conditional's each arm returns itself, with no move to
// a register the two share and no jump to the return.
func (g *gen) ret(e ast.Expr) {
	if c, ok := e.(*ast.Conditional); ok {
		els := g.newMark()
		g.cond(c.Test, false, els)
		mark := g.top
		g.ret(c.Cons)
		g.top = mark
		g.bind(els)
		g.ret(c.Alt)
		return
	}
	r := g.expr(e, -1)
	g.retReg(r)
}

func (g *gen) allocLoop(v loop) *loop {
	if g.loopUsed < len(g.s.loopBuf) {
		l := &g.s.loopBuf[g.loopUsed]
		g.loopUsed++
		*l = v
		return l
	}
	l := new(loop)
	*l = v
	return l
}

func (g *gen) pushLoop(label labelSet) *loop {
	l := g.allocLoop(loop{label: label, brk: g.newMark(), cont: g.newMark(), isLoop: true})
	g.loops = append(g.loops, l)
	return l
}

func (g *gen) popLoop() { g.loops = g.loops[:len(g.loops)-1] }

func (g *gen) findLoop(label string, cont bool) *loop {
	for i := len(g.loops) - 1; i >= 0; i-- {
		l := g.loops[i]
		if cont && !l.isLoop {
			// A switch or a labelled statement is no continue's target.
			if label != "" && l.label.has(label) {
				return nil
			}
			continue
		}
		if label == "" && !l.named || l.label.has(label) {
			return l
		}
	}
	return nil
}

// labelSet is the labels of a statement: `a: b: while (...)` is the
// target of a break or a continue naming either.
type labelSet []string

func (s labelSet) has(name string) bool {
	for _, x := range s {
		if x == name {
			return true
		}
	}
	return false
}

func (g *gen) forStmt(n *ast.ForStmt, label labelSet) {
	if vd, ok := n.Init.(*ast.VarDecl); ok && vd.Kind.IsUsing() {
		// What the head declares is disposed of when the loop is done
		// with, not at each turn.
		g.usingScope(n.Start, vd.Kind == ast.DeclAwaitUsing, func() { g.forLoop(n, label) })
		return
	}
	g.forLoop(n, label)
}

func (g *gen) forLoop(n *ast.ForStmt, label labelSet) {
	// The head's bindings are each turn's own where a closure captures
	// them; the check is made as the loop is entered.
	l := g.pushLoop(label)
	var copies []int
	if n.Init != nil {
		switch init := n.Init.(type) {
		case *ast.VarDecl:
			g.enterBlock([]ast.Stmt{init})
			g.varDecl(init)
			// A let binding a closure keeps is each turn's own, copied
			// from the turn before's (CreatePerIterationEnvironment):
			// closed after the head's initialization and at each turn's
			// end, the closures made before keep theirs.
			if init.Kind == ast.DeclLet {
				copies = g.capturedRegs(init)
				g.closeRegs(copies)
			}
		case *ast.ExprStmt:
			g.discard(init.X)
		default:
			g.fail("a for loop's head")
		}
	}
	if truthy, ok := fold.Dead(n.Test); ok && !truthy {
		// A loop whose test is false runs its init clause alone
		// (fold.Dead).
		g.popLoop()
		return
	}
	g.top = g.stmtTop()
	test := g.newMark()
	body := g.newMark()
	g.jump(bytecode.MakeR(bytecode.RJmp, 0, 0, 0, 0), test, false)
	g.bind(body)
	g.stmt(n.Body)
	g.bind(l.cont)
	g.closeRegs(copies)
	if n.Update != nil {
		mark := g.top
		g.debugMark(n.Update.Pos())
		g.discard(n.Update)
		g.top = mark
	}
	g.bind(test)
	if n.Test != nil {
		mark := g.top
		g.debugMark(n.Test.Pos())
		g.cond(n.Test, true, body)
		g.top = mark
	} else {
		g.jump(bytecode.MakeR(bytecode.RJmp, 0, 0, 0, 0), body, false)
	}
	g.bind(l.brk)
	g.popLoop()
}

// topAfterBindings is the first temporary register.
func (g *gen) topAfterBindings() int { return regParams + g.fn.ParamCount + g.inits }

// stmtTop is the first register a statement's temporaries may take: the
// first after the bindings and after the registers a statement around it
// holds for as long as it runs (hold) -- a for-of loop's cursor, a
// finally clause's exception, a return's value on its way through
// finally clauses.
func (g *gen) stmtTop() int { return max(g.topAfterBindings(), g.held) }

// hold keeps the registers below g.top from the temporaries of the
// statements compiled until the release it returns is called.
func (g *gen) hold() func() {
	saved := g.held
	g.held = g.top
	return func() { g.held = saved }
}

func (g *gen) varDecl(n *ast.VarDecl) {
	if n.Kind.IsUsing() {
		g.usingDecl(n)
		return
	}
	for _, d := range n.Decls {
		id, ok := d.Target.(*ast.Ident)
		if g.argAliases != nil && ok && g.argAliases.inits[id.Start] {
			continue
		}
		if !ok {
			if d.Init == nil {
				// The parser allows one only in a for-of or for-in head,
				// which forOfStmt compiles.
				panic("regcomp: a pattern declared without a value")
			}
			g.pattern(d.Target, g.patternSource(d.Init), true)
			g.top = g.stmtTop()
			continue
		}
		if d.Init == nil {
			if n.Kind == ast.DeclVar {
				continue
			}
			res, ok := g.rec.WriteOf(id)
			if ok && (res.Kind == ResGlobalLexInit || res.Kind == ResModuleLexInit) {
				v := g.alloc()
				g.emit(bytecode.MakeR(bytecode.RLoadUndef, 0, r16(v), 0, 0))
				g.lexInit(res.Kind, id.Name, v, int(id.Start))
				g.top = g.stmtTop()
				continue
			}
			if !ok || res.Kind != ResLocalInit {
				g.fail("a declaration without a binding")
				return
			}
			if k := g.farOf(res.Index); k >= 0 {
				u := g.alloc()
				g.emit(bytecode.MakeR(bytecode.RLoadUndef, 0, r16(u), 0, 0))
				g.movToFar(k, u)
				g.top = g.stmtTop()
				continue
			}
			g.emit(bytecode.MakeR(bytecode.RLoadUndef, 0, r16(int(g.slotReg[res.Index])), 0, 0))
			continue
		}
		if fn, ok := d.Init.(*ast.FuncLit); ok && n.Kind == ast.DeclVar && g.rec.Reused[int32(fn.Start)] && len(g.loops) > 0 {
			if res, ok := g.rec.WriteOf(id); ok && (res.Kind == ResLocal || res.Kind == ResLocalInit) && g.slotReg[res.Index] >= 0 && g.farOf(res.Index) < 0 {
				// A function nothing can tell from the one the last
				// iteration made, which the var holds then: made the
				// first time, and left after that (Record.Reused).
				skip := g.newMark()
				g.jump(bytecode.MakeR(bytecode.RJmpT, 0, r16(int(g.slotReg[res.Index])), 0, 0), skip, false)
				g.storeIdent(id, d.Init, false)
				g.top = g.stmtTop()
				g.bind(skip)
				continue
			}
		}
		g.storeIdent(id, d.Init, false)
		g.top = g.stmtTop()
	}
}

// --- expressions ----------------------------------------------------------

// discard compiles e for its effects alone.
func (g *gen) discard(e ast.Expr) {
	switch n := e.(type) {
	case *ast.Update:
		if m, ok := n.Operand.(*ast.Member); ok {
			var step int32
			switch n.Op {
			case ast.OpInc:
				step = 1
			case ast.OpDec:
				step = -1
			}
			if g.addProp(m, nil, step, int(n.Start)) || g.addIndex(m, nil, step, int(n.Start)) {
				return
			}
		}
		g.update(n, false, -1)
		return
	case *ast.Assign:
		if m, ok := n.Target.(*ast.Member); ok && n.Op == ast.OpAddAssign && (g.addProp(m, n.Value, 0, int(n.Start)) || g.addIndex(m, n.Value, 0, int(n.Start))) {
			return
		}
		g.assign(n, -1, false)
		return
	case *ast.Call:
		g.dead = n
	case *ast.Sequence:
		// Each expression's registers given back before the next, as a
		// statement's are: a minified bundle's comma sequences of
		// assignments, a statement each, took a register for each.
		mark := g.top
		for _, x := range n.Exprs {
			g.discard(x)
			g.top = mark
		}
		return
	case *ast.Logical:
		// A short circuit around an append whose value nothing uses:
		// the append stores, and leaves nothing.
		if a, ok := n.Right.(*ast.Assign); ok && n.Op != ast.OpNullish && g.rec.AppendOf(a) != nil {
			skip := g.newMark()
			g.cond(n.Left, n.Op == ast.OpOr, skip)
			g.discard(a)
			g.bind(skip)
			return
		}
	}
	g.expr(e, -1)
}

// isBinding reports whether r is a binding's register rather than a
// temporary.
func (g *gen) isBinding(r int) bool { return r >= regParams && r < g.topAfterBindings() }

// slotOf is the slot whose register is r, or -1.
func (g *gen) slotOf(r int) int {
	for slot, reg := range g.slotReg {
		if int(reg) == r {
			return slot
		}
	}
	return -1
}

// guard copies a binding's register r to a temporary where evaluating the
// expressions of rest, which the program does before r is used, could change
// the binding: an assignment or an update of it in them (writes), or
// anything that runs code where code elsewhere may write it (othersWrite).
func (g *gen) guard(r int, rest ...ast.Expr) int {
	slot := g.guarded(r)
	if slot < 0 {
		return r
	}
	others := g.othersWrite(slot)
	for _, e := range rest {
		if others && !g.pure(e) || g.stored[slot] && g.writes(e, slot) {
			return g.copied(r)
		}
	}
	return r
}

// guardCode is guard of a register used again after an instruction that
// may run code of the program's -- a property's read or its store, which
// may be an accessor's -- besides evaluating rest.
func (g *gen) guardCode(r int, rest ...ast.Expr) int {
	if slot := g.guarded(r); slot >= 0 && g.othersWrite(slot) {
		return g.copied(r)
	}
	return g.guard(r, rest...)
}

// kept is register v, whose value a store that may run a setter stores,
// and which, where keep says so, is the assignment's value after it.
func (g *gen) kept(v int, keep bool) int {
	if !keep {
		return v
	}
	return g.guardCode(v)
}

// guarded is the slot of the binding whose register r is, or -1 where r is
// none's.
func (g *gen) guarded(r int) int {
	if !g.isBinding(r) {
		return -1
	}
	return g.slotOf(r)
}

// copied is a temporary given the value in register r.
func (g *gen) copied(r int) int {
	t := g.alloc()
	g.emit(bytecode.MakeR(bytecode.RMove, 0, r16(t), r16(r), 0))
	return t
}

// othersWrite reports whether code other than the function's own
// instructions may write the binding in slot: a closure the walk found
// may assign it (UpvalueDesc's Assigned), a direct eval or a debugger,
// which reach every binding they see, or what is handed the sloppy
// arguments object that aliases a parameter.
func (g *gen) othersWrite(slot int) bool {
	return g.assigned[slot] || g.mapped(slot) ||
		g.fn.Locals[slot].Captured && (g.fn.HasDirectEval || g.fn.Debug != nil || g.rec.hasEvals())
}

// mapped reports whether slot is a parameter's that the sloppy arguments
// object aliases.
func (g *gen) mapped(slot int) bool {
	return slot < g.fn.ParamCount && g.fn.MappedArguments && (g.fn.UsesArguments || g.fn.MakesArguments)
}

// pure reports whether evaluating e runs no code of the program's: a
// literal, or a name the walk resolved to a binding, though its read may
// throw for its dead zone. A global's read, or that of a name a with object
// may answer, runs an accessor's code. Anything else is taken to run some.
func (g *gen) pure(e ast.Expr) bool {
	switch n := e.(type) {
	case nil, *ast.NumberLit, *ast.StringLit, *ast.BoolLit, *ast.NullLit, *ast.BigIntLit, *ast.RegexpLit,
		*ast.This, *ast.NewTarget, *ast.FuncLit, *regExpr:
		return true
	case *ast.Ident:
		switch g.rec.readRes(n).Kind {
		case ResLocal, ResLocalCheck, ResUpval, ResUpvalCheck, ResCallee, ResLiteral:
			return true
		}
		return false
	}
	_, ok := numberLit(e)
	return ok
}

// writes reports whether evaluating e may write the binding in slot by an
// instruction of the function's own, a store the record resolves to it.
// What a function written in e assigns is othersWrite's to say. The answer
// is yes for a kind of expression this does not know
// (TestExpressionKinds), and once the searches of the compile have looked
// at more expressions than searchLimit, so that operands nested without
// end cost what they are long: a copy too many is right.
func (g *gen) writes(e ast.Expr, slot int) bool {
	if e == nil {
		return false
	}
	if g.searched++; g.searched > g.searchLimit() {
		return true
	}
	any := func(list []ast.Expr) bool {
		for _, x := range list {
			if g.writes(x, slot) {
				return true
			}
		}
		return false
	}
	switch x := e.(type) {
	case *ast.Ident, *ast.PrivateName, *ast.NumberLit, *ast.StringLit, *ast.BigIntLit, *ast.BoolLit, *ast.NullLit,
		*ast.RegexpLit, *ast.This, *ast.Super, *ast.NewTarget, *ast.ImportMeta, *ast.FuncLit, *regExpr:
		return false
	case *ast.Assign:
		return g.targetWrites(x.Target, slot) || g.writes(x.Value, slot)
	case *ast.Update:
		return g.targetWrites(x.Operand, slot)
	case *ast.Binary:
		return g.writes(x.Left, slot) || g.writes(x.Right, slot)
	case *ast.Logical:
		return g.writes(x.Left, slot) || g.writes(x.Right, slot)
	case *ast.Unary:
		return g.writes(x.Operand, slot)
	case *ast.Conditional:
		return g.writes(x.Test, slot) || g.writes(x.Cons, slot) || g.writes(x.Alt, slot)
	case *ast.Call:
		return g.writes(x.Callee, slot) || any(x.Args)
	case *ast.New:
		return g.writes(x.Callee, slot) || any(x.Args)
	case *ast.Member:
		return g.writes(x.Object, slot) || x.Computed && g.writes(x.Property, slot)
	case *ast.OptionalChain:
		return g.writes(x.Base, slot)
	case *ast.Sequence:
		return any(x.Exprs)
	case *ast.Spread:
		return g.writes(x.Arg, slot)
	case *ast.Yield:
		return g.writes(x.Arg, slot)
	case *ast.Await:
		return g.writes(x.Arg, slot)
	case *ast.TemplateLit:
		return any(x.Exprs)
	case *ast.TaggedTemplate:
		return g.writes(x.Tag, slot) || any(x.Quasi.Exprs)
	case *ast.ArrayLit:
		return any(x.Elements)
	case *ast.ObjectLit:
		for _, p := range x.Props {
			if p.Computed && g.writes(p.Key, slot) || g.writes(p.Value, slot) {
				return true
			}
		}
		return false
	case *ast.ClassLit:
		// Its heritage and its computed keys: its methods, its fields'
		// values and its static blocks are functions of their own.
		if g.writes(x.Extends, slot) {
			return true
		}
		for _, m := range x.Members {
			if m.Computed && g.writes(m.Key, slot) {
				return true
			}
		}
		for _, f := range x.Fields {
			if f.Computed && g.writes(f.Key, slot) {
				return true
			}
		}
		return false
	}
	return true
}

// searchLimit is how many expressions a compile's searches (writes) look
// at before they answer yes: many times those of the function, of as many
// identifiers as the record has slots.
func (g *gen) searchLimit() int { return 1<<14 + 64*len(g.rec.slots) }

// targetWrites reports whether storing to target -- an assignment's, an
// update's or a pattern's -- may write the binding in slot, by the store
// itself or by what evaluating the target does.
func (g *gen) targetWrites(target ast.Expr, slot int) bool {
	switch t := target.(type) {
	case *ast.Ident:
		switch res := g.rec.writeRes(t); res.Kind {
		case ResLocal, ResLocalInit, ResLocalCheck:
			return int(res.Index) == slot
		case ResUpval, ResUpvalCheck, ResGlobal, ResGlobalStrict, ResGlobalVar, ResConstAssign, ResIgnore:
			return false
		}
		// ResWith: the binding's own where no object answers.
		return true
	case *ast.AssignPattern:
		return g.targetWrites(t.Target, slot) || g.writes(t.Default, slot)
	case *ast.RestElement:
		return g.targetWrites(t.Arg, slot)
	case *ast.ArrayPattern:
		for _, el := range t.Elements {
			if el != nil && g.targetWrites(el, slot) {
				return true
			}
		}
		return t.Rest != nil && g.targetWrites(t.Rest, slot)
	case *ast.ObjectPattern:
		for _, p := range t.Props {
			if p.Computed && g.writes(p.Key, slot) || g.targetWrites(p.Value, slot) {
				return true
			}
		}
		return t.Rest != nil && g.targetWrites(t.Rest, slot)
	}
	return g.writes(target, slot)
}

// direct reports whether e may be compiled into the register dst of a
// binding itself: an operation that reads all its operands, and runs what
// code it runs, before it writes its result, rather than one that builds
// its result in the register. A kind not listed is not known to be.
func (g *gen) direct(e ast.Expr, dst int) bool {
	switch n := e.(type) {
	case *ast.Ident, *ast.NumberLit, *ast.StringLit, *ast.BigIntLit, *ast.BoolLit, *ast.NullLit, *ast.RegexpLit,
		*ast.This, *ast.NewTarget, *ast.ImportMeta, *ast.FuncLit, *ast.Binary, *ast.Unary, *ast.Member,
		*ast.OptionalChain, *ast.Call, *ast.New, *ast.TemplateLit, *ast.TaggedTemplate, *ast.Yield, *ast.Await,
		*regExpr:
		return true
	case *ast.Assign:
		// An element's store whose value is made in the register last
		// (assign), after the store's object and key are read, and which
		// nothing the store runs, or leaves for, reads there.
		t, ok := n.Target.(*ast.Member)
		return n.Op == ast.OpAssign && ok && t.Computed && !t.Optional && g.unseen(dst) && g.direct(n.Value, dst)
	}
	return false
}

// unseen reports whether what is in register r before the instructions of
// an expression are done is read by them alone: r is a temporary, or a
// binding's that no closure, eval, debugger or arguments object reaches,
// where no handler of the function takes what they throw.
func (g *gen) unseen(r int) bool {
	if !g.isBinding(r) {
		return true
	}
	slot := g.slotOf(r)
	return slot >= 0 && !g.fn.Locals[slot].Captured && !g.mapped(slot) && g.fn.Debug == nil && g.innerHandler() == nil
}

// into compiles e into register dst.
func (g *gen) into(e ast.Expr, dst int) {
	if g.isBinding(dst) && !g.direct(e, dst) {
		r := g.expr(e, -1)
		g.emit(bytecode.MakeR(bytecode.RMove, 0, r16(dst), r16(r), 0))
		return
	}
	r := g.expr(e, dst)
	if r != dst {
		g.emit(bytecode.MakeR(bytecode.RMove, 0, r16(dst), r16(r), 0))
	}
}

// inPlace reports whether e is read where it is, in a binding's register
// or the this's, with no instruction but a check of its initialisation.
func (g *gen) inPlace(e ast.Expr) bool {
	switch n := e.(type) {
	case *ast.This:
		return !g.thisRef || g.thisBound
	case *regExpr:
		return true
	case *ast.Ident:
		res, ok := g.rec.ReadOf(n)
		return ok && (res.Kind == ResLocal || res.Kind == ResLocalCheck) &&
			!(g.fn.ForwardsArguments && g.isArguments(n))
	}
	return false
}

// expr compiles e and returns the register holding its value: dst, or,
// for -1, wherever it is -- a binding's own register, read in place.
func (g *gen) expr(e ast.Expr, dst int) int {
	if g.err != "" {
		if dst >= 0 {
			return dst
		}
		return 0
	}
	switch n := e.(type) {
	case *ast.NumberLit:
		return g.number(n.Value, dst)
	case *ast.StringLit:
		d := g.dest(dst)
		if n.Value == "" {
			g.emit(bytecode.MakeR(bytecode.RLoadEmpty, 0, r16(d), 0, 0))
		} else {
			g.emit(bytecode.MakeRBC(bytecode.RLoadConst, 0, r16(d), g.constIdx(bytecode.Constant{Kind: bytecode.ConstString, Str: n.Value})))
		}
		return d
	case *ast.RegexpLit:
		d := g.dest(dst)
		g.at(n.Start)
		g.emit(bytecode.MakeRBC(bytecode.RNewRegExp, 0, r16(d), g.regexpConst(n)))
		return d
	case *ast.BoolLit:
		d := g.dest(dst)
		op := bytecode.RLoadFalse
		if n.Value {
			op = bytecode.RLoadTrue
		}
		g.emit(bytecode.MakeR(op, 0, r16(d), 0, 0))
		return d
	case *ast.NullLit:
		d := g.dest(dst)
		g.emit(bytecode.MakeR(bytecode.RLoadNull, 0, r16(d), 0, 0))
		return d
	case *ast.This:
		return g.thisExpr(n, dst)
	case *ast.ClassLit:
		return g.class(n, dst, -1)
	case *ast.NewTarget:
		return g.newTarget(dst)
	case *ast.Ident:
		return g.ident(n, dst)
	case *ast.Binary:
		return g.binary(n, dst)
	case *ast.Logical:
		return g.logical(n, dst)
	case *ast.Unary:
		return g.unary(n, dst)
	case *ast.Update:
		return g.update(n, true, dst)
	case *ast.Assign:
		return g.assign(n, dst, true)
	case *ast.Conditional:
		d := g.dest(dst)
		els, end := g.newMark(), g.newMark()
		g.cond(n.Test, false, els)
		g.into(n.Cons, d)
		g.jump(bytecode.MakeR(bytecode.RJmp, 0, 0, 0, 0), end, false)
		g.bind(els)
		g.into(n.Alt, d)
		g.bind(end)
		return d
	case *ast.Sequence:
		mark := g.top
		for _, x := range n.Exprs[:len(n.Exprs)-1] {
			g.discard(x)
			g.top = mark
		}
		return g.expr(n.Exprs[len(n.Exprs)-1], dst)
	case *ast.Member:
		return g.member(n, dst)
	case *ast.Call:
		mark := g.top
		return g.freeAbove(mark, g.call(n, dst))
	case *ast.New:
		mark := g.top
		return g.freeAbove(mark, g.newExpr(n, dst))
	case *ast.ObjectLit:
		return g.object(n, dst)
	case *ast.ArrayLit:
		return g.array(n, dst)
	case *ast.FuncLit:
		d := g.dest(dst)
		g.closure(n, d)
		return d
	case *ast.BigIntLit:
		return g.bigInt(n, dst)
	case *ast.TemplateLit:
		return g.template(n, dst)
	case *ast.TaggedTemplate:
		return g.taggedTemplate(n, dst)
	case *ast.OptionalChain:
		return g.optionalChain(n, dst)
	case *ast.Yield:
		return g.yieldExpr(n, dst)
	case *ast.Await:
		return g.awaitExpr(n, dst)
	case *regExpr:
		return g.place(n.reg, dst)
	case *ast.ImportMeta:
		d := g.dest(dst)
		g.cold(bytecode.RImportMeta, d, 0, 0)
		return d
	}
	g.fail(fmt.Sprintf("an expression the backend does not compile (%T)", e))
	return g.dest(dst)
}

// place is a value in register r, moved to dst if there is one.
func (g *gen) place(r, dst int) int {
	if dst < 0 || dst == r {
		return r
	}
	g.emit(bytecode.MakeR(bytecode.RMove, 0, r16(dst), r16(r), 0))
	return dst
}

// isNullish reports whether e is the literal null.
func isNullish(e ast.Expr) bool {
	_, ok := e.(*ast.NullLit)
	return ok
}

func smallInt(v float64) (int32, bool) {
	i := int32(v)
	return i, float64(i) == v && !(v == 0 && math.Signbit(v))
}

// numberLit is the value of e where it is a number literal, or the
// negation of one: -1 is a unary minus of 1 in the AST, and an operand as
// much a constant as 1.
func numberLit(e ast.Expr) (float64, bool) {
	switch n := e.(type) {
	case *ast.NumberLit:
		return n.Value, true
	case *ast.Unary:
		if lit, ok := n.Operand.(*ast.NumberLit); ok && n.Op == ast.OpSub {
			return -lit.Value, true
		}
	}
	return 0, false
}

// constant loads v, a value the compile knows (fold), as the literal of
// it would be.
func (g *gen) constant(v fold.Const, dst int) int {
	if v.Kind == fold.Number {
		return g.number(v.Num, dst)
	}
	d := g.dest(dst)
	switch v.Kind {
	case fold.String:
		if v.Str == "" {
			g.emit(bytecode.MakeR(bytecode.RLoadEmpty, 0, r16(d), 0, 0))
		} else {
			g.emit(bytecode.MakeRBC(bytecode.RLoadConst, 0, r16(d), g.constIdx(bytecode.Constant{Kind: bytecode.ConstString, Str: v.Str})))
		}
	case fold.Bool:
		op := bytecode.RLoadFalse
		if v.Bool {
			op = bytecode.RLoadTrue
		}
		g.emit(bytecode.MakeR(op, 0, r16(d), 0, 0))
	case fold.Null:
		g.emit(bytecode.MakeR(bytecode.RLoadNull, 0, r16(d), 0, 0))
	case fold.BigInt:
		g.emit(bytecode.MakeRBC(bytecode.RLoadConst, 0, r16(d), g.constIdx(bytecode.Constant{Kind: bytecode.ConstBigInt, Str: v.Str})))
	default:
		g.emit(bytecode.MakeR(bytecode.RLoadUndef, 0, r16(d), 0, 0))
	}
	return d
}

// foldsVoid reports whether void's operand e is a value the compile
// knows, which runs nothing and is not evaluated: a literal, or an
// operator that folds (fold).
func foldsVoid(e ast.Expr) bool {
	switch e.(type) {
	case *ast.NumberLit, *ast.StringLit, *ast.BoolLit, *ast.NullLit, *ast.BigIntLit:
		return fold.On(fold.Unary)
	}
	_, ok := fold.Value(e)
	return ok
}

func imm16(e ast.Expr) (int32, bool) {
	n, ok := numberLit(e)
	if !ok {
		return 0, false
	}
	i, ok := smallInt(n)
	return i, ok && i >= -1<<15 && i < 1<<15
}

func (g *gen) number(v float64, dst int) int {
	d := g.dest(dst)
	if i, ok := smallInt(v); ok {
		g.emit(bytecode.MakeRBC(bytecode.RLoadInt, 0, r16(d), uint32(i)))
		return d
	}
	g.emit(bytecode.MakeRBC(bytecode.RLoadConst, 0, r16(d), g.constIdx(bytecode.Constant{Kind: bytecode.ConstNumber, Num: v})))
	return d
}

func (g *gen) ident(n *ast.Ident, dst int) int {
	res, ok := g.rec.ReadOf(n)
	if !ok {
		g.fail("a name the record does not resolve")
		return g.dest(dst)
	}
	switch res.Kind {
	case ResWith:
		return g.withIdent(n, dst)
	case ResLocal, ResLocalCheck:
		if g.fn.ForwardsArguments && g.isArguments(n) {
			// Never made: only apply_args hands the arguments on.
			g.fail("the arguments object of a function that forwards it")
			return g.dest(dst)
		}
		if k := g.farOf(res.Index); k >= 0 {
			d := g.dest(dst)
			g.movFar(d, k)
			return d
		}
		r := int(g.slotReg[res.Index])
		if res.Kind == ResLocalCheck {
			g.at(int(n.Start))
			g.checkRef(r, res.Index)
		}
		g.freeze(n, r)
		return g.place(r, dst)
	case ResUpval:
		d := g.dest(dst)
		g.emit(bytecode.MakeRBC(bytecode.RGetUpval, 0, r16(d), res.Index))
		g.freeze(n, d)
		return d
	case ResUpvalCheck:
		d := g.dest(dst)
		g.at(int(n.Start))
		g.emit(bytecode.MakeRBC(bytecode.RGetUpvalCheck, 0, r16(d), res.Index))
		return d
	case ResGlobal:
		d := g.dest(dst)
		g.at(int(n.Start))
		g.far(g.emit(bytecode.MakeR(bytecode.RGetGlobal, 0, r16(d), g.name16(n.Name), g.globalSite(bytecode.RGetGlobal, 0, n.Name))), n.Name)
		return d
	case ResCallee:
		return g.place(regCallee, dst)
	case ResLiteral:
		if res.Lit == nil {
			d := g.dest(dst)
			g.emit(bytecode.MakeR(bytecode.RLoadUndef, 0, r16(d), 0, 0))
			return d
		}
		return g.expr(res.Lit, dst)
	}
	g.fail("a name the backend does not read")
	return g.dest(dst)
}

// typeofOperand compiles typeof's operand e: a name that resolves nowhere,
// which the record does not resolve, read as get_global_opt, which does
// not throw for an undeclared global.
func (g *gen) typeofOperand(e ast.Expr) int {
	id, ok := e.(*ast.Ident)
	if !ok {
		return g.expr(e, -1)
	}
	if g.withs[g.rec.keyOf(id)] != nil {
		g.probeOp(id, bytecode.OpWithTypeof)
		d := g.alloc()
		g.probed(id, bytecode.RWithGet, d, func() { g.place(g.typeofOperand(id), d) })
		return d
	}
	if _, ok := g.rec.ReadOf(id); ok {
		return g.expr(e, -1)
	}
	d := g.alloc()
	g.at(int(id.Start))
	g.far(g.emit(bytecode.MakeR(bytecode.RGetGlobalOpt, 0, r16(d), g.name16(id.Name), 0)), id.Name)
	return d
}

// globalSite is a cache site of op, a global's read, check or write, a
// strict one's X among them, whose operand names the global; or 0, no
// site, where there is none to be had (site16).
func (g *gen) globalSite(op bytecode.ROp, x uint8, name string) uint16 {
	return g.site16(siteKey{op: op, x: x, name: g.nameIdx(name)})
}

var binOps = [ast.OpCount]bytecode.Op{
	ast.OpAdd: bytecode.OpAdd, ast.OpSub: bytecode.OpSub, ast.OpMul: bytecode.OpMul, ast.OpDiv: bytecode.OpDiv, ast.OpMod: bytecode.OpMod,
	ast.OpPow: bytecode.OpPow, ast.OpBitAnd: bytecode.OpBitAnd, ast.OpBitOr: bytecode.OpBitOr, ast.OpBitXor: bytecode.OpBitXor,
	ast.OpShl: bytecode.OpShl, ast.OpShr: bytecode.OpShr, ast.OpUShr: bytecode.OpUShr,
	ast.OpEq: bytecode.OpEq, ast.OpNe: bytecode.OpNe, ast.OpStrictEq: bytecode.OpStrictEq, ast.OpStrictNe: bytecode.OpStrictNe,
	ast.OpLt: bytecode.OpLt, ast.OpLe: bytecode.OpLe, ast.OpGt: bytecode.OpGt, ast.OpGe: bytecode.OpGe,
}

// regOps are the operators of two registers with an operation of their own.
var regOps = [ast.OpCount]bytecode.ROp{
	ast.OpAdd: bytecode.RAdd, ast.OpSub: bytecode.RSub, ast.OpMul: bytecode.RMul,
	ast.OpBitAnd: bytecode.RBitAnd, ast.OpBitOr: bytecode.RBitOr, ast.OpBitXor: bytecode.RBitXor,
	ast.OpShl: bytecode.RShl, ast.OpShr: bytecode.RShr, ast.OpUShr: bytecode.RUShr,
}

// immOps are the operators of a register and an immediate with one.
var immOps = [ast.OpCount]bytecode.ROp{
	ast.OpAdd: bytecode.RAddI, ast.OpSub: bytecode.RSubI, ast.OpMul: bytecode.RMulI,
	ast.OpBitAnd: bytecode.RAndI, ast.OpBitOr: bytecode.ROrI, ast.OpBitXor: bytecode.RXorI,
	ast.OpShl: bytecode.RShlI, ast.OpShr: bytecode.RShrI, ast.OpUShr: bytecode.RUShrI,
}

func (g *gen) binary(n *ast.Binary, dst int) int {
	if n.Op == ast.OpAdd {
		if d, ok := g.stringChain(n, dst); ok {
			return d
		}
	}
	if n.Op == ast.OpBitOr {
		if v, ok := numberLit(n.Right); ok && v == 0 {
			if d, ok := g.orZero(n, dst); ok {
				return d
			}
		}
	}
	switch n.Op {
	case ast.OpInstanceOf, ast.OpIn:
		if pn, ok := n.Left.(*ast.PrivateName); ok {
			return g.privateIn(pn, n.Right, int(n.Start), dst)
		}
		a := g.guard(g.expr(n.Left, -1), n.Right)
		b := g.expr(n.Right, -1)
		d := g.dest(dst)
		g.at(int(n.Start))
		if n.Op == ast.OpIn {
			g.emit(bytecode.MakeR(bytecode.RIn, 0, r16(d), r16(a), r16(b)))
			return d
		}
		at := g.emit(bytecode.MakeR(bytecode.RInstanceOf, 0, r16(d), r16(a), r16(b)))
		g.auxSite(at)
		return d
	}
	op := binOps[n.Op]
	if op == 0 {
		g.fail("the operator " + n.Op.String())
		return g.dest(dst)
	}
	if _, isCmp := g.compareJump(n.Op, true); isCmp {
		// A comparison's value, through its compare-and-branch, whose fast
		// path the generic operator has not: load true, branch over the
		// load of false.
		d := g.dest(dst)
		if g.isBinding(d) {
			d = g.alloc()
		}
		done := g.newMark()
		yes := g.newMark()
		g.cond(n, true, yes)
		g.emit(bytecode.MakeR(bytecode.RLoadFalse, 0, r16(d), 0, 0))
		g.jump(bytecode.MakeR(bytecode.RJmp, 0, 0, 0, 0), done, false)
		g.bind(yes)
		g.emit(bytecode.MakeR(bytecode.RLoadTrue, 0, r16(d), 0, 0))
		g.bind(done)
		return g.place(d, dst)
	}
	return g.operate(n.Op, op, n.Left, n.Right, -1, dst, int(n.Start))
}

// orZero compiles n, x | 0, where its | can be left out or made one with
// the operator under it, and reports false, having emitted nothing,
// elsewhere:
//
//   - (x + y) | 0 and (x - y) | 0 are one add_i32 or sub_i32, and
//     (x + k) | 0 and (x - k) | 0, k of 16 bits, one add_imm_i32: the
//     operands evaluated as operate evaluates them, the instruction placed
//     at the + or the -, whose errors are its own, and the |'s position
//     kept for a pc past the code's (Aux), where a BigInt sum's TypeError
//     is placed. A + of a string chain, which is a string, is left alone;
//   - x | 0 whose x is a bitwise operator of which an operand is a number
//     literal or a >>> -- (b ^ (a >>> 7)) | 0, (x & 255) | 0 -- is x: such
//     an operator's result is an int32 Number, or it threw, as a BigInt
//     operand mixed with a Number throws, so the | 0 changes nothing. Of
//     two operands of unknown type it is not, as (a ^ b) | 0 of two
//     BigInts throws at the |.
func (g *gen) orZero(n *ast.Binary, dst int) (int, bool) {
	inner, ok := n.Left.(*ast.Binary)
	if !ok {
		return 0, false
	}
	switch inner.Op {
	case ast.OpBitAnd, ast.OpBitOr, ast.OpBitXor, ast.OpShl, ast.OpShr:
		if int32Operand(inner.Left) || int32Operand(inner.Right) {
			return g.expr(inner, dst), true
		}
		return 0, false
	case ast.OpAdd, ast.OpSub:
	default:
		return 0, false
	}
	if inner.Op == ast.OpAdd && hasStringPart(inner) {
		return 0, false
	}
	mark := g.top
	a := g.guard(g.expr(inner.Left, -1), inner.Right)
	var at int
	if k, ok := imm16(inner.Right); ok && (inner.Op == ast.OpAdd || k != -1<<15) {
		x := uint8(0)
		if inner.Op == ast.OpSub {
			k, x = -k, bytecode.RAddII32Sub
		}
		d := g.result(mark, dst)
		g.at(int(inner.Start))
		at = g.emit(bytecode.MakeR(bytecode.RAddII32, x, r16(d), r16(a), uint16(int16(k))))
		g.storeAt(at, int(n.Start))
		return d, true
	}
	b := g.expr(inner.Right, -1)
	d := g.result(mark, dst)
	op := bytecode.RAddI32
	if inner.Op == ast.OpSub {
		op = bytecode.RSubI32
	}
	g.at(int(inner.Start))
	at = g.emit(bytecode.MakeR(op, 0, r16(d), r16(a), r16(b)))
	g.storeAt(at, int(n.Start))
	return d, true
}

// int32Operand reports whether e, a bitwise operator's operand, makes
// the operator's result a Number: a number literal, or a >>>, whose
// result is one or which threw.
func int32Operand(e ast.Expr) bool {
	if _, ok := numberLit(e); ok {
		return true
	}
	b, ok := e.(*ast.Binary)
	return ok && b.Op == ast.OpUShr
}

// hasStringPart reports whether e, a + chain, has a string literal or a
// template among its operands: a sum that is a string, which stringChain
// may compile as a concat.
func hasStringPart(e ast.Expr) bool {
	switch n := e.(type) {
	case *ast.StringLit, *ast.TemplateLit:
		return true
	case *ast.Binary:
		return n.Op == ast.OpAdd && (hasStringPart(n.Left) || hasStringPart(n.Right))
	}
	return false
}

// storeAt keeps pos for the instruction at pc, for a pc past the code's
// that finish gives its Aux: where an error of a second operator the
// instruction makes, a store's or a | 0's, is placed.
func (g *gen) storeAt(pc, pos int) {
	g.stores = append(g.stores, pcI32{pc: pc, v: int32(pos)})
}

// operate is left op right into dst; a is left's register, where it has
// been evaluated already (a compound assignment's target), or -1.
func (g *gen) operate(bop ast.Op, op bytecode.Op, left, right ast.Expr, a, dst, pos int) int {
	mark := g.top
	var x bytecode.ArithMarks
	if bop == ast.OpMul && a < 0 {
		// k * x as x * k, an immediate's: ToNumeric of a literal runs
		// nothing, the product commutes, -0 and NaN alike, and a BigInt x
		// throws the same TypeError either way. Not +'s, of strings.
		if _, ok := imm16(left); ok {
			if _, ok := imm16(right); !ok {
				left, right = right, left
			}
		}
	}
	if a < 0 {
		a = g.guard(g.expr(left, -1), right)
		if g.fresh(left, a) {
			x |= bytecode.RArithFreshB
		}
	}
	if imm, ok := imm16(right); ok {
		if rop := immOps[bop]; rop != 0 {
			d := g.result(mark, dst)
			g.at(pos)
			g.emit(bytecode.MakeR(rop, 0, r16(d), r16(a), uint16(int16(imm))))
			return d
		}
	}
	b := g.expr(right, -1)
	if g.fresh(right, b) {
		x |= bytecode.RArithFreshC
	}
	d := g.result(mark, dst)
	g.at(pos)
	if rop := regOps[bop]; rop != 0 {
		at := g.emit(bytecode.MakeR(rop, 0, r16(d), r16(a), r16(b)).WithArithMarks(x))
		if g.isBinding(d) {
			// Into a binding's register, which may hold its values
			// alone (markSole).
			g.ownCands = append(g.ownCands, at)
		}
	} else {
		g.emit(bytecode.MakeR(bytecode.RBin, uint8(op), r16(d), r16(a), r16(b)))
	}
	return d
}

// fresh reports whether r, the register e was just evaluated into, holds
// a result of arithmetic nothing else has: e is an arithmetic or bitwise
// operator of two operands, or a negation, compiled straight into r, a
// temporary, by the instruction emitted last. An operator of a BigInt
// may give the block of such an operand back once it has made its own
// result (the VM's bigRelease). A conditional or anything else whose
// last instruction is an arithmetic one may leave another value in r.
func (g *gen) fresh(e ast.Expr, r int) bool {
	switch n := e.(type) {
	case *ast.Binary:
		switch n.Op {
		case ast.OpAdd, ast.OpSub, ast.OpMul, ast.OpDiv, ast.OpMod, ast.OpPow,
			ast.OpBitAnd, ast.OpBitOr, ast.OpBitXor, ast.OpShl, ast.OpShr, ast.OpUShr:
		default:
			return false
		}
	case *ast.Unary:
		if n.Op != ast.OpSub && n.Op != ast.OpBitNot {
			return false
		}
	default:
		return false
	}
	if g.isBinding(r) || r < regParams || len(g.code) == 0 {
		return false
	}
	w := g.code[len(g.code)-1]
	if int(w.A()) != r {
		return false
	}
	switch w.Op() {
	case bytecode.RAdd, bytecode.RSub, bytecode.RMul, bytecode.RBin,
		bytecode.RBitAnd, bytecode.RBitOr, bytecode.RBitXor, bytecode.RShl, bytecode.RShr, bytecode.RUShr, bytecode.RUnary:
		return true
	}
	return false
}

func (g *gen) logical(n *ast.Logical, dst int) int {
	if n.Op == ast.OpNullish {
		return g.nullish(n, dst)
	}
	d := g.dest(dst)
	end := g.newMark()
	g.into(n.Left, d)
	switch n.Op {
	case ast.OpAnd:
		g.jump(bytecode.MakeR(bytecode.RJmpF, 0, r16(d), 0, 0), end, false)
	case ast.OpOr:
		g.jump(bytecode.MakeR(bytecode.RJmpT, 0, r16(d), 0, 0), end, false)
	}
	g.into(n.Right, d)
	g.bind(end)
	return d
}

func (g *gen) unary(n *ast.Unary, dst int) int {
	switch n.Op {
	case ast.OpNot, ast.OpTypeof:
		// Of a value the compile knows -- typeof 1, !void 0; the parser
		// has folded ! of a literal -- the literal of its value
		// (fold.Value), at the operator's
		// position, where the operation would have been.
		if v, ok := fold.Value(n); ok {
			g.at(int(n.Start))
			return g.constant(v, dst)
		}
	case ast.OpVoid:
		if foldsVoid(n.Operand) {
			// void 0, minifiers' undefined: an operand that folds runs
			// nothing and is not evaluated.
			d := g.dest(dst)
			g.emit(bytecode.MakeR(bytecode.RLoadUndef, 0, r16(d), 0, 0))
			return d
		}
	}
	switch n.Op {
	case ast.OpSub:
		if v, ok := numberLit(n); ok {
			return g.number(v, dst)
		}
		return g.unaryOp(bytecode.OpNeg, n.Operand, dst, int(n.Start))
	case ast.OpAdd:
		return g.unaryOp(bytecode.OpPos, n.Operand, dst, int(n.Start))
	case ast.OpNot:
		return g.unaryOp(bytecode.OpNot, n.Operand, dst, int(n.Start))
	case ast.OpBitNot:
		return g.unaryOp(bytecode.OpBitNot, n.Operand, dst, int(n.Start))
	case ast.OpTypeof:
		a := g.typeofOperand(n.Operand)
		d := g.dest(dst)
		g.at(int(n.Start))
		g.emit(bytecode.MakeR(bytecode.RTypeof, 0, r16(d), r16(a), 0))
		return d
	case ast.OpDelete:
		switch o := n.Operand.(type) {
		case *ast.Member:
			return g.deleteMember(n, o, dst)
		case *ast.OptionalChain:
			if m, ok := o.Base.(*ast.Member); ok {
				return g.deleteChain(n, m, dst)
			}
		case *ast.Ident:
			return g.deleteName(n, o, dst)
		}
		// delete of anything but a property or a name is true, its
		// operand evaluated.
		g.discard(n.Operand)
		d := g.dest(dst)
		g.emit(bytecode.MakeR(bytecode.RLoadTrue, 0, r16(d), 0, 0))
		return d
	case ast.OpVoid:
		g.discard(n.Operand)
		d := g.dest(dst)
		g.emit(bytecode.MakeR(bytecode.RLoadUndef, 0, r16(d), 0, 0))
		return d
	}
	g.fail("the unary operator " + n.Op.String())
	return g.dest(dst)
}

// importPhase reports whether n is import(...), import.defer(...) or
// import.source(...), and which: the parser writes each as a call of a
// name no script can write (the walk's importPhase).
func importPhase(n *ast.Call) (int, bool) {
	id, ok := n.Callee.(*ast.Ident)
	if !ok {
		return 0, false
	}
	switch id.Name {
	case "import":
		return bytecode.ImportEvaluate, true
	case "import.defer":
		return bytecode.ImportDefer, true
	case "import.source":
		return bytecode.ImportSource, true
	}
	return 0, false
}

// importCall compiles an import call: its specifier and options in a
// window, the promise of the module made by import (cold), at the call's
// position.
func (g *gen) importCall(n *ast.Call, phase, dst int) int {
	argc := len(n.Args)
	if argc < 1 || argc > 2 || hasSpread(n.Args) {
		panic("regcomp: an import call of other than one or two arguments")
	}
	w := g.allocN(argc)
	for i, a := range n.Args {
		g.into(a, w+i)
	}
	d := g.dest(dst)
	g.at(n.TracePos())
	g.cold(bytecode.RImport, d, w, phase<<2|argc)
	return d
}

// deleteMember compiles delete o.k, delete o[k] and, inside an optional
// chain, delete o?.k.
func (g *gen) deleteMember(n *ast.Unary, m *ast.Member, dst int) int {
	if m.Optional {
		mm := *m
		mm.Optional = false
		mm.Object = g.optionalLink(m.Object)
		m = &mm
	}
	if _, isSuper := m.Object.(*ast.Super); isSuper {
		g.deleteSuper(n, m)
		d := g.dest(dst)
		g.emit(bytecode.MakeR(bytecode.RLoadTrue, 0, r16(d), 0, 0))
		return d
	}
	o := g.expr(m.Object, -1)
	var k int
	if m.Computed {
		o = g.guard(o, m.Property)
		k = g.expr(m.Property, -1)
	} else {
		name := memberName(m)
		k = g.alloc()
		g.emit(bytecode.MakeRBC(bytecode.RLoadConst, 0, r16(k), g.constIdx(bytecode.Constant{Kind: bytecode.ConstString, Str: name})))
	}
	d := g.dest(dst)
	g.at(int(n.Start))
	g.emit(bytecode.MakeR(bytecode.RDelete, g.strictMark(), r16(d), r16(o), r16(k)))
	return d
}

// deleteChain compiles delete of an optional chain's property, a?.b or
// a?.b.c: true where a link is nullish, as optionalChain's undefined.
func (g *gen) deleteChain(n *ast.Unary, m *ast.Member, dst int) int {
	saved := g.chain
	c := &chainCtx{nullish: g.newMark()}
	g.chain = c
	r := g.deleteMember(n, m, -1)
	g.chain = saved
	d := dst
	if d < 0 || g.isBinding(d) && d != r {
		d = g.alloc()
	}
	if r != d {
		g.emit(bytecode.MakeR(bytecode.RMove, 0, r16(d), r16(r), 0))
	}
	end := g.newMark()
	g.jump(bytecode.MakeR(bytecode.RJmp, 0, 0, 0, 0), end, false)
	g.bind(c.nullish)
	g.emit(bytecode.MakeR(bytecode.RLoadTrue, 0, r16(d), 0, 0))
	g.bind(end)
	return g.place(d, dst)
}

// deleteName compiles delete of a name, which sloppy code alone has:
// false for a binding, and for a global what deleting the property gives
// (delete_var), as the record resolves it.
func (g *gen) deleteName(n *ast.Unary, id *ast.Ident, dst int) int {
	res, ok := g.rec.ReadOf(id)
	if !ok {
		g.fail("a name the record does not resolve")
		return g.dest(dst)
	}
	d := g.dest(dst)
	switch res.Kind {
	case ResWith:
		g.probeOp(id, bytecode.OpWithDelete)
		g.probed(id, bytecode.RWithDelete, d, func() { g.deleteName(n, id, d) })
	case ResLocal, ResUpval:
		g.emit(bytecode.MakeR(bytecode.RLoadFalse, 0, r16(d), 0, 0))
	case ResGlobal:
		g.at(int(n.Start))
		g.far(g.emit(bytecode.MakeR(bytecode.RDeleteVar, 0, r16(d), g.name16(id.Name), 0)), id.Name)
	default:
		panic("regcomp: delete of a name resolved as " + fmt.Sprint(res.Kind))
	}
	return d
}

func (g *gen) unaryOp(op bytecode.Op, operand ast.Expr, dst, pos int) int {
	mark := g.top
	a := g.expr(operand, -1)
	d := g.result(mark, dst)
	g.at(pos)
	g.emit(bytecode.MakeR(bytecode.RUnary, uint8(op), r16(d), r16(a), 0))
	return d
}

// cond jumps to target where e's truthiness is when, and falls through
// otherwise.
func (g *gen) cond(e ast.Expr, when bool, target *mark) {
	mark := g.top
	defer func() { g.top = mark }()
	// A constant -- a literal, or an operator that folds, !0 -- is true
	// or false as the compile knows (fold.Test).
	if truthy, ok := fold.Test(e); ok {
		if truthy == when {
			g.jump(bytecode.MakeR(bytecode.RJmp, 0, 0, 0, 0), target, false)
		}
		return
	}
	switch n := e.(type) {
	case *ast.Unary:
		if n.Op == ast.OpNot {
			g.cond(n.Operand, !when, target)
			return
		}
	case *ast.BoolLit:
		if n.Value == when {
			g.jump(bytecode.MakeR(bytecode.RJmp, 0, 0, 0, 0), target, false)
		}
		return
	case *ast.Logical:
		switch {
		case n.Op == ast.OpAnd && when:
			skip := g.newMark()
			g.cond(n.Left, false, skip)
			g.cond(n.Right, true, target)
			g.bind(skip)
			return
		case n.Op == ast.OpAnd:
			g.cond(n.Left, false, target)
			g.cond(n.Right, false, target)
			return
		case n.Op == ast.OpOr && when:
			g.cond(n.Left, true, target)
			g.cond(n.Right, true, target)
			return
		case n.Op == ast.OpOr:
			skip := g.newMark()
			g.cond(n.Left, true, skip)
			g.cond(n.Right, false, target)
			g.bind(skip)
			return
		}
	case *ast.Binary:
		if n.Op == ast.OpStrictEq || n.Op == ast.OpStrictNe {
			other, literal := n.Left, n.Right
			if _, ok := n.Left.(*ast.BoolLit); ok {
				other, literal = n.Right, n.Left
			}
			if b, ok := literal.(*ast.BoolLit); ok {
				a := g.expr(other, -1)
				var x uint8
				if b.Value {
					x = 1
				}
				if (n.Op == ast.OpStrictEq) == when {
					x |= bytecode.RCmpTrue
				}
				g.at(int(n.Start))
				g.jump(bytecode.MakeR(bytecode.RJBool, x, r16(a), 0, 0), target, true)
				return
			}
			other = n.Left
			_, rightNull := n.Right.(*ast.NullLit)
			_, leftNull := n.Left.(*ast.NullLit)
			if leftNull {
				other = n.Right
			}
			if leftNull || rightNull {
				a := g.expr(other, -1)
				op := bytecode.RJNull
				if (n.Op == ast.OpStrictEq) != when {
					op = bytecode.RJNotNull
				}
				g.at(int(n.Start))
				g.jump(bytecode.MakeR(op, bytecode.RNullStrict, r16(a), 0, 0), target, true)
				return
			}
		}
		if n.Op == ast.OpEq || n.Op == ast.OpNe {
			// == null and != null: whether the value is null or undefined.
			other, isNull := n.Left, isNullish(n.Right)
			if !isNull {
				other, isNull = n.Right, isNullish(n.Left)
			}
			if isNull {
				a := g.expr(other, -1)
				op := bytecode.RJNull
				if (n.Op == ast.OpEq) != when {
					op = bytecode.RJNotNull
				}
				g.at(int(n.Start))
				g.jump(bytecode.MakeR(op, 0, r16(a), 0, 0), target, true)
				return
			}
		}
		if x, i, ok := g.typeofCompare(n); ok {
			// typeof x === "name": the type asked of x, with no string
			// made or compared.
			a := g.typeofOperand(x)
			flag := uint8(i)
			if (n.Op == ast.OpStrictEq || n.Op == ast.OpEq) == when {
				flag |= bytecode.RCmpTrue
			}
			g.at(int(n.Start))
			g.jump(bytecode.MakeR(bytecode.RJTypeof, flag, r16(a), 0, 0), target, true)
			return
		}
		if op, ok := g.compareJump(n.Op, when); ok {
			a := g.guard(g.expr(n.Left, -1), n.Right)
			g.at(int(n.Start))
			if imm, ok := imm16(n.Right); ok {
				g.jump(bytecode.MakeR(op+immOffset(op), 0, r16(a), uint16(int16(imm)), 0), target, true)
				return
			}
			if u, ok := g.upvalOperand(n.Right); ok {
				if uop, ok := upvalJump[op]; ok {
					g.jump(bytecode.MakeR(uop, 0, r16(a), uint16(u), 0), target, true)
					return
				}
			}
			b := g.expr(n.Right, -1)
			g.at(int(n.Start))
			g.jump(bytecode.MakeR(op, 0, r16(a), r16(b), 0), target, true)
			return
		}
	}
	if c, ok := e.(*ast.Call); ok {
		g.dead = c
	}
	r := g.expr(e, -1)
	if n, ok := e.(*ast.Binary); ok && n.Op == ast.OpInstanceOf {
		// cond alone consumes the result: the partner may branch without
		// materializing the boolean in this temporary.
		pc := len(g.code) - 1
		w := g.code[pc]
		if w.Op() == bytecode.RInstanceOf && int(w.A()) == r && !g.isBinding(r) {
			g.code[pc] = bytecode.MakeR(bytecode.RInstanceOfNext, w.X(), w.A(), w.B(), w.C())
			if pc > 0 && g.fn.Debug == nil {
				p := g.code[pc-1]
				if p.Op() == bytecode.RGetGlobal && p.A() == w.C() && p.A() != w.B() && !g.isBinding(int(p.A())) {
					g.code[pc-1] = bytecode.MakeR(bytecode.RGetGlobalInstanceOf, p.X(), p.A(), p.B(), p.C())
				}
			}
		}
	}
	op := bytecode.RJmpF
	if when {
		op = bytecode.RJmpT
	}
	g.jump(bytecode.MakeR(op, 0, r16(r), 0, 0), target, false)
}

// upvalJump is the compare-and-branch of a register with an upvalue for
// each one of two registers that has one: a loop's bound a closure
// captures, read in the comparison rather than into a register first.
var upvalJump = map[bytecode.ROp]bytecode.ROp{
	bytecode.RJLt: bytecode.RJLtU, bytecode.RJNLt: bytecode.RJNLtU,
	bytecode.RJLe: bytecode.RJLeU, bytecode.RJNLe: bytecode.RJNLeU,
}

// upvalOperand is the upvalue e reads, where e is a name whose read is an
// upvalue's, which needs no check of its dead zone.
func (g *gen) upvalOperand(e ast.Expr) (uint32, bool) {
	id, ok := e.(*ast.Ident)
	if !ok {
		return 0, false
	}
	res, ok := g.rec.ReadOf(id)
	if !ok || res.Kind != ResUpval || res.Index >= limit16 {
		return 0, false
	}
	return res.Index, true
}

// compareJump is the register form of the compare-and-branch that jumps
// when the comparison text is when.
func (g *gen) compareJump(op ast.Op, when bool) (bytecode.ROp, bool) {
	var yes, no bytecode.ROp
	switch op {
	case ast.OpLt:
		yes, no = bytecode.RJLt, bytecode.RJNLt
	case ast.OpLe:
		yes, no = bytecode.RJLe, bytecode.RJNLe
	case ast.OpGt:
		yes, no = bytecode.RJGt, bytecode.RJNGt
	case ast.OpGe:
		yes, no = bytecode.RJGe, bytecode.RJNGe
	case ast.OpStrictEq:
		yes, no = bytecode.RJSEq, bytecode.RJSNe
	case ast.OpStrictNe:
		yes, no = bytecode.RJSNe, bytecode.RJSEq
	case ast.OpEq:
		yes, no = bytecode.RJEq, bytecode.RJNe
	case ast.OpNe:
		yes, no = bytecode.RJNe, bytecode.RJEq
	default:
		return 0, false
	}
	if when {
		return yes, true
	}
	return no, true
}

// immOffset is how far a compare-and-branch's immediate form is from its
// register form.
func immOffset(op bytecode.ROp) bytecode.ROp {
	switch op {
	case bytecode.RJSEq, bytecode.RJSNe:
		return bytecode.RJSEqI - bytecode.RJSEq
	case bytecode.RJEq, bytecode.RJNe:
		return bytecode.RJEqI - bytecode.RJEq
	}
	return bytecode.RJLtI - bytecode.RJLt
}

// --- stores ---------------------------------------------------------------

// runsNoCode reports whether e's value is made without throwing or running
// a script's code: a literal, a function expression, or a read of a binding
// that needs no check of its initialisation.
func (g *gen) runsNoCode(e ast.Expr) bool {
	switch n := e.(type) {
	case *ast.NumberLit, *ast.StringLit, *ast.BoolLit, *ast.NullLit, *ast.FuncLit:
		return true
	case *ast.Ident:
		res, ok := g.rec.ReadOf(n)
		return ok && (res.Kind == ResLocal || res.Kind == ResUpval || res.Kind == ResLiteral && res.Lit == nil) &&
			!(g.fn.ForwardsArguments && g.isArguments(n))
	}
	_, ok := numberLit(e)
	return ok
}

// settled reports whether e's value is made without running code (runsNoCode)
// and is the same whatever code runs before it: not the read of a binding
// something else may write.
func (g *gen) settled(e ast.Expr) bool {
	if !g.runsNoCode(e) {
		return false
	}
	id, ok := e.(*ast.Ident)
	if !ok {
		return true
	}
	switch res := g.rec.readRes(id); res.Kind {
	case ResLocal:
		return !g.othersWrite(int(res.Index))
	case ResUpval:
		u := &g.fn.Upvalues[res.Index]
		return !u.Mutable || u.ByValue || u.FuncSelf
	case ResLiteral:
		return true
	}
	return false
}

// storeIdent stores value into the binding id names, and returns the
// register of what it stored, whose value, where keep says so, is used
// after the store (kept).
func (g *gen) storeIdent(id *ast.Ident, value ast.Expr, keep bool) int {
	res, ok := g.rec.WriteOf(id)
	if !ok {
		g.fail("a store the record does not resolve")
		return 0
	}
	switch res.Kind {
	case ResWith:
		return g.withAssign(id, value, keep)
	case ResLocal, ResLocalInit:
		if k := g.farOf(res.Index); k >= 0 {
			v := g.expr(value, -1)
			g.movToFar(k, v)
			return v
		}
		r := int(g.slotReg[res.Index])
		g.into(value, r)
		return r
	case ResLocalCheck:
		// A binding in its dead zone throws as it is set, after the value
		// is made.
		v := g.expr(value, -1)
		g.storeValue(id, v)
		return v
	case ResUpval:
		v := g.expr(value, -1)
		g.emit(bytecode.MakeRBC(bytecode.RSetUpval, 0, r16(v), res.Index))
		return v
	case ResUpvalCheck:
		v := g.expr(value, -1)
		g.storeValue(id, v)
		return v
	case ResGlobal:
		var strict uint8
		if g.strict() {
			// Whether the name resolves is settled before the value is
			// evaluated: a value that
			// runs no code cannot change the answer, and the store asks it
			// (set_global_strict's folding, foldGlobalCheck).
			if !g.runsNoCode(value) {
				// Settled before the value runs, reported after it
				// (check_global_ref and assert_resolved).
				ok := g.alloc()
				g.at(int(id.Start))
				name := g.name16(id.Name)
				g.far(g.emit(bytecode.MakeR(bytecode.RCheckGlobalRef, 0, r16(ok), name, g.globalSite(bytecode.RCheckGlobalRef, 0, id.Name))), id.Name)
				v := g.kept(g.expr(value, -1), keep)
				g.at(int(id.Start))
				g.far(g.emit(bytecode.MakeR(bytecode.RAssertResolved, 0, r16(ok), name, 0)), id.Name)
				g.far(g.emit(bytecode.MakeR(bytecode.RSetGlobal, g.strictMark(), r16(v), name, g.globalSite(bytecode.RSetGlobal, g.strictMark(), id.Name))), id.Name)
				return v
			}
			strict = bytecode.RSetGlobalAsk
		}
		v := g.kept(g.expr(value, -1), keep)
		g.at(int(id.Start))
		g.far(g.emit(bytecode.MakeR(bytecode.RSetGlobal, strict|g.strictMark(), r16(v), g.name16(id.Name), g.globalSite(bytecode.RSetGlobal, strict|g.strictMark(), id.Name))), id.Name)
		return v
	case ResGlobalVar:
		// A var's store: the var exists, and the store is set_global's
		// whatever the code's strictness.
		v := g.expr(value, -1)
		g.at(int(id.Start))
		g.far(g.emit(bytecode.MakeR(bytecode.RSetGlobal, g.strictMark(), r16(v), g.name16(id.Name), g.globalSite(bytecode.RSetGlobal, g.strictMark(), id.Name))), id.Name)
		return v
	case ResGlobalLexInit, ResModuleLexInit:
		v := g.expr(value, -1)
		g.lexInit(res.Kind, id.Name, v, int(id.Start))
		return v
	case ResIgnore:
		return g.expr(value, -1)
	case ResConstAssign:
		v := g.expr(value, -1)
		g.assignConst(id)
		return v
	}
	g.fail("a store the backend does not compile")
	return 0
}

// freeze emits str_freeze of r, the read n, where the walk marks the read
// (Record.NoteFreeze): the binding is one an append grows, and what reads it
// here may keep what it read. A read the register form makes no value of
// -- a compare's operand, a step -- keeps nothing and is not frozen.
func (g *gen) freeze(n *ast.Ident, r int) {
	if g.rec.Frozen(n) {
		g.emit(bytecode.MakeR(bytecode.RStrFreeze, 0, r16(r), 0, 0))
	}
}

// appendLocal compiles n, an append to a local whose value nothing uses
// (Record's Appends), as append, and returns the local's register and
// whether it did.
func (g *gen) appendLocal(n *ast.Assign, operand ast.Expr) (int, bool) {
	id, ok := n.Target.(*ast.Ident)
	if !ok {
		return 0, false
	}
	res, ok := g.rec.WriteOf(id)
	if !ok || res.Kind != ResLocal || int(res.Index) >= len(g.slotReg) || g.slotReg[res.Index] < 0 || g.farOf(res.Index) >= 0 {
		return 0, false
	}
	r := int(g.slotReg[res.Index])
	v := g.expr(operand, -1)
	pos := n.Pos()
	if n.Op == ast.OpAssign {
		pos = n.Value.Pos()
	}
	g.at(pos)
	var direction uint8
	if n.Op == ast.OpAssign && n.Value.(*ast.Binary).Left == operand {
		direction = bytecode.RAppendPrefix
	}
	g.emit(bytecode.MakeR(bytecode.RAppend, direction, r16(r), r16(v), 0))
	return r, true
}

func (g *gen) assign(n *ast.Assign, dst int, keep bool) int {
	if call, ok := n.Target.(*ast.Call); ok {
		// Sloppy code's assignment to a call, of any operator: the value
		// is never made.
		return g.place(g.callTarget(call, int(n.Start)), dst)
	}
	if operand := g.rec.AppendOf(n); !keep && dst < 0 && operand != nil {
		if r, ok := g.appendLocal(n, operand); ok {
			return r
		}
	}
	if n.Op == ast.OpAssign {
		switch t := n.Target.(type) {
		case *ast.Ident:
			r := g.storeIdent(t, n.Value, keep)
			return g.place(r, dst)
		case *ast.ArrayPattern, *ast.ObjectPattern:
			v := g.patternSource(n.Value)
			g.pattern(t, v, false)
			return g.place(v, dst)
		case *ast.Member:
			if special(t) {
				return g.specialStore(t, n.Value, dst)
			}
			o := g.expr(t.Object, -1)
			if t.Computed {
				o = g.guard(o, t.Property, n.Value)
				if k, ok := imm16(t.Property); ok && k >= 0 {
					v := g.kept(g.expr(n.Value, -1), keep)
					g.at(int(n.Start))
					g.setIndexI(o, k, v)
					return g.place(v, dst)
				}
				k := g.guard(g.expr(t.Property, -1), n.Value)
				// The value made in the place the assignment's own value
				// goes, where the store reads nothing there and nothing sees
				// it there early: lastX = x[i] = e, with no move after the
				// store.
				into := -1
				if dst >= 0 && dst != o && dst != k && g.unseen(dst) && g.direct(n.Value, dst) {
					into = dst
				}
				v := g.kept(g.expr(n.Value, into), keep)
				g.at(int(n.Start))
				g.setIndex(o, k, v)
				return g.place(v, dst)
			}
			o = g.guard(o, n.Value)
			name := memberName(t)
			v := g.kept(g.expr(n.Value, -1), keep)
			g.at(int(n.Start))
			g.setProp(o, v, name)
			return g.place(v, dst)
		}
		panic(fmt.Sprintf("regcomp: an assignment target %T", n.Target))
	}
	switch n.Op {
	case ast.OpOrAssign, ast.OpAndAssign, ast.OpNullishAssign:
		return g.logicalAssign(n, dst)
	}
	bop := n.Op.BinaryOp()
	op := binOps[bop]
	if op == 0 {
		panic("regcomp: an assignment operator " + n.Op.String())
	}
	switch t := n.Target.(type) {
	case *ast.Ident:
		res := g.rec.writeRes(t)
		if res.Kind == ResLocal && g.farOf(res.Index) < 0 {
			r := int(g.slotReg[res.Index])
			if rr := g.rec.readRes(t); rr.Kind != ResLocal || rr.Index != res.Index {
				g.fail("a compound assignment's read")
				return 0
			}
			a := g.guard(r, n.Value)
			g.operate(bop, op, nil, n.Value, a, r, int(n.Start))
			return g.place(r, dst)
		}
		old := g.guard(g.readForWrite(t, -1), n.Value)
		v := g.operate(bop, op, nil, n.Value, old, -1, int(n.Start))
		if res.Kind == ResUpval && !keep && dst < 0 && n.Op == ast.OpAddAssign && g.rec.AppendOf(n) != nil {
			// An append to an upvalue the walk found one (Record.NoteAppend):
			// the add marked, which grows the string the
			// binding alone holds in place.
			if last := len(g.code) - 1; g.code[last].Op() == bytecode.RAdd && g.code[last].A() == uint16(v) {
				w := g.code[last]
				g.code[last] = bytecode.MakeR(bytecode.RAdd, bytecode.RAddAppend, w.A(), w.B(), w.C())
			}
		}
		g.storeValue(t, v)
		return g.place(v, dst)
	case *ast.Member:
		if special(t) {
			return g.specialCompound(t, bop, op, n.Value, int(n.Start), dst)
		}
		// The property's read, before the value and the store, may run a
		// getter.
		o := g.expr(t.Object, -1)
		var k int
		var name string
		if t.Computed {
			o = g.guardCode(o, t.Property, n.Value)
			k = g.key(t, g.guardCode(g.expr(t.Property, -1), n.Value), o)
		} else {
			o = g.guardCode(o, n.Value)
			name = memberName(t)
		}
		cur := g.alloc()
		g.at(t.Property.Pos())
		if t.Computed {
			g.emit(bytecode.MakeR(bytecode.RGetIndex, 0, r16(cur), r16(o), r16(k)))
		} else {
			g.getNamed(bytecode.RGetProp, cur, o, name)
		}
		v := g.operate(bop, op, nil, n.Value, cur, cur, int(n.Start))
		g.at(int(n.Start))
		if t.Computed {
			g.setIndex(o, k, v)
		} else {
			g.setProp(o, v, name)
		}
		return g.place(v, dst)
	}
	panic(fmt.Sprintf("regcomp: a compound assignment target %T", n.Target))
}

// callTarget compiles call, which sloppy code assigned to, updated or
// named as a for-in or for-of head's target: the call is made, and then the assignment is a
// ReferenceError, at position pos. The call's value, in the register it
// returns, stands for the expression's on the path nothing reaches.
func (g *gen) callTarget(call *ast.Call, pos int) int {
	r := g.expr(call, -1)
	g.at(pos)
	g.far(g.cold(bytecode.RThrowRef, 0, int(g.name16("invalid assignment target")), 0), "invalid assignment target")
	return r
}

// addProp compiles o.name += value, or, with value nil, o.name += imm, whose
// value is unused, as one add_prop: where value is a constant or a binding
// no one else writes, which reading the property first would not see
// change, so that reading it in the operation is the same.
func (g *gen) addProp(m *ast.Member, value ast.Expr, imm int32, pos int) bool {
	name, ok := propName(m)
	if !ok || g.strictMark() != 0 {
		return false
	}
	if _, isSuper := m.Object.(*ast.Super); isSuper {
		return false
	}
	var v int
	op := bytecode.RAddPropI
	if value != nil {
		if i, ok := imm16(value); ok {
			imm = i
		} else {
			id, isIdent := value.(*ast.Ident)
			if !isIdent {
				return false
			}
			res, ok := g.rec.ReadOf(id)
			if !ok || res.Kind != ResLocal || g.fn.Locals[res.Index].Captured || g.mapped(int(res.Index)) {
				return false
			}
			op = bytecode.RAddProp
		}
	}
	if g.sitesOut(op, name) {
		return false
	}
	o := g.expr(m.Object, -1)
	if op == bytecode.RAddProp {
		v = g.expr(value, -1)
	}
	g.at(pos)
	site := g.propSite(op, g.nameIdx(name))
	if op == bytecode.RAddProp {
		g.emit(bytecode.MakeR(op, 0, r16(o), r16(v), site))
	} else {
		// X says an update, ++ or --, which converts by ToNumeric where +=
		// adds as + does.
		x := uint8(0)
		if value == nil {
			x = 1
		}
		g.emit(bytecode.MakeR(op, x, r16(o), uint16(int16(imm)), site))
	}
	return true
}

// addIndex compiles o[k] += value and o[k]++ as addProp does o.name's, one
// add_index: the key in a register, or an index of 16 bits (add_index_k),
// and the value a binding no one else writes or a constant, an immediate
// where the key is in a register (add_index_imm).
func (g *gen) addIndex(m *ast.Member, value ast.Expr, imm int32, pos int) bool {
	if !m.Computed || g.strictMark() != 0 {
		return false
	}
	if _, isSuper := m.Object.(*ast.Super); isSuper {
		return false
	}
	x := uint8(0)
	valImm := value == nil
	if valImm {
		x = 1
	} else if i, ok := imm16(value); ok {
		imm, valImm = i, true
	} else {
		id, isIdent := value.(*ast.Ident)
		if !isIdent {
			return false
		}
		res, ok := g.rec.ReadOf(id)
		if !ok || res.Kind != ResLocal || g.fn.Locals[res.Index].Captured || g.mapped(int(res.Index)) {
			return false
		}
	}
	key, keyImm := imm16(m.Property)
	keyImm = keyImm && key >= 0
	o := g.expr(m.Object, -1)
	if !keyImm {
		o = g.guard(o, m.Property)
		k := g.expr(m.Property, -1)
		if valImm {
			g.readStore(m, pos, bytecode.MakeR(bytecode.RAddIndexI, x, r16(o), r16(k), uint16(int16(imm))))
			return true
		}
		v := g.expr(value, -1)
		g.readStore(m, pos, bytecode.MakeR(bytecode.RAddIndex, 0, r16(o), r16(k), r16(v)))
		return true
	}
	var v int
	if valImm {
		v = g.number(float64(imm), -1)
		if x != 0 && imm < 0 {
			// --: its step is in a register (bytecode's UpdateStep).
			x = bytecode.RAddIndexKDec
		}
	} else {
		v = g.expr(value, -1)
	}
	g.readStore(m, pos, bytecode.MakeR(bytecode.RAddIndexK, x, r16(o), r16(v), uint16(key)))
	return true
}

// readStore emits w, which reads m and stores to it: placed where V8
// places the read -- at m's key, or at m itself where the key is a
// literal (add_index_k), which V8 gives no position of its own -- with the
// store's position, the statement's, kept past the code (Aux), where an
// error of the store is placed.
func (g *gen) readStore(m *ast.Member, pos int, w bytecode.RInstr) {
	if w.Op() == bytecode.RAddIndexK {
		g.at(m.Pos())
	} else {
		g.at(m.Property.Pos())
	}
	at := g.emit(w)
	g.stores = append(g.stores, pcI32{pc: at, v: int32(pos)})
}

// readForWrite reads the binding a compound assignment or an update of
// id names, which the record may give the store's own resolution rather
// than a read of its own.
func (g *gen) readForWrite(id *ast.Ident, dst int) int {
	if w := g.withs[g.rec.keyOf(id)]; w != nil && g.rec.writeRes(id).Kind == ResWith {
		g.withRefFor(id)
		return g.refRead(id, g.withRefs[id], dst)
	}
	if _, ok := g.rec.ReadOf(id); ok {
		return g.ident(id, dst)
	}
	res := g.rec.writeRes(id)
	d := g.dest(dst)
	switch res.Kind {
	case ResUpval:
		g.emit(bytecode.MakeRBC(bytecode.RGetUpval, 0, r16(d), res.Index))
	case ResUpvalCheck:
		g.at(int(id.Start))
		g.emit(bytecode.MakeRBC(bytecode.RGetUpvalCheck, 0, r16(d), res.Index))
	case ResGlobal:
		g.at(int(id.Start))
		g.far(g.emit(bytecode.MakeR(bytecode.RGetGlobal, 0, r16(d), g.name16(id.Name), g.globalSite(bytecode.RGetGlobal, 0, id.Name))), id.Name)
	default:
		g.fail("a compound assignment's read")
	}
	return d
}

// storeValue stores register v into the binding id names.
func (g *gen) storeValue(id *ast.Ident, v int) {
	res := g.rec.writeRes(id)
	switch res.Kind {
	case ResWith:
		g.withStore(id, v)
	case ResLocal, ResLocalInit:
		if k := g.farOf(res.Index); k >= 0 {
			g.movToFar(k, v)
			return
		}
		g.emit(bytecode.MakeR(bytecode.RMove, 0, r16(int(g.slotReg[res.Index])), r16(v), 0))
	case ResLocalCheck:
		r := int(g.slotReg[res.Index])
		g.at(int(id.Start))
		g.checkRef(r, res.Index)
		if !g.fn.Locals[res.Index].Mutable {
			// A constant past its dead zone, as set_local_check finds it:
			// a switch case's, which the dead zone marks.
			g.far(g.emit(bytecode.MakeR(bytecode.RAssignConst, 0, 0, g.name16(id.Name), 0)), id.Name)
			return
		}
		g.emit(bytecode.MakeR(bytecode.RMove, 0, r16(r), r16(v), 0))
	case ResUpval:
		g.emit(bytecode.MakeRBC(bytecode.RSetUpval, 0, r16(v), res.Index))
	case ResUpvalCheck:
		g.at(int(id.Start))
		g.emit(bytecode.MakeRBC(bytecode.RSetUpvalCheck, 0, r16(v), res.Index))
	case ResGlobalVar:
		// A var's store: set_global whatever the code's strictness.
		g.at(int(id.Start))
		g.far(g.emit(bytecode.MakeR(bytecode.RSetGlobal, g.strictMark(), r16(v), g.name16(id.Name), g.globalSite(bytecode.RSetGlobal, g.strictMark(), id.Name))), id.Name)
	case ResGlobalLexInit, ResModuleLexInit:
		g.lexInit(res.Kind, id.Name, v, int(id.Start))
	case ResGlobal:
		// An update's or a compound assignment's store, after its read has
		// resolved the name: in strict code the store asks again, and a
		// binding the value's code deleted is a ReferenceError.
		var strict uint8
		if g.strict() {
			strict = bytecode.RSetGlobalAsk
		}
		g.at(int(id.Start))
		g.far(g.emit(bytecode.MakeR(bytecode.RSetGlobal, strict|g.strictMark(), r16(v), g.name16(id.Name), g.globalSite(bytecode.RSetGlobal, strict|g.strictMark(), id.Name))), id.Name)
	case ResConstAssign:
		g.assignConst(id)
	case ResIgnore:
	default:
		g.fail("a store the backend does not compile")
	}
}

// assignConst throws as an assignment to the constant id does.
func (g *gen) assignConst(id *ast.Ident) {
	g.at(int(id.Start))
	g.far(g.emit(bytecode.MakeR(bytecode.RAssignConst, 0, 0, g.name16(id.Name), 0)), id.Name)
}

func (g *gen) update(n *ast.Update, keep bool, dst int) int {
	step := bytecode.RInc
	if n.Op == ast.OpDec {
		step = bytecode.RDec
	}
	switch t := n.Operand.(type) {
	case *ast.Call:
		return g.place(g.callTarget(t, int(n.Start)), dst)
	case *ast.Ident:
		res := g.rec.writeRes(t)
		if res.Kind == ResLocal && g.farOf(res.Index) < 0 {
			r := int(g.slotReg[res.Index])
			g.at(int(n.Start))
			if !keep || n.Prefix {
				g.emit(bytecode.MakeR(step, 0, r16(r), r16(r), 0))
				return g.place(r, dst)
			}
			old := g.dest(dst)
			if old == r {
				old = g.alloc()
			}
			post := bytecode.RPostInc
			if step == bytecode.RDec {
				post = bytecode.RPostDec
			}
			g.emit(bytecode.MakeR(post, 0, r16(old), r16(r), 0))
			return g.place(old, dst)
		}
		cur := g.readForWrite(t, g.alloc())
		return g.stepped(n, cur, step, keep, dst, func(v int) { g.storeValue(t, v) })
	case *ast.Member:
		if special(t) {
			return g.specialUpdate(n, t, step, keep, dst)
		}
		// The property's read, before the store, may run a getter.
		o := g.expr(t.Object, -1)
		if t.Computed {
			o = g.guardCode(o, t.Property)
			cur := g.alloc()
			k := g.key(t, g.guardCode(g.expr(t.Property, -1)), o)
			g.at(int(t.Start))
			g.emit(bytecode.MakeR(bytecode.RGetIndex, 0, r16(cur), r16(o), r16(k)))
			return g.stepped(n, cur, step, keep, dst, func(v int) {
				g.at(int(n.Start))
				g.setIndex(o, k, v)
			})
		}
		o = g.guardCode(o)
		cur := g.alloc()
		name := memberName(t)
		g.at(int(t.Start))
		g.getNamed(bytecode.RGetProp, cur, o, name)
		return g.stepped(n, cur, step, keep, dst, func(v int) {
			g.at(int(n.Start))
			g.setProp(o, v, name)
		})
	}
	panic(fmt.Sprintf("regcomp: an update target %T", n.Operand))
}

// stepped is an update of the value in cur, stored by store.
func (g *gen) stepped(n *ast.Update, cur int, step bytecode.ROp, keep bool, dst int, store func(int)) int {
	g.at(int(n.Start))
	if keep && !n.Prefix {
		old := g.alloc()
		g.emit(bytecode.MakeR(bytecode.RUnary, uint8(bytecode.OpToNumeric), r16(old), r16(cur), 0))
		g.emit(bytecode.MakeR(step, 0, r16(cur), r16(old), 0))
		store(cur)
		return g.place(old, dst)
	}
	g.emit(bytecode.MakeR(step, 0, r16(cur), r16(cur), 0))
	store(cur)
	return g.place(cur, dst)
}

// --- properties, calls, literals ------------------------------------------

// memberName is the name of m, a member that is neither computed nor
// private: the parser gives such a member an identifier as its property,
// so anything else is the parser's bug.
func memberName(m *ast.Member) string {
	name, ok := propName(m)
	if !ok {
		panic("regcomp: a member's property that is not a name")
	}
	return name
}

func propName(m *ast.Member) (string, bool) {
	if m.Computed {
		return "", false
	}
	id, ok := m.Property.(*ast.Ident)
	if !ok {
		return "", false
	}
	return id.Name, true
}

// preStepped is the register and step of e where e is ++i or --i of a
// local i, which an element's read steps in place (RGetIndexPre).
func (g *gen) preStepped(e ast.Expr) (int, int8, bool) {
	return g.localStep(e, true)
}

// localStep is the register and step of e where e is an update of a local
// i, prefix or postfix as prefix says.
func (g *gen) localStep(e ast.Expr, prefix bool) (int, int8, bool) {
	u, ok := e.(*ast.Update)
	if !ok || u.Prefix != prefix {
		return 0, 0, false
	}
	id, ok := u.Operand.(*ast.Ident)
	if !ok {
		return 0, 0, false
	}
	res := g.rec.writeRes(id)
	if res.Kind != ResLocal || g.farOf(res.Index) >= 0 {
		return 0, 0, false
	}
	if u.Op == ast.OpDec {
		return int(g.slotReg[res.Index]), -1, true
	}
	return int(g.slotReg[res.Index]), 1, true
}

func (g *gen) member(n *ast.Member, dst int) int {
	if n.Optional {
		m := *n
		m.Optional = false
		m.Object = g.optionalLink(n.Object)
		return g.member(&m, dst)
	}
	if id, ok := n.Object.(*ast.Ident); ok {
		res := g.rec.readRes(id)
		if g.argAliases != nil && g.argAliases.reads[id.Start] {
			res = Res{Kind: ResLazyArgs, Index: g.argAliases.slot}
		}
		if res.Kind == ResLazyArgs {
			// The arguments read where they lie, the object's local
			// undefined until something makes it (arguments_index).
			a := int(g.slotReg[res.Index])
			if !n.Computed {
				d := g.dest(dst)
				g.at(n.Property.Pos())
				g.emit(bytecode.MakeR(bytecode.RArgsLen, 0, r16(d), r16(a), 0))
				return d
			}
			k := g.expr(n.Property, -1)
			d := g.dest(dst)
			g.at(n.Property.Pos())
			g.emit(bytecode.MakeR(bytecode.RArgsIndex, 0, r16(d), r16(a), r16(k)))
			return d
		}
	}
	if special(n) {
		return g.specialMember(n, dst)
	}
	o := g.expr(n.Object, -1)
	if n.Computed {
		if k, ok := imm16(n.Property); ok && k >= 0 {
			d := g.dest(dst)
			g.at(n.Property.Pos())
			g.emit(bytecode.MakeR(bytecode.RGetIndexI, 0, r16(d), r16(o), uint16(k)))
			return d
		}
		o = g.guard(o, n.Property)
		if k, step, ok := g.preStepped(n.Property); ok {
			// x[++i] of a local i: the step and the read as one operation.
			d := g.dest(dst)
			g.at(n.Property.Pos())
			g.emit(bytecode.MakeR(bytecode.RGetIndexPre, uint8(step), r16(d), r16(o), r16(k)))
			return d
		}
		if k, step, ok := g.localStep(n.Property, false); ok {
			// x[i++] of a local i: the read and the step as one operation.
			d := g.dest(dst)
			g.at(n.Property.Pos())
			g.emit(bytecode.MakeR(bytecode.RGetIndexPost, uint8(step), r16(d), r16(o), r16(k)))
			return d
		}
		k := g.expr(n.Property, -1)
		d := g.dest(dst)
		g.at(n.Property.Pos())
		g.emit(bytecode.MakeR(bytecode.RGetIndex, 0, r16(d), r16(o), r16(k)))
		return d
	}
	name := memberName(n)
	d := g.dest(dst)
	g.at(n.Property.Pos())
	if name == "length" {
		g.emit(bytecode.MakeR(bytecode.RGetLength, 0, r16(d), r16(o), 0))
		return d
	}
	if inner, ok := n.Object.(*ast.Member); ok && !inner.Optional && !inner.Computed && !special(inner) &&
		!g.isBinding(o) && len(g.code) > 0 && !g.sitesOut(bytecode.RGetProp, name) {
		pc := len(g.code) - 1
		w := g.code[pc]
		if w.Op() == bytecode.RGetProp && int(w.A()) == o &&
			(pc == 0 || g.code[pc-1].Op() != bytecode.RGetPropNext) {
			g.code[pc] = bytecode.MakeR(bytecode.RGetPropNext, w.X(), w.A(), w.B(), w.C())
		}
	}
	g.getNamed(bytecode.RGetProp, d, o, name)
	return d
}

// directEval compiles a call the walk recorded as a direct eval
// (Record.NoteEval): the
// callee, undefined as its receiver and the arguments -- or an array of
// them, where one is a spread -- in a window, and direct_eval (cold) at
// the call's position, its scope's index in Aux.
func (g *gen) directEval(n *ast.Call, idx uint32, dst int) int {
	argc := len(n.Args)
	spread := wideArgs(n.Args)
	if spread {
		argc = 1
		idx |= bytecode.RDirectEvalSpread
	}
	w := g.window(2 + argc)
	static := func() {
		g.into(n.Callee, w)
		g.emit(bytecode.MakeR(bytecode.RLoadUndef, 0, r16(w+1), 0, 0))
	}
	if id, ok := n.Callee.(*ast.Ident); ok && g.withs[g.rec.keyOf(id)] != nil {
		// A with object's own eval is called with it as the receiver.
		g.probeOp(id, bytecode.OpWithGetThis)
		g.probed(id, bytecode.RWithGetThis, w, static)
	} else {
		static()
	}
	if spread {
		g.spreadArray(n.Args, w+2)
		argc = 0
	} else {
		g.args(n.Args, w+2)
	}
	d := g.dest(dst)
	g.at(int(n.Start))
	at := g.cold(bytecode.RDirectEval, w, d, argc)
	g.aux(at, idx)
	if g.rec.Tail(n) {
		g.mark(at, bytecode.RMarkTail)
	}
	return d
}

func (g *gen) args(args []ast.Expr, at int) {
	// Each argument in its place, what computing it took given back
	// before the next (into's registers, below the mark, stay).
	mark := g.top
	for i, a := range args {
		if _, ok := a.(*ast.Spread); ok {
			g.fail("a spread argument")
			return
		}
		g.into(a, at+i)
		g.top = mark
	}
}

func (g *gen) call(n *ast.Call, dst int) int {
	dead, called := g.dead == n, g.called == n
	g.dead, g.called = nil, nil
	if phase, ok := importPhase(n); ok {
		return g.importCall(n, phase, dst)
	}
	if idx, ok := g.rec.EvalOf(n); ok {
		return g.directEval(n, idx, dst)
	}
	if n.Optional || isChainCall(n) {
		return g.chainCall(n, dst)
	}
	if isSuper(n.Callee) {
		return g.superCall(n, dst)
	}
	if wideArgs(n.Args) {
		return g.spreadCall(n, dst, called)
	}
	if m, ok := n.Callee.(*ast.Member); ok && g.fn.ForwardsArguments && len(n.Args) == 2 && g.isArguments(n.Args[1]) {
		if name, ok := propName(m); ok && name == "apply" && !m.Computed && !m.Optional {
			return g.applyArgs(n, m, dst)
		}
	}
	if d, ok := g.charCodeAt(n, dst); ok {
		return d
	}
	if d, ok := g.regexpLitCall(n, dst, dead); ok {
		return d
	}
	argc := len(n.Args)
	// A receiver computed -- a call's, as each of a chain of calls'
	// a.f(x).g(y)... is the one before it -- is computed before the window
	// is taken, so that what computing it takes is given back first
	// (freeAbove) and the windows of a chain are not one above another:
	// get_method_w puts it in the window.
	recv, recvTemp := -1, false
	if c, ok := n.Callee.(*ast.Member); ok && !c.Optional && !special(c) && !c.Computed && !g.inPlace(c.Object) {
		m := g.top
		recv = g.expr(c.Object, -1)
		// A temporary of its own, or a binding's register that an
		// assignment left it in -- (o = x).f() -- which the call's value
		// must not take.
		recvTemp = recv >= m && !called
	}
	// What is called, or the receiver of a computed key's method, where it
	// is a call's value too.
	in, reg := n.Callee, 0
	if c, ok := n.Callee.(*ast.Member); ok && c.Computed && !c.Optional && !special(c) {
		in, reg = c.Object, 1
	}
	w, computed := g.windowOf(in, 2+argc, reg)
	op := bytecode.RCallW
	argLit, mname := false, ""
	switch c := n.Callee.(type) {
	case *ast.Member:
		if c.Optional {
			g.fail("an optional chain")
			return w
		}
		if special(c) {
			g.specialCallee(c, w)
		} else if recv >= 0 {
			g.at(c.Property.Pos())
			g.getNamed(bytecode.RGetMethodW, w, recv, memberName(c))
		} else if !c.Computed && g.inPlace(c.Object) {
			// A receiver in a binding: get_method_w puts it in the window.
			name := memberName(c)
			o := g.expr(c.Object, -1)
			g.at(c.Property.Pos())
			g.getNamed(bytecode.RGetMethodW, w, o, name)
		} else if c.Computed {
			if !computed {
				g.into(c.Object, w+1)
			}
			k := g.expr(c.Property, -1)
			g.at(c.Property.Pos())
			g.emit(bytecode.MakeR(bytecode.RGetIndex, 0, r16(w), r16(w+1), r16(k)))
		}
		op = bytecode.RCallMW
		if name, ok := propName(c); ok && !c.Computed {
			mname = name
			if argc > 0 {
				switch name {
				case "replace", "replaceAll", "split", "match", "search":
					_, argLit = n.Args[0].(*ast.RegexpLit)
				}
			}
		}
	case *ast.Ident:
		if wn := g.withs[g.rec.keyOf(c)]; wn != nil && wn.probe.Op == bytecode.OpWithGetThis {
			// Through the object that has the name, which is the call's
			// receiver (with_get_this).
			g.probed(c, bytecode.RWithGetThis, w, func() {
				g.into(c, w)
				g.emit(bytecode.MakeR(bytecode.RLoadUndef, 0, r16(w+1), 0, 0))
			})
			op = bytecode.RCallMW
			break
		}
		g.into(c, w)
	default:
		if !computed {
			g.into(n.Callee, w)
		}
	}
	if argLit {
		// The literal is made by call_arg_lit: nothing can see it made
		// after the arguments that follow it.
		g.args(n.Args[1:], w+3)
	} else {
		g.args(n.Args, w+2)
	}
	if op == bytecode.RCallMW && argc == 2 && (mname == "asUintN" || mname == "asIntN") && len(g.code) > 0 {
		// X.asUintN(w, x op y): the operator, the arguments' last
		// instruction, may make the call's value at once (RWrap).
		if l := g.code[len(g.code)-1]; int(l.A()) == w+3 && wrapsOp(l.Op()) {
			g.code[len(g.code)-1] = bytecode.MakeR(bytecode.RWrap, 0, l.A(), l.B(), l.C())
			g.aux(len(g.code)-1, uint32(l.Op()))
		}
	}
	d := dst
	if d < 0 {
		d = w
		if recvTemp {
			// The receiver's register, below the window, which the window
			// has its copy of: a chain's calls then each leave their value
			// where the one before left its.
			d = recv
		}
	}
	g.at(n.TracePos())
	dead = dead && (mname == "exec" || mname == "replace")
	if g.rec.Tail(n) && !argLit {
		// A call in tail position, whose frame is given up once the
		// stack is deep (Record.NoteTail).
		op = tailOp(op)
	}
	at := g.emit(bytecode.MakeR(op, uint8(argc), r16(w), r16(d), g.callSite(op)))
	if argLit {
		// A RegExp literal given to replace, replaceAll, split, match or
		// search, made by the call, which may have its RegExp back once it is
		// done with it.
		g.aux(at, g.regexpConst(n.Args[0].(*ast.RegexpLit)))
		g.mark(at, bytecode.RMarkLitArg|deadMark(dead))
	} else if dead {
		// A call of exec or replace whose value nothing reads but its
		// truth: a mark the call of the built-in reads.
		g.mark(at, bytecode.RMarkDead)
	} else if mname == "exec" && dst >= 0 {
		// A binding's, whose arrays may be made again (reuseSites).
		if l := g.bindingOf(dst); l >= 0 {
			g.reuseCands = append(g.reuseCands, reuseCand{pc: at, local: l})
		}
	}
	return d
}

// deadMark is the mark of a regexp call that says nothing reads its value
// but its truth.
func deadMark(dead bool) uint8 {
	if dead {
		return bytecode.RMarkDead
	}
	return 0
}

// mark gives the call at pc marks m (RegCode.Marks).
func (g *gen) mark(pc int, m uint8) {
	g.marks = append(g.marks, pcU8{pc: pc, v: m})
}

// regexpConst is the constant of the RegExp literal n.
func (g *gen) regexpConst(n *ast.RegexpLit) uint32 {
	return g.constIdx(bytecode.Constant{Kind: bytecode.ConstRegExp, Str: n.Pattern, Flags: n.Flags})
}

// regexpLitCall compiles /x/.exec(...) and /x/.test(...) as lit_exec or
// lit_test and call_lit, the literal's RegExp the receiver, and reports
// false for any other call: the method is not read where it is the
// built-in, and the RegExp, where the built-in given a primitive was
// called, is the literal's again.
func (g *gen) regexpLitCall(n *ast.Call, dst int, dead bool) (int, bool) {
	m, ok := n.Callee.(*ast.Member)
	if !ok || m.Computed || m.Optional {
		return 0, false
	}
	lit, ok := m.Object.(*ast.RegexpLit)
	if !ok {
		return 0, false
	}
	name, ok := propName(m)
	if !ok || name != "exec" && name != "test" {
		return 0, false
	}
	k := g.regexpConst(lit)
	if k >= limit16 {
		return 0, false
	}
	// The method's name among the function's, which the JIT reads it by
	// (lowerreg's regexpLit).
	g.nameIdx(name)
	if len(n.Args) == 1 && g.unchanging(n.Args[0]) {
		// One argument that the method's read cannot change, put in the
		// window first: the literal made, its method read and called by
		// one operation.
		w := g.window(3)
		g.into(n.Args[0], w+2)
		d := dst
		if d < 0 {
			d = w
		}
		x := uint8(bytecode.RLitCall) | litTest(name)
		if dead && name == "exec" {
			x |= bytecode.RLitDead
		}
		g.at(n.TracePos())
		at := g.emit(bytecode.MakeR(bytecode.RLit, x, r16(w), r16(d), uint16(k)))
		g.stores = append(g.stores, pcI32{pc: at, v: int32(lit.Start)})
		return d, true
	}
	argc := len(n.Args)
	w := g.window(2 + argc)
	g.at(lit.Start)
	g.emit(bytecode.MakeR(bytecode.RLit, litTest(name), r16(w), 0, uint16(k)))
	g.args(n.Args, w+2)
	d := dst
	if d < 0 {
		d = w
	}
	g.at(n.TracePos())
	at := g.emit(bytecode.MakeR(bytecode.RCallMW, uint8(argc), r16(w), r16(d), g.callSite(bytecode.RCallMW)))
	g.aux(at, k)
	g.mark(at, bytecode.RMarkLitRecv|deadMark(dead && name == "exec"))
	return d, true
}

// wrapsOp reports whether op is an operator RWrap may make: one the VM's
// wrapShort makes BigInt.asUintN's and asIntN's of from its operands.
func wrapsOp(op bytecode.ROp) bool {
	switch op {
	case bytecode.RAdd, bytecode.RSub, bytecode.RMul,
		bytecode.RBitAnd, bytecode.RBitOr, bytecode.RBitXor, bytecode.RShl, bytecode.RShr:
		return true
	}
	return false
}

// tailOp is call op's form in tail position.
func tailOp(op bytecode.ROp) bytecode.ROp {
	if op == bytecode.RCallMW {
		return bytecode.RCallMWT
	}
	return bytecode.RCallWT
}

// litTest is regexp_lit's flag of a literal's test, for name test.
func litTest(name string) uint8 {
	if name == "test" {
		return bytecode.RLitTest
	}
	return 0
}

// unchanging reports whether e's value, read before a method's read, is
// what it would be read after it: a constant, or a local of the function's
// own that nothing captures, in a function with no arguments object to
// write it through, and that needs no check of its initialization -- which
// the read, a getter, could neither write nor see uninitialized.
func (g *gen) unchanging(e ast.Expr) bool {
	switch n := e.(type) {
	case *ast.NumberLit, *ast.StringLit, *ast.BoolLit, *ast.NullLit:
		return true
	case *ast.Ident:
		res, ok := g.rec.ReadOf(n)
		return ok && res.Kind == ResLocal && !g.fn.Locals[res.Index].Captured && !g.fn.UsesArguments
	}
	return false
}

// charCodeAt compiles recv.charCodeAt(i), a receiver in a binding and its
// argument a local no one else writes in one of the first 256 registers, as
// char_code_at, and reports false for any other call. The argument is read
// after the method, as the call reads it, and nothing the read runs can
// write it.
func (g *gen) charCodeAt(n *ast.Call, dst int) (int, bool) {
	m, ok := n.Callee.(*ast.Member)
	if !ok || m.Computed || m.Optional || len(n.Args) != 1 || !g.inPlace(m.Object) {
		return 0, false
	}
	if _, ok := m.Object.(*ast.Super); ok {
		return 0, false
	}
	if name, ok := propName(m); !ok || name != "charCodeAt" {
		return 0, false
	}
	id, ok := n.Args[0].(*ast.Ident)
	if !ok {
		return 0, false
	}
	res, ok := g.rec.ReadOf(id)
	if !ok || res.Kind != ResLocal || g.fn.Locals[res.Index].Captured || g.slotReg[res.Index] >= 256 {
		return 0, false
	}
	if g.sitesOut(bytecode.RCharCodeAt, "charCodeAt") {
		return 0, false
	}
	o := g.expr(m.Object, -1)
	a := g.expr(id, -1)
	if a >= 256 {
		g.fail("char_code_at's argument past register 255")
		return g.dest(dst), true
	}
	d := g.dest(dst)
	site := g.propSite(bytecode.RCharCodeAt, g.nameIdx("charCodeAt"))
	g.at(n.TracePos())
	at := g.emit(bytecode.MakeR(bytecode.RCharCodeAt, uint8(a), r16(d), r16(o), site))
	g.stores = append(g.stores, pcI32{pc: at, v: int32(m.Property.Pos())})
	return d, true
}

// key is the register of the key k of t, a computed member read and then
// written, converted once to a property key with its object o checked
// first (key_of_base): the
// read and the write would otherwise each convert an object's key, and
// run its toString twice. A literal key needs nothing; a binding's value
// is converted into a temporary, the binding left as it is. A key that an
// operator made is a primitive, whose conversion runs nothing and which a
// null or undefined object fails on in the read as in key_of_base, so it
// needs nothing either: this.t-1 is converted once whichever way.
func (g *gen) key(t *ast.Member, k, o int) int {
	switch t.Property.(type) {
	case *ast.StringLit, *ast.NumberLit, *ast.Binary, *ast.Unary, *ast.Update, *ast.TemplateLit:
		return k
	}
	d := k
	if k < g.topAfterBindings() {
		d = g.alloc()
	}
	g.at(t.Property.Pos())
	g.emit(bytecode.MakeR(bytecode.RKeyOfBase, 0, r16(d), r16(o), r16(k)))
	return d
}

// maxChainParts is the most parts stringChain joins in one concat: a longer
// chain is joined a run at a time, each run's string the first part of the
// next.
const maxChainParts = 32

// plusChain is the addition that is n's left operand, the chain of
// additions n's is less its last, or nil. An addition chain stringChain
// does not join -- one that starts at a template, has no string literal or
// too few parts -- is a chain of those its left operand's is not joined
// either, which the addition is compiled into next: the compile would look
// at a chain of each addition of a long one, as long, without it.
func plusChain(n *ast.Binary) *ast.Binary {
	if l, ok := n.Left.(*ast.Binary); ok && l.Op == ast.OpAdd {
		return l
	}
	return nil
}

// stringChain compiles a + b + c + ..., once a string literal among its
// operands has made every addition from there on a concatenation, as one
// concat of the parts in consecutive registers, with each conversion
// where the additions would make it:
// the operands before the literal added as they were and their sum
// converted where the literal was added to it, each operand after it
// converted as soon as it is evaluated (str_part), but a literal or a
// number, which concat writes out itself. It reports false, having emitted
// nothing, where the additions are compiled as additions.
func (g *gen) stringChain(n *ast.Binary, dst int) (int, bool) {
	if n == g.noChain {
		g.noChain = plusChain(n)
		return 0, false
	}
	var adds []*ast.Binary
	for b := n; ; {
		adds = append(adds, b)
		l, ok := b.Left.(*ast.Binary)
		if !ok || l.Op != ast.OpAdd {
			break
		}
		b = l
	}
	if len(adds) < 2 {
		return 0, false
	}
	slices.Reverse(adds)
	operand := func(i int) ast.Expr {
		if i == 0 {
			return adds[0].Left
		}
		return adds[i-1].Right
	}
	first := -1
	for i := range len(adds) + 1 {
		if _, ok := operand(i).(*ast.StringLit); ok {
			first = i
			break
		}
		if _, ok := operand(i).(*ast.TemplateLit); ok && i == 0 {
			// A chain that starts at a template is compiled as
			// additions.
			g.noChain = plusChain(n)
			return 0, false
		}
	}
	if first < 0 {
		g.noChain = plusChain(n)
		return 0, false
	}
	empty := func(e ast.Expr) bool {
		s, ok := e.(*ast.StringLit)
		return ok && s.Value == ""
	}
	parts := 0
	if first > 0 {
		parts++
	}
	for i := first; i <= len(adds); i++ {
		if !empty(operand(i)) {
			parts++
		}
	}
	if parts < 3 {
		g.noChain = plusChain(n)
		return 0, false
	}
	w := g.top
	k := 0
	// next is the register of the next part, taken before the part is
	// compiled into it, so that what the part computes goes past it.
	next := func() int {
		g.top = w + k
		return g.alloc()
	}
	part := func() {
		k++
		if k == maxChainParts {
			g.at(int(n.Start))
			g.emit(bytecode.MakeR(bytecode.RConcat, 0, r16(w), r16(w), uint16(k)))
			k = 1
		}
	}
	convert := func(pos int) {
		g.at(pos)
		g.emit(bytecode.MakeR(bytecode.RStrPart, 0, r16(w+k), 0, 0))
	}
	if first > 0 {
		if first == 1 {
			g.into(operand(0), next())
		} else {
			g.into(adds[first-2], next())
		}
		convert(int(adds[first-1].Start))
		part()
	}
	for i := first; i <= len(adds); i++ {
		switch e := operand(i); e.(type) {
		case *ast.StringLit:
			if empty(e) {
				continue
			}
			g.into(e, next())
		case *ast.NumberLit:
			g.into(e, next())
		default:
			g.into(e, next())
			if _, ok := numberLit(e); !ok {
				convert(int(adds[i-1].Start))
			}
		}
		part()
	}
	d := dst
	if d < 0 {
		d = w
	}
	if k > 1 {
		g.at(int(n.Start))
		g.emit(bytecode.MakeR(bytecode.RConcat, 0, r16(d), r16(w), uint16(k)))
	} else if d != w {
		g.emit(bytecode.MakeR(bytecode.RMove, 0, r16(d), r16(w), 0))
	}
	g.top = w
	if dst < 0 {
		g.top = w + 1
	}
	return d, true
}

// isArguments reports whether e is the function's own arguments binding.
func (g *gen) isArguments(e ast.Expr) bool {
	id, ok := e.(*ast.Ident)
	if !ok || id.Name != "arguments" {
		return false
	}
	res, ok := g.rec.ReadOf(id)
	return ok && (res.Kind == ResLocal || res.Kind == ResLocalCheck) && int(res.Index) < len(g.fn.Locals) &&
		g.fn.Locals[res.Index].Name == "arguments"
}

// applyArgs compiles f.apply(x, arguments) of a function whose arguments
// object is never made: f, what f.apply reads and x in three registers,
// and apply_args, which hands on the frame's arguments as passed, R[C]
// the arguments binding's register.
func (g *gen) applyArgs(n *ast.Call, m *ast.Member, dst int) int {
	if _, ok := m.Object.(*ast.Super); ok {
		g.fail("super")
		return g.dest(dst)
	}
	w := g.window(3)
	g.into(m.Object, w)
	g.at(m.Property.Pos())
	g.getNamed(bytecode.RGetProp, w+1, w, "apply")
	g.into(n.Args[0], w+2)
	d := dst
	if d < 0 {
		d = w
	}
	// The arguments binding's register, undefined until an apply other
	// than the built-in is given the object, which is kept there so that
	// every such call is given the same one.
	g.at(n.TracePos())
	g.emit(bytecode.MakeR(bytecode.RApplyArgs, 0, r16(d), r16(w), r16(int(g.slotReg[g.rec.readRes(n.Args[1].(*ast.Ident)).Index]))))
	return d
}

// aux gives the instruction at pc its extra operand (RegCode.Aux).
// debugMark is the cold debug of a place code compiled for a debugger can
// stop at pos, where the walk recorded one (Record.NoteDebug): at each
// statement, loop test and update, and for-in and for-of head.
func (g *gen) debugMark(pos int) {
	m, ok := g.rec.debugAt(int32(pos))
	if !ok {
		return
	}
	g.at(pos)
	b := 0
	if m.Debugger {
		b = 1
	}
	g.aux(g.cold(bytecode.RDebug, 0, b, 0), m.Index)
}

// keyedSite gives the keyed store at pc, a set_index or a define_index, a
// cache site of its own, its Aux: the VM's keyed store cache, which
// remembers for the pairs of an object's shape and a key the store met
// where the value went -- a slot the object has, or the transition that
// adds it.
func (g *gen) keyedSite(pc int) {
	g.auxSite(pc)
}

func (g *gen) aux(pc int, v uint32) {
	g.auxes = append(g.auxes, pcU32{pc: pc, v: v})
}

func (g *gen) hasAux(pc int) bool {
	for _, e := range g.auxes {
		if e.pc == pc {
			return true
		}
	}
	return false
}

// callSite is a call's cache: the function it called last, and how.
//
// Past 16 bits, the function is compiled again with its sites shared
// (errSites): the calls of one operation share one, whose entry is
// checked against the callee it is made for.
func (g *gen) callSite(op bytecode.ROp) uint16 {
	if g.shareSites {
		return g.sharedCallSite(op)
	}
	s := g.calls
	g.calls++
	if s >= limit16 {
		g.fail(errSites)
		return 0
	}
	return uint16(s)
}

// sharedCallSite is callSite where the sites are shared: one for each
// operation.
func (g *gen) sharedCallSite(op bytecode.ROp) uint16 {
	if s, ok := g.sharedCalls[op]; ok {
		return s
	}
	s := g.calls
	g.calls++
	if s >= limit16 {
		g.fail(errSites)
		return 0
	}
	if g.sharedCalls == nil {
		g.sharedCalls = map[bytecode.ROp]uint16{}
	}
	g.sharedCalls[op] = uint16(s)
	return uint16(s)
}

func (g *gen) newExpr(n *ast.New, dst int) int {
	if wideArgs(n.Args) {
		w := g.window(3)
		g.into(n.Callee, w)
		// new F(...xs), one spread alone, as spreadCall's f(...xs): the
		// iterable itself, which the construct snapshots.
		var flags uint8
		if spread, ok := n.Args[0].(*ast.Spread); ok && len(n.Args) == 1 {
			g.into(spread.Arg, w+2)
			flags = bytecode.RCallSpreadIterable
		} else {
			g.spreadArray(n.Args, w+2)
		}
		d := g.dest(dst)
		g.at(n.Start)
		g.emit(bytecode.MakeR(bytecode.RCallSpread, flags, r16(w), r16(d), 1))
		return d
	}
	argc := len(n.Args)
	w := g.window(2 + argc)
	g.into(n.Callee, w)
	g.args(n.Args, w+2)
	d := dst
	if d < 0 {
		d = w
	}
	g.at(n.Start)
	g.emit(bytecode.MakeR(bytecode.RNewW, uint8(argc), r16(w), r16(d), g.callSite(bytecode.RNewW)))
	return d
}

func (g *gen) object(n *ast.ObjectLit, dst int) int {
	if lit := g.objectAtOnce(n, dst); lit >= 0 {
		return lit
	}
	d := g.dest(dst)
	g.at(n.Start)
	// B is the room the literal asks for, a hint. X says the literal's keys
	// are names alone, whose hash Aux has (objectKeys).
	var says uint8
	h := objectKeys(n)
	if h != 0 {
		says = 1
	}
	at := g.emit(bytecode.MakeR(bytecode.RNewObject, says, r16(d), uint16(min(len(n.Props), limit16-1)), g.site16(siteKey{op: bytecode.RNewObject})))
	if h != 0 {
		g.objKeySpans = append(g.objKeySpans, objKeySpan{})
		g.objKeysHash = append(g.objKeysHash, h)
		g.aux(at, uint32(len(g.objKeySpans)-1))
	}
	for _, p := range n.Props {
		if g.err != "" {
			return d
		}
		mark := g.top
		g.property(d, p)
		g.top = mark
	}
	return d
}

// objectKeys is the hash of the keys of n, a literal new_object makes, by
// which the realm's root for its objects is found, as new_object_lit's
// (bytecode.HashLiteralKeys): its names, each once, in the order its
// objects are given them -- a method's, an accessor's or a value's, the
// layout's keys, whatever their kinds -- or 0 where it says no list of
// them: a spread, a computed key, a number's that is no index, __proto__
// given a value, or more than bytecode.MaxLiteralKeys. An index, a number's
// or a string's, is no name of the layout: an ordinary object keeps its
// index keys apart (the VM's ordelems.go). A literal of a method, an
// accessor or a key twice was made from a root of its site's own, of which
// each closure made anew, in each run, had its own.
func objectKeys(n *ast.ObjectLit) uint64 {
	if len(n.Props) == 0 {
		return 0
	}
	keys := make([]string, 0, len(n.Props))
	seen := map[string]bool{}
	for _, p := range n.Props {
		if p.Kind == ast.PropSpread || p.Computed {
			return 0
		}
		var key string
		switch k := p.Key.(type) {
		case *ast.Ident:
			key = k.Name
		case *ast.StringLit:
			key = k.Value
		case *ast.NumberLit:
			if i := uint32(k.Value); float64(i) == k.Value && i < maxIndexKey && !(k.Value == 0 && math.Signbit(k.Value)) {
				continue
			}
			return 0
		default:
			return 0
		}
		if indexName(key) {
			continue
		}
		if key == "__proto__" && p.Kind == ast.PropInit && !p.Shorthand && !p.Method {
			return 0
		}
		if !seen[key] {
			seen[key] = true
			keys = append(keys, key)
		}
	}
	if len(keys) > bytecode.MaxLiteralKeys {
		return 0
	}
	return bytecode.HashLiteralKeys(keys)
}

// maxIndexKey is one past the largest index a key the VM keeps as an index
// names: its atoms carry an index below 2^31 (the VM's atomIndexTag).
const maxIndexKey = 1 << 31

// indexName reports whether a key's name is the canonical decimal of an
// index below maxIndexKey: "0", "42", not "042" or "-1".
func indexName(key string) bool {
	if key == "" || len(key) > 10 || key[0] == '0' && len(key) > 1 {
		return false
	}
	n := uint64(0)
	for i := 0; i < len(key); i++ {
		c := key[i]
		if c < '0' || c > '9' {
			return false
		}
		n = n*10 + uint64(c-'0')
	}
	return n < maxIndexKey
}

// objectAtOnce compiles a literal of plain keys and values, none twice and
// no __proto__, of at most 255, as new_object_lit: its values into
// registers in order, then the object made of them at once, rather than a
// define_field each. It is -1 for any other literal, nothing emitted.
func (g *gen) objectAtOnce(n *ast.ObjectLit, dst int) int {
	np := len(n.Props)
	if np == 0 || np > 255 {
		return -1
	}
	var strsBuf [16]string
	var strs []string
	if np <= len(strsBuf) {
		strs = strsBuf[:0]
	} else {
		strs = make([]string, 0, np)
	}
	var seen map[string]struct{}
	if np > len(strsBuf) {
		seen = make(map[string]struct{}, np)
	}
	for _, p := range n.Props {
		if p.Kind != ast.PropInit || p.Computed || p.Method {
			return -1
		}
		var key string
		switch k := p.Key.(type) {
		case *ast.Ident:
			key = k.Name
		case *ast.StringLit:
			key = k.Value
		default:
			return -1
		}
		if key == "__proto__" || indexName(key) {
			// An index, which an ordinary object keeps apart from its
			// layout (the VM's ordelems.go), is defined as a property.
			return -1
		}
		if seen != nil {
			if _, dup := seen[key]; dup {
				return -1
			}
			seen[key] = struct{}{}
		} else {
			for _, prev := range strs {
				if prev == key {
					return -1
				}
			}
		}
		strs = append(strs, key)
	}
	var keysBuf [16]uint32
	var keys []uint32
	if np <= len(keysBuf) {
		keys = keysBuf[:np]
	} else {
		keys = make([]uint32, np)
	}
	var site uint16
	if g.shareSites {
		for i := range keys {
			keys[i] = g.nameIdx(strs[i])
		}
		// A copy of keys goes to fmt.Sprint, whose callees the compiler
		// does not see: keys itself would send keysBuf to the heap for
		// every literal compiled, its sites shared or not.
		if site = g.site16(siteKey{op: bytecode.RNewObjectLit, keys: fmt.Sprint(slices.Clone(keys))}); site == 0 {
			// Its properties defined one by one, by operations without
			// a site.
			return -1
		}
	}
	base := g.allocN(np)
	mark := g.top
	for i, p := range n.Props {
		keys[i] = g.nameIdx(strs[i])
		g.into(p.Value, base+i)
		g.top = mark
	}
	start := uint32(len(g.objKeysFlat))
	g.objKeysFlat = append(g.objKeysFlat, keys...)
	g.objKeySpans = append(g.objKeySpans, objKeySpan{start: start, n: uint32(np)})
	// The hash the realm's root for literals of these keys is found by,
	// (bytecode.HashLiteralKeys).
	var h uint64
	if len(strs) <= bytecode.MaxLiteralKeys {
		h = bytecode.HashLiteralKeys(strs)
	}
	g.objKeysHash = append(g.objKeysHash, h)
	d := g.dest(dst)
	g.at(n.Start)
	if !g.shareSites {
		site = g.site16Plain(0)
	}
	at := g.emit(bytecode.MakeR(bytecode.RNewObjectLit, uint8(len(n.Props)), r16(d), r16(base), site))
	g.aux(at, uint32(len(g.objKeySpans)-1))
	return d
}

func (g *gen) array(n *ast.ArrayLit, dst int) int {
	elems, constants := g.constantElements(n.Elements)
	var site uint16
	if constants && g.shareSites {
		// Without a site the elements are made one by one, as any
		// literal's.
		site = g.site16(siteKey{op: bytecode.RNewArrayK, keys: fmt.Sprint(elems)})
		constants = site != 0
	}
	if constants {
		// A literal of constants: its arrays share them until one is
		// written.
		g.literals = append(g.literals, elems)
		d := g.dest(dst)
		// B is the count, or 0 past 16 bits: the literal's.
		count := uint16(len(elems))
		if len(elems) >= limit16 {
			count = 0
		}
		if !g.shareSites {
			site = g.site16Plain(0)
		}
		g.at(int(n.Start))
		at := g.emit(bytecode.MakeR(bytecode.RNewArrayK, 0, r16(d), count, site))
		g.aux(at, uint32(len(g.literals)-1))
		return d
	}
	if len(n.Elements) == 0 {
		if g.arrays >= limit16 {
			// Past 16 bits of empty arrays' sites: one made with none.
			d := g.dest(dst)
			g.at(int(n.Start))
			g.emit(bytecode.MakeR(bytecode.RNewArray, 0, r16(d), r16(d), 0))
			return d
		}
		d := g.dest(dst)
		g.at(int(n.Start))
		g.emit(bytecode.MakeR(bytecode.RNewArrayE, 0, r16(d), uint16(g.arrays), 0))
		g.arrays++
		return d
	}
	if hasSpread(n.Elements) || len(n.Elements) > arrayChunk {
		return g.spreadArray(n.Elements, dst)
	}
	base := g.allocN(len(n.Elements))
	mark := g.top
	for i, e := range n.Elements {
		if e == nil {
			// A hole: the length grows by one, with no element made.
			g.emit(bytecode.MakeR(bytecode.RLoadUninit, 0, r16(base+i), 0, 0))
			continue
		}
		g.into(e, base+i)
		// What computing it took, given back: each element's an object
		// literal's of its own values had taken them all at once.
		g.top = mark
	}
	d := g.dest(dst)
	g.at(int(n.Start))
	g.emit(bytecode.MakeR(bytecode.RNewArray, 0, r16(d), r16(base), uint16(len(n.Elements))))
	return d
}

// constantElements is a literal's elements as constants, where each is a
// number, a negated number, a string, a boolean, null or undefined.
func (g *gen) constantElements(els []ast.Expr) ([]bytecode.LitElem, bool) {
	if len(els) == 0 {
		return nil, false
	}
	out := g.s.litElems[:0]
	for _, e := range els {
		switch v := e.(type) {
		case *ast.NumberLit, *ast.Unary:
			n, ok := numberLit(v)
			if !ok {
				g.s.litElems = out[:0]
				return nil, false
			}
			out = append(out, bytecode.LitElem{K: g.constIdx(bytecode.Constant{Kind: bytecode.ConstNumber, Num: n})})
		case *ast.StringLit:
			out = append(out, bytecode.LitElem{K: g.constIdx(bytecode.Constant{Kind: bytecode.ConstString, Str: v.Value})})
		case *ast.BoolLit:
			var le bytecode.LitElem
			if v.Value {
				le.Kind = bytecode.LitTrue
			} else {
				le.Kind = bytecode.LitFalse
			}
			out = append(out, le)
		case *ast.NullLit:
			out = append(out, bytecode.LitElem{Kind: bytecode.LitNull})
		case *ast.Ident:
			if res, ok := g.rec.ReadOf(v); !ok || res.Kind != ResLiteral || res.Lit != nil {
				g.s.litElems = out[:0]
				return nil, false
			}
			out = append(out, bytecode.LitElem{Kind: bytecode.LitUndefined})
		default:
			g.s.litElems = out[:0]
			return nil, false
		}
	}
	g.s.litElems = out[:0]
	return slices.Clone(out), true
}

// closure makes a closure of the nested function lit into register d.
func (g *gen) closure(lit *ast.FuncLit, d int) {
	k := -1
	if len(g.fn.Constants) > 16 {
		if g.funcByStart == nil {
			m := emptyMap(&g.s.funcByStart)
			for i, c := range g.fn.Constants {
				if c.Kind == bytecode.ConstFunction && c.Fn != nil {
					if _, exists := m[int(c.Fn.Start)]; !exists {
						m[int(c.Fn.Start)] = i
					}
				}
			}
			g.funcByStart = m
		}
		if idx, ok := g.funcByStart[lit.Start]; ok {
			k = idx
		}
	} else {
		for i, c := range g.fn.Constants {
			if c.Kind == bytecode.ConstFunction && c.Fn != nil && int(c.Fn.Start) == lit.Start {
				k = i
				break
			}
		}
	}
	if k < 0 {
		g.fail("a function the walk made no template of")
		return
	}
	g.closureConst(k, d)
}

// closureConst makes a closure of the function of constant k into
// register d.
func (g *gen) closureConst(k, d int) {
	if k < 0 || k >= len(g.fn.Constants) || g.fn.Constants[k].Kind != bytecode.ConstFunction || g.fn.Constants[k].Fn == nil {
		g.fail("a function the walk made no template of")
		return
	}
	tmpl := g.fn.Constants[k].Fn
	var caps []uint16
	if len(tmpl.Upvalues) == 0 {
		caps = emptyCaps
	} else {
		caps = make([]uint16, len(tmpl.Upvalues))
		for i, u := range tmpl.Upvalues {
			if !u.FromParent {
				continue
			}
			r := g.slotReg[u.Index]
			if r < 0 {
				g.fail("a capture of a binding without a register")
				return
			}
			caps[i] = uint16(r)
		}
	}
	if k >= len(g.caps) {
		n := len(g.fn.Constants)
		if g.caps == nil {
			g.caps = zeroed(&g.s.caps, n)
		} else {
			old := len(g.caps)
			g.caps = slices.Grow(g.caps, n-old)[:n]
			clear(g.caps[old:])
		}
	}
	g.caps[k] = caps
	g.emit(bytecode.MakeRBC(bytecode.RClosureW, 0, r16(d), uint32(k)))
}

// --- the result -----------------------------------------------------------

func (g *gen) finish() *bytecode.RegCode {
	g.numberAuxSites()
	g.reuseSites()
	g.markSole()
	g.trailingRet()
	// Each instruction's position, an entry where it changes; and past the
	// code, the position of each error an instruction places apart from
	// its own (storeAt), whose pc its Aux holds.
	lines := g.s.table[:0]
	last := int32(-1)
	for i, p := range g.pos {
		if i == 0 || p != last {
			lines = append(lines, bytecode.SourceLoc{PC: uint32(i), Pos: p})
			last = p
		}
	}
	if len(g.stores) > 0 {
		// Stores are usually appended in strictly increasing pc order; sort and
		// keep the last entry per pc only when out of order or duplicated.
		ordered := true
		for i := 1; i < len(g.stores); i++ {
			if g.stores[i].pc <= g.stores[i-1].pc {
				ordered = false
				break
			}
		}
		stores := g.stores
		if !ordered {
			slices.SortStableFunc(stores, func(a, b pcI32) int { return a.pc - b.pc })
			n := 0
			for i := 0; i < len(stores); i++ {
				if i+1 < len(stores) && stores[i+1].pc == stores[i].pc {
					continue
				}
				stores[n] = stores[i]
				n++
			}
			stores = stores[:n]
		}
		for i, e := range stores {
			v := uint32(len(g.code) + i)
			lines = append(lines, bytecode.SourceLoc{PC: v, Pos: e.v})
			g.aux(e.pc, v)
		}
	}
	g.s.table = lines
	var switches [][]bytecode.SwitchCase
	for _, t := range g.switches {
		cases := make([]bytecode.SwitchCase, len(t))
		for i, e := range t {
			cases[i] = e.c
			cases[i].To = uint32(e.body.at)
		}
		switches = append(switches, cases)
	}
	if n := int(g.fn.PropSites) + 1 - len(g.siteName); n > 0 {
		g.siteName = append(g.siteName, make([]uint32, n)...)
	}
	var marks []uint8
	// A far binding's k made its register, past every near one.
	for _, pc := range g.farPCs {
		g.code[pc] = g.code[pc].WithBC(uint32(g.max+1) + g.code[pc].BC())
	}
	// Pack all pointer-free RegCode slices into one noscan buffer so a
	// function's bytecode, line table, site names, and side tables share a
	// single allocation without cross-function arena pinning.
	const (
		_ = uint(8 - unsafe.Sizeof(bytecode.RInstr(0)))
		_ = uint(unsafe.Sizeof(bytecode.RInstr(0)) - 8)
		_ = uint(8 - unsafe.Sizeof(bytecode.SourceLoc{}))
		_ = uint(unsafe.Sizeof(bytecode.SourceLoc{}) - 8)
		_ = uint(8 - unsafe.Alignof(bytecode.RInstr(0)))
		_ = uint(8 - unsafe.Alignof(bytecode.SourceLoc{}))
	)
	nCode := len(g.code)
	nLines := len(lines)
	var nObjHash, nObjFlat int
	if len(g.objKeySpans) > 0 {
		nObjHash = len(g.objKeysHash)
		nObjFlat = len(g.objKeysFlat)
	}
	var siteName []uint32
	var nSite int
	if len(g.siteName) == 1 && g.siteName[0] == 0 {
		siteName = zeroSiteName
	} else if len(g.siteName) > 0 {
		nSite = len(g.siteName)
	}
	var nAux, nFar, nMarks int
	if len(g.auxes) > 0 {
		nAux = nCode
	}
	if len(g.farNames) > 0 {
		nFar = nCode
	}
	if len(g.marks) > 0 {
		nMarks = nCode
	}
	nBack := len(g.backLive)
	var nLocalReg int
	if (g.reuses || g.rec.hasEvals() || g.fn.Debug != nil) && len(g.slotReg) > 0 {
		nLocalReg = len(g.slotReg)
	}
	nU32 := nSite + nAux + nFar + nBack + nObjFlat + nLocalReg
	n8 := nCode + nLines + nObjHash + (nU32+1)/2 + (nMarks+7)/8
	var (
		code        []bytecode.RInstr
		rcLines     []bytecode.SourceLoc
		objKeysHash []uint64
		aux         []uint32
		farNames    []uint32
		backLive    []uint32
		objKeysFlat []uint32
		localReg    []int32
	)
	if n8 > 0 {
		buf := make([]uint64, n8)
		off := 0
		if nCode > 0 {
			code = unsafe.Slice((*bytecode.RInstr)(unsafe.Pointer(&buf[off])), nCode)[:nCode:nCode]
			off += nCode
		}
		if nLines > 0 {
			rcLines = unsafe.Slice((*bytecode.SourceLoc)(unsafe.Pointer(&buf[off])), nLines)[:nLines:nLines]
			off += nLines
		}
		if nObjHash > 0 {
			objKeysHash = buf[off : off+nObjHash : off+nObjHash]
			off += nObjHash
		}
		if nU32 > 0 {
			u32 := unsafe.Slice((*uint32)(unsafe.Pointer(&buf[off])), nU32)
			uoff := 0
			if nSite > 0 {
				siteName = u32[uoff : uoff+nSite : uoff+nSite]
				uoff += nSite
			}
			if nAux > 0 {
				aux = u32[uoff : uoff+nAux : uoff+nAux]
				uoff += nAux
			}
			if nFar > 0 {
				farNames = u32[uoff : uoff+nFar : uoff+nFar]
				uoff += nFar
			}
			if nBack > 0 {
				backLive = u32[uoff : uoff+nBack : uoff+nBack]
				uoff += nBack
			}
			if nObjFlat > 0 {
				objKeysFlat = u32[uoff : uoff+nObjFlat : uoff+nObjFlat]
				uoff += nObjFlat
			}
			if nLocalReg > 0 {
				localReg = unsafe.Slice((*int32)(unsafe.Pointer(&u32[uoff])), nLocalReg)[:nLocalReg:nLocalReg]
			}
			off += (nU32 + 1) / 2
		}
		if nMarks > 0 {
			marks = unsafe.Slice((*uint8)(unsafe.Pointer(&buf[off])), nMarks)[:nMarks:nMarks]
		}
	}
	if nMarks > 0 {
		for _, e := range g.marks {
			marks[e.pc] |= e.v
		}
	}
	g.fuseSteps(marks)
	if nCode > 0 {
		copy(code, g.code)
	}
	if nLines > 0 {
		copy(rcLines, lines)
	}
	if nSite > 0 {
		copy(siteName, g.siteName)
	}
	if nAux > 0 {
		for _, e := range g.auxes {
			aux[e.pc] = e.v
		}
	}
	if nFar > 0 {
		for _, e := range g.farNames {
			farNames[e.pc] = e.v
		}
	}
	if nBack > 0 {
		copy(backLive, g.backLive)
		if g.nfar > 0 {
			// The far bindings are the frame's last registers, past every
			// temporary, and live in each turn: none is past the live ones.
			for i := 1; i < nBack; i += 2 {
				backLive[i] = uint32(g.max + 1 + g.nfar)
			}
		}
	}
	if nLocalReg > 0 {
		copy(localReg, g.slotReg)
		for i, r := range localReg {
			if r >= farReg {
				// What reads a local by its register reads a near one: a far
				// binding has none it can (farSlots keeps every binding a
				// direct eval or a debugger reaches near).
				localReg[i] = -1
			}
		}
	}
	// A function's caps are one for each of its constants, nil but for
	// its closures': a function that makes none shares noCaps's.
	caps := noCapsOf(len(g.fn.Constants))
	if len(g.caps) > 0 {
		caps = make([][]uint16, len(g.fn.Constants))
		copy(caps, g.caps)
	}
	var objKeys [][]uint32
	if len(g.objKeySpans) > 0 {
		if nObjFlat > 0 {
			copy(objKeysFlat, g.objKeysFlat)
		}
		if nObjHash > 0 {
			copy(objKeysHash, g.objKeysHash)
		}
		objKeys = make([][]uint32, len(g.objKeySpans))
		for i, sp := range g.objKeySpans {
			if sp.n > 0 {
				objKeys[i] = objKeysFlat[sp.start : sp.start+sp.n : sp.start+sp.n]
			}
		}
	}
	rc := &bytecode.RegCode{
		Aux: aux, FarNames: farNames, Marks: marks, Switches: switches, Literals: g.literals, ObjKeys: objKeys, ObjKeysHash: objKeysHash, UsesArguments: (g.fn.UsesArguments || g.fn.MakesArguments) && !g.fn.ForwardsArguments,
		ForwardsArguments: g.fn.ForwardsArguments,
		Code:              code, NumRegs: g.max + 1 + g.nfar, Lines: rcLines, SiteName: siteName, This: -1,
		LocalReg: localReg,
		Wide:     true, Params: g.fn.ParamCount, Inits: g.inits, Caps: caps, CallSites: g.calls,
		Handlers: g.handlerTable(), BackLive: backLive, KeepsArgs: g.fn.HasRest || g.forwardsArgs, ThisRef: g.thisRef,
	}
	rc.Reach = int32(g.reach())
	// The scratch's tables as the code grew them, for the next compile.
	if g.caps != nil {
		g.s.caps = g.caps
	}
	g.s.siteName = g.siteName[:0]
	g.s.marks, g.s.auxes, g.s.farNames, g.s.stores = g.marks[:0], g.auxes[:0], g.farNames[:0], g.stores[:0]
	trimInits(g.fn, rc, g.s)
	leafOf(g.fn, rc)
	if why := Verify(rc, g.fn); why != "" {
		Refuse(g.orig, why)
		return nil
	}
	return rc
}

// reach is the length of the code runs can reach (RegCode's Reach): its
// length less the instructions at its end that follow one no run goes on
// from -- a ret, a ret_undef, a throw, a jmp -- and that nothing jumps,
// branches, switches or hands an exception to (labels' answer at them).
// The last position a jump or a branch goes to is the code's as the
// jumps are patched (lastTarget), so that what follows it is told with
// nothing more read: labels' table of every position, and the handler
// table it makes, had been a compile's cost at every function.
func (g *gen) reach() int {
	code := g.code
	n := len(code)
	k := n
	for k > 1 {
		switch code[k-2].Op() {
		case bytecode.RRet, bytecode.RRetUndef, bytecode.RThrow, bytecode.RThrowRef, bytecode.RJmp:
			k--
			continue
		}
		break
	}
	if k == n {
		return n
	}
	if len(g.switches) > 0 {
		// A switch's cases are bound past this (finish): labels keeps
		// all of the code.
		return n
	}
	// The code reaches the last of [k, n) a jump, a branch or a handler
	// goes to, and all before it.
	last := k - 1
	if g.lastTarget > last {
		last = g.lastTarget
	}
	for _, p := range g.handlers {
		if to := p.to.at; to > last {
			last = to
		}
	}
	if last >= n {
		// No jump nor handler of code Verify passes goes past its end:
		// kept whole, should one.
		return n
	}
	return last + 1
}

// trailingRet gives code with a loop whose every ret returns a register a
// closure captures one ret more, past its end, which nothing jumps to: of
// a register no closure captures, a temporary the code has where one is
// free, else one more. Native code entered at a loop's header by
// on-stack replacement, which returns, has the interpreter end the frame
// at such a ret, the value written to its register (the VM's findReturns):
// a captured register's written so would change what the closure sees,
// and code with no other ret was never entered at its loops. The ret
// takes the position of the instruction before it, so that it adds no
// entry to the line table and has no statement of its own.
func (g *gen) trailingRet() {
	if len(g.backLive) == 0 || len(g.code) == 0 || len(g.caps) == 0 {
		return
	}
	var captured map[int]bool
	for _, w := range g.code {
		if w.Op() != bytecode.RClosureW {
			continue
		}
		k := int(w.BC())
		if k >= len(g.caps) || k >= len(g.fn.Constants) || g.fn.Constants[k].Fn == nil {
			continue
		}
		ups := g.fn.Constants[k].Fn.Upvalues
		for i, r := range g.caps[k] {
			if i < len(ups) && ups[i].FromParent {
				if captured == nil {
					captured = map[int]bool{}
				}
				captured[int(r)] = true
			}
		}
	}
	if len(captured) == 0 {
		return
	}
	rets := false
	for _, w := range g.code {
		if w.Op() == bytecode.RRet {
			if !captured[int(w.A())] {
				return
			}
			rets = true
		}
	}
	if !rets {
		return
	}
	// A temporary: no binding's, nor the function's, the receiver's or a
	// parameter's register, which an arguments object may alias.
	bound := map[int]bool{0: true, 1: true}
	for i := range g.fn.ParamCount {
		bound[2+i] = true
	}
	for _, r := range g.slotReg {
		if r < farReg {
			bound[int(r)] = true
		}
	}
	reg := -1
	for r := g.max; r >= 2; r-- {
		if !bound[r] && !captured[r] {
			reg = r
			break
		}
	}
	if reg < 0 {
		g.max++
		reg = g.max
	}
	g.code = append(g.code, bytecode.MakeR(bytecode.RRet, 0, r16(reg), 0, 0))
	g.pos = append(g.pos, g.pos[len(g.pos)-1])
}

// exactly is a copy of s, of its length, never nil: the code's copy of a
// table of the scratch's.
// noCaps backs the caps of the functions that make no closure, which
// nothing writes to (noCapsOf).
var noCaps [256][]uint16

// noCapsOf is the caps of a function of n constants that makes no
// closure: nil for each.
func noCapsOf(n int) [][]uint16 {
	if n <= len(noCaps) {
		return noCaps[:n:n]
	}
	return make([][]uint16, n)
}

func exactly[T any](s []T) []T {
	t := make([]T, len(s))
	copy(t, s)
	return t
}

// capturedRegs is the registers of the bindings a lexical declaration
// declares that a closure keeps.
func (g *gen) capturedRegs(d *ast.VarDecl) []int {
	var idBuf [8]*ast.Ident
	ids := idBuf[:0]
	for _, x := range d.Decls {
		ids = patternNames(x.Target, ids)
	}
	var regs []int
	for _, id := range ids {
		if res, ok := g.rec.WriteOf(id); ok && res.Kind == ResLocalInit && g.fn.Locals[res.Index].Captured && g.slotReg[res.Index] >= 0 {
			regs = append(regs, int(g.slotReg[res.Index]))
		}
	}
	return regs
}

// closeRegs closes the captures open on each of regs (close_regs): the
// closures that keep them keep the values they have, and the next closure
// made opens new ones.
func (g *gen) closeRegs(regs []int) {
	for _, r := range regs {
		g.cold(bytecode.RCloseRegs, r, 1, 0)
	}
}
