//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"math"
	"math/bits"
	"slices"
	"sync/atomic"
	"unsafe"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
	"github.com/go-quickjs/go-quickjs/internal/heap"
	"github.com/go-quickjs/go-quickjs/internal/jit/abi"
	"github.com/go-quickjs/go-quickjs/internal/jit/ir"
	"github.com/go-quickjs/go-quickjs/internal/jit/ssa"
)

// fillShapeIDs gives f the numbers of the layouts that fb keeps for the code
// (ssa.Func's SetShapeID).
func (fb *jitFeedback) fillShapeIDs(f *ssa.Func) {
	if fb == nil || f == nil {
		return
	}
	k := fb.keep()
	if len(k.shapes) == 0 {
		return
	}
	f.ShapeIDRoom(len(k.shapes))
	for _, sh := range k.shapes {
		if sh == nil {
			continue
		}
		if id := atomic.LoadUint32(&sh.recordID); id != 0 {
			f.SetShapeID(uintptr(unsafe.Pointer(sh)), id)
		}
	}
}

// jitRegFeedback is the JIT's feedback for a function's register code, the
// program compile.LowerReg makes of it (docs/register-interpreter.md,
// "Inline caches and feedback"): asked by the program's instructions, as
// the builder asks, and read through each one's origin, the register pc,
// from the caches the register interpreter fills -- a property site by its
// instruction's C, a global's by its C and name, a call's by its C
// (regCalls).
//
// What the code made from the function's register code learned at its
// exits, by register pc (jitState's regLearned), is its jitFeedback's
// entry: the property sites' cases, primitives and megamorphic marks it
// met, and the register pcs whose guards failed (Generic). jitFeedback
// holds the state its answers share; the methods the builder asks are
// jitRegFeedback's, and the snapshot of a background compile
// (jit_snapshot_gen.go) is generated from them.
type jitRegFeedback struct {
	fb *jitFeedback
	rc *bytecode.RegCode
	p  *ir.Program
	// fwd, for a callee inlined with its call's arguments, which it hands
	// on (ssa.InlineSite's Arguments), is that call: its apply_args are
	// the calls inlined with them (forwardInline).
	fwd *jitForwardFrame
	// asked are the answers Inline and NativeCalls gave, askedAt their
	// indexes by the program's instruction (askedOf).
	asked   []jitRegAsked
	askedAt []int32
	// nat is the record of its function's learning and the interpreter's
	// marks the methods that read them answer from (native).
	nat *jitNativeData
	// calls is the record of its closure's call caches and the realm's
	// built-ins the calls' methods answer from (callsData).
	calls *jitCallsData
	// live is the source its property questions read the live caches
	// through (propLive).
	live jitPropLive
	// captured are the register pcs whose regDefined came of a captured
	// binding of its callee's, for a snapshot's (gatherNode); nil where
	// nobody asks.
	captured *[]int32
	// sites holds the inline sites Inline found (newSite) where f has no
	// compile scratch, whose slab holds them otherwise.
	sites []ssa.InlineSite
}

// newSite is room for an inline site Inline found, from the compile
// scratch's slab where f has one (newInlineSite), or else from f's chunks
// of them, which grow as they are used: a site a heap object of its own, a
// compile's inlined calls had been as many allocations.
func (f *jitRegFeedback) newSite() *ssa.InlineSite {
	if sc := f.scratch(); sc != nil {
		return sc.newInlineSite()
	}
	if len(f.sites) == cap(f.sites) {
		f.sites = make([]ssa.InlineSite, 0, min(max(2*cap(f.sites), 2), 16))
	}
	f.sites = f.sites[:len(f.sites)+1]
	return &f.sites[len(f.sites)-1]
}

// jitRegFeedbackFor is cl's register code's feedback for p, the program
// LowerReg made of it.
func (r *Runtime) jitRegFeedbackFor(cl *closure, p *ir.Program) *jitRegFeedback {
	if p == nil || p.Origin == nil {
		return nil
	}
	f := r.jitRegFeedbackOf(cl)
	if f != nil {
		f.p = p
	}
	return f
}

// jitRegFeedbackOf is cl's register code's feedback with no program yet:
// a compile in the background's, whose worker lowers the program
// (jitRegJob's lowerRoot).
func (r *Runtime) jitRegFeedbackOf(cl *closure) *jitRegFeedback {
	if cl == nil || cl.fn == nil || cl.fn.RegCode() == nil {
		return nil
	}
	// Not made with jitRegFeedbackWith: the code keeps its jitFeedback
	// (jitRegEntry's keep), which is to keep none of what this asked.
	fb := &jitFeedback{r: r, fn: cl.fn, cl: cl, e: r.jitState().regLearnedOf(r.jitRegKeyOf(cl))}
	return &jitRegFeedback{fb: fb, rc: cl.fn.RegCode()}
}

// jitRegFeedbackWith is a register feedback of rc lowered as p over fb,
// both made in one allocation, for a callee a compile asks to inline: the
// root's keep holds it from its list of them (regCallees) as long as the
// code lives, and each holds the other.
func jitRegFeedbackWith(fb jitFeedback, rc *bytecode.RegCode, p *ir.Program) *jitRegFeedback {
	x := &struct {
		f  jitRegFeedback
		fb jitFeedback
	}{fb: fb}
	x.f = jitRegFeedback{fb: &x.fb, rc: rc, p: p}
	return &x.f
}

// at is the register instruction of the program's instruction pc, and what
// that instruction is.
func (f *jitRegFeedback) at(pc int) (bytecode.RInstr, ir.Op, bool) {
	return jitRegAt(f.p, f.rc, pc)
}

// jitRegAt is the register instruction of the program p's instruction pc,
// p lowered from rc, and what that instruction is (jitRegFeedback's at).
func jitRegAt(p *ir.Program, rc *bytecode.RegCode, pc int) (bytecode.RInstr, ir.Op, bool) {
	if pc < 0 || pc >= len(p.Code) || int(p.Origin[pc]) >= len(rc.Code) {
		return 0, 0, false
	}
	return rc.Code[p.Origin[pc]], p.Code[pc].Op, true
}

// name is the atom of the register instruction w's name operand n, at
// register pc rpc (bytecode.RNameFar).
func (f *jitRegFeedback) name(rpc int, n uint16) (Atom, bool) {
	return jitRegNameOf(f.rc, f.fb.cl, rpc, n)
}

// jitRegNameOf is name's of cl's register code rc.
func jitRegNameOf(rc *bytecode.RegCode, cl *closure, rpc int, n uint16) (Atom, bool) {
	i := uint32(n)
	if n == bytecode.RNameFar {
		if rpc >= len(rc.FarNames) {
			return 0, false
		}
		i = rc.FarNames[rpc]
	}
	if int(i) >= len(cl.names) {
		return 0, false
	}
	return cl.names[i], true
}

// propertyAt is the property site the program's instruction pc reads or
// writes, of the heap as it is (jitPropCode's propertyAt).
func (f *jitRegFeedback) propertyAt(pc int) (rpc int, key Atom, c *propCache, write, method, plain, ok bool) {
	code := f.propCode()
	return code.propertyAt(pc, f.propLive())
}

// propLive is the source f's property questions read the live caches
// through, kept in f and given by its address: a jitPropLive, of two
// words, given as a jitPropSrc by value is put on the heap at each
// question.
func (f *jitRegFeedback) propLive() *jitPropLive {
	if f.live.f == nil {
		f.live = jitPropLive{f: f, r: f.fb.r}
	}
	return &f.live
}

// propCode is f's function as a property site's question is decoded from
// it (jitPropCode).
func (f *jitRegFeedback) propCode() jitPropCode {
	code := jitPropCode{rc: f.rc, p: f.p}
	if cl := f.fb.cl; cl != nil {
		code.names, code.cl = cl.names, true
	}
	return code
}

// jitPropCode is what of a function a property site's question is decoded
// from: its register code, the program LowerReg made of it, and its
// closure's names, none of which changes once made, so that a worker may
// decode it as the runtime's goroutine does (jit_snapprop.go).
type jitPropCode struct {
	rc    *bytecode.RegCode
	p     *ir.Program
	names []Atom
	// cl says the feedback has a closure, whose names these are.
	cl bool
}

// at is the register instruction of the program's instruction pc, and what
// that instruction is.
func (c *jitPropCode) at(pc int) (bytecode.RInstr, ir.Op, bool) {
	if pc < 0 || pc >= len(c.p.Code) || int(c.p.Origin[pc]) >= len(c.rc.Code) {
		return 0, 0, false
	}
	return c.rc.Code[c.p.Origin[pc]], c.p.Code[pc].Op, true
}

// nameAt is the name operand n of the register instruction at rpc.
func (c *jitPropCode) nameAt(rpc int, n uint16) (Atom, bool) {
	i := uint32(n)
	if n == bytecode.RNameFar {
		if rpc >= len(c.rc.FarNames) {
			return 0, false
		}
		i = c.rc.FarNames[rpc]
	}
	if int(i) >= len(c.names) {
		return 0, false
	}
	return c.names[i], true
}

// propertyAt is the property site the program's instruction pc reads or
// writes -- get_prop's, get_method's, get_method_w's, set_prop's, or
// add_prop's read or store, which share the store's site, or a class
// field's define_field -- its register
// pc, its key, its cache by the register instruction's C, as src has it
// (nil past the closure's caches), and whether it is a write, a method's
// read, or a plain read (get_prop's).
func (c *jitPropCode) propertyAt(pc int, src jitPropSrc) (rpc int, key Atom, cache *propCache, write, method, plain, ok bool) {
	w, op, ok := c.at(pc)
	if !ok || !c.cl {
		return
	}
	if w.Op() == bytecode.RLit {
		// regexp_lit's read of its method (regLitCache).
		if op != ir.ReferenceRead {
			return 0, 0, nil, false, false, false, false
		}
		rpc = int(c.p.Origin[pc])
		key, cache, ok = src.litRead(rpc, w)
		if !ok {
			return 0, 0, nil, false, false, false, false
		}
		return rpc, key, cache, false, true, false, true
	}
	switch w.Op() {
	case bytecode.RGetProp, bytecode.RGetPropNext, bytecode.RGetMethod, bytecode.RGetMethodW, bytecode.RSetProp, bytecode.RAddProp, bytecode.RAddPropI:
	case bytecode.RDefineField:
		// A class's field: its site is its Aux, its key its own.
		if op != ir.PropertyWrite {
			return 0, 0, nil, false, false, false, false
		}
		rpc = int(c.p.Origin[pc])
		if key, ok = c.nameAt(rpc, w.C()); !ok {
			return 0, 0, nil, false, false, false, false
		}
		return rpc, key, src.cache(int(c.rc.Aux[rpc])), true, false, false, true
	default:
		return 0, 0, nil, false, false, false, false
	}
	if op != ir.PropertyRead && op != ir.ReferenceRead && op != ir.PropertyWrite {
		return 0, 0, nil, false, false, false, false
	}
	site := int(w.C())
	if site >= len(c.rc.SiteName) || int(c.rc.SiteName[site]) >= len(c.names) {
		return 0, 0, nil, false, false, false, false
	}
	key = c.names[c.rc.SiteName[site]]
	cache = src.cache(site)
	write = op == ir.PropertyWrite
	method = w.Op() == bytecode.RGetMethod || w.Op() == bytecode.RGetMethodW
	plain = w.Op() == bytecode.RGetProp || w.Op() == bytecode.RGetPropNext
	return int(c.p.Origin[pc]), key, cache, write, method, plain, true
}

// regLitCache is the cache of regexp_lit's read of its method, exec or
// test, of its literal's RegExp (compile's regexpLit), the register
// instruction w at register pc rpc, which no cache of the interpreter's
// has: a cache of the code's own, filled by a read of the method off a
// RegExp of the literal -- or none where it is found an accessor, which a
// read would call before the call it ends in (ir's windowLast) -- and the
// method's key.
func (f *jitRegFeedback) regLitCache(rpc int, w bytecode.RInstr) (key Atom, c *propCache, ok bool) {
	fb, r := f.fb, f.fb.r
	consts, k := regConsts(fb.cl.fn, f.rc), int(w.C())
	if fb.e == nil || !f.regLitFedAt(rpc) || k >= len(consts) {
		return 0, nil, false
	}
	key = atomExec
	if w.X()&bytecode.RLitTest != 0 {
		key = r.atoms.intern("test")
	}
	if fb.e.regLitReads == nil {
		fb.e.regLitReads = map[int32]*propCache{}
	}
	c = fb.e.regLitReads[int32(rpc)]
	if c == nil {
		lit, err := r.newRegExpLiteral(&consts[k])
		if err != nil || !lit.IsObject() {
			return 0, nil, false
		}
		// Filled by the first read, answered by the second.
		c = &propCache{shape: noShape, ownShape: noShape}
		learns := r.jitLearnsNow()
		r.cachedProp(c, lit.Object(), key)
		_, found := r.cachedProp(c, lit.Object(), key)
		r.jitLearnsBack(learns)
		if !found || c.getter {
			return 0, nil, false
		}
		fb.e.took()
		fb.e.regLitReads[int32(rpc)] = c
	}
	return key, c, true
}

// regKnownRead is a cache for the read of key at register pc rpc, whose own
// cache never filled -- its instruction not reached when the function was
// compiled -- filled from the object a captured binding holds now, which
// the register instruction before it reads into the read's receiver
// register (regDefined). The read's checks catch a receiver of another
// shape, as a filled cache's would. It is kept with regexp_lit's caches
// while the function's code lives (regLitReads). Without it, RegExp's
// runBlock0, compiled in the first of its two dozen loops, had each later
// loop's re.exec deoptimize until it had feedback, and was compiled again
// once a loop. A global's, or a property's of one, is left to the read's
// first run, as a site with no feedback is in V8: the reads of a branch
// that opened after the compile are compiled for at once (feedReopt).
func (f *jitRegFeedback) regKnownRead(rpc int, key Atom) (*propCache, bool) {
	fb := f.fb
	if fb.e == nil || !jitKnownReadAt(f.rc, rpc) {
		return nil, false
	}
	v, ok := f.regDefined(rpc, int(f.rc.Code[rpc].B()))
	if !ok || !v.IsObject() {
		return nil, false
	}
	o := v.Object()
	prev := fb.e.regLitReads[int32(rpc)]
	if prev != nil && prev.ownShape == fb.r.objShape(o) && prev.ownShape != noShape {
		return prev, true
	}
	// Filled by the first read, answered by the second, in a cache on the
	// stack: one is made only for a read the code is given, and kept for
	// the site: a compile again whose probe finds what the kept one holds,
	// field for field, is given that one, and one that finds anything else
	// one of its own, filled anew, as the code it is made for reads what
	// the read finds now. An own property's, its object's shape the one
	// the kept cache was filled for, is that cache's at once. It begins with
	// noShape: no layout at all is what an empty object of no prototype has.
	tmp := propCache{shape: noShape, ownShape: noShape}
	learns := fb.r.jitLearnsNow()
	fb.r.cachedProp(&tmp, o, key)
	_, found := fb.r.cachedProp(&tmp, o, key)
	fb.r.jitLearnsBack(learns)
	if !found || tmp.getter {
		return nil, false
	}
	if prev != nil && samePropCache(prev, &tmp) {
		return prev, true
	}
	c := new(propCache)
	*c = tmp
	if fb.e.regLitReads == nil {
		fb.e.regLitReads = map[int32]*propCache{}
	}
	fb.e.took()
	fb.e.regLitReads[int32(rpc)] = c
	return c, true
}

