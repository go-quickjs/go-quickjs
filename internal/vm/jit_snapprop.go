//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"slices"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
	"github.com/go-quickjs/go-quickjs/internal/jit/ir"
	"github.com/go-quickjs/go-quickjs/internal/jit/ssa"
)

// The property sites' answers derived on the worker (jit_snapderive.go):
// Property's, from a copy of the function's caches and of what its code
// learned of them, which the snapshot's gather makes once on the runtime's
// goroutine (gatherProperty), as Property itself derives them from the live
// caches (jitPropertyOf), one implementation of either.

// jitPropSrc is what a property site's answer is derived from besides the
// function's code (jitPropCode): the caches, what the code learned at its
// exits, and what of the heap the runtime's goroutine may change while a
// worker derives -- the live state (jitPropLive) or a snapshot's copy of
// it (jitPropData).
type jitPropSrc interface {
	// cache is the closure's cache of the site numbered site, nil past
	// them.
	cache(site int) *propCache
	// litRead is regexp_lit's read's at register pc rpc, the register
	// instruction w (regLitCache); knownRead a read's whose own cache
	// never filled (regKnownRead); forward a forwarded callee's read
	// (forwardProperty).
	litRead(rpc int, w bytecode.RInstr) (Atom, *propCache, bool)
	knownRead(rpc int, key Atom) (*propCache, bool)
	forward(rpc int, key Atom) (ssa.PropertySite, bool)
	// polyAt is what the code learned at register pc rpc (jitPolySite),
	// nil for nothing.
	polyAt(rpc int) *jitPolySite
	// symbol is the symbol a private member's key atom denotes; keyName
	// a string key's text, "" for an index's or a symbol's (KeyedStoreSite's
	// Names).
	symbol(a Atom) Symbol
	keyName(a Atom) string
	// slotKey is the key of the slot i of sh, a layout a keyed store's cache
	// holds: of an object's own layout the array of keys is its next one's
	// too, which a delete writes.
	slotKey(sh *shape, i int32) Atom
	// unindexed reports whether next, the shape an addition makes, wants
	// its table's index built, which native code leaves to Go; cellAdd is
	// the addition a cache of a chain's cell makes (fb.add).
	unindexed(next *shape) bool
	cellAdd(c *propCache) (jitDeepAdd, bool)
	// keep is s, which the code is compiled for, remembered (remember)
	// where it may not be yet.
	keep(s *shape) *shape
	ctx() jitPropCtx
	// protoCell is the validity cell of the prototype chain from p up
	// (chainCell), valid, or nil where none is kept; protoNow is p's
	// layout and table once it was taken, live or gathered,
	// zero for a p the source does not know (jitChainCells), and
	// protoMethod the object p's slot i has, 0 where it has none or p's
	// values are not protected (methodsKept).
	protoCell(p Object) *protoCell
	protoNow(p Object) jitProtoLayout
	protoMethod(p Object, i int32) Object
	// inside reports whether every object of s has its values in its own
	// allocation (valuesInside), as the heap was as it was asked.
	inside(s *shape) bool
}

// jitPropCtx is what of the asked feedback an answer is derived from: that
// it has learned state (e), is an inlined callee's (root), whose learned
// state is a register entry's (e.reg), and whether a write of a
// primitive's property is left to deoptimize (jitStress.primLeave).
type jitPropCtx struct {
	learned, callee, reg, primLeave bool
}

// jitPropLive is the live state of f's function, as the runtime's
// goroutine reads it; f is nil for a question of a cache alone (siteOf).
type jitPropLive struct {
	f *jitRegFeedback
	r *Runtime
}

func (l jitPropLive) cache(site int) *propCache {
	if cl := l.f.fb.cl; cl != nil && site < len(cl.ic) {
		return &cl.ic[site]
	}
	return nil
}

func (l jitPropLive) litRead(rpc int, w bytecode.RInstr) (Atom, *propCache, bool) {
	return l.f.regLitCache(rpc, w)
}

func (l jitPropLive) knownRead(rpc int, key Atom) (*propCache, bool) {
	return l.f.regKnownRead(rpc, key)
}

func (l jitPropLive) forward(rpc int, key Atom) (ssa.PropertySite, bool) {
	if f := l.f; f.fwd != nil && f.fwd.ctor != 0 {
		return f.forwardProperty(rpc, key)
	}
	return ssa.PropertySite{}, false
}

func (l jitPropLive) polyAt(rpc int) *jitPolySite {
	if e := l.f.fb.e; e != nil {
		return jitPolyAt(e.poly, rpc)
	}
	return nil
}

func (l jitPropLive) symbol(a Atom) Symbol { return l.r.atoms.symbol(a) }

