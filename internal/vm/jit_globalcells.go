//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"slices"
	"unsafe"

	"github.com/go-quickjs/go-quickjs/internal/heap"
	"github.com/go-quickjs/go-quickjs/internal/jit/ir"
	"github.com/go-quickjs/go-quickjs/internal/jit/ssa"
)

// globalCells is, on the layout of a realm's global object and on that of
// its script-level lexical bindings (globalLex), what compiled code took of
// the bindings: V8's property cells, of the constant ones. A binding is
// constant until another value is written over the one it has -- undefined
// aside, which a var has before its initializer runs, and the mark of the
// dead zone -- and it then varies for good (variesCell). Code that reads a
// constant binding has its value, checks nothing, and is listed on the
// binding's cell, which what ends the constancy breaks before it does: a
// write (Object's written), a change of the property's attributes or its
// deletion (redefined), a script-level lexical binding of the name, which
// shadows a global object's (declareGlobalLex), and the realm made a
// context, whose sandbox does (Contextify).
//
// A write of the value a constant binding has changes nothing, and leaves
// it constant however often it is made: the code that writes one compares
// the value with the binding's, bit for bit (sameBits), and leaves for Go
// where it differs (jitWritesGlobal, ssa.OpSameBits), as V8's compares it
// with the constant, and an assignment's site has the handlers compare it
// so (closureCode's regEpochs). V8 compares two numbers its heap holds by
// their address: one computed again ends the constancy there, not here.
//
// Every other write of a constant binding is therefore one Go makes: no
// cache and no compiled code stores to one. An assignment's site takes its
// place to store at only of a binding that varies (regNoteGlobal), a
// property write's cache too (fillStoreCache); the megamorphic cache names a
// constant one as if it were read-only (megaFill); and a site that has given
// up, whose store the handlers and baseline code make in the object's own
// table, leaves one with a cell to Go (propTaken). So the second value, which
// Go writes, marks it, and those after go the short way.
//
// A binding not here is constant, or has never been written, and no code
// has read it: a cell is made as code is compiled that does. Until then a
// site that has given up may have changed its value, of which nothing is
// told: it is constant from the value it has when its cell is made.
type globalCells struct {
	r     *Runtime
	cells map[Atom]*globalCell
}

// globalCell is a constant binding's: its validity, with the code that
// depends on it, and the value, which code reads one that is no number in.
// The code keeps it (jit.SSACode's Bindings). One no code has read yet only
// counts, and is not valid.
type globalCell struct {
	// First, so that a cell's address is its validity's.
	protoCell
	// value is undefined, which no constant binding's is, until code reads
	// the binding. That code keeps the value past the binding's change, as
	// it keeps the functions it inlined, until it is let go of or parked
	// (globalsLetGo).
	value Value
	// recorded says, in the verifier's build, that same holds a value's
	// words, which checkGlobalCells holds the binding to: +0's are all
	// zero, as no value's are. Elsewhere it has no size, and the check
	// takes words all zero for none.
	recorded verifyMark
	// same is the value's words, which the code that writes the binding
	// compares with: no pointer, as the binding holds the value while they
	// are read. Code that sets a global to undefined, to let go of what it
	// held, had kept that as a value of its own until it was let go of.
	// They are safe to compare with only while the binding has that very
	// value: collected, it leaves its address to another object, which would
	// compare equal and not be stored. So whatever ends the constancy, by
	// any path, makes them no value's (notSame) before the binding's value
	// changes (vary), and the code's frames under way, which leave the code
	// only at their next check, find every value another.
	same globalBits
	_    [0]func() // never compared: no equality function
}

// globalBits is a Value's word, which holds no Go pointer.
type globalBits uint64

// bitsOf is v's raw 64-bit word.
func bitsOf(v Value) globalBits { return globalBits(v) }

// notSame is the words of the mark of the dead zone, which no code assigns.
var notSame = bitsOf(uninitialized)

// variesCell is the cell of the bindings that vary and had code to break,
// brokenCell's: kept for good, under their names, so that a name breaks code
// once, whatever is deleted and added again. variesCell is that of the rest,
// which goes with the binding: a program that uses the global object as a
// table, adding and deleting names, would grow the cells without bound.
var variesCell, brokenCell = &globalCell{}, &globalCell{}

// varies reports whether c is the cell of a binding that varies.
func (c *globalCell) varies() bool { return c == variesCell || c == brokenCell }