// samePropCache reports whether a and b hold the same, every field
// compared: what the compiler would generate for a == b, which the layout
// lock lists no equality function of (layouteq.txt).
func samePropCache(a, b *propCache) bool {
	return a.shape == b.shape && a.next == b.next && a.p1 == b.p1 && a.p2 == b.p2 &&
		a.s1 == b.s1 && a.s2 == b.s2 && a.cell == b.cell && a.poly == b.poly &&
		a.idx == b.idx && a.getter == b.getter && a.fills == b.fills &&
		a.instanceProto == b.instanceProto && a.ownShape == b.ownShape
}

// jitKnownReadAt reports whether the read at register pc rpc of rc reads
// what the register instruction before it reads of a captured binding, as
// regKnownRead asks.
func jitKnownReadAt(rc *bytecode.RegCode, rpc int) bool {
	if rpc < 1 || rpc >= len(rc.Code) {
		return false
	}
	op := rc.Code[rpc-1].Op()
	return op == bytecode.RGetUpval || op == bytecode.RGetUpvalCheck
}

// jitKnownReadWanted reports whether a read whose cache is c, a write's
// where write says, is answered by a cache of its own (regKnownRead): a
// read whose cache never filled.
func jitKnownReadWanted(c *propCache, write bool) bool {
	return !write && (c.shape == nil || c.shape == noShape) && c.fills == 0
}

// Property is ssa.Feedback's: the property site of a read or a write the
// program's instruction pc makes (jitPropertyOf), of the heap as it is.
func (f *jitRegFeedback) Property(pc int) (ssa.PropertySite, bool) {
	code := f.propCode()
	return jitPropertyOf(&code, pc, f.propLive(), f.fb)
}

// jitPropertyOf is Property's answer at the program's instruction pc of
// code, from what src has of the caches, of what the code learned and of
// the heap, what it keeps appended to fb's lists: the property site of a
// read or a write (propertyAt), as its cache knows it, with the cases the
// code met at its exits (jitRegDeoptSeen, jitRegHostSeen), a read's past
// what a cache holds, or a write's additions. A cache that gave up, or
// holds dictionary objects or a chain's cell, or a site that met more than
// its cases hold, is megamorphic; a read whose cache never filled searches
// the receiver's own table (Scan). The feedback derives it so from the
// live caches, a snapshot's worker from their copy (jit_snapprop.go).
func jitPropertyOf(code *jitPropCode, pc int, src jitPropSrc, fb *jitFeedback) (ssa.PropertySite, bool) {
	site, ok := jitPropertySite(code, pc, src, fb)
	if ok && !site.Megamorphic {
		jitChainCells(&site, src, fb)
	}
	if ok {
		jitInsideShapes(&site, src)
		jitVerifyChainLayouts(&site)
	}
	return site, ok
}

// jitInsideShapes says of site's own properties and additions which of
// their shapes keep every object's values in the object
// (ssa.PropertySite's Inside, PropertyAdd's), as src has it.
func jitInsideShapes(site *ssa.PropertySite, src jitPropSrc) {
	as := func(x uintptr) *shape { return *(**shape)(unsafe.Pointer(&x)) }
	own := func(s uintptr, h ssa.Holder) {
		if s != 0 && h.Object == 0 && src.inside(as(s)) {
			site.Inside = append(site.Inside, s)
		}
	}
	if site.Primitive == 0 {
		own(site.Shape, site.Holders[0])
	}
	for i := range site.Cases {
		own(site.Cases[i].Shape, site.Cases[i].Holders[0])
	}
	if a := site.Add; a != nil {
		a.Inside = src.inside(as(a.From))
	}
	for _, a := range site.Adds {
		a.Inside = src.inside(as(a.From))
	}
}

// jitChainCells gives each prototype chain of site -- its holders, its
// cases', its additions' -- the validity cell of the chain from its first
// holder up (ssa.Holder's Cell), where src has one (chainCell) and every
// holder on the chain has the layout the site is compiled for once it was
// taken: the code then takes the chain as it is, comparing none of its
// layouts, and depends on the cell, which the runtime invalidates before
// any of them changes, as V8's code depends on stable prototype chains
// (DependOnStablePrototypeChains). A chain through absentHolder, which is
// no prototype, has none. fb keeps each cell. A megamorphic site, whose
// code compares the layouts to search where they changed, takes none.
func jitChainCells(site *ssa.PropertySite, src jitPropSrc, fb *jitFeedback) {
	as := func(x uintptr) Object { return Object(x) }
	chain := func(h *[2]ssa.Holder, more []ssa.Holder) {
		if h[0].Object == 0 || h[0].Cell != 0 {
			return
		}
		first := as(h[0].Object)
		if first == absentHolder {
			return
		}
		c := src.protoCell(first)
		if c == nil {
			return
		}
		same := func(x ssa.Holder) bool {
			if x.Object == 0 {
				return true
			}
			o := as(x.Object)
			return o != absentHolder && uintptr(unsafe.Pointer(src.protoNow(o))) == x.Shape
		}
		if !same(h[0]) || !same(h[1]) {
			return
		}
		for _, x := range more {
			if !same(x) {
				return
			}
		}
		k := fb.keep()
		k.chainCells = append(k.chainCells, c)
		h[0].Cell = uintptr(unsafe.Pointer(c))
	}
	chain(&site.Holders, site.More)
	for i := range site.Cases {
		chain(&site.Cases[i].Holders, site.Cases[i].More)
	}
	if site.Add != nil && !site.Add.Define {
		chain(&site.Add.Protos, site.Add.More)
	}
	for _, a := range site.Adds {
		if a != nil && !a.Define {
			chain(&a.Protos, a.More)
		}
	}
}

// jitPropertySite is jitPropertyOf's answer before its chains are given
// their cells.
func jitPropertySite(code *jitPropCode, pc int, src jitPropSrc, fb *jitFeedback) (ssa.PropertySite, bool) {
	if w, op, ok := code.at(pc); ok && (w.Op() == bytecode.RGetPrivate || w.Op() == bytecode.RSetPrivate || w.Op() == bytecode.RPrivateIn || w.Op() == bytecode.RDefinePrivate) && code.p.Code[pc].Private {
		if w.Op() == bytecode.RDefinePrivate {
			return jitPrivateDefineOf(code, pc, src, fb)
		}
		return jitPrivatePropertyOf(code, pc, op, src, fb)
	}
	rpc, key, cache, write, _, plain, ok := code.propertyAt(pc, src)
	if !ok {
		return ssa.PropertySite{}, false
	}
	if !write {
		if site, ok := src.forward(rpc, key); ok {
			return site, true
		}
	}
	if cache == nil {
		return ssa.PropertySite{Key: uint32(key)}, true
	}
	ownNames := !write && cache.instanceProto == siteOwnNames
	if !ownNames && jitKnownReadWanted(cache, write) {
		if c, ok := src.knownRead(rpc, key); ok {
			cache = c
		}
	}
	x := src.ctx()
	site, ok := fb.siteFrom(key, write, cache, src)
	if !ok {
		return site, false
	}
	p := src.polyAt(rpc)
	deep := false
	if !write && site.Shape == 0 && site.Holders[0].Object == 0 && (cache.shape == nil || cache.shape == noShape || cache.cell != nil) {
		// A read its cache could not hold, the property past the two
		// prototypes it holds: compiled for the first of the shapes it
		// met, the others its cases.
		if cases := fb.deepCasesOf(&x, p, cache); len(cases) != 0 {
			k := cases[0]
			site.Shape, site.Index, site.Holders, site.More, site.Cases = k.Shape, k.Index, k.Holders, k.More, cases[1:]
			deep = true
		}
	}
	if write {
		site.Cases, site.Adds = fb.writeCases(p, site, src)
		if code.p.Code[pc].Define {
			jitDefineAdds(&site)
		}
	} else if site.Shape != 0 && !deep {
		site.Cases = fb.cases(p, site.Shape)
	}
	site.Megamorphic = megamorphicOf(&x, p, cache, write, site)
	site.Primitives = p != nil && p.prim
	site.OwnNames = ownNames
	if write && cache.jitPrimWriteSeen() && !x.primLeave {
		// A write the interpreter has seen make of a primitive's property
		// (jitNotePrimWrite): Go's from native code, as one the code met
		// at an exit is (jitRegHostSeen). Learned only at exits, each site
		// had deoptimized once: carried_exit_loops' 24 loops, a number's
		// write in each, had their function compiled 24 times more, the
		// interpreter running the rest of each invocation that failed.
		site.Megamorphic, site.Primitives = true, true
	}
	if plain && !site.Megamorphic && cache.fills == 0 {
		site.Scan = true
	}
	return site, true
}

// jitPrivatePropertyOf is Property's site for get_private's or
// set_private's read or write, the program's instruction pc of code,
// lowered to op: the property of the key its site's cache (Aux's high 16
// bits) met it under -- a symbol each evaluation of the class mints, which
// the code checks the key's register holds (ssa.PropertySite's Private) --
// in the objects of the shapes the cache holds of it, each an own data
// property, a write's writable: the entry's first, the rest its cases. A
// cache that holds none -- or whose first is another evaluation's key's --
// answers nothing, and the site is Go's, whose read or write fills the
// cache (regGetPrivate, regSetPrivate) for the code compiled next. For
// private_in, whose site is its whole Aux, the shapes are those of the
// objects that have the member, of any kind, and one that has given up is
// megamorphic.
func jitPrivatePropertyOf(code *jitPropCode, pc int, op ir.Op, src jitPropSrc, fb *jitFeedback) (ssa.PropertySite, bool) {
	rpc := int(code.p.Origin[pc])
	if !code.cl || rpc >= len(code.rc.Aux) {
		return ssa.PropertySite{}, false
	}
	site := int(code.rc.Aux[rpc] >> 16)
	if op == ir.HasProperty {
		site = int(code.rc.Aux[rpc])
	}
	c := src.cache(site)
	if site == 0 || c == nil {
		return ssa.PropertySite{}, false
	}
	cases, atom, ok := jitPrivateCases(c, op)
	if !ok {
		return ssa.PropertySite{}, false
	}
	sym := src.symbol(atom)
	if sym == 0 {
		return ssa.PropertySite{}, false
	}
	ps := ssa.PropertySite{Key: uint32(atom), Private: uintptr(sym)}
	ps.Megamorphic = op == ir.HasProperty && c.fills >= maxCacheFills
	k := fb.keep()
	for i, c := range cases {
		k.shapes = append(k.shapes, src.keep(c.shape))
		if i == 0 {
			ps.Shape, ps.Index = uintptr(unsafe.Pointer(c.shape)), c.idx
			continue
		}
		ps.Cases = append(ps.Cases, ssa.PropertyCase{Shape: uintptr(unsafe.Pointer(c.shape)), Index: c.idx})
	}
	return ps, true
}

// jitDefineAdds makes the additions of site a field definition's, which its
// prototypes do not intercept (ssa.PropertyAdd's Define).
func jitDefineAdds(site *ssa.PropertySite) {
	define := func(a *ssa.PropertyAdd) {
		a.Define, a.Key, a.Protos, a.More = true, site.Key, [2]ssa.Holder{}, nil
	}
	if site.Add != nil {
		define(site.Add)
	}
	for _, a := range site.Adds {
		define(a)
	}
}

// jitPrivateDefineOf is Property's site for define_private's addition, the
// program's instruction pc of code: the transitions its site's cache holds
// by the key its first has (jitPrivateAdds), the key one evaluation of the
// class minted, which the code checks the key's register holds. A site that
// has given up is megamorphic; one that holds none answers nothing.
func jitPrivateDefineOf(code *jitPropCode, pc int, src jitPropSrc, fb *jitFeedback) (ssa.PropertySite, bool) {
	rpc := int(code.p.Origin[pc])
	if !code.cl || rpc >= len(code.rc.Aux) || code.rc.Aux[rpc] == 0 {
		return ssa.PropertySite{}, false
	}
	c := src.cache(int(code.rc.Aux[rpc]))
	if c == nil {
		return ssa.PropertySite{}, false
	}
	adds, atom, ok := jitPrivateAdds(c)
	if !ok {
		return ssa.PropertySite{}, false
	}
	sym := src.symbol(atom)
	if sym == 0 {
		return ssa.PropertySite{}, false
	}
	ps := ssa.PropertySite{Key: uint32(atom), Private: uintptr(sym)}
	for i := range adds {
		if a := fb.add(&adds[i], src); a != nil {
			ps.Adds = append(ps.Adds, a)
		}
	}
	if len(ps.Adds) == 0 {
		return ssa.PropertySite{}, false
	}
	ps.Add, ps.Adds = ps.Adds[0], ps.Adds[1:]
	jitDefineAdds(&ps)
	return ps, true
}

// jitPrivateAdds are the additions a private field's site, its cache c,
// holds of the key of its first, and that key.
func jitPrivateAdds(c *propCache) (adds []propCache, atom Atom, ok bool) {
	add := func(e *propCache) {
		if e.shape == nil || e.shape == noShape || e.next == nil || e.next == setterNext || e.cell != nil || e.getter ||
			len(adds) != 0 && e.next.key != atom {
			return
		}
		atom = e.next.key
		adds = append(adds, propCache{shape: e.shape, next: e.next})
	}
	add(c)
	if p := c.poly; p != nil {
		for i := range p.n {
			add(&p.entries[i])
		}
	}
	return adds, atom, len(adds) != 0
}

// jitPrivateCases are the entries of a private member's site, its cache c,
// that jitPrivatePropertyOf compiles op for, and the key of the first:
// those jitPrivateCase says, of that key -- an object of another
// evaluation's shape is Go's, whose brand check throws.
func jitPrivateCases(c *propCache, op ir.Op) ([]propCache, Atom, bool) {
	var cases []propCache
	own := func(e *propCache) {
		if jitPrivateCase(e, op) {
			cases = append(cases, propCache{shape: e.shape, idx: e.idx})
		}
	}
	own(c)
	if p := c.poly; p != nil {
		for i := range p.n {
			own(&p.entries[i])
		}
	}
	if len(cases) == 0 {
		return nil, 0, false
	}
	atom := cases[0].shape.keys[cases[0].idx].key
	cases = slices.DeleteFunc(cases, func(c propCache) bool { return c.shape.keys[c.idx].key != atom })
	return cases, atom, true
}