// keyName is the text of a, a key that a keyed store's site has learned: a
// collection while the code is compiled has the name to visit (jitFeedback's
// learned).
func (l jitPropLive) keyName(a Atom) string {
	k := l.f.fb.keep()
	k.learned = append(k.learned, a)
	if a.IsIndex() || l.r.atoms.symbol(a) != 0 {
		return ""
	}
	return l.r.atoms.name(a)
}

func (l jitPropLive) unindexed(next *shape) bool {
	return next.index == nil && int(next.n) > linearScanLimit
}

func (l jitPropLive) cellAdd(c *propCache) (jitDeepAdd, bool) {
	if !c.cell.valid {
		return jitDeepAdd{}, false
	}
	return l.r.jitDeepAddFrom(c.shape, c.next, c.p1, c.next.key)
}

func (l jitPropLive) keep(s *shape) *shape { return remember(s) }

func (l jitPropLive) slotKey(sh *shape, i int32) Atom { return sh.keys[i].key }

func (l jitPropLive) protoCell(p Object) *protoCell { return l.r.jitStableCell(p) }

// jitStableCell is the validity cell of the prototype chain from p up, or
// nil: only where every object on it has a layout of its own already, not
// loose, its prototype in its layout, so that taking the cell (chainCell)
// changes no layout -- it gives each its info, and registers it with the
// one above it, and nothing more. Taking one had given a prototype of a
// shared layout one of its own while a compile's feedback was asked, past
// the layouts its other answers had named: the compile's compares failed
// at once, and it was compiled again, and the caches that had met the old
// layout met a new one (TestJITRegPolymorphicCallSeeded,
// TestJITDeoptsBoundedBySites). A chain of any other is compared.
func (r *Runtime) jitStableCell(p Object) *protoCell {
	for q := p; q != 0; q = r.objProto(q) {
		if s := r.objShape(q); s == nil || !s.unique || s.loose || r.objFlags(q)&objPolyProto != 0 {
			return nil
		}
	}
	if c := r.chainCell(p); c != nil && c.valid {
		return c
	}
	return nil
}

// armMethods protects an ordinary prototype at the first use of its own
// layout by a cache. No cache can yet write through the new layout.
// A native write scan checks pristine before taking a slot. The first
// overwrite goes through Go (writtenSlow), which breaks the chains
// through the prototype before changing a method. It protects none while
// native code goes by layouts it has checked (layoutsHeld): a store of
// that code compares no more, so Go would not hear of it. A cache then
// remembers the layout as it is, and it stays without protection.
func (r *Runtime) armMethods(p Object) {
	if r.jit != nil && r.jit.layoutsHeld {
		return
	}
	s := r.objShape(p)
	// An intrinsic armed by armPristine already has a side, which
	// follows it across layout changes. Never rearm it as a method table.
	if s == nil || !s.unique || s.loose || s.seen() || s.side != nil || r.shapes.building ||
		s.n == 0 || r.objClass(p) != ClassObject || r.objFlags(p)&objGlobalBindings != 0 {
		return
	}
	for i, v := range r.objVals(p) {
		if s.keys[i].flags&(propAccessor|propDeleted|propPrivate|propUninit) != 0 ||
			!v.IsObject() || r.objClass(v.Object()) != ClassFunction {
			return
		}
	}
	remember(s)
	sideOf[struct{}](s)
	s.pristine = true
}

// jitProtoLayout pairs a prototype's layout with the Ref of its first
// property slot. Only code depending on the chain's cell may take that
// Ref as a constant. The holder keeps the table alive while it is valid.
// methods, in a snapshot, are the values of a protected prototype (methodsKept).
type jitProtoLayout struct {
	shape   *shape
	table   uint32
	methods []Value
}

func (l jitPropLive) protoNow(p Object) jitProtoLayout {
	h := l.r.head(p)
	return jitProtoLayout{shape: l.r.headShape(h), table: uint32(h.Vals)}
}

func (l jitPropLive) protoMethod(p Object, i int32) Object {
	if !l.r.methodsKept(p) || i < 0 || int(i) >= int(l.r.objValn(p)) {
		return 0
	}
	if v := l.r.objVals(p)[i]; v.IsObject() {
		return v.Object()
	}
	return 0
}

// jitHoldLayouts sets whether native code goes by layouts it has checked
// (layoutsHeld), and returns what it was.
func (r *Runtime) jitHoldLayouts(on bool) bool {
	was := r.jit.layoutsHeld
	r.jit.layoutsHeld = on
	return was
}

// methodsKept reports whether p is an ordinary object whose values are
// protected: a write of one breaks the chains through p before it is made
// (shape's pristine).
func (r *Runtime) methodsKept(p Object) bool {
	s := r.objShape(p)
	return s != nil && s.pristine && r.objClass(p) == ClassObject
}

func (l jitPropLive) inside(s *shape) bool { return s.valuesInside() }