// armGlobalCells has the current realm's global object, just built, and its
// globalLex keep their bindings' cells, each on a layout of its own, whose
// side goes with its layout's new identities (passSide). With the JIT off
// too, which may be turned on later: the caches filled until then have a
// write of no constant binding.
func (r *Runtime) armGlobalCells() {
	for _, g := range [...]Object{r.global, r.globalLex} {
		if g == 0 || r.objClass(g) != ClassObject || r.shapes.building {
			continue
		}
		s := r.ensureProtoShape(g)
		if s == nil || s.loose {
			continue
		}
		if !s.unique {
			s.marks |= shapeSeen
			r.layoutChanged(g)
		}
		sideOf[struct{}](r.objShape(g)).globals = &globalCells{r: r, cells: map[Atom]*globalCell{}}
	}
}

// globalCellsOf is o's cells, or nil where it has none: it is no realm's
// global object or globalLex.
func (r *Runtime) globalCellsOf(o Object) *globalCells {
	s := r.objShape(o)
	if s == nil || s.side == nil {
		return nil
	}
	return s.side.globals
}

// vary marks the binding of key one that varies, and breaks the code that
// took it to be constant.
func (g *globalCells) vary(key Atom) {
	c := g.cells[key]
	if c.varies() {
		return
	}
	g.cells[key] = variesCell
	if c == nil {
		return
	}
	if c.deps != nil {
		g.cells[key] = brokenCell
	}
	c.valid, c.same = false, notSame
	c.recorded.set(false)
	if d := c.deps; d != nil {
		c.deps = nil
		g.r.jitDepsBreak(d, "global")
	}
}

// globalWritten is written's for an object whose bindings have cells: v is
// to be assigned to the property at position i of o.
func (r *Runtime) globalWritten(o Object, i int32, v Value) {
	if r.globalUnset(o, i) {
		return
	}
	if !r.objVals(o)[i].sameBits(v) {
		s := r.objShape(o)
		s.side.globals.vary(s.keys[i].key)
		s.keys[i].flags &^= propTaken
	}
}

// globalRedefined is globalWritten for a binding about to be defined again
// or deleted, which no value it had before keeps constant.
func (r *Runtime) globalRedefined(o Object, i int32) {
	if !r.globalUnset(o, i) {
		s := r.objShape(o)
		s.side.globals.vary(s.keys[i].key)
		s.keys[i].flags &^= propTaken
	}
}

// globalUnset says that the binding at position i of o has no value yet,
// which no code relies on: its first is what it may be constant as.
func (r *Runtime) globalUnset(o Object, i int32) bool {
	was := r.objVals(o)[i]
	return (was.IsUndefined() || was.IsUninitialized()) && !r.objShape(o).keys[i].isAccessor()
}

// globalDeleted is globalRedefined for a binding of o, a realm's global
// object, about to be deleted, whose cell it lets go of where that broke no
// code. A script-level lexical binding is never deleted.
func (r *Runtime) globalDeleted(o Object, i int32) {
	g := r.globalCellsOf(o)
	if g == nil {
		return
	}
	r.globalRedefined(o, i)
	if key := r.objShape(o).keys[i].key; g.cells[key] == variesCell {
		delete(g.cells, key)
	}
}

// globalVaries reports whether a write of the binding key of o may be
// made with nothing told: o keeps no cells, or the binding varies.
func (r *Runtime) globalVaries(o Object, key Atom) bool {
	g := r.globalCellsOf(o)
	return g == nil || g.cells[key].varies()
}

// globalShadowed ends the constancy of the binding key of o, which a
// script-level lexical binding shadows from now on.
func (r *Runtime) globalShadowed(o Object, key Atom) {
	if g := r.globalCellsOf(o); g != nil {
		g.vary(key)
	}
}

// globalsShadowed is globalShadowed of every binding of o, a realm's global
// object: code reads the realm's globals as a context's from now on.
func (r *Runtime) globalsShadowed(o Object) {
	if g := r.globalCellsOf(o); g != nil {
		for key := range g.cells {
			g.vary(key)
		}
	}
}

// globalConstant is the cell of o's binding at position i, made where
// there is none, if it is constant: plain data that has a value, and has had
// no other or, read-only and not configurable, can have none from now on.
// nil otherwise. The cell has the value's words and, for code that reads it,
// the value.
func (r *Runtime) globalConstant(o Object, i int32, reads bool) *globalCell {
	g := r.globalCellsOf(o)
	if g == nil {
		return nil
	}
	s := r.objShape(o)
	p, v := s.keys[i], r.objVals(o)[i]
	if p.flags&(propAccessor|propPrivate|propDeleted|propUninit) != 0 || v.IsUndefined() || v.IsUninitialized() {
		return nil
	}
	c := g.cells[p.key]
	if c.varies() && p.flags&(propWritable|propConfigurable) == 0 {
		c = nil
	}
	switch {
	case c.varies():
		return nil
	case c == nil:
		c = &globalCell{protoCell: protoCell{valid: true}, value: Undefined}
		g.cells[p.key] = c
	case !c.valid:
		c.valid, c.value = true, Undefined
	case verifyShapes && !c.value.IsUndefined() && !c.value.sameBits(v):
		panic("a constant global's value has changed: " + g.r.atoms.name(p.key))
	}
	if p.flags&propWritable != 0 {
		s.keys[i].flags |= propTaken
	}
	c.same = bitsOf(v)
	c.recorded.set(true)
	if reads {
		c.value = v
		if s.recordID != 0 {
			r.heap.TouchRecord(heap.RecordShape, s.recordID)
		}
	}
	return c
}