// jitPrivateCase reports whether native code is compiled for e, an entry
// of a private member's site, whose operation is op: an own data
// property's for a read (ir.PropertyRead) or a write, a write's writable;
// any member's for its presence (ir.HasProperty).
func jitPrivateCase(e *propCache, op ir.Op) bool {
	sh := e.shape
	if sh == nil || sh == noShape || sh == dictShape || e.ownShape != sh || e.getter || e.idx < 0 || e.idx >= sh.n || sh.loose {
		return false
	}
	p := &sh.keys[e.idx]
	return p.flags&(propDeleted|propUninit) == 0 && (op == ir.HasProperty || !p.isAccessor()) &&
		(op != ir.PropertyWrite || p.flags&propWritable != 0)
}

// StringProperty is ssa.StringPropertyFeedback's: a method's read whose
// cache holds no shape, of a method of the prototype of the primitive its
// receivers have been -- a string's, or the BigInt's, number's or boolean's
// the code met at its exits -- read off that prototype (jitFeedback's
// stringPropertyOf).
func (f *jitRegFeedback) StringProperty(pc int) (ssa.PropertySite, bool) {
	if f.fb.e == nil {
		return ssa.PropertySite{}, false
	}
	rpc, key, cache, _, method, _, ok := f.propertyAt(pc)
	if !ok || !method || cache == nil {
		return ssa.PropertySite{}, false
	}
	return f.stringPropertyAt(rpc, key, cache)
}

// stringPropertyAt is StringProperty's answer for the method's read of key
// at register pc rpc, its cache cache, as accessorAt is Accessor's.
func (f *jitRegFeedback) stringPropertyAt(rpc int, key Atom, cache *propCache) (ssa.PropertySite, bool) {
	if f.fb.e == nil {
		return ssa.PropertySite{}, false
	}
	return f.fb.stringPropertyOf(rpc, cache, key, false)
}

// Accessor is ssa.AccessorFeedback's: the getter a plain or method read
// found on its receivers or their prototypes, or the setter a write found
// (jitFeedback's accessorOf): from its cache, the entries it held before,
// and what the code met at its exits. Go calls it from native code, or
// the code inlines it (accessorInline).
//
// An element read's by a key string, of one key whose getter it met
// (jitKeyedAccessorSeen), is a read of that key's atom (keyedAccessorAt).
// A private member's has a site of its own kind (privateAccessorAt).
func (f *jitRegFeedback) Accessor(pc int) (ssa.AccessorSite, bool) {
	rpc, key, cache, write, method, plain, ok := f.propertyAt(pc)
	if !ok {
		code := f.propCode()
		if rpc, ok := code.keyedAccessorAt(pc); ok {
			return f.keyedAccessorAt(rpc)
		}
		if rpc, write, ok := code.privateAccessorAt(pc); ok {
			return f.privateAccessorAt(rpc, write)
		}
		return ssa.AccessorSite{}, false
	}
	if cache == nil || !write && !plain && !method {
		return ssa.AccessorSite{}, false
	}
	return f.accessorAt(rpc, key, cache, write)
}

// accessorAt is Accessor's answer for the read or write of key at register
// pc rpc, its cache cache: of the register code, which a snapshot's
// gather asks it by (jitPropData's askedAt).
func (f *jitRegFeedback) accessorAt(rpc int, key Atom, cache *propCache, write bool) (ssa.AccessorSite, bool) {
	a, fns, ok := f.fb.accessorOf(rpc, cache, key, write)
	return f.accessorCalled(a, fns, ok, write)
}

// accessorCalled is a, an accessor site that has met fns, with the inline
// site and the native call the code makes of the one function, where it
// may; or, of several, or of one by its code (jitAccessorSpread), the
// native calls of those it may call so (ssa.AccessorSite's Calls) -- none,
// and Go makes each -- and any function through its link past
// jitCallTargets of them.
func (f *jitRegFeedback) accessorCalled(a ssa.AccessorSite, fns []jitAccessorFn, ok, write bool) (ssa.AccessorSite, bool) {
	if !ok {
		return a, false
	}
	r := f.fb.r
	if jitAccessorSpread(fns) {
		for i := range fns {
			if cl := r.jitAccessorClosure(&fns[i]); cl != nil {
				if site, ok := f.accessorCall(fns[i].fn, cl, write, fns[i].byCode); ok {
					a.Calls = append(a.Calls, site)
				}
			}
		}
		if q := f.callCtx(); len(a.Calls) != 0 && len(fns) == jitCallTargets && q.cl != nil && !q.rc.Typed {
			s := &a.Calls[0]
			s.Generic, s.GenericEnv, s.GenericRealm = true, uintptr(q.cl.env), uintptr(unsafe.Pointer(q.cl.realm))
		}
		return a, true
	}
	callee := fns[0].fn
	cl := r.jitAccessorClosure(&fns[0])
	if cl == nil {
		return a, true
	}
	if site, ok := f.accessorInline(callee, cl, write); ok {
		a.Inline = &site
	}
	// Its native call, where the builder does not inline it -- past the
	// inlining's budget, a getter's loop among them.
	if site, ok := f.accessorCall(callee, cl, write, false); ok {
		a.Call = &site
	}
	return a, true
}

// accessorCall is the native call of the getter or setter callee, cl's
// function object, a register read or write makes where it is not inlined
// (AccessorSite's Call), through its function's link, as a method's call
// of it is (regCallSite): register code native callers may call, not an
// arrow that reads its this, which the receiver in its register 1 is not
// (accessorOf). The read or write has no window of its registers; the call makes
// its callee's past the VM's stack's top, as every register call does --
// the function in its register 0 where it reads it, the receiver in 1, a
// setter's value in 2 (mir's windowAccessor) -- Window marking it register
// code's. A callee with no code native callers may call yet Go runs from
// native code at each call (the link's entry 0) and compiles for them
// (jitRegKnownCallee), as it does a call's callee. byCode has the function
// checked by its code, as a call's is (callSite), whose closure, captured
// bindings and realm are the function's at run time: callee may be 0 then.
func (f *jitRegFeedback) accessorCall(callee Object, cl *closure, write, byCode bool) (ssa.CallSite, bool) {
	r := f.fb.r
	argc := jitB2i(write)
	rc := cl.reg
	if rc == nil {
		return ssa.CallSite{}, false
	}
	// One known by its code alone has no object of it left: its facts are
	// its closure's (jitRegTargetFree).
	fd := r.objFn(callee)
	if fd == nil {
		fd = &funcData{closure: cl, arrow: cl.fn.Kind == bytecode.KindArrow}
	}
	if isClassConstructorKind(cl.fn.Kind) || !r.jitRegTargetGiven(fd, cl, rc, argc) || fd.arrow && cl.fn.UsesThis {
		return ssa.CallSite{}, false
	}
	l := r.jitState().regLinkOf(cl, rc)
	k := f.fb.keep()
	k.links = append(k.links, l)
	site := ssa.CallSite{
		Callee: uintptr(callee), Closure: uintptr(unsafe.Pointer(cl)),
		Entry: uintptr(unsafe.Pointer(&l.entry)), Count: uintptr(unsafe.Pointer(&l.in)),
		Argc: argc, Method: true, Params: 2 + int(rc.params), LocalCount: int(rc.numRegs), ThisSlot: -1,
		Window: 1, FrameArgs: rc.args, ReadsFunction: true,
	}
	if byCode {
		site.ByCode, site.Env, site.Realm = jitCodeWord(cl.fn), uintptr(cl.env), uintptr(unsafe.Pointer(cl.realm))
		site.Callee, site.Closure = 0, 0
	} else {
		k.holders = append(k.holders, callee)
	}
	if cl.fn.HasTailCall {
		// As a method call's: its calls in tail position may give its
		// frame up.
		site.Tail, site.TailFrame = true, true
	}
	return site, true
}

// accessorInline is the getter or setter callee, cl's function object, of
// a register read or write, to inline (AccessorSite's Inline), as a
// method's call of it is (Inline): register code native callers may call,
// not the compiled function's, nor an arrow that reads its this
// (accessorOf), nor one that keeps its arguments (regCode's args): the builder leaves such a callee's
// arguments.length and arguments[k] to an exit, whose frame of the
// inlined level is given the arguments of a call's window alone
// (jitRegInlineArgs) -- a setter's, inlined, counted none. Its window the
// function, from a cell (InlineSite's FunctionCell), the receiver, a
// setter's value.
func (f *jitRegFeedback) accessorInline(callee Object, cl *closure, write bool) (ssa.InlineSite, bool) {
	r := f.fb.r
	argc := jitB2i(write)
	if cl.reg == nil || !r.jitRegCallable(callee, cl, cl.reg, argc) || r.objFn(callee).arrow && cl.fn.UsesThis || cl.fn == f.fb.fn || cl.fn == f.fb.keep().fn ||
		r.jitNoInlined(cl.fn) || cl.reg.args || r.jitMegaGetter(cl) {
		return ssa.InlineSite{}, false
	}
	p, err := f.fb.r.jitRegLower(cl, cl.reg.rc, jitLowerInline)
	if err != nil {
		return ssa.InlineSite{}, false
	}
	r.jitRegSeenInlined(f.fb.keep(), cl)
	k := f.fb.keep()
	cell := new(Value)
	*cell = Obj(callee)
	k.cells = append(k.cells, cell)
	k.holders = append(k.holders, callee)
	k.inlined = append(k.inlined, cl)
	return ssa.InlineSite{
		Program: p, Feedback: r.jitRegCalleeOf(k, cl, callee, p), Inlined: r.jitRegInlinedOf(cl),
		Callee: uintptr(callee), Closure: uintptr(unsafe.Pointer(cl)),
		Argc: argc, Method: true, Params: 2 + int(cl.reg.params), ThisSlot: -1, Window: true,
		Upvalues: jitUpvalueCells(callee, cl), FunctionCell: uintptr(unsafe.Pointer(cell)),
	}, true
}

// Global is ssa.Feedback's: the global a read, a write or a strict
// assignment's check at the program's instruction pc names, found where
// the global object or a script's lexical bindings have it, starting from
// the slot its cache, by the register instruction's C, remembers.
func (f *jitRegFeedback) Global(pc int) (ssa.GlobalSite, bool) {
	w, op, ok := f.at(pc)
	if !ok || f.fb.cl == nil || !jitGlobalOp(op) {
		return ssa.GlobalSite{}, false
	}
	return f.globalAt(int(f.p.Origin[pc]), w)
}

// CallShape is ssa.CalledClosureFeedback's: the argument count of the call
// at the program's instruction pc, and whether it is a method's -- call_w's
// and call_method_w's, not one in tail position, nor, in the function's own
// code, one whose inlining left native code too often (jitInlineLeft).
func (f *jitRegFeedback) CallShape(pc int) (int, bool, bool) {
	return f.native().callShape(pc)
}

// CalledClosure is ssa.CalledClosureFeedback's: the closure closure_w makes
// at the program's instruction pc, which the code's calls of it -- its own,
// or a callee's it is given to -- may inline, leaving it unmade (ssa's
// calledClosures): its template, which the code keeps, as the inlined
// frames' closure an exit names, and what it captures -- a register of its
// maker's (the register code's Caps), or one of the maker's own captured
// bindings -- and its function's InlineSite (madeInline); and the
// instructions of the maker's that close what it captures at a scope's end
// (close_regs, which the register form's lowering leaves to Go whole,
// naming no register the builder sees), past which a call inlined would
// read the binding the scope's next entry makes, the closure the one it
// took (MadeCallback's Closes). Not an arrow that reads its maker's
// new.target or super (jitNeedsMaker). In the function's own code alone.
func (f *jitRegFeedback) CalledClosure(pc int) (ssa.MadeCallback, ssa.InlineSite, bool) {
	q := f.callCtx()
	return jitCalledClosureOf(&q, pc, jitInlineLive{f})
}

// callTarget is the function the call at the program's instruction pc last
// called, as its site's cache (regCalls, by the register instruction's C)
// holds it: a monomorphic target from the first compile. Its closure is nil
// for a built-in.
func (f *jitRegFeedback) callTarget(pc int) (Object, *closure, bool) {
	return f.callsData().callTarget(pc)
}

// StringCell is ssa.ConstantFeedback's: a cell holding the string constant
// the program's instruction pc reads, as jitFeedback's, and the constant.
func (f *jitRegFeedback) StringCell(pc int) (cell uintptr, word uint64, ok bool) {
	c := f.constSrc()
	return jitStringCellOf(&c, pc, f.fb.keep())
}

// StringContent is ssa.StringContentFeedback's: the string the constant at
// the program's instruction pc is, flat.
func (f *jitRegFeedback) StringContent(pc int) (string, bool) {
	c := f.constSrc()
	return jitStringContentOf(&c, pc)
}

// BigIntCell is ssa.BigIntConstFeedback's: the cell a copy of the BigInt
// constant at the program's instruction pc is in, as jitFeedback's.
func (f *jitRegFeedback) BigIntCell(pc int) (uintptr, uint64, int, bool) {
	c := f.constSrc()
	return jitBigIntCellOf(&c, pc, f.fb.keep())
}

// Generic is ssa.Feedback's: the register instruction of the program's
// instruction pc is one a guard of the function's code failed at before
// (jitState's regLearned): built generic, what it did not expect is Go's to
// make.
func (f *jitRegFeedback) Generic(pc int) bool {
	return f.native().generic(pc)
}

// regLitFed reports whether the program's instruction pc, of regexp_lit's
// expansion (compile's regexpLit), is fed: not after a guard of it failed,
// from which on the builder leaves the instruction to Go whole at its
// start -- a literal, a read or a call it is not fed for is an exit there.
func (f *jitRegFeedback) regLitFed(pc int) bool {
	return f.regLitFedAt(int(f.p.Origin[pc]))
}

// regLitFedAt is regLitFed's of register pc rpc.
func (f *jitRegFeedback) regLitFedAt(rpc int) bool {
	return f.fb.e == nil || !jitListHas(f.fb.e.failed, int32(rpc))
}