func (l jitPropLive) ctx() jitPropCtx {
	fb := l.f.fb
	return jitPropCtx{learned: fb.e != nil, callee: fb.root != nil, reg: fb.e != nil && fb.e.reg, primLeave: fb.r.jitStress.primLeave}
}

// jitPolyAt is poly's learned site at register pc rpc, nil for none: one
// at most at a PC, kept sorted by pc (jitPolySiteAt), found by a scan of
// up to 8 sites and a binary search of more.
func jitPolyAt(poly []jitPolySite, rpc int) *jitPolySite {
	n := len(poly)
	if n == 0 {
		return nil
	}
	target := uint32(rpc)
	if n <= 8 {
		for i := range poly {
			if poly[i].pc == target {
				return &poly[i]
			}
		}
		return nil
	}
	lo, hi := 0, n
	for lo < hi {
		mid := int(uint(lo+hi) >> 1)
		if poly[mid].pc < target {
			lo = mid + 1
		} else {
			hi = mid
		}
	}
	if lo < n && poly[lo].pc == target {
		return &poly[lo]
	}
	return nil
}

// jitPropData is a snapshot's copy of what its function's property sites'
// answers are made of (jitPropSrc), which its gather made on the runtime's
// goroutine: the closure's caches, each one's earlier entries a copy of its
// own (its closure's copy, jitClosureCopy); what the code learned of its sites; the caches the feedback makes
// of its own (regLitCache, regKnownRead), copied; and what of the heap the
// derivation asks -- the symbols of private members' keys, the shapes
// whose index an addition wants built, the additions of chains' cells. A
// shape a copied cache names is one its cache remembered, or a shared one,
// whose fields the worker reads as they are: no change of an object's
// layout changes it (remember).
type jitPropData struct {
	code jitPropCode
	ic   []propCache
	// lit and known are the caches of regexp_lit's reads and of known
	// reads, by register pc, copied with their keys.
	lit, known map[int32]jitPropCopied
	// poly is the learned sites as the gather found them, held, not
	// copied: the runtime's goroutine makes its list anew before it
	// writes a site again (jitPolyTake).
	poly    []jitPolySite
	syms    map[Atom]Symbol
	unindex map[*shape]bool
	cells   []jitPropCellAdd
	x       jitPropCtx
	// accessors and strings are the answers of Accessor and
	// StringProperty asked by register pc (askedAt).
	accessors []jitPropAsked[jitSnapAnsAccessor]
	strings   []jitPropAsked[jitSnapAnsStringProperty]
	// eager marks a forwarded callee's snapshot (forwardProperty), whose
	// reads of its forwarding frame's receiver read the heap: Property
	// is asked at its PCs on the goroutine, as before.
	eager bool
}

// jitPropCopied is a cache the feedback made of its own, copied, with the
// key it reads.
type jitPropCopied struct {
	key Atom
	c   *propCache
}

// jitPropCellAdd is the addition of a cache of a chain's cell (cellAdd),
// by the entry's from, next and receiver's prototype.
type jitPropCellAdd struct {
	from, next *shape
	p1         Object
	add        jitDeepAdd
	ok         bool
}

func (d *jitPropData) cache(site int) *propCache {
	if site < len(d.ic) {
		return &d.ic[site]
	}
	return nil
}

func (d *jitPropData) litRead(rpc int, w bytecode.RInstr) (Atom, *propCache, bool) {
	c, ok := d.lit[int32(rpc)]
	return c.key, c.c, ok
}

func (d *jitPropData) knownRead(rpc int, key Atom) (*propCache, bool) {
	c, ok := d.known[int32(rpc)]
	return c.c, ok
}

func (d *jitPropData) forward(rpc int, key Atom) (ssa.PropertySite, bool) {
	return ssa.PropertySite{}, false
}

func (d *jitPropData) polyAt(rpc int) *jitPolySite { return jitPolyAt(d.poly, rpc) }

func (d *jitPropData) symbol(a Atom) Symbol { return d.syms[a] }

func (d *jitPropData) keyName(Atom) string { return "" }

func (d *jitPropData) unindexed(next *shape) bool { return d.unindex[next] }

func (d *jitPropData) cellAdd(c *propCache) (jitDeepAdd, bool) {
	for i := range d.cells {
		if k := &d.cells[i]; k.from == c.shape && k.next == c.next && k.p1 == c.p1 {
			return k.add, k.ok
		}
	}
	return jitDeepAdd{}, false
}

// keep is s: the gather remembered what was not yet.
func (d *jitPropData) keep(s *shape) *shape { return s }

// protoCell and protoNow know no chain of the data's own: the worker's
// derive asks them of the snapshot's root (jitPropDataSrc).
func (d *jitPropData) protoCell(Object) *protoCell { return nil }

func (d *jitPropData) protoNow(Object) jitProtoLayout { return jitProtoLayout{} }

func (d *jitPropData) protoMethod(Object, int32) Object { return 0 }

func (d *jitPropData) inside(*shape) bool { return false }