// globalsLetGo has the bindings among cells, those of code being parked, that are
// constant no longer hold no value: none but code invalidated reads them,
// and no frame runs. The others' values are the bindings' own.
func globalsLetGo(cells []unsafe.Pointer) {
	for _, p := range cells {
		if c := (*globalCell)(p); !c.valid {
			c.value = Undefined
		}
	}
}

// jitWritesGlobal says of site, an assignment's to the binding name of o, at
// position i, how compiled code makes it. It stores to one that varies. Of a
// constant one it compares the value with the binding's (ssa.GlobalSite's
// Same) and stores nothing, Go writing another, and site depends on its
// staying constant: the code is compiled again once it does not, the store
// then its own. One that has no value yet, which no code has taken to be
// constant, varies from now on.
func (r *Runtime) jitWritesGlobal(site *ssa.GlobalSite, o Object, name Atom, i int32) {
	if r.globalVaries(o, name) {
		return
	}
	if c := r.globalConstant(o, i, false); c != nil {
		site.Valid, site.Same = unsafe.Pointer(c), true
		site.Value, site.Number = uintptr(unsafe.Pointer(&c.same)), r.objVals(o)[i].IsNumber()
		return
	}
	r.globalCellsOf(o).vary(name)
}

// jitConstantGlobal has site, a read's of the binding of c, depend on c and
// take its value from it.
func (r *Runtime) jitConstantGlobal(site *ssa.GlobalSite, c *globalCell) {
	site.Valid = unsafe.Pointer(c)
	switch v := c.value; {
	case v.IsNumber():
		site.Fixed, site.Constant = true, ir.Float(v.Number())
	case v.IsBool():
		site.Fixed, site.Constant = true, ir.Bool(v.BoolValue())
	case v.IsNull():
		site.Fixed, site.Constant = true, ir.Value{Kind: ir.Null}
	default:
		site.Value = uintptr(unsafe.Pointer(&c.value))
		if v.IsObject() {
			o := v.Object()
			site.Object, site.Function = uintptr(o), r.objClass(o) == ClassFunction
		}
	}
}

// hasCode reports whether code is listed on a binding's cell, which vary
// would break.
func (g *globalCells) hasCode(key Atom) bool {
	c := g.cells[key]
	return c != nil && c.deps != nil && slices.ContainsFunc(c.deps.code, func(c jitDepCode) bool { return c.e.Value() != nil })
}

// checkGlobalCells panics where a constant binding's cell is not what o's
// table has, in a build with the quickjs_verify tag.
func (r *Runtime) checkGlobalCells(o Object) {
	g := r.globalCellsOf(o)
	if g == nil {
		return
	}
	for key, c := range g.cells {
		if c.varies() || !c.valid || !c.recorded.on() && (verifyShapes || c.same == 0) {
			continue
		}
		if i := r.objFindOwn(o, key); i < 0 || bitsOf(r.objVals(o)[i]) != c.same || !c.value.IsUndefined() && !r.objVals(o)[i].sameBits(c.value) {
			panic("a constant global's value has changed: " + g.r.atoms.name(key))
		} else if k := r.objShape(o).keys[i]; k.flags&(propWritable|propTaken) == propWritable {
			panic("a constant global's binding does not say that code took it: " + g.r.atoms.name(key))
		}
	}
}

// randomCell is Math.random's cache's validity (mathRandom's cell), a cell
// of the kind a constant global's is, which the code that draws numbers
// from the cache itself depends on (ssa.Intrinsic's Valid, Func's Bindings).
type randomCell = globalCell

// jitRandomSourced has the validity of m, Math.random's cache, follow its
// source: a host's ends it, invalidating the code that draws from the cache
// itself. The host's Go must not run script, but is not trusted to keep to
// that (hostRandom), and native code's refill (ssa.GoRandom) would run it
// where the code reads nothing again; without one, code compiled from then
// on draws from the cache again.
func jitRandomSourced(m *mathRandom) {
	if m.source == nil {
		if !m.cell.valid {
			m.cell = globalCell{protoCell: protoCell{valid: true}, value: Undefined}
		}
		return
	}
	if m.cell.valid {
		m.cell.valid = false
		if d := m.cell.deps; d != nil {
			d.r.jitDepsBreak(d, "random source")
		}
	}
}