// Resumed is ssa.ResumeFeedback's: Go has gone on at register pc rpc, after
// what it ran where the code had no entry (jitRegResumeSeen), which the next
// compile has one at. The builder asks it by the state's PC, a register
// pc. After a call of the function itself, which its recursion's outer
// runs are all suspended at, it has one too: one leaving deep in the
// recursion has Go go on after the call in each, which had run the rest of
// each outer level in the interpreter. Whether the call calls the function
// is its targets' answer, found here where no question of the compile has
// found them yet (callsItself): a call's targets are learned as they are
// found (callTargets), and answered from what the learning held at the
// first ask, Resumed had depended on whether the call's own questions --
// Inline, NativeCalls -- were asked before it, which an ask the plan left
// out changed.
func (f *jitRegFeedback) Resumed(rpc int) bool {
	e := f.fb.e
	if e == nil {
		return false
	}
	if slices.Contains(e.resumed, uint32(rpc)) {
		return true
	}
	return f.callsItself(rpc - 1)
}

// callsItself reports whether the code calls its own function natively,
// or inlined, at register pc rpc, as its learning holds once the call's
// targets are found: found here where no question of the compile found
// them before (jitFeedback's found).
func (f *jitRegFeedback) callsItself(rpc int) bool {
	fb := f.fb
	if rpc < 0 || rpc >= len(f.rc.Code) {
		return false
	}
	if w := f.rc.Code[rpc]; !fb.targetsFound(rpc) {
		switch op := jitRegCallOp(w.Op()); op {
		case bytecode.RCallW, bytecode.RCallMW, bytecode.RNewW:
			q := f.callCtx()
			q.p = nil
			var t jitRegTargets
			q.callTargets(&t, rpc, w, int(w.X()), op == bytecode.RCallMW)
		}
	}
	// What the learning holds past what was looked at before: a compile's
	// questions append to its lists, and write an entry anew only as another
	// closure's of the same function (jitLearnedByCode). Searched whole for
	// each call, the lists had cost a function of 1,200 calls 1,200 times
	// their length.
	for i, list := range [2][]jitInline{fb.e.nativeCalls, fb.e.inlines} {
		for k := min(fb.selfSeen[i], len(list)); k < len(list); k++ {
			// Its function's, by the template's address, which the closure
			// has whether it lives or not (jitWeakClosure).
			if x := &list[k]; x.cl.fn == uintptr(unsafe.Pointer(fb.fn)) && x.pc >= 0 && int(x.pc) < len(f.rc.Code) {
				if fb.self == nil {
					fb.self = make([]bool, len(f.rc.Code))
				}
				fb.self[x.pc] = true
			}
		}
		fb.selfSeen[i] = len(list)
	}
	itself := fb.self != nil && fb.self[rpc]
	if verifyWindows {
		held := false
		for _, x := range jitTargets(fb.e) {
			held = held || int(x.pc) == rpc && x.cl.fn == uintptr(unsafe.Pointer(fb.fn))
		}
		if held != itself {
			panic(fmt.Sprintf("vm: the call at register pc %d calls its own function: %v by the learning, %v as noted", rpc, held, itself))
		}
	}
	return itself
}

// targetsFound reports whether a question of the compile has found the
// targets of the call at register pc rpc (found).
func (fb *jitFeedback) targetsFound(rpc int) bool {
	return rpc < len(fb.found) && fb.found[rpc]
}

// snapshotStatePCs visits the sparse lists backing the state questions.
// Unlisted PCs already have false answers in jitRegSnapshot.get.
func (fb *jitRegFeedback) snapshotStatePCs(s *jitSnapshot) {
	if t := &s.d.calls.tg; t.gathered {
		// Derived on the worker, from the learning as it is now and what
		// the derivations append to it (jitTargetsDerive).
		t.late(fb)
		return
	}
	e := fb.fb.e
	if e == nil {
		return
	}
	n := int64(len(fb.rc.Code))
	for _, pc := range e.resumed {
		if int64(pc) < n {
			jitRegSnapAskResumed(s, fb, int(pc))
		}
	}
	for _, x := range jitTargets(e) {
		// After a call of the function itself (callsItself).
		if pc := int64(x.pc) + 1; x.cl.fn == uintptr(unsafe.Pointer(fb.fb.fn)) && pc >= 0 && pc < n {
			jitRegSnapAskResumed(s, fb, int(pc))
		}
	}
	for _, pc := range e.failedEntries {
		if int64(pc) < n {
			jitRegSnapAskEntryGeneric(s, fb, int(pc))
		}
	}
}

// EntryGeneric is ssa.Feedback's: an entry at register pc pc whose
// speculation failed before (jitRegEntrySeen), which the builder asks by
// the state's PC, a register pc.
func (f *jitRegFeedback) EntryGeneric(pc int) bool {
	return f.fb.e != nil && slices.Contains(f.fb.e.failedEntries, uint32(pc))
}

// Inline is ssa.Feedback's: a plain call, a method's or a construction of a
// base constructor -- call_w's, call_method_w's, new_w's, or a call in tail
// position, tail_call_w's and tail_call_method_w's -- of one function, the
// one its site's cache holds and its code learned it calls or constructs
// with (regCallSites), no other, that runs register code native callers may
// call, not the caller's own nor the compiled function's, nor an arrow, is
// the callee to inline, its program its register code lowered for an
// inlined frame (LowerRegInline), asked by its own register feedback, the
// root's keep holding what its sites name; the builder decides whether its
// program may be (ssa's InlineCalls) and fits, and how deep. An inlined
// callee's calls are asked so too, of its own caches and what its code
// learned, as V8 inlines a callee's callees. A call whose inlined callee
// left native code too often is not inlined again (jitInlineLeft's
// notInline). A callee that keeps its arguments is inlined too: one that
// reads them, its reads the call's (ReadsArguments); one that hands them
// on, with them, its apply_args the inlined calls of what it forwards to
// (Arguments, forwardInline).
//
// Asked once a compile for each instruction (askedOf): the builder asks it
// of each of the root's calls in each of its builds, and of each call of a
// callee it plans to inline, and the answer, a search of the VM's caches
// and a callee's feedback made, does not change while it builds.
func (f *jitRegFeedback) Inline(pc int) (ssa.InlineSite, bool) {
	a := f.askedOf(pc)
	if a == nil {
		return f.inline(pc)
	}
	if a.did&askedInline == 0 {
		// Found before a is written: the finding may grow the answers.
		site, ok := f.inline(pc)
		a = f.askedOf(pc)
		a.did |= askedInline
		if ok {
			// Taking &site would allocate it even for a rejected inline.
			a.site = f.newSite()
			*a.site = site
		}
	}
	if a.site == nil {
		return ssa.InlineSite{}, false
	}
	return *a.site, true
}

// jitRegAsked is what a register compile's feedback answered for one of
// its program's instructions, asked once (jitRegFeedback's askedOf): its
// Inline's answer, site, nil for none, and its NativeCalls', calls, where
// did says they were asked.
type jitRegAsked struct {
	site    *ssa.InlineSite
	calls   []ssa.CallSite
	targets []ssa.InlineSite
	did     uint8
}

// What a jitRegAsked holds (did).
const (
	askedInline uint8 = 1 << iota
	askedCalls
	askedTargets
)

// InlineTargets is ssa.PolyInlineFeedback's: at a plain call or a
// method's of from two to four functions (callTargets), in the order of
// the call's targets, the InlineSite of each that Inline would inline
// were it the call's only one, as Inline makes it, for the builder to
// inline behind a check of its function, and a site of no program for
// each other, which the call makes; nil where none may be inlined
// (jitInlineTargetsOf). Asked once a compile for each instruction, as
// Inline is.
func (f *jitRegFeedback) InlineTargets(pc int) []ssa.InlineSite {
	a := f.askedOf(pc)
	if a == nil {
		return f.inlineTargets(pc)
	}
	if a.did&askedTargets == 0 {
		// Found before a is written: the finding may grow the answers.
		sites := f.inlineTargets(pc)
		a = f.askedOf(pc)
		a.did |= askedTargets
		a.targets = sites
	}
	return a.targets
}

// inlineTargets is InlineTargets' answer, found, of the live state.
func (f *jitRegFeedback) inlineTargets(pc int) []ssa.InlineSite {
	q := jitCallCtx{p: f.p, rc: f.rc, src: jitCallLive{f}}
	if f.fb != nil {
		q = f.callCtx()
	}
	return jitInlineTargetsOf(&q, pc, jitInlineLive{f}, f.scratch())
}

// askedOf is the answers f gave for its program's instruction pc, made
// empty at its first ask, or nil past the program. The answers are by
// index, which askedAt keeps by pc, one past it: most of a program's
// instructions are no calls.
func (f *jitRegFeedback) askedOf(pc int) *jitRegAsked {
	if pc < 0 || pc >= len(f.p.Code) {
		return nil
	}
	if f.askedAt == nil {
		// Room for an answer at each call, which is what is asked of,
		// made once rather than grown by doubling.
		n := 0
		for _, in := range f.p.Code {
			if in.Op == ir.Call || in.Op == ir.Host {
				n++
			}
		}
		if sc := f.scratch(); sc != nil {
			f.askedAt = sc.allocInt32(len(f.p.Code))
			f.asked = sc.allocAsked(n)
		} else {
			f.askedAt = make([]int32, len(f.p.Code))
			f.asked = make([]jitRegAsked, 0, n)
		}
	}
	if i := f.askedAt[pc]; i != 0 {
		return &f.asked[i-1]
	}
	a := f.appendAsked()
	f.askedAt[pc] = int32(len(f.asked))
	return a
}

// jitRegCalleeOf is the feedback of cl's register code lowered as p for a
// callee that the compile whose root's feedback is k asks to inline: one
// for all of its calls the compile asks of (k's regCallees), as its
// answers are its code's, its caches' and those of what callee, the function
// called, captures (jitFeedback's callee), the same at each -- but a
// forwarding callee's, whose frame is its call's (jitRegFeedback's fwd).
// Made at each ask, they had been most of what the asks allocated, a
// large function asking of every call it makes, and inlining a few. Each
// is made in the compile scratch where k has one (jitCalleePair), the
// compile's alone.
func (r *Runtime) jitRegCalleeOf(k *jitFeedback, cl *closure, callee Object, p *ir.Program) *jitRegFeedback {
	if !jitApart(cl) {
		callee = 0
	}
	for _, c := range k.regCallees {
		// sharecheck: callee, compared beside it, is the function where its
		// captures may be its own (TestJITFunctionsAlikeShareASnapshot).
		if c.fb.cl == cl && c.fb.callee == callee && c.p == p {
			return c
		}
	}
	fb := r.jitCalleeFeedback(k, cl, callee)
	var c *jitRegFeedback
	if sc := k.scratch; sc != nil {
		pair := sc.newCalleePair()
		pair.fb = fb
		pair.f = jitRegFeedback{fb: &pair.fb, rc: cl.fn.RegCode(), p: p}
		c = &pair.f
	} else {
		c = jitRegFeedbackWith(fb, cl.fn.RegCode(), p)
	}
	k.regCallees = append(k.regCallees, c)
	return c
}

// jitCalleeLearned is what the code of cl, a callee a compile asks to
// inline, learned (regLearnedOf), asked by whatever reads it for a compile
// of its caller. A callee whose code was parked as the runtime returned to
// its host is brought back first (jitRegUnpark): what it learned is in its
// parked state, whose objects it may hold no longer, and until then its
// function has only the copy that names none (regForgotten).
func (r *Runtime) jitCalleeLearned(cl *closure) *jitEntry {
	s, key := r.jitState(), r.jitRegKeyOf(cl)
	if e := s.regParked[key]; e != nil {
		s.jitRegUnpark(e)
	}
	return s.regLearnedOf(key)
}

// jitCalleeFeedback is the feedback of cl's code for the compile whose
// root's is k, which inlines it where it calls callee, 0 where it is not
// known by its object: every callee's is made here, so that none is asked
// while its code is parked (jitCalleeLearned).
func (r *Runtime) jitCalleeFeedback(k *jitFeedback, cl *closure, callee Object) jitFeedback {
	if !jitApart(cl) {
		callee = 0
	}
	return jitFeedback{callee: callee, r: r, fn: cl.fn, cl: cl, e: r.jitCalleeLearned(cl), root: k}
}

// inline is Inline's answer, found, of the live state (jitInlineOf).
func (f *jitRegFeedback) inline(pc int) (ssa.InlineSite, bool) {
	q := jitCallCtx{p: f.p, rc: f.rc, src: jitCallLive{f}}
	if f.fb != nil {
		// A test's feedback of a program alone has none.
		q = f.callCtx()
	}
	return jitInlineOf(&q, pc, jitInlineLive{f})
}

// jitRegCallOp is op with a call in tail position's opcode as the
// ordinary call's, as native code makes it where the stack is shallow.
func jitRegCallOp(op bytecode.ROp) bytecode.ROp {
	switch op {
	case bytecode.RCallWT:
		return bytecode.RCallW
	case bytecode.RCallMWT:
		return bytecode.RCallMW
	}
	return op
}

// GoCalls is ssa.GoFeedback's: native code made from register code calls
// Go, which makes what needs no frame of the VM's from what the code passes
// it, and a call on the register frame (jitRegGoCall); what needs more, a
// call of Go refuses, and the code leaves there.
func (f *jitRegFeedback) GoCalls() bool { return f.native().goCalls() }

// NativeCalls is ssa.Feedback's: a call -- call_w's, call_method_w's or
// new_w's, of any number of operands -- of the function
// its site's cache holds (regCalls), or of one its code learned it calls,
// a construction's with a pool of its objects, where that runs register
// code native callers may call, is a native call of it (regCallSites); any
// other of no more operands than a call of Go takes is a call of Go
// (ssa.GoCall), which makes it on the register frame without leaving
// native code (jitRegGoCall), and one of more leaves. A call in tail
// position is
// neither, which the interpreter makes in constant space at a host exit.
//
// Asked once a compile for each instruction, as Inline is.
func (f *jitRegFeedback) NativeCalls(pc int) []ssa.CallSite {
	a := f.askedOf(pc)
	if a == nil {
		return f.nativeCalls(pc)
	}
	if a.did&askedCalls == 0 {
		calls := f.nativeCalls(pc)
		a = f.askedOf(pc)
		a.calls, a.did = calls, a.did|askedCalls
		return calls
	}
	return a.calls
}

// nativeCalls is NativeCalls' answer, found.
func (f *jitRegFeedback) nativeCalls(pc int) []ssa.CallSite {
	q := f.callCtx()
	return q.nativeCalls(pc)
}