// jitPropDataSrc is a snapshot's property data as the worker's derive
// reads it, with the chains' cells and prototypes' layouts its gathers
// took, which the root holds for every node of the snapshot
// (jitSnapRoot's chains), so that no node's data grows by them.
type jitPropDataSrc struct {
	*jitPropData
	root *jitSnapRoot
}

func (d jitPropDataSrc) protoCell(p Object) *protoCell { return d.root.chains[p] }

func (d jitPropDataSrc) protoNow(p Object) jitProtoLayout { return d.root.protoNow[p] }

func (d jitPropDataSrc) protoMethod(p Object, i int32) Object {
	m := d.root.protoNow[p].methods
	if i < 0 || int(i) >= len(m) || !m[i].IsObject() {
		return 0
	}
	return m[i].Object()
}

func (d jitPropDataSrc) inside(s *shape) bool { return d.root.inside[s] }

// slotKey is a keyed store's alone (jitKeyedSrc).
func (d *jitPropData) slotKey(*shape, int32) Atom { return 0 }

func (d *jitPropData) ctx() jitPropCtx { return d.x }

func init() {
	jitSnapDerived |= 1<<snapProperty | 1<<snapAccessor | 1<<snapStringProperty
	jitSnapAskedAtGather |= 1<<snapAccessor | 1<<snapStringProperty
	jitSnapFuncGatherers = append(jitSnapFuncGatherers, gatherProperty)
	jitSnapBinders = append(jitSnapBinders, bindPropertyAsked)
	jitSnapDerivers[jitDeriveCopies] = append(jitSnapDerivers[jitDeriveCopies], deriveProperty)
}

// gatherProperty copies, for s, the snapshot of fb, what its property
// sites' answers are made of (jitPropData), on the runtime's goroutine:
// a bulk copy of the closure's caches and of what its code learned, and
// the few questions of the heap the register code's sites ask -- the
// caches regexp_lit's reads and known reads are given (regLitCache,
// regKnownRead), made where the asking made them, the symbols of private
// members' keys -- and of the additions the caches name.
func gatherProperty(s *jitSnapshot, fb *jitRegFeedback) {
	d := &s.d.prop
	if fb.fwd != nil && fb.fwd.ctor != 0 {
		// A forwarded callee's: asked at its PCs, as before.
		d.eager = true
		for pc, op := range s.ops {
			if jitSnapAsks[op]&(1<<snapProperty) != 0 {
				jitRegSnapAskProperty(s, fb, pc)
			}
		}
		for pc, op := range s.ops {
			if jitSnapAsks[op]&(1<<snapAccessor) != 0 {
				jitRegSnapAskAccessor(s, fb, pc)
			}
			if jitSnapAsks[op]&(1<<snapStringProperty) != 0 {
				jitRegSnapAskStringProperty(s, fb, pc)
			}
		}
		return
	}
	f, r := fb.fb, fb.fb.r
	// Of the register code: the program, which the answers are put at,
	// is bound after (bindPropertyAsked).
	d.code = fb.propCode()
	d.code.p = nil
	d.x = jitPropLive{f: fb, r: r}.ctx()
	cl := f.cl
	if cl == nil {
		return
	}
	d.ic = s.root.closureCopy(cl).ic
	// The learned sites as they are: the runtime's goroutine makes the list
	// anew before it writes a site again (jitPolyTake).
	d.poly = jitPolyTake(f.e)
	rc := fb.rc
	var poly []jitPolySite
	if e := f.e; e != nil {
		poly = e.poly
	}
	live := jitPropLive{f: fb, r: r}
	for rpc, w := range rc.Code {
		switch w.Op() {
		case bytecode.RLit:
			if key, c, ok := fb.regLitCache(rpc, w); ok {
				if d.lit == nil {
					d.lit = map[int32]jitPropCopied{}
				}
				d.lit[int32(rpc)] = jitPropCopied{key, s.propCopyCache(c)}
			}
		case bytecode.RGetPrivate, bytecode.RSetPrivate:
			if rpc >= len(rc.Aux) {
				continue
			}
			c := d.cache(int(rc.Aux[rpc] >> 16))
			if c == nil {
				continue
			}
			for _, op := range [2]ir.Op{ir.PropertyRead, ir.PropertyWrite} {
				if _, atom, ok := jitPrivateCases(c, op); ok {
					if d.syms == nil {
						d.syms = map[Atom]Symbol{}
					}
					d.syms[atom] = r.atoms.symbol(atom)
				}
			}
		case bytecode.RPrivateIn:
			if rpc >= len(rc.Aux) || rc.Aux[rpc] == 0 {
				continue
			}
			if c := d.cache(int(rc.Aux[rpc])); c != nil {
				if _, atom, ok := jitPrivateCases(c, ir.HasProperty); ok {
					if d.syms == nil {
						d.syms = map[Atom]Symbol{}
					}
					d.syms[atom] = r.atoms.symbol(atom)
				}
			}
		case bytecode.RDefinePrivate:
			if rpc >= len(rc.Aux) || rc.Aux[rpc] == 0 {
				continue
			}
			if c := d.cache(int(rc.Aux[rpc])); c != nil {
				if _, atom, ok := jitPrivateAdds(c); ok {
					if d.syms == nil {
						d.syms = map[Atom]Symbol{}
					}
					d.syms[atom] = r.atoms.symbol(atom)
				}
			}
		case bytecode.RGetProp, bytecode.RGetPropNext, bytecode.RGetMethod, bytecode.RGetMethodW:
			site := int(w.C())
			if site >= len(d.ic) || site >= len(rc.SiteName) || int(rc.SiteName[site]) >= len(cl.names) ||
				!jitKnownReadWanted(&d.ic[site], false) || !jitKnownReadAt(rc, rpc) {
				continue
			}
			key := cl.names[rc.SiteName[site]]
			if c, ok := fb.regKnownRead(rpc, key); ok {
				if d.known == nil {
					d.known = map[int32]jitPropCopied{}
				}
				d.known[int32(rpc)] = jitPropCopied{key, s.propCopyCache(c)}
			}
		}
	}
	// The additions the caches and the learned sites name: whether their
	// next shapes want their index built, a chain's cell's addition, and
	// the prototypes' shapes an addition along a chain is compiled for,
	// remembered as the asking remembered them.
	add := func(c *propCache) {
		next := c.next
		if next == nil {
			return
		}
		if live.unindexed(next) {
			if d.unindex == nil {
				d.unindex = map[*shape]bool{}
			}
			d.unindex[next] = true
			return
		}
		if c.cell == nil || c.shape == nil || c.shape == noShape {
			return
		}
		a, ok := live.cellAdd(c)
		d.cells = append(d.cells, jitPropCellAdd{from: c.shape, next: next, p1: c.p1, add: a, ok: ok})
		if ok {
			d.deep(live, a)
		}
	}
	for i := range d.ic {
		add(&d.ic[i])
	}
	for _, c := range d.lit {
		add(c.c)
	}
	for _, c := range d.known {
		add(c.c)
	}
	for i := range d.poly {
		p := &d.poly[i]
		for j := range p.cases {
			add(&p.cases[j])
		}
		for _, a := range p.adds {
			d.deep(live, a)
		}
	}
	d.gatherChains(s.root.jitSnapRoot, r)
	d.gatherInside(s.root.jitSnapRoot)
	// Accessor and StringProperty where they may answer (askedAt), once
	// the caches the feedback makes of its own and the additions are
	// taken, which the answers read of the heap as the asking at the PCs
	// had found them.
	for rpc, w := range rc.Code {
		d.askedAt(s, fb, rpc, w, live, poly)
	}
}

// gatherChains takes, for the worker's jitChainCells, the validity cell of
// the chain from each prototype the copied caches' and the learned sites'
// chains start from (jitStableCell), and the layout and table each prototype
// has, as jitPropLive answers them on the goroutine, into root, which
// holds them for every node of the snapshot. A prototype it does not note
// has no cell, and its chain's layouts are compared.
func (d *jitPropData) gatherChains(root *jitSnapRoot, r *Runtime) {
	var firsts, all []Object
	note := func(up ...Object) {
		for i, p := range up {
			if p == 0 || p == absentHolder {
				return
			}
			if i == 0 {
				firsts = append(firsts, p)
			}
			all = append(all, p)
		}
	}
	cache := func(c *propCache) {
		if c != nil && c.shape != noShape {
			note(c.p1, c.p2)
		}
	}
	for i := range d.ic {
		cache(&d.ic[i])
	}
	for _, c := range d.lit {
		cache(c.c)
	}
	for _, c := range d.known {
		cache(c.c)
	}
	for i := range d.poly {
		p := &d.poly[i]
		for j := range p.cases {
			cache(&p.cases[j])
		}
		for j := range p.reads {
			note(p.reads[j].up[:p.reads[j].n]...)
		}
		for j := range p.adds {
			note(p.adds[j].up[:p.adds[j].n]...)
		}
	}
	for i := range d.cells {
		if c := &d.cells[i]; c.ok {
			note(c.add.up[:c.add.n]...)
		}
	}
	if len(all) == 0 {
		return
	}
	if root.chains == nil {
		root.chains, root.protoNow = map[Object]*protoCell{}, map[Object]jitProtoLayout{}
	}
	for _, p := range firsts {
		if _, ok := root.chains[p]; !ok {
			root.chains[p] = r.jitStableCell(p)
		}
	}
	for _, p := range all {
		if _, ok := root.protoNow[p]; !ok {
			x := jitPropLive{r: r}.protoNow(p)
			if r.methodsKept(p) {
				// The worker must not see an overwrite after the snapshot.
				x.methods = slices.Clone(r.objVals(p))
			}
			root.protoNow[p] = x
		}
	}
}