// nativeCalls is NativeCalls' answer, of q's source. What it answers
// reading the heap, or making what the runtime keeps, it asks of the live
// feedback (mustLive), at the PCs a snapshot's gather asks on the
// runtime's goroutine (callsLive).
func (q *jitCallCtx) nativeCalls(pc int) []ssa.CallSite {
	w, op, ok := jitRegAt(q.p, q.rc, pc)
	if ok && op == ir.IterStep && (w.Op() == bytecode.RIterNext && !q.p.Code[pc].When || w.Op() == bytecode.RIterStep) && !q.p.Code[pc].Rest {
		// A loop's or a destructuring's step's native call of its iterator's next
		// (regStepSites).
		return q.stepSites(pc)
	}
	if ok && op == ir.IterClose && w.Op() == bytecode.RIterClose {
		// A cursor's close's native call of its iterator's return.
		return q.protocolSites(pc)
	}
	if ok && op == ir.Host && q.p.Code[pc].Whole && w.Op() == bytecode.RForOfStart {
		// A for...of's start's native call of its iterable's
		// Symbol.iterator, and Go's of any other start.
		return append(q.protocolSites(pc), q.wholeSite(pc, w)...)
	}
	if ok && (op == ir.Host && q.p.Code[pc].Whole || op == ir.FieldDefine && w.Op() == bytecode.RDefineField) {
		// An instruction Go runs whole, its fast paths native code's
		// (regWholeSite).
		return q.wholeSite(pc, w)
	}
	if !ok || op != ir.Host || !q.p.Code[pc].Window {
		return nil
	}
	switch w.Op() {
	case bytecode.RTypeof:
		// Its name, which Go makes from native code.
		return q.singleCallSite(ssa.CallSite{Go: ssa.GoCall, TypeOf: true, ThisSlot: -1})
	case bytecode.RInstanceOf, bytecode.RInstanceOfNext:
		// Go's, from native code, by the site's cache, as the interpreter
		// makes it: it may run code, a Symbol.hasInstance method or a
		// proxy's trap.
		return q.singleCallSite(ssa.CallSite{Go: ssa.GoCall, InstanceOf: true, Argc: 1, ThisSlot: -1})
	}
	rpc := int(q.p.Origin[pc])
	if w.Op() == bytecode.RSuperCall {
		// A derived constructor's super(...) (regSuperSites).
		return q.superSites(pc, w)
	}
	if w.Op() == bytecode.RLit {
		// regexp_lit's call of the method its expansion read, of its one
		// argument: Go's from native code, as call_method_w's marked to
		// give the literal back (jitRegGoCall), or the leaf's (Leaf), its
		// receiver the literal's RegExp from its pool (regLitPool), which
		// the leaf gives back to it (ssa.CallSite's Give,
		// jitRegExpLeafGive).
		if l := q.src.learned(); l != nil && jitListHas(l.failed, int32(rpc)) {
			// Fed no more (regLitFed).
			return nil
		}
		return q.singleCallSite(ssa.CallSite{Go: ssa.GoCall, Argc: 1, Method: true, ThisSlot: -1, Give: q.litPool(rpc, w)})
	}
	if rpc < len(q.rc.Marks) && q.rc.Marks[rpc]&bytecode.RMarkTail != 0 {
		return nil
	}
	// A call in tail position (tail_call_w, tail_call_method_w) is made as
	// the ordinary call, where the stack is shallow (ir's Tail).
	argc, method := int(w.X()), w.Op().MethodCall()
	if w.Op() == bytecode.RApplyArgs {
		// f.apply(x, arguments): a native call of the functions its code
		// learned it forwards to (regCallSite's Forward), or else a call of
		// Go, which makes it from the frame's arguments in the context --
		// Array.apply(null, arguments) without a frame (jitForwardPlain) --
		// the realm's apply checked by the code.
		applyFn := q.src.realm().applyFn
		if !q.p.Forwards || applyFn == 0 {
			return nil
		}
		if sites := q.forwardSites(pc, w); len(sites) != 0 {
			return sites
		}
		k := q.src.keep()
		k.holders = append(k.holders, applyFn)
		return q.singleCallSite(ssa.CallSite{Go: ssa.GoCall, Forward: true, Apply: uintptr(applyFn), Argc: 2, ThisSlot: -1})
	}
	n := argc + 1
	if method {
		n++
	}
	// More operands than a call of Go takes in the context: a native call
	// all the same, its window holding them, where Go reads them when it
	// makes the call (mir's windowGoCall) -- not a call of Go alone, which
	// has nowhere else to take them from, nor a built-in's.
	wide := n > abi.MaxGoArgs
	if w.Op() == bytecode.RNewW {
		if site, ok := q.allocSite(rpc, w, argc); ok && !wide {
			return q.singleCallSite(site)
		}
		if l := q.src.learned(); !wide && l != nil && slices.Contains(l.genericCalls, int32(rpc)) {
			// A construction that met more functions than it constructs
			// with natively (jitRegGenericNew) -- classes a loop makes
			// anew, each with a prototype of its own -- is Go's from native
			// code, whatever it constructs with, as V8's code constructs
			// through its generic Construct builtin.
			return q.singleCallSite(ssa.CallSite{Go: ssa.GoCall, Argc: argc, New: true, ThisSlot: -1})
		}
	}
	if sites, generic := q.callSites(pc, w, argc, method); len(sites) != 0 {
		l := q.src.learned()
		fb := q.src.callFeed(int(w.C()))
		if sites[0].Via != 0 && !wide && (len(sites) > 1 || generic || l != nil && slices.Contains(l.genericCalls, int32(rpc)) || fb.flags&(jitFeedGeneric|jitFeedMega) != 0) {
			// A call through Function.prototype.call (ssa.CallSite's Via)
			// that has met more than one function, or a function native
			// callers never call: any function of the caller's environment
			// and realm with code native callers may call, through its link,
			// x its receiver (mir's genericCheck of the call's receiver), as
			// V8's code calls through its Call builtin a G its feedback has
			// not settled on; any other the call of Go. Made by Go at every
			// call, it had been the commonest call of Go of Web Tooling's
			// parsers: acorn's 155,000 a run, lebab's 229,000.
			sites = nil
			if realm := q.src.realm(); realm.callFn != 0 && argc >= 1 && q.cl != nil && !q.rc.Typed {
				k := q.src.keep()
				k.holders = append(k.holders, realm.callFn)
				return q.singleCallSite(ssa.CallSite{Generic: true, GenericMet: true, Via: uintptr(realm.callFn),
					GenericEnv: uintptr(q.cl.env), GenericRealm: uintptr(unsafe.Pointer(q.cl.realm)),
					Argc: argc, Method: true, ThisSlot: -1, Window: q.window(pc)})
			}
		}
		if len(sites) != 0 {
			if w.Op() != bytecode.RNewW {
				if q.cl != nil && !q.rc.Typed {
					sites[0].GenericEnv, sites[0].GenericRealm = uintptr(q.cl.env), uintptr(unsafe.Pointer(q.cl.realm))
				}
				met := generic || l != nil && slices.Contains(l.genericCalls, int32(rpc)) || fb.flags&(jitFeedGeneric|jitFeedMega) != 0
				if met || l != nil && jitCountAt(l.nativeCalls, rpc) >= jitCallTargets {
					// As many as it calls natively: any other function it calls
					// through its link (ssa.CallSite's Generic) -- where Go had
					// made every call past them, AWFY's Richards' tasks' functions,
					// which each run makes anew. So too a call that met a function
					// native callers never call (jitRegGenericSeen, jitFeedGeneric),
					// which Go calls from native code: x.toString() of objects and
					// numbers, where each number's call had left native code.
					sites[0].Generic, sites[0].GenericMet = true, met
					if q.cl != nil && q.rc.Typed {
						sites[0].GenericEnv, sites[0].GenericRealm = uintptr(q.cl.env), uintptr(unsafe.Pointer(q.cl.realm))
					}
					if q.rc.Typed {
						// Typed code's call through a function table: any of its
						// functions by the call's index (regTableEntries).
						sites[0].Table, sites[0].TableLen = q.mustLive().regTableEntries(pc, w, argc)
					}
				}
			}
			return sites
		}
	}
	if q.builtinAt(w, method) {
		if site, ok := q.builtinSite(w, argc, method); ok {
			// Made natively of its operands, however many (mir's push).
			return q.singleCallSite(site)
		}
	}
	if wide {
		return nil
	}
	site := ssa.CallSite{Go: ssa.GoCall, Argc: argc, Method: method, New: w.Op() == bytecode.RNewW, ThisSlot: -1}
	if (w.Op() == bytecode.RCallWT || w.Op() == bytecode.RCallMWT) && q.cl != nil && !q.rc.Typed {
		// A call in tail position that learned no function: deep in the
		// stack, any function of the caller's environment and realm with
		// code native callers may call takes the frame's place through its
		// link (mir's genericWindowTailJump), as a generic call's does,
		// where Go had made the call at a host exit.
		site.GenericEnv, site.GenericRealm = uintptr(q.cl.env), uintptr(unsafe.Pointer(q.cl.realm))
		// One that learned a built-in it calls directly: deep in the
		// stack too, by Go, the frame given up (ssa.CallSite's TailBuiltin).
		site.TailBuiltin = q.tailBuiltinAt(w)
	}
	if method && q.litAt(rpc, w) {
		// A RegExp literal's call, whose RegExp a leaf's call gives back
		// to the literal's pool (ssa.CallSite's Give).
		site.Give = q.litPool(rpc, w)
	}
	// A call of the realm's next on generators the code resumes natively
	// (regGenNextSite), or a generator function's call, its generator made
	// natively (regGenMakeSite).
	if !site.New {
		resumed, made := q.genAt(rpc)
		if resumed {
			q.genNextSite(rpc, &site)
		}
		if (resumed || made) && site.Pool == 0 {
			q.genMakeSite(rpc, &site)
		}
	}
	if (w.Op() == bytecode.RCallW || w.Op() == bytecode.RCallMW || w.Op() == bytecode.RNewW) && site.Give == 0 && site.Pool == 0 && site.GenMake == 0 && !q.rc.Typed && q.unfed(rpc, w) {
		// A call or a construction neither the interpreter nor native code
		// has made -- its site's cache empty, its feedback none, nothing
		// learned of it -- deoptimizes the code in the function's own frame
		// (ssa.CallSite's Unfed, jitRegUnfedSeen): the interpreter makes
		// it and learns its target, which the function's next compile, on
		// its own budget, calls -- V8's deoptimization at a call of
		// insufficient feedback (Maglev's EmitUnconditionalDeopt,
		// TurboFan's ReduceForInsufficientFeedback). Before, Go made it
		// from native code, learned its target and had the code compiled
		// again for it.
		site.Unfed = true
	}
	if w.Op() != bytecode.RNewW && site.Give == 0 && site.Pool == 0 && site.GenMake == 0 && !site.Unfed && q.tailBuiltinAt(w) {
		// A call that learned a built-in it calls directly: its operands
		// written to the callee's window past the stack's top, where Go
		// calls the built-in on them in place (ssa.CallSite's GoWindow,
		// jitRegBuiltinMade), as V8's code calls a C++ builtin on its
		// arguments on the stack; a miss's call reads them back
		// (jitGoWindowArgs).
		site.GoWindow = true
		site.Builtin = q.builtinTarget(rpc, w)
	}
	return q.singleCallSite(site)
}

// builtinTarget is the built-in the call w at register pc rpc learned
// (tailBuiltinAt), where Go may make its call without asking anything of
// the site or the built-in at each call (ssa.CallSite's Builtin, the
// VM's jitCallBuiltinGo): a function of the code's realm with a native
// body, none of Math's, which mathCall answers, not bound, nor
// Function.prototype.call, nor a leaf jitGoDirect makes without a frame
// (jitCallBuiltinFn), at a call of no marks (jitRegBuiltin). The code
// holds it. 0 otherwise.
func (q *jitCallCtx) builtinTarget(rpc int, w bytecode.RInstr) uintptr {
	src := q.src
	if rpc < len(q.rc.Marks) && q.rc.Marks[rpc] != 0 {
		return 0
	}
	calls := src.calls(int(w.C()))
	if uint(w.C()) >= uint(len(calls)) {
		return 0
	}
	o := calls[w.C()].callee
	if o == 0 {
		return 0
	}
	realm := src.realm()
	fd := src.fnOf(o)
	if fd == nil || fd.native == nil || fd.mathOp != 0 || fd.bound || o == realm.callFn || fd.realm != nil && fd.realm != realm.realm ||
		jitLeafOp(fd.elemOp) || fd.elemOp == elemPush {
		return 0
	}
	k := src.keep()
	k.holders = append(k.holders, o)
	return uintptr(o)
}

// unfed reports whether the call w at register pc rpc has fed nothing the
// code may be compiled from: its site's cache never filled, its shared
// feedback empty, and nothing learned of it at an exit or a call of Go --
// nor deoptimized for it once (jitRegUnfedSeen), Go's from native code
// from then on.
func (q *jitCallCtx) unfed(rpc int, w bytecode.RInstr) bool {
	calls := q.src.calls(int(w.C()))
	if uint(w.C()) < uint(len(calls)) && calls[w.C()].callee != 0 {
		return false
	}
	if fb := q.src.callFeed(int(w.C())); fb.n != 0 || fb.flags != 0 {
		return false
	}
	l := q.src.learned()
	if l == nil {
		return false
	}
	at := int32(rpc)
	return !slices.Contains(l.genericCalls, at) && !slices.Contains(l.leafMissed, at) && !slices.Contains(l.unfedCalls, at) &&
		!slices.ContainsFunc(l.nativeCalls, func(x jitInline) bool { return x.pc == at }) &&
		!slices.ContainsFunc(l.inlines, func(x jitInline) bool { return x.pc == at }) &&
		!slices.ContainsFunc(l.viaLeaves, func(x jitViaLeaf) bool { return x.pc == at })
}

// singleCallSite is NativeCalls' answer of the one site site: from the
// compile scratch where q's source has one (allocCallSites), which holds
// it until the compile ends, on the heap otherwise.
func (q *jitCallCtx) singleCallSite(site ssa.CallSite) []ssa.CallSite {
	if k := q.src.keep(); k != nil && k.scratch != nil {
		out := k.scratch.allocCallSites(1)
		out[0] = site
		return out
	}
	return []ssa.CallSite{site}
}

// callSites is regCallSites' answer, of q's source, copied out of the
// targets' arrays to the compile scratch where the source has one, or to
// the heap.
func (q *jitCallCtx) callSites(pc int, w bytecode.RInstr, argc int, method bool) ([]ssa.CallSite, bool) {
	var t jitRegTargets
	q.callTargets(&t, pc, w, argc, method)
	if t.n == 0 {
		return nil, false
	}
	if k := q.src.keep(); k != nil && k.scratch != nil {
		out := k.scratch.allocCallSites(t.n)
		copy(out, t.sites[:t.n])
		return out, t.generic
	}
	return slices.Clone(t.sites[:t.n]), t.generic
}