// gatherInside takes, for the worker's jitInsideShapes, whether each layout
// the copied caches and the learned sites have of an object's own property,
// or of one given another, keeps its objects' values in them
// (valuesInside), into root: a worker does not read a layout's mark, which
// the runtime's goroutine writes.
func (d *jitPropData) gatherInside(root *jitSnapRoot) {
	note := func(s *shape) {
		if s == nil || s.unique || s.loose {
			return
		}
		if _, ok := root.inside[s]; ok {
			return
		}
		if root.inside == nil {
			root.inside = map[*shape]bool{}
		}
		root.inside[s] = s.valuesInside()
	}
	cache := func(c *propCache) {
		if c != nil && c.shape != noShape && (c.p1 == 0 || c.next != nil) {
			note(c.shape)
		}
	}
	for i := range d.ic {
		cache(&d.ic[i])
	}
	for _, c := range d.lit {
		cache(c.c)
	}
	for _, c := range d.known {
		cache(c.c)
	}
	for i := range d.poly {
		p := &d.poly[i]
		for j := range p.cases {
			cache(&p.cases[j])
		}
		for j := range p.adds {
			note(p.adds[j].from)
		}
	}
	for i := range d.cells {
		note(d.cells[i].from)
	}
}

// deep notes a, an addition along a chain: whether its next shape wants
// its index built, and if not, the chain's prototypes' shapes remembered,
// as deepAdd keeps them.
func (d *jitPropData) deep(live jitPropLive, a jitDeepAdd) {
	if live.unindexed(a.next) {
		if d.unindex == nil {
			d.unindex = map[*shape]bool{}
		}
		d.unindex[a.next] = true
		return
	}
	for j := range int(a.n) {
		remember(a.shapes[j])
	}
}

// propCopyCache is a copy of c, as a closure's copy copies its caches
// (jitCopyCaches).
func (s *jitSnapshot) propCopyCache(c *propCache) *propCache {
	out, _ := jitCopyCaches([]propCache{*c})
	return &out[0]
}

// deriveProperty puts s's Property answers, at every PC whose op asks it,
// derived from what its gather copied, their effects appended to its sink.
func deriveProperty(s *jitSnapshot) {
	d := &s.d.prop
	if d.eager {
		return
	}
	sink := s.sinkOf()
	// All PCs read the same copy. Pass one pointer through jitPropSrc
	// instead of boxing its two pointers at every property.
	src := &jitPropDataSrc{d, s.root.jitSnapRoot}
	for pc, op := range s.ops {
		if jitSnapAsks[op]&(1<<snapProperty) == 0 {
			continue
		}
		before := s.begin(sink)
		site, ok := jitPropertyOf(&d.code, pc, src, sink)
		eff := s.endDerived(sink, before)
		if h := s.d.asked; h != nil {
			h(s, snapProperty, int64(pc), ok, []any{site, ok})
		}
		if ok || eff != 0 {
			s.a.Property.reserve(s, snapProperty)
			s.a.Property.put(int64(pc), eff, ok, jitSnapAnsProperty{r0: site, r1: ok})
		}
	}
}