// forwardSites are the functions the call at pc, w, one that hands on an
// argument list (ssa.CallSite's Forward), calls natively: those its code
// learned (jitRegForwardSeen), or none.
func (q *jitCallCtx) forwardSites(pc int, w bytecode.RInstr) []ssa.CallSite {
	sites, generic := q.callSites(pc, w, 2, false)
	if len(sites) == 0 {
		return nil
	}
	if w.Op() == bytecode.RCallSpread && q.src.realm().quirks {
		// Not a function it has not learned, whose arguments f.arguments may
		// have to have (callSite): those are Go's.
		return sites
	}
	if l := q.src.learned(); generic || l != nil && jitCountAt(l.nativeCalls, int(q.rpcOf(pc))) >= jitCallTargets {
		// As many as it calls natively: any other through its link
		// (ssa.CallSite's Generic), as a call's, register code's (mir's
		// genWindowForward), or Go's.
		sites[0].Generic = true
		sites[0].GenericEnv, sites[0].GenericRealm = uintptr(q.cl.env), uintptr(unsafe.Pointer(q.cl.realm))
	}
	return sites
}

// builtinAt reports whether the call w's site's cache holds a built-in the
// call may make natively (regBuiltinSite): a method call's of a native
// function.
func (q *jitCallCtx) builtinAt(w bytecode.RInstr, method bool) bool {
	if !method {
		return false
	}
	calls := q.src.calls(int(w.C()))
	if uint(w.C()) >= uint(len(calls)) {
		return false
	}
	e := &calls[w.C()]
	return e.kind&^regCallMarks == regCallNative && e.callee != 0
}

// tailBuiltinAt reports whether the call w, in tail position, learned a
// built-in it calls directly (regCallNative), not through
// Function.prototype.call (regCallThrough).
func (q *jitCallCtx) tailBuiltinAt(w bytecode.RInstr) bool {
	calls := q.src.calls(int(w.C()))
	if uint(w.C()) >= uint(len(calls)) {
		return false
	}
	e := &calls[w.C()]
	return e.kind&^regCallMarks == regCallNative && e.callee != 0
}

// litAt reports whether the method call w at register pc rpc is marked to
// give a RegExp literal back (regLitPool).
func (q *jitCallCtx) litAt(rpc int, w bytecode.RInstr) bool {
	return w.Op() == bytecode.RCallMW && rpc < len(q.rc.Marks) && q.rc.Marks[rpc]&(bytecode.RMarkLitArg|bytecode.RMarkLitRecv) != 0
}

// genAt reports whether the code learned generators resumed at register pc
// rpc, and whether it learned one made there: apart, as a snapshot's gather
// takes what each is asked for (jitTargetsGather).
func (q *jitCallCtx) genAt(rpc int) (resumed, made bool) {
	l := q.src.learned()
	if l == nil {
		return false, false
	}
	for i := range l.genSteps {
		if int(l.genSteps[i].pc) == rpc {
			resumed = true
			break
		}
	}
	for i := range l.genMakes {
		// Its pc alone: its pool is made in place at its first ask
		// (jitGenMakePool), on the runtime's goroutine.
		if int(l.genMakes[i].pc) == rpc {
			return resumed, true
		}
	}
	return resumed, false
}

// regBuiltinSite is the call of a built-in native code makes itself whose
// target call_method_w w's site's cache holds (regCallNative): the realm's
// Array.prototype.pop, of no argument, or push, of any, whose fast path the
// call's checks keep to -- the receiver an array of the realm's prototype,
// and, for push, the prototypes as they are now, with no index in their
// tables. The call leaves anything else to Go.
func (f *jitRegFeedback) regBuiltinSite(w bytecode.RInstr, argc int, method bool) (ssa.CallSite, bool) {
	q := f.callCtx()
	return q.builtinSite(w, argc, method)
}

// builtinSite is regBuiltinSite's, of q's source.
func (q *jitCallCtx) builtinSite(w bytecode.RInstr, argc int, method bool) (ssa.CallSite, bool) {
	src := q.src
	calls := src.calls(int(w.C()))
	if !method || uint(w.C()) >= uint(len(calls)) {
		return ssa.CallSite{}, false
	}
	e := &calls[w.C()]
	o := e.callee
	if e.kind&^regCallMarks != regCallNative || o == 0 {
		return ssa.CallSite{}, false
	}
	realm := src.realm()
	fd := src.fnOf(o)
	if fd == nil || fd.realm != realm.realm {
		return ssa.CallSite{}, false
	}
	k := src.keep()
	switch {
	case argc == 0 && fd.elemOp == elemPop:
		k.holders = append(k.holders, o)
		return ssa.CallSite{Callee: uintptr(o), ThisSlot: -1, Method: true, Pop: true,
			Protos: [2]ssa.Holder{{Object: uintptr(realm.array)}}}, true
	case argc >= 0 && fd.elemOp == elemPush:
		p := src.arrayProtos()
		if !p.ok {
			return ssa.CallSite{}, false
		}
		k.shapes = append(k.shapes, p.apShape, p.opShape)
		k.holders = append(k.holders, o, p.ap, p.op)
		return ssa.CallSite{Callee: uintptr(o), ThisSlot: -1, Argc: argc, Method: true, Push: true,
			Protos: [2]ssa.Holder{{Object: uintptr(p.ap), Shape: uintptr(unsafe.Pointer(p.apShape))},
				{Object: uintptr(p.op), Shape: uintptr(unsafe.Pointer(p.opShape))}}}, true
	}
	return ssa.CallSite{}, false
}

// BigIntSole is ssa.BigIntRecycleFeedback's: the registers of the first 64
// that hold their values alone (regSoleRegisters), and whether the code may
// give BigInts' blocks back at all: a function's that does not suspend.
func (f *jitRegFeedback) BigIntSole() (uint64, bool) {
	return f.native().bigIntSole()
}

// regSoleRegisters is the registers of rc, fn's register code lowered to p,
// of the first 64, that hold their values alone: its bindings past the
// function, this and the parameters -- not its temporaries, whose values an
// operator's call gives back as it takes them (ssa's regBigFresh) -- none a
// closure captures (ir.Program's Captured), each read only as an operand of
// an operator that makes a value of its own -- arithmetic, bitwise, a
// comparison, a test, a branch -- in a function that is no generator, no
// async function, has no direct eval and no arguments object, of
// instructions this knows: any other has the function none. A move from
// one, a call's window or a return of it, a store of it to a global, a read
// of its property or a postfix update of it, which leaves its value in
// another register, has it hold its value no more. What an operator stores
// to one is the register's alone (heap.BigSole), and its old value
// given back where it was so (ssa's ReleaseOld).
func regSoleRegisters(fn *bytecode.Function, rc *bytecode.RegCode, p *ir.Program) uint64 {
	if bits.UintSize != 64 || fn.Generator || fn.Async || fn.HasDirectEval || fn.UsesArguments || rc.UsesArguments || rc.LocalReg != nil {
		return 0
	}
	var cand uint64
	for k := 2 + fn.ParamCount; k < 2+fn.ParamCount+rc.Inits && k < rc.NumRegs && k < 64; k++ {
		if !p.IsCaptured(k) {
			cand |= 1 << uint(k)
		}
	}
	escaped := uint64(0)
	escape := func(k int) {
		if k >= 0 && k < 64 {
			escaped |= 1 << uint(k)
		}
	}
	for _, w := range rc.Code {
		a, b := int(w.A()), int(w.B())
		switch w.Op() {
		case bytecode.RNop, bytecode.RLoadInt, bytecode.RLoadConst, bytecode.RLoadUndef, bytecode.RLoadNull,
			bytecode.RLoadTrue, bytecode.RLoadFalse, bytecode.RLoadEmpty, bytecode.RLoadUninit, bytecode.RGetGlobal, bytecode.RGetGlobalInstanceOf,
			bytecode.RAdd, bytecode.RSub, bytecode.RMul, bytecode.RBin, bytecode.RAddI, bytecode.RSubI,
			bytecode.RBitAnd, bytecode.RBitOr, bytecode.RBitXor, bytecode.RShl, bytecode.RShr, bytecode.RUShr,
			bytecode.RAndI, bytecode.ROrI, bytecode.RXorI, bytecode.RShlI, bytecode.RShrI, bytecode.RUShrI,
			bytecode.RInc, bytecode.RDec, bytecode.RUnary,
			bytecode.RMulI, bytecode.RAddI32, bytecode.RSubI32, bytecode.RAddII32,
			bytecode.RJmp, bytecode.RJmpF, bytecode.RJmpT,
			bytecode.RJLt, bytecode.RJNLt, bytecode.RJLe, bytecode.RJNLe, bytecode.RJGt, bytecode.RJNGt, bytecode.RJGe, bytecode.RJNGe,
			bytecode.RJLtI, bytecode.RJNLtI, bytecode.RJLeI, bytecode.RJNLeI, bytecode.RJGtI, bytecode.RJNGtI, bytecode.RJGeI, bytecode.RJNGeI,
			bytecode.RJSEq, bytecode.RJSNe, bytecode.RJSEqI, bytecode.RJSNeI, bytecode.RJBool,
			bytecode.RJEq, bytecode.RJNe, bytecode.RJEqI, bytecode.RJNeI, bytecode.RJNull, bytecode.RJNotNull,
			bytecode.RStepJLt, bytecode.RStepJLe, bytecode.RStepJLtI, bytecode.RStepJGtI, bytecode.RStepJGeI,
			bytecode.RRetUndef, bytecode.RAppend, bytecode.RStrFreeze:
			// Operands, results of their own, tests and branches; an
			// append's addition, of a result of its own, and a read of the
			// string it grows that leaves the value where it is.
		case bytecode.RMove, bytecode.RPostInc, bytecode.RPostDec, bytecode.RGetLength, bytecode.RGetMethod, bytecode.RGetMethodW, bytecode.RGetProp, bytecode.RGetPropNext:
			// Its value left in another register, or read a property of.
			escape(b)
		case bytecode.RRet, bytecode.RSetGlobal:
			escape(a)
		case bytecode.RCallW, bytecode.RCallMW, bytecode.RNewW, bytecode.RCallWT, bytecode.RCallMWT:
			// The window, the callee's frame.
			for k := a; k < a+2+int(w.X()); k++ {
				escape(k)
			}
		default:
			return 0
		}
	}
	return cand &^ escaped
}

// Leaf is ssa.LeafFeedback's: the built-in the call at the program's
// instruction pc -- an ordinary call or one in tail position -- last
// called, as its site's cache holds it (regCalls), where that is a
// leaf of the realm's that native code calls without a frame (jitLeafOp):
// answered from the interpreter's cache at the first compile.
func (f *jitRegFeedback) Leaf(pc int) (uintptr, bool) {
	src := f.leafSrc()
	return jitLeafOf(&src, pc, f.fb.keep())
}

// ViaLeaf is ssa.ViaLeafFeedback's: for the method call at the program's
// instruction pc, the realm's Function.prototype.call and the built-in G
// the call was seen to call through it, G.call(x, ...) --
// hasOwnProperty.call(o, k) -- where G is a leaf native code calls without
// a frame (jitLeafOp), as its plain call learned it (jitViaLeafSeen), and
// no function of the script's it calls natively.
func (f *jitRegFeedback) ViaLeaf(pc int) (uintptr, uintptr, bool) {
	q := f.callCtx()
	return q.viaLeaf(pc)
}

// viaLeaf is ViaLeaf's answer, of q's source.
func (q *jitCallCtx) viaLeaf(pc int) (uintptr, uintptr, bool) {
	w, op, ok := jitRegAt(q.p, q.rc, pc)
	l, realm := q.src.learned(), q.src.realm()
	if !ok || op != ir.Host || !q.p.Code[pc].Window || l == nil || realm.callFn == 0 || jitRegCallOp(w.Op()) != bytecode.RCallMW || w.X() < 1 {
		return 0, 0, false
	}
	rpc := int32(q.p.Origin[pc])
	if int(rpc) < len(q.rc.Marks) && q.rc.Marks[rpc]&bytecode.RMarkTail != 0 {
		return 0, 0, false
	}
	for i := range l.nativeCalls {
		if l.nativeCalls[i].pc == rpc {
			// A call that met a function of the script's too, which its
			// exits taught it: the general way, which makes both.
			return 0, 0, false
		}
	}
	for _, x := range l.viaLeaves {
		if x.pc != rpc {
			continue
		}
		if !jitViaLeafCallableFD(q.src.fnOf(x.obj), realm.realm) {
			return 0, 0, false
		}
		k := q.src.keep()
		k.holders = append(k.holders, realm.callFn, x.obj)
		return uintptr(realm.callFn), uintptr(x.obj), true
	}
	return 0, 0, false
}

// jitViaLeafCallable reports whether o, a function a call learned it
// calls through Function.prototype.call (jitViaLeafSeen), is a leaf native
// code calls without a frame (jitLeafOp), of realm or of none: what of it
// is fixed when it is made.
func (r *Runtime) jitViaLeafCallable(o Object, realm *Realm) bool {
	return jitViaLeafCallableFD(r.objFn(o), realm)
}

func jitViaLeafCallableFD(fd *funcData, realm *Realm) bool {
	return fd != nil && fd.native != nil && !fd.bound && jitLeafOp(fd.elemOp) && (fd.realm == nil || fd.realm == realm)
}

// methodCall is the built-in the call at the program's instruction pc --
// call_w's, or call_method_w's where method says, including tail position
// -- last called, as its site's cache holds it (regCalls), and its argument
// count.
func (f *jitRegFeedback) methodCall(pc int, method bool) (Object, int, bool) {
	return f.callsData().methodCall(pc, method)
}

// CharCode is ssa.CharCodeFeedback's: the method call of one argument at
// the program's instruction pc calls String.prototype.charCodeAt, the
// realm's own (methodCall).
func (f *jitRegFeedback) CharCode(pc int) bool {
	return f.callsData().charCode(pc)
}

// Substring is ssa.SubstringFeedback's: String.prototype's substring,
// slice, substr or charAt, the realm's own, which the method call at the
// program's instruction pc calls (methodCall), and which it is.
func (f *jitRegFeedback) Substring(pc int) (uintptr, int, bool) {
	return f.callsData().substring(pc)
}

// FromCharCode is ssa.FromCharCodeFeedback's: String.fromCharCode, the
// realm's own, which the method call of one argument at the program's
// instruction pc calls (methodCall).
func (f *jitRegFeedback) FromCharCode(pc int) (uintptr, bool) {
	return f.callsData().fromCharCode(pc)
}

// Intrinsic is ssa.IntrinsicFeedback's: the realm's Math function a call at
// the program's instruction pc -- a method's, Math.sqrt(x), or a plain one
// of the function read before -- calls (methodCall), made natively or by Go
// called from native code (mathIntrinsicOf).
func (f *jitRegFeedback) Intrinsic(pc int) (ssa.Intrinsic, bool) {
	return f.callsData().intrinsic(pc, f.fb.keep())
}

// regConstOperand is the number p's instruction pc, a window's call, finds
// in slot, its window's register: a constant the program copies there
// before it, with nothing between that may write the slot -- what writes
// only its own register, an operation, a call's window or an instruction
// Go runs whole, writes another -- nor jumps or is jumped to, nor an entry,
// nor a handler: what every path to the call reads there. It reports
// whether it is one.
func regConstOperand(p *ir.Program, pc, slot int) (float64, bool) {
	q := pc - 1
	for ; q >= 0; q-- {
		in := &p.Code[q]
		switch {
		case in.Op == ir.Jump, in.Op == ir.Branch, in.Op == ir.IterStep, in.Op == ir.Call,
			in.Op == ir.Host && !in.Window && !in.Whole:
			return 0, false
		}
		if in.Dest == slot {
			break
		}
	}
	if q < 0 {
		return 0, false
	}
	in := &p.Code[q]
	if in.Op != ir.Copy || in.Left.Slot >= 0 || in.Left.Literal.Kind != ir.Number {
		return 0, false
	}
	into := func(t int) bool { return t > q && t <= pc }
	for k := range p.Code {
		if t := &p.Code[k]; (t.Op == ir.Jump || t.Op == ir.Branch || t.Op == ir.IterStep) && into(t.Target) {
			return 0, false
		}
	}
	for _, h := range p.Handlers {
		if into(int(h.PC)) {
			return 0, false
		}
	}
	if slices.ContainsFunc(p.Entries, into) {
		return 0, false
	}
	return math.Float64frombits(in.Left.Literal.Bits), true
}

// Literal is ssa.LiteralFeedback's: the literal the program's instruction
// pc makes natively from its pool -- new_object's and new_object_lit's
// object, new_array's and new_array_empty's array, new_regexp's RegExp --
// kept, by register pc, in what the function's code learned (regLearned),
// across its compiles.
func (f *jitRegFeedback) Literal(pc int) (ssa.LiteralSite, bool) {
	return f.literalSite(f.literalAt(pc))
}

// literalSite is Literal's answer of l, a literal found or made
// (literalOf), what the code keeps of it appended to f's keep.
func (f *jitRegFeedback) literalSite(l *jitLiteral) (ssa.LiteralSite, bool) {
	if l == nil {
		return ssa.LiteralSite{}, false
	}
	k := f.fb.keep()
	k.pools = append(k.pools, l.pool)
	if l.root != nil {
		k.shapes = append(k.shapes, remember(l.root))
	}
	return ssa.LiteralSite{Pool: uintptr(unsafe.Pointer(l.pool)), Shared: l.shared, Reused: l.lit != nil}, true
}

// regLitPool is the address of the pool of the RegExp literal whose RegExp
// is the receiver of the call at the program's instruction pc, w's -- a
// regexp_lit's that calls (compile's regexpLit), or a call_method_w marked
// to give its receiver back (RMarkLitRecv), the regexp_lit before it that
// does not call having put the RegExp in its window -- or its first
// argument, a call_method_w's that makes it (RMarkLitArg), which nothing
// but the call reaches: the literal literalAt finds or makes for that
// regexp_lit's ObjectLiteral, or the call's own, by the register pc they
// share, kept with the code. 0 for any other call, or where it has none.
func (f *jitRegFeedback) regLitPool(pc int, w bytecode.RInstr) uintptr {
	if pc >= len(f.p.Origin) {
		return 0
	}
	q := f.callCtx()
	return q.litPool(int(f.p.Origin[pc]), w)
}

// litPool is regLitPool's of register pc rpc, of q's source: the
// literal's pool, kept by the compile.
func (q *jitCallCtx) litPool(rpc int, w bytecode.RInstr) uintptr {
	pool := q.src.literal(rpc, w)
	if pool == nil {
		return 0
	}
	k := q.src.keep()
	k.pools = append(k.pools, pool)
	return uintptr(unsafe.Pointer(pool))
}

// regLiteralAt is the pool regLitPool gives, of register pc rpc, made
// where the literal has none (jitRegExpLiteral).
func (f *jitRegFeedback) regLiteralAt(rpc int, w bytecode.RInstr) *abi.ObjectPool {
	e, cl, r := f.fb.e, f.fb.cl, f.fb.r
	if e == nil || cl == nil || rpc >= len(f.rc.Code) {
		return nil
	}
	k := int(w.C())
	switch {
	case w.Op() == bytecode.RLit && w.X()&bytecode.RLitCall != 0:
	case w.Op() == bytecode.RCallMW && rpc < len(f.rc.Marks) && f.rc.Marks[rpc]&bytecode.RMarkLitArg != 0 && rpc < len(f.rc.Aux):
		k = int(f.rc.Aux[rpc])
	case w.Op() == bytecode.RCallMW && rpc < len(f.rc.Marks) && f.rc.Marks[rpc]&bytecode.RMarkLitRecv != 0 && rpc < len(f.rc.Aux):
		// Its literal's regexp_lit, of its window and its constant
		// (regcomp's regexpLitCall): the instructions between make the
		// arguments.
		k = int(f.rc.Aux[rpc])
		at := -1
		for q := rpc - 1; q >= 0; q-- {
			if x := f.rc.Code[q]; x.Op() == bytecode.RLit && x.X()&bytecode.RLitCall == 0 && x.A() == w.A() && int(x.C()) == k {
				at = q
				break
			}
		}
		if at < 0 {
			return nil
		}
		rpc = at
	default:
		return nil
	}
	var l *jitLiteral
	for i := range e.literals {
		if int(e.literals[i].pc) == rpc && e.literals[i].fn == cl.fn {
			l = &e.literals[i]
			break
		}
	}
	if l == nil {
		consts := regConsts(cl.fn, f.rc)
		if k >= len(consts) || consts[k].Kind != bytecode.ConstRegExp {
			return nil
		}
		l = r.jitRegExpLiteral(e, cl, rpc, &consts[k])
	}
	if l == nil || l.lit == nil {
		return nil
	}
	return l.pool
}

// literalAt is the literal of the register instruction of the program's
// instruction pc, an ObjectLiteral or an ArrayLiteral, made if it has none.
func (f *jitRegFeedback) literalAt(pc int) *jitLiteral {
	w, op, ok := f.at(pc)
	if !ok || op != ir.ObjectLiteral && op != ir.ArrayLiteral {
		return nil
	}
	return f.literalOf(int(f.p.Origin[pc]), w)
}

// literalRootMoved reports whether l, the object literal of the register
// instruction w at register pc rpc kept from an earlier compile, starts
// its objects from another root than its site's cache holds, which the
// interpreter's objects start from. One whose keys are known does not: the
// cache holds the realm's root for them, which is never made anew while it
// lives, a sweep of the tree or none (rootOfKeys), and a site that has made
// no object is given that root here (keySite), as its first object would
// be. One that names no list of keys -- a computed key, a spread -- starts
// from a root of its site's own, and a program run again has new sites,
// where what its functions' code learned, its literals among it, is kept
// for the next run's (jitState's regLearned). Kept, the literal had the code
// compiled in the next run make objects of a layout the interpreter's do
// not have, which what reads them both had met.
func (f *jitRegFeedback) literalRootMoved(l *jitLiteral, rpc int, w bytecode.RInstr) bool {
	cl := f.fb.cl
	op := w.Op()
	if l.root == nil || op != bytecode.RNewObject && op != bytecode.RNewObjectLit || int(w.C()) >= len(cl.ic) {
		return false
	}
	keySite[struct{}](f.fb.r, cl, rpc, uint32(w.C()))
	return cl.ic[w.C()].shape != l.root
}

// literalOf is literalAt's literal of the register instruction w at
// register pc rpc, of the register code alone: the snapshot asks it so
// (jit_snapliteral.go). An object literal is kept across compiles with
// its pool, but a compile plans it from the root its site's cache holds
// now (literalRootMoved), as the interpreter's next object starts from.
func (f *jitRegFeedback) literalOf(rpc int, w bytecode.RInstr) *jitLiteral {
	e, cl, r := f.fb.e, f.fb.cl, f.fb.r
	if e == nil || cl == nil || rpc >= len(f.rc.Code) {
		return nil
	}
	stale := -1
	for i := range e.literals {
		if l := &e.literals[i]; int(l.pc) == rpc && l.fn == cl.fn {
			if f.literalRootMoved(l, rpc, w) {
				stale = i
				break
			}
			return l
		}
	}
	switch w.Op() {
	case bytecode.RNewObject, bytecode.RNewObjectLit:
		n := int(w.B())
		if w.Op() == bytecode.RNewObjectLit {
			n = int(w.X())
		}
		if int(w.C()) >= len(cl.ic) {
			return nil
		}
		if w.Op() == bytecode.RNewObjectLit && cl.reg != nil {
			// Its root the realm's for literals of its keys, as the
			// interpreter's first object takes it (regLiteralKeyedRoot),
			// where the code makes the site's first.
			ic := &cl.ic[w.C()]
			was := siteHeldOf(ic)
			r.regLiteralKeyedRoot(cl.reg, rpc, ic)
			cl.siteLearned(ic, was)
		}
		l := r.jitObjectLiteral(e, cl, rpc, uint32(w.C()), n)
		if l == nil || stale < 0 {
			return l
		}
		// In the place of the literal whose root the site left, which
		// code compiled before keeps by its pool (its keep's pools).
		last := len(e.literals) - 1
		e.took()
		e.literals[stale] = e.literals[last]
		e.literals = e.literals[:last]
		return &e.literals[stale]
	case bytecode.RNewArray:
		if int(w.C()) > ir.MaxArrayLiteral {
			return nil
		}
		return r.jitArrayLiteral(e, cl, rpc, int(w.C()))
	case bytecode.RNewArrayE:
		return r.jitArrayLiteral(e, cl, rpc, 0)
	case bytecode.RNewArrayK:
		// Its arrays sharing its constants where the site does still, the
		// interpreter's; where it has given sharing up, of their own, the
		// constants written to them (jitArrayLiteral).
		if l := r.jitRegSharedLiteral(e, cl, f.rc, rpc, w); l != nil {
			return l
		}
		if rpc < len(f.rc.Aux) && int(f.rc.Aux[rpc]) < len(f.rc.Literals) {
			return r.jitArrayLiteral(e, cl, rpc, len(f.rc.Literals[f.rc.Aux[rpc]]))
		}
	case bytecode.RNewRegExp:
		// The register code's constant (regConsts), its own table where
		// it has one.
		if consts, k := regConsts(cl.fn, f.rc), int(w.BC()); k < len(consts) && consts[k].Kind == bytecode.ConstRegExp {
			return r.jitRegExpLiteral(e, cl, rpc, &consts[k])
		}
	case bytecode.RLit:
		// regexp_lit's literal (compile's regexpLit).
		if consts, k := regConsts(cl.fn, f.rc), int(w.C()); f.regLitFedAt(rpc) && k < len(consts) && consts[k].Kind == bytecode.ConstRegExp {
			return r.jitRegExpLiteral(e, cl, rpc, &consts[k])
		}
	case bytecode.RCallMW:
		// The literal a call makes its first argument (RMarkLitArg), of
		// its constant Aux (lowerreg's literal before the call).
		if k, ok := regLitArgConst(f.rc, rpc); ok {
			if consts := regConsts(cl.fn, f.rc); k < len(consts) && consts[k].Kind == bytecode.ConstRegExp {
				return r.jitRegExpLiteral(e, cl, rpc, &consts[k])
			}
		}
	}
	return nil
}

// regLitArgConst is the constant of the RegExp literal the call_method_w at
// register pc rpc of rc makes its first argument (RMarkLitArg, its Aux),
// false where it makes none.
func regLitArgConst(rc *bytecode.RegCode, rpc int) (int, bool) {
	if rpc >= len(rc.Marks) || rc.Marks[rpc]&bytecode.RMarkLitArg == 0 || rpc >= len(rc.Aux) || rc.Code[rpc].Op() != bytecode.RCallMW {
		return 0, false
	}
	return int(rc.Aux[rpc]), true
}

// jitRegSharedLiteral is the literal of new_array_k w at register pc rpc of
// cl's register code rc, made in e: an array of the constants of
// Literals[Aux[rpc]] whose arrays share them, natively from a pool of
// arrays made as the interpreter makes them (rsNewArrayK, sharedShare),
// over its site's storage, made here where the interpreter has not made it.
// nil where the site has given sharing up, its arrays then Go's.
func (r *Runtime) jitRegSharedLiteral(e *jitEntry, cl *closure, rc *bytecode.RegCode, rpc int, w bytecode.RInstr) *jitLiteral {
	if int(w.C()) >= len(cl.ic) || rpc >= len(rc.Aux) || int(rc.Aux[rpc]) >= len(rc.Literals) {
		return nil
	}
	ic := &cl.ic[w.C()]
	if ic.p1 == 0 {
		lit := rc.Literals[rc.Aux[rpc]]
		vals := make([]Value, len(lit))
		for i, x := range lit {
			switch x.Kind {
			case bytecode.LitConst:
				if int(x.K) >= len(cl.consts) {
					return nil
				}
				vals[i] = cl.consts[x.K]
			case bytecode.LitTrue:
				vals[i] = True
			case bytecode.LitFalse:
				vals[i] = False
			case bytecode.LitNull:
				vals[i] = Null
			default:
				vals[i] = Undefined
			}
		}
		r.cacheGlobal(ic, sharedMade(r, vals))
		if cl.recordID != 0 {
			// The site's array, which the template keeps (rsNewArrayK).
			r.heap.TouchRecord(heap.RecordTemplate, cl.recordID)
		}
	}
	store := r.heap.ObjElemsStore(heap.Ref(ic.p1))
	if ic.idx < 0 || store == heap.RefNull || r.heap.StoreLiteralSiteID(store) >= sharedGiveUp {
		return nil
	}
	n := int(r.heap.ObjElemsLen(heap.Ref(ic.p1)))
	e.took()
	e.literals = append(e.literals, jitLiteral{pc: int32(rpc), pool: new(abi.ObjectPool), array: true, n: n, fn: cl.fn, shared: true})
	l := &e.literals[len(e.literals)-1]
	l.pool.Source = unsafe.Pointer(&jitPoolSource{array: true, n: n, sharedOf: cl.closureCode, sharedPC: int32(w.C())})
	r.jitFillLiteral(l)
	return l
}