// askedAt asks fb, for s, Accessor and StringProperty by register pc, of
// the register instruction w at rpc, where its site, as gatherProperty
// copied it, may answer: an accessor's read or write whose cache, an
// earlier entry of it or what the code learned there holds an accessor
// (accessorOf's cases); a method's read whose code learned the primitives
// it met there, or whose cache and code know nothing of it
// (stringPropertyOf). Every other site's answer is none, with no effect,
// as the feedback's asking gives it: most of the reads and writes these
// methods are asked at, which cost the goroutine the asking. Their answers
// read the heap -- the accessors' pairs, a getter's register code and its
// lowering, the primitives' prototypes -- and are asked so, on the
// goroutine, of the register code: each kept with its register pc and
// whether it is a write's, which bindPropertyAsked puts at the program's
// PCs lowered of it (jitSnapBinders).
func (d *jitPropData) askedAt(s *jitSnapshot, fb *jitRegFeedback, rpc int, w bytecode.RInstr, live jitPropLive, poly []jitPolySite) {
	e := fb.fb.e
	var read, write, method, plain bool
	switch w.Op() {
	case bytecode.RGetProp, bytecode.RGetPropNext:
		read, plain = true, true
	case bytecode.RGetMethod, bytecode.RGetMethodW:
		read, method = true, true
	case bytecode.RSetProp:
		write = true
	case bytecode.RAddProp, bytecode.RAddPropI:
		// Its read and its store share the store's site.
		read, write = true, true
	case bytecode.RGetIndex:
		// An element read that met one key's getter: a named read's
		// accessor site (keyedAccessorAt).
		if p := jitPolyAt(poly, rpc); p != nil && p.key != nil && !p.mega && len(p.accessors) != 0 {
			d.askKeyedAccessor(s, fb, rpc)
		}
		return
	case bytecode.RGetPrivate, bytecode.RSetPrivate:
		// A private member's, whose site met an accessor.
		if rpc < len(fb.rc.Aux) {
			if c := d.cache(int(fb.rc.Aux[rpc] >> 16)); c != nil && c.getter {
				d.askPrivateAccessor(s, fb, rpc, w.Op() == bytecode.RSetPrivate)
			}
		}
		return
	case bytecode.RLit:
		// regexp_lit's read of its method, of a cache of the code's own
		// (regLitCache): a method's, which only StringProperty asks of.
		if e == nil {
			return
		}
		if _, c, ok := d.litRead(rpc, w); !ok || !jitStringPropertyMaybe(e, rpc, c, poly) {
			return
		}
		if key, lc, ok := live.litRead(rpc, w); ok {
			d.askString(s, fb, rpc, key, lc)
		}
		return
	default:
		return
	}
	key, c, ok := d.code.siteAt(rpc, w, d)
	if !ok || c == nil {
		return
	}
	p := jitPolyAt(poly, rpc)
	lc := live.cache(int(w.C()))
	if (plain || method || write) && jitAccessorMaybe(&d.x, c, p) {
		if read && (plain || method) {
			d.askAccessor(s, fb, rpc, key, lc, false)
		}
		if write {
			d.askAccessor(s, fb, rpc, key, lc, true)
		}
	}
	if read && method && e != nil && jitStringPropertyMaybe(e, rpc, c, poly) {
		d.askString(s, fb, rpc, key, lc)
	}
}

// jitPropAsked is an answer askedAt asked of the feedback at a
// register pc, a write's where write says: its effect's index past 0, and
// its results.
type jitPropAsked[T any] struct {
	// Nothing compares it: comparable, the type had an equality function
	// the compiler lays out among package vm's code.
	_     [0]func()
	rpc   int32
	write bool
	// keyed marks an element read's answer (askKeyedAccessor).
	keyed bool
	eff   int32
	ok    bool
	v     T
	// bound marks one put at a PC of the program (bindPropertyAsked).
	bound bool
}

// askAccessor asks fb Accessor's answer for the read or write of key at
// register pc rpc, its cache c, as its asker does at a PC (the effects
// taken back, the inline site's callee asked in turn).
func (d *jitPropData) askAccessor(s *jitSnapshot, fb *jitRegFeedback, rpc int, key Atom, c *propCache, write bool) {
	before := s.begin(fb.fb)
	r0, r1 := fb.accessorAt(rpc, key, c, write)
	eff := s.end(fb.fb, before)
	if r0.Inline != nil {
		nested := s.nestReg(*r0.Inline)
		r0.Inline = &nested
	}
	if r1 || eff != 0 {
		d.accessors = append(d.accessors, jitPropAsked[jitSnapAnsAccessor]{rpc: int32(rpc), write: write, eff: eff, ok: r1, v: jitSnapAnsAccessor{r0: r0, r1: r1}})
	}
}

// askKeyedAccessor asks fb Accessor's answer for the element read at
// register pc rpc that met one key's getter, as askAccessor asks a
// property site's: its key the keyed flag binds it by (bindPropertyAsked).
func (d *jitPropData) askKeyedAccessor(s *jitSnapshot, fb *jitRegFeedback, rpc int) {
	before := s.begin(fb.fb)
	r0, r1 := fb.keyedAccessorAt(rpc)
	eff := s.end(fb.fb, before)
	if r0.Inline != nil {
		nested := s.nestReg(*r0.Inline)
		r0.Inline = &nested
	}
	if r1 || eff != 0 {
		d.accessors = append(d.accessors, jitPropAsked[jitSnapAnsAccessor]{rpc: int32(rpc), keyed: true, eff: eff, ok: r1, v: jitSnapAnsAccessor{r0: r0, r1: r1}})
	}
}

// askPrivateAccessor asks fb Accessor's answer for the private member's
// read or write at register pc rpc, as askAccessor asks a property site's.
func (d *jitPropData) askPrivateAccessor(s *jitSnapshot, fb *jitRegFeedback, rpc int, write bool) {
	before := s.begin(fb.fb)
	r0, r1 := fb.privateAccessorAt(rpc, write)
	eff := s.end(fb.fb, before)
	if r0.Inline != nil {
		nested := s.nestReg(*r0.Inline)
		r0.Inline = &nested
	}
	if r1 || eff != 0 {
		d.accessors = append(d.accessors, jitPropAsked[jitSnapAnsAccessor]{rpc: int32(rpc), write: write, eff: eff, ok: r1, v: jitSnapAnsAccessor{r0: r0, r1: r1}})
	}
}

// askString asks fb StringProperty's answer for the method's read of key
// at register pc rpc, its cache c.
func (d *jitPropData) askString(s *jitSnapshot, fb *jitRegFeedback, rpc int, key Atom, c *propCache) {
	before := s.begin(fb.fb)
	r0, r1 := fb.stringPropertyAt(rpc, key, c)
	eff := s.end(fb.fb, before)
	if r1 || eff != 0 {
		d.strings = append(d.strings, jitPropAsked[jitSnapAnsStringProperty]{rpc: int32(rpc), eff: eff, ok: r1, v: jitSnapAnsStringProperty{r0: r0, r1: r1}})
	}
}

// bindPropertyAsked puts the answers askedAt asked by register
// pc at each PC of s's program lowered of it whose op asks their method:
// one of a read at a read's, a write's at a write's (propertyAt).
func bindPropertyAsked(s *jitSnapshot) {
	d := &s.d.prop
	d.code.p = s.p
	if d.eager || len(d.accessors)+len(d.strings) == 0 {
		return
	}
	for pc, op := range s.ops {
		asks := jitSnapAsks[op] & (1<<snapAccessor | 1<<snapStringProperty)
		if asks == 0 {
			continue
		}
		rpc, _, _, write, _, _, ok := d.code.propertyAt(pc, d)
		keyed := false
		if !ok {
			if rpc, ok = d.code.keyedAccessorAt(pc); ok {
				keyed = true
			} else if rpc, write, ok = d.code.privateAccessorAt(pc); !ok {
				continue
			}
		}
		if asks&(1<<snapAccessor) != 0 {
			for i := range d.accessors {
				if a := &d.accessors[i]; int(a.rpc) == rpc && a.write == write && a.keyed == keyed {
					a.bound = true
					if h := s.d.asked; h != nil {
						h(s, snapAccessor, int64(pc), a.ok, []any{a.v.r0, a.v.r1})
					}
					s.a.Accessor.reserve(s, snapAccessor)
					s.a.Accessor.put(int64(pc), a.eff, a.ok, a.v)
				}
			}
		}
		if asks&(1<<snapStringProperty) != 0 && !write {
			for i := range d.strings {
				if a := &d.strings[i]; int(a.rpc) == rpc {
					a.bound = true
					if h := s.d.asked; h != nil {
						h(s, snapStringProperty, int64(pc), a.ok, []any{a.v.r0, a.v.r1})
					}
					s.a.StringProperty.reserve(s, snapStringProperty)
					s.a.StringProperty.put(int64(pc), a.eff, a.ok, a.v)
				}
			}
		}
	}
}

// jitAccessorMaybe reports whether accessorOf may find an accessor for a
// site whose cache is c and whose learned site is p (nil for none), of a
// feedback as x has it: its cache's entry or one of its earlier ones is an
// accessor's, of either a read or a write, or the code met one there.
func jitAccessorMaybe(x *jitPropCtx, c *propCache, p *jitPolySite) bool {
	if x.learned && (!x.callee || x.reg) && p != nil && p.mega {
		return false
	}
	maybe := func(c *propCache) bool {
		return c.getter && c.shape != nil && c.shape != noShape && c.idx >= 0 && c.p1 != 0 && (c.next == nil || c.next == setterNext)
	}
	if maybe(c) {
		return true
	}
	if seen := c.seenOf(); seen != nil {
		for i := range seen.entries[:seen.n] {
			if maybe(&seen.entries[i]) {
				return true
			}
		}
	}
	return x.learned && (!x.callee || x.reg) && p != nil && len(p.accessors) != 0
}

// jitStringPropertyMaybe reports whether stringPropertyOf may answer for
// the method's read at register pc rpc of e's code, its cache c: the code
// learned the primitives it met there, or neither the cache nor the code
// knows anything of it.
func jitStringPropertyMaybe(e *jitEntry, rpc int, c *propCache, poly []jitPolySite) bool {
	if jitPrimitiveLearned(e, rpc) {
		return true
	}
	return (c.shape == nil || c.shape == noShape) && c.fills == 0 && jitPolyAt(poly, rpc) == nil
}

// siteAt is the property site of the register instruction w at register
// pc rpc -- a read's, a write's or add_prop's, which share the store's
// site -- its key, and its cache as src has it (nil past the closure's
// caches): propertyAt's, of the register code alone.
func (c *jitPropCode) siteAt(rpc int, w bytecode.RInstr, src jitPropSrc) (key Atom, cache *propCache, ok bool) {
	if !c.cl {
		return 0, nil, false
	}
	site := int(w.C())
	if site >= len(c.rc.SiteName) || int(c.rc.SiteName[site]) >= len(c.names) {
		return 0, nil, false
	}
	return c.names[c.rc.SiteName[site]], src.cache(site), true
}