// Define is ssa.LiteralFeedback's: what the field the program's
// instruction pc defines on a new_object_lit's object adds, along the
// shapes' transitions from the shape its pool's objects have -- the
// fields before it, in the literal's order, each a step -- as the stack
// form's define_field (jitFeedback's Define). Go defines a field whose
// transition no object has taken yet.
func (f *jitRegFeedback) Define(pc int) (*ssa.PropertyAdd, bool) {
	w, op, ok := f.at(pc)
	if !ok || op != ir.FieldDefine || w.Op() != bytecode.RNewObjectLit {
		return nil, false
	}
	// The literal's object, the origin's first instruction, and the field's
	// place among its definitions after it.
	first := pc
	for first > 0 && f.p.Origin[first-1] == f.p.Origin[pc] {
		first--
	}
	if f.p.Code[first].Op != ir.ObjectLiteral {
		return nil, false
	}
	return f.defineAt(int(f.p.Origin[pc]), w, pc-first-1)
}

// defineAt is Define's answer for field i of the object literal of the
// register instruction w at register pc rpc, of the register code alone:
// the snapshot asks it so (jit_snapliteral.go).
func (f *jitRegFeedback) defineAt(rpc int, w bytecode.RInstr, i int) (*ssa.PropertyAdd, bool) {
	cl := f.fb.cl
	if cl == nil || w.Op() != bytecode.RNewObjectLit {
		return nil, false
	}
	l := f.literalOf(rpc, w)
	if l == nil || l.root == nil {
		return nil, false
	}
	keys := f.rc.ObjKeys[f.rc.Aux[rpc]]
	s, next, key, ok := regLiteralField(cl, keys, l.root, i)
	if !ok {
		return nil, false
	}
	k := f.fb.keep()
	k.shapes = append(k.shapes, remember(s), remember(next))
	return f.newDefineAdd(s, next, key), true
}

// regLiteralField is the shape from which field i of an object literal of
// cl's keys, its objects of root, adds its key -- the fields before it, in
// the literal's order, each a step along the transitions objects have taken
// (takenTransition) -- the shape it adds it to and that key, which Define
// plans the field's definition along: ok only where an object has taken
// every transition to the field's, the field's own among them.
func regLiteralField(cl *closure, keys []uint32, root *shape, i int) (s, next *shape, key Atom, ok bool) {
	if root == nil || i < 0 || i >= len(keys) {
		return nil, nil, 0, false
	}
	for _, k := range keys[:i+1] {
		if int(k) >= len(cl.names) {
			return nil, nil, 0, false
		}
	}
	s = root
	for _, k := range keys[:i] {
		if s = takenTransition(s, shapeEdge{cl.names[k], propDefault}); s == nil {
			return nil, nil, 0, false
		}
	}
	key = cl.names[keys[i]]
	next = takenTransition(s, shapeEdge{key, propDefault})
	if next == nil || next.index == nil && int(next.n) > linearScanLimit {
		return nil, nil, 0, false
	}
	return s, next, key, true
}

// takenTransition is the shape an object of s takes by e where one has
// taken it before -- a transition of s, first or not, or one a sweep made
// weak (sweepShapes) whose shape lives -- read without making one: nil where
// none has. A sweep had hidden every literal's fields from the code compiled
// after it, an interpreted site making its objects with the layout it kept
// (regNewObjectLit), until Go, defining a field at an exit of that code,
// took the field's transition again: of a sweep in the middle of a Web
// Tooling tool's run, prepack's code left native code at a literal 894
// times, prettier's 602.
func takenTransition(s *shape, e shapeEdge) *shape {
	if s.next != nil {
		if s.nextEdge() == e {
			return s.next
		}
		if c := s.more[e.word()]; c != nil {
			return c
		}
	}
	if t := s.tree; t != nil && len(t.weakEdges) != 0 {
		if w, ok := t.weakEdges[shapeEdgeKey{uintptr(unsafe.Pointer(s)), e.word()}]; ok {
			if c := w.Value(); c != nil && !c.recordDead {
				return c
			}
		}
	}
	return nil
}

// jitRegLiteralSeen learns, at a host exit of e's code at site of its
// program, a field of an object literal (new_object_lit) whose definition
// the code was compiled without, no object having taken its transition
// then (Define), and which Go, running the literal whole at the exit, has
// now defined: it reports whether the code compiled again plans that
// definition, which leaves native code no more. Not learned, Splay's
// GeneratePayloadTree, compiled at its first call before any of its
// inner literals had made an object, had left at every call, and was then
// found not to pay for its exits. A definition the code did plan -- it
// holds the layout it comes to (keep) -- left for another reason, which
// compiled again it would meet again: nothing to learn.
func (r *Runtime) jitRegLiteralSeen(f *frame, e *jitRegEntry, site int) bool {
	p := e.p
	if site < 0 || p == nil || e.life == nil || site >= len(p.Code) || site >= len(p.Origin) || p.Code[site].Op != ir.FieldDefine {
		return false
	}
	rpc := int(p.Origin[site])
	rc := e.rc
	if rc == nil || rpc >= len(rc.Code) || rc.Code[rpc].Op() != bytecode.RNewObjectLit || rpc >= len(rc.Aux) || int(rc.Aux[rpc]) >= len(rc.ObjKeys) {
		return false
	}
	first := site
	for first > 0 && p.Origin[first-1] == p.Origin[site] {
		first--
	}
	for i := range e.life.literals {
		if l := &e.life.literals[i]; int(l.pc) == rpc && l.fn == f.cl.fn {
			_, next, _, ok := regLiteralField(f.cl, rc.ObjKeys[rc.Aux[rpc]], l.root, site-first-1)
			return ok && (e.keep == nil || !slices.Contains(e.keep.shapes, next))
		}
	}
	return false
}

// LeafKind is ssa.LeafKindFeedback's, jitFeedback's.
func (f *jitRegFeedback) LeafKind(fn uintptr) (ssa.LeafKind, ssa.Writes) {
	return f.fb.LeafKind(fn)
}

// The runtime's addresses the builder asks once a function, the same for
// either form's code: jitFeedback's answers.

// ArrayProtos is ssa.AppendFeedback's, jitFeedback's.
func (f *jitRegFeedback) ArrayProtos() ([2]ssa.Holder, bool) { return f.fb.ArrayProtos() }

// GenNext is ssa.GenStepFeedback's half that is the realm's, jitFeedback's.
func (f *jitRegFeedback) GenNext() uintptr { return f.fb.GenNext() }

// GenSteps is ssa.GenStepFeedback's other half: the generators the step
// of the program's instruction pc has met (jitRegGenSeen), which it
// resumes natively (regGenSteps).
func (f *jitRegFeedback) GenSteps(pc int) []ssa.GenStep {
	if pc < 0 || pc >= len(f.p.Code) {
		return nil
	}
	return f.regGenSteps(int(f.p.Origin[pc]))
}

// HasCache is ssa.HasCacheFeedback's, jitFeedback's.
func (f *jitRegFeedback) HasCache() uintptr { return f.fb.HasCache() }

// KeyAtoms is ssa.KeyAtomsFeedback's, jitFeedback's.
func (f *jitRegFeedback) KeyAtoms() (uintptr, uintptr) { return f.fb.KeyAtoms() }

// MapNexts is ssa.MapStepFeedback's, jitFeedback's.
func (f *jitRegFeedback) MapNexts() [2]uintptr { return f.fb.MapNexts() }

// TypeofCells is ssa.TypeofFeedback's, jitFeedback's.
func (f *jitRegFeedback) TypeofCells() (uintptr, bool) { return f.fb.TypeofCells() }

// WalkedCloseCell is ssa.WalkedCloseFeedback's, jitFeedback's.
func (f *jitRegFeedback) WalkedCloseCell() uintptr { return f.fb.WalkedCloseCell() }

// TypedKind is ssa.TypedKindFeedback's: the cell the element kinds native
// code met at the program's instruction pc gather in, as jitFeedback's, by
// the register instruction's pc -- kept in the function's lowering, under
// keys of their own (-1-pc).
func (f *jitRegFeedback) TypedKind(pc int) (ssa.TypedSite, bool) {
	if pc < 0 || pc >= len(f.p.Origin) {
		return ssa.TypedSite{}, false
	}
	return f.typedKindAt(int(f.p.Origin[pc]))
}

// typedKindAt is TypedKind's answer for the register instruction at
// register pc rpc, of the register code alone: the snapshot asks it so
// (jit_snaptyped.go).
func (f *jitRegFeedback) typedKindAt(rpc int) (ssa.TypedSite, bool) {
	s := f.fb.r.jit
	if s == nil {
		return ssa.TypedSite{}, false
	}
	l := s.lowering(f.fb.fn)
	key := -1 - int32(rpc)
	cell := l.typedCells[key]
	if cell == nil {
		if l.typedCells == nil {
			l.typedCells = map[int32]*Value{}
		}
		cell = new(Value)
		l.typedCells[key] = cell
		l.bytes += jitTypedCellBytes
		s.lowerBytes += jitTypedCellBytes
	}
	if kind, ok := f.elemWrote(rpc); ok {
		// The type an element write's lattice byte says it stored into in
		// the interpreter, known to the cell as native code's call of Go
		// would make it (jitTypedLearn), so that the write is compiled for
		// it from the first, with no compile again for it.
		*cell = Value(uint64(*cell) | 1<<kind)
	} else if kind, ok := f.elemReadKind(rpc); ok {
		// An element read's, the type its typed arrays had
		// (abi.ElemSeenKinded): read natively from the first.
		*cell = Value(uint64(*cell) | 1<<kind)
	}
	k := f.fb.keep()
	k.cells = append(k.cells, cell)
	met := uint64(*cell)
	return ssa.TypedSite{Kinds: uint16(met), Cell: uintptr(unsafe.Pointer(cell)), Over: met&abi.TypedCellOver != 0}, true
}

// elemWrote is the element type the write at register pc rpc stored into
// in the interpreter, its lattice byte's (abi.ElemWroteTyped), where it met
// one type alone.
func (f *jitRegFeedback) elemWrote(rpc int) (int, bool) {
	cl := f.fb.cl
	if cl == nil || cl.reg == nil || cl.reg.rc != f.rc || rpc < 0 || rpc >= len(f.rc.Code) || rpc >= len(cl.jitRegOps) {
		return 0, false
	}
	return jitElemWroteOf(f.rc.Code[rpc].Op(), cl.jitRegOps[rpc])
}

// elemReadKind is the element type of the typed arrays the read at
// register pc rpc met in the interpreter, its lattice byte's
// (abi.ElemSeen's TypedKind), where it met one type alone.
func (f *jitRegFeedback) elemReadKind(rpc int) (int, bool) {
	cl := f.fb.cl
	if cl == nil || cl.reg == nil || cl.reg.rc != f.rc || rpc < 0 || rpc >= len(f.rc.Code) || rpc >= len(cl.jitRegOps) ||
		f.rc.Code[rpc].Op().ElemLattice() == bytecode.ElemNone && !jitElemUpdates(f.rc.Code[rpc].Op()) {
		return 0, false
	}
	return abi.ElemSeen(cl.jitRegOps[rpc]).TypedKind()
}

// jitElemWroteOf is the element type b, the lattice byte of op, says an
// element write stored into: one type alone (abi.ElemWroteTyped, not
// ElemWroteSeveral).
func jitElemWroteOf(op bytecode.ROp, b uint8) (int, bool) {
	if !op.ElemWriteLattice() || b&abi.ElemWroteTyped == 0 || b&abi.ElemWroteSeveral != 0 {
		return 0, false
	}
	kind := int(b&abi.ElemWroteKind) - 1
	return kind, kind >= 0 && kind <= abi.ElemBigUint64
}

// jitMegaGetter reports whether a read of cl's register code, at a site
// that is megamorphic -- its cache gave up, or the code met more shapes
// than its cases hold (jitRegSiteMegamorphic) -- has met a getter on its
// receivers' prototypes and receivers of more than one shape, or, at any
// site, accessors of several functions (jitAccessorSpreadAt): an entry of
// its cache's, or of those it held before (poly, seen), is an accessor's
// (propCache's getter), and their shapes are not all one. Such a callee
// is not inlined (Inline). A site of one receiver shape, whose cache gave
// up on a getter it cannot hold -- a function's legacy arguments, read
// by method.arguments -- is compiled for the getter, which checks that
// shape, and inlined.
func (r *Runtime) jitMegaGetter(cl *closure) bool {
	c := cl.reg
	if c == nil {
		return false
	}
	return r.jitMegaGetterIn(cl, c, r.jitCalleeLearned(cl))
}

// jitAccessorSpreadAt reports whether the read or write w at register pc
// rpc of cl's code, l what the code learned (nil for none), is of accessors
// of several functions (jitAccessorSpread), which only the function's own
// code calls: inlined, it left native code at each.
func (r *Runtime) jitAccessorSpreadAt(cl *closure, l *jitEntry, rpc int, w bytecode.RInstr) bool {
	c := &cl.ic[w.C()]
	var p *jitPolySite
	if l != nil {
		p = jitPolyAt(l.poly, rpc)
	}
	if !c.getter && c.seenOf() == nil && (p == nil || len(p.accessors) == 0) {
		return false
	}
	_, fns := r.jitAccessorsAt(c, p, w.Op() == bytecode.RSetProp)
	return jitAccessorSpread(fns)
}

// jitMegaGetterIn is jitMegaGetter's answer of cl, whose register code is
// c, with l what its code learned: the runtime's, or a snapshot's entry
// made for a callee that has none (jit_snapwalk.go).
func (r *Runtime) jitMegaGetterIn(cl *closure, c *regCode, l *jitEntry) bool {
	if l != nil && len(l.keyedGetters) != 0 {
		// An element read that met a getter by its name, which Go calls:
		// inlined, it left native code at each call (keyedGetters).
		return true
	}
	for rpc, w := range c.rc.Code {
		site := int(w.C())
		switch w.Op() {
		case bytecode.RGetProp:
		case bytecode.RGetPropNext, bytecode.RGetMethod, bytecode.RGetMethodW, bytecode.RSetProp:
			if site < len(cl.ic) && r.jitAccessorSpreadAt(cl, l, rpc, w) {
				return true
			}
			continue
		default:
			continue
		}
		if site < len(cl.ic) && r.jitAccessorSpreadAt(cl, l, rpc, w) {
			return true
		}
		if site >= len(cl.ic) || !r.jitRegSiteMegamorphic(cl, c, l, rpc) {
			continue
		}
		var one *shape
		getter, shapes := false, 0
		note := func(e *propCache) {
			if e.shape == nil || e.shape == noShape {
				return
			}
			getter = getter || e.getter
			if shapes == 0 || e.shape != one && shapes == 1 {
				one = e.shape
				shapes++
			}
		}
		e := &cl.ic[site]
		note(e)
		if p := e.poly; p != nil {
			for i := range p.n {
				note(&p.entries[i])
			}
		}
		if s := e.seenOf(); s != nil {
			for i := range s.n {
				note(&s.entries[i])
			}
		}
		if getter && shapes > 1 {
			return true
		}
	}
	return false
}
