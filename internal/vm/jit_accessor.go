//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"slices"
	"unsafe"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
	"github.com/go-quickjs/go-quickjs/internal/jit/ir"
	"github.com/go-quickjs/go-quickjs/internal/jit/ssa"
)

// jitAccessorCase is an accessor a read or a write found on the prototypes
// of an object of shape: at idx in the table of the last of up, the
// prototypes from the object's on, each of the shape in shapes then; and
// its function (jitAccessorFn). A site that reads and writes (o.x += 1)
// learns a getter's and a setter's, each of its own.
type jitAccessorCase struct {
	jitAccessorFn
	shape  *shape
	idx    int32
	up     []Object
	shapes []*shape
}

// jitAccessorCaseOf is the accessor a read of key from o, of shape sh, or
// a write, finds on o itself or on o's prototypes, up to jitAddDepth of
// them, each of a class with shapes that does not answer the key before
// it -- a getter for a read, a setter for a write -- or false. An own
// accessor has up and shapes nil; native code guards on the receiver's
// shape and checks the slot's accessor function (OpAccessorIs, or the
// call's checks).
// One on the prototypes is noted for the layout jitChainLayout gives,
// which may change o's.
func (r *Runtime) jitAccessorCaseOf(o Object, sh *shape, key Atom, write bool) (jitAccessorCase, bool) {
	return r.jitAccessorCaseUp(o, sh, key, write, true)
}

// jitOwnAccessorCaseOf is jitAccessorCaseOf's case of an accessor o has
// itself, or false: it walks no prototype and changes nothing.
func (r *Runtime) jitOwnAccessorCaseOf(o Object, sh *shape, key Atom, write bool) (jitAccessorCase, bool) {
	return r.jitAccessorCaseUp(o, sh, key, write, false)
}

// jitAccessorCaseUp is jitAccessorCaseOf's case, of o's prototypes too
// where up says so.
func (r *Runtime) jitAccessorCaseUp(o Object, sh *shape, key Atom, write, up bool) (jitAccessorCase, bool) {
	const kind = propAccessor | propPrivate | propDeleted | propUninit
	if key.IsIndex() || sh == nil || sh == noShape || sh.loose {
		return jitAccessorCase{}, false
	}
	h := r.head(o)
	if cls := headClass(h); !shapeClass(cls) || cls != ClassObject && r.objSynthesizes(o, key) {
		return jitAccessorCase{}, false
	}
	os := r.headShape(h)
	if i := os.find(int(r.refs.PropsLen(h)), key); i >= 0 {
		if i >= sh.n || sh.keys[i].key != key || sh.keys[i].flags&kind != propAccessor {
			return jitAccessorCase{}, false
		}
		getter, setter, ok := r.accessorOf(r.headVal(h, i))
		if !ok {
			return jitAccessorCase{}, false
		}
		fn := getter
		if write {
			fn = setter
		}
		if fn == 0 {
			return jitAccessorCase{}, false
		}
		return jitAccessorCase{jitAccessorFn: jitAccessorFn{fn: fn, set: write}, shape: remember(sh), idx: i}, true
	}
	if !up {
		return jitAccessorCase{}, false
	}
	// The holder found first, the prototypes only kept for one that has
	// the accessor: a read of a property nothing has -- React's
	// children.$$typeof of an array, at every call Go made of it -- had
	// made the two slices each time.
	first := r.headProto(h, os)
	if sh != os && (sh.unique || sh.recordDead || sh.proto != first || sh.find(int(sh.n), key) >= 0) {
		// A setter gave o another prototype, or took from it a property of
		// its own by key: an object of sh has the prototypes o had, or
		// answers key itself, and what o's find says nothing of it.
		return jitAccessorCase{}, false
	}
	depth, at := 0, int32(-1)
	var fn Object
	for p := first; at < 0; {
		if p == 0 || depth == jitAddDepth {
			return jitAccessorCase{}, false
		}
		ph := r.head(p)
		psh := r.ensureProtoShape(p)
		if cls := headClass(ph); psh == nil || psh.loose || !shapeClass(cls) || cls != ClassObject && r.objSynthesizes(p, key) {
			return jitAccessorCase{}, false
		}
		depth++
		if at = psh.find(int(r.refs.PropsLen(ph)), key); at < 0 {
			p = r.headProto(ph, psh)
			continue
		}
		if psh.keys[at].flags&kind != propAccessor {
			return jitAccessorCase{}, false
		}
		getter, setter, ok := r.accessorOf(r.headVal(ph, at))
		if !ok {
			return jitAccessorCase{}, false
		}
		if fn = getter; write {
			fn = setter
		}
	}
	if fn == 0 {
		return jitAccessorCase{}, false
	}
	sh, ok := r.jitChainLayout(o, sh)
	if !ok {
		return jitAccessorCase{}, false
	}
	a := jitAccessorCase{jitAccessorFn: jitAccessorFn{fn: fn, set: write}, shape: sh, idx: at, up: make([]Object, depth), shapes: make([]*shape, depth)}
	remember(sh)
	for i, p := 0, first; i < depth; i++ {
		ph := r.head(p)
		psh := r.headShape(ph)
		a.up[i], a.shapes[i] = p, remember(psh)
		p = r.headProto(ph, psh)
	}
	return a, true
}

// jitChainLayout is the layout a case of o and its prototypes -- an
// accessor of theirs (jitAccessorCaseOf), a property read past the
// prototypes a cache holds (jitDeepReadOf), an addition along them
// (jitDeepAddOf) -- is noted for, sh being the layout o had at the
// operation; or false, where none may be. The code compiled for the case
// guards on the receiver's layout alone, which must say the prototype the
// walk began at.
//
// The layout of an object that keeps its prototype in its table
// (objPolyProto, polyLayout) says none and is every such object's,
// whatever their prototypes (polyproto.go): a case of it with the
// prototypes found from o passes the guard for another such object, whose
// prototypes are others. So where sh is o's layout, o is given a layout
// of its own, which holds its prototype (depoly), and the case is noted
// for that. Where sh is an earlier one -- an addition's, from the layout
// before it, a write's, from before a setter -- nothing is noted and o is
// left as it is, which no case would then be noted for. A layout of such
// an object that o no longer has gives none either.
//
// A loose layout of o's own changes in place, a key o is given or loses
// after the case is noted included, and proves nothing: o is given one that
// does not (keptShape), a typed array too, once, and the case is noted for
// that one. A loose template its objects share stays as it is (typed arrays
// of no properties have one), each of them leaving it as it changes.
//
// It changes o, and runs only where the runtime's goroutine learns -- at
// an exit, at a call of Go from native code, as the interpreter fills a
// cache -- never as a compile's feedback is asked or a snapshot derived:
// the feedback reads the cases it noted.
func (r *Runtime) jitChainLayout(o Object, sh *shape) (*shape, bool) {
	if r.objFlags(o)&objPolyProto != 0 {
		if sh != r.objShape(o) {
			return nil, false
		}
		r.depoly(o)
		return r.objShape(o), true
	}
	if sh != nil && sh.loose && sh.unique {
		if sh != r.objShape(o) || r.shapes.building {
			return nil, false
		}
		return keptShape[struct{}](r, o), true
	}
	return sh, !polyLayout(sh)
}

// polyLayout reports whether sh is a layout of objects that keep their
// prototype in their table (newPolyObject, polySetProto): shared, of no
// prototype, its first key the slot. A layout depoly gives keeps the slot's
// key, but is an object's own and holds the prototype.
func polyLayout(sh *shape) bool {
	return sh != nil && sh != noShape && !sh.unique && sh.proto == 0 && sh.n > 0 && sh.keys[0].key == atomProtoSlot
}

// jitVerifyChainLayouts, in the verifier's build, panics where site, a
// compile's property or accessor site, takes a prototype chain on a
// receiver's layout that does not say its prototype (polyLayout): a case
// noted past jitChainLayout, which native code would take for every
// object of the layout, whatever its prototype. A read off a primitive's
// prototypes, whose first link is the primitive's kind and not a layout,
// is jitVerifyPrimitiveChain's.
func jitVerifyChainLayouts(site *ssa.PropertySite) {
	if !verifyShapes {
		return
	}
	check := func(s uintptr, h ssa.Holder, what string) {
		if s != 0 && h.Object != 0 && polyLayout(*(**shape)(unsafe.Pointer(&s))) {
			panic("jit: " + what + " takes a prototype chain on a layout that does not say the prototype")
		}
	}
	check(site.Shape, site.Holders[0], "a property site")
	for i := range site.Cases {
		check(site.Cases[i].Shape, site.Cases[i].Holders[0], "a property site's case")
	}
	if a := site.Add; a != nil {
		check(a.From, a.Protos[0], "an addition")
	}
	for _, a := range site.Adds {
		check(a.From, a.Protos[0], "an addition")
	}
}

// jitVerifyPrimitiveChain, in the verifier's build, panics where site, a
// read off the prototypes of a primitive's kind (primitiveSiteOf), names a
// holder whose shape is not the one it has, or does not say the prototype
// the chain goes on to (a layout that keeps it in the table, polyLayout,
// or another object), or a property shape other than its last holder's:
// native code checks the holders' shapes alone, the chain's first link
// fixed by the kind.
func (r *Runtime) jitVerifyPrimitiveChain(site *ssa.PropertySite) {
	if !verifyShapes {
		return
	}
	n := 0
	for n < len(site.Holders) && site.Holders[n].Object != 0 {
		n++
	}
	all := append(site.Holders[:n:n], site.More...)
	shp := func(p uintptr) *shape { return *(**shape)(unsafe.Pointer(&p)) }
	for j, h := range all {
		sh := shp(h.Shape)
		switch {
		case sh != r.objShape(Object(h.Object)):
			panic("jit: a primitive's chain names a holder by a shape it has not")
		case polyLayout(sh):
			panic("jit: a primitive's chain takes a holder on a layout that does not say its prototype")
		case j+1 < len(all) && sh.proto != Object(all[j+1].Object):
			panic("jit: a primitive's chain goes on past a holder to an object its shape does not name")
		}
	}
	if len(all) > 0 && site.Shape != all[len(all)-1].Shape {
		panic("jit: a primitive's read names a shape other than its holder's")
	}
}

// jitAddAccessorCase adds a to a site's accessors -- a getter's among the
// getters', a setter's among the setters' -- up to jitPropertyCases shapes
// of each, and a's function, which a shape the site has may have another
// of, to the site's functions (jitAccessorFns), and reports whether it
// changed the site. A function that is another closure of one the site has
// for a's shape, alive or not, has the site call that one by its code from
// then on (jitAccessorFn). More shapes than the cases hold make the site
// megamorphic, read and written by Go from native code rather than
// compiled again for each.
func (r *Runtime) jitAddAccessorCase(p *jitPolySite, a jitAccessorCase) bool {
	if p.mega {
		return false
	}
	n, at := 0, -1
	for i := range p.accessors {
		if k := &p.accessors[i]; k.set != a.set {
			continue
		} else if k.shape == a.shape {
			at = i
			break
		}
		n++
	}
	if at >= 0 {
		// A list a snapshot may read is made anew, not written in.
		if k := &p.accessors[at]; k.fn == a.fn {
			return false
		} else if !k.byCode && k.sameCode(r, &a.jitAccessorFn) {
			p.accessors = slices.Clone(p.accessors)
			p.accessors[at].calledByCode()
			return true
		}
		for i := range p.accessorFns {
			if k := &p.accessorFns[i]; k.set == a.set && k.fn != a.fn && !k.byCode && k.sameCode(r, &a.jitAccessorFn) {
				p.accessorFns = slices.Clone(p.accessorFns)
				p.accessorFns[i].calledByCode()
				return true
			}
		}
		if r.jitAccessorKnown(p, a.fn, a.set) {
			return false
		}
		p.accessorFns = append(p.accessorFns, r.jitAccessorLearned(a.jitAccessorFn))
		return true
	}
	if n >= jitPropertyCases {
		p.mega = true
		return true
	}
	a.jitAccessorFn = r.jitAccessorLearned(a.jitAccessorFn)
	p.accessors = append(p.accessors, a)
	return true
}

// jitAccessorFn is a function an accessor's site calls (jitAccessorFns):
// fn, a getter, or, set, a setter -- or, byCode, any closure of its code,
// environment and realm (jitRegSameClosureCode), of which the site has met
// more than one: each object an object literal makes has a getter of its
// own.
//
// What a site has learned (jitPolySite) names fn as weakly as its shapes,
// and holds the function's code by a template (tmpl), as a call's learning
// does (jitInline's). One whose fn has died is compiled for by its code
// (settled): let go of, the next object's getter was learned by its object,
// as the site's first, and the code compiled for that one failed at the
// object after it; at the eighth such failure (jitSiteDeopts) the site's
// every read was a call of Go for good, in a loop that makes the objects it
// reads after eight collections. tmpl is nil in a cache's
// (propSeen's accessors), of a function no closure runs, of another realm's
// (jitAccessorLearned), and of a typed function's twin (jitTemplateOf): those
// go with their object.
type jitAccessorFn struct {
	_      [0]func()
	fn     Object
	set    bool
	byCode bool
	tmpl   *jitTemplate
}

// jitAccessorLearned is f, a function an accessor's site met, as the site
// learns it: with its template, unless it is another realm's. Such a one Go
// calls (jitAccessorClosure), and a template of it would keep that realm,
// though the host dropped it, for as long as the function with the site lives.
func (r *Runtime) jitAccessorLearned(f jitAccessorFn) jitAccessorFn {
	if fd := r.objFn(f.fn); fd != nil && fd.closure != nil && fd.closure.realm == r.Realm {
		f.tmpl = jitTemplateOf(fd.closure)
	}
	return f
}

// calledByCode has f, a site's learned function, called by its code, which
// needs none of its objects: one with a template (jitAccessorLearned).
func (f *jitAccessorFn) calledByCode() {
	if f.byCode = true; f.tmpl != nil {
		f.fn = 0
	}
}

// settled is f as a compile is given it: by its code where its object died.
func (f jitAccessorFn) settled() jitAccessorFn {
	f.byCode = f.byCode || f.fn == 0
	return f
}

// closure is a closure of f's function: its object's, or its template's
// where it has none; nil of a function no closure runs.
func (f *jitAccessorFn) closure(r *Runtime) *closure {
	if f.fn != 0 {
		if fd := r.objFn(f.fn); fd != nil {
			return fd.closure
		}
		return nil
	}
	return (*closure)(f.tmpl)
}

// sameCode reports whether f and g are functions of closures of the same
// code, environment and realm.
func (f *jitAccessorFn) sameCode(r *Runtime, g *jitAccessorFn) bool {
	x, y := f.closure(r), g.closure(r)
	return x != nil && y != nil && jitRegSameClosureCode(x, y)
}

// is reports whether the site's call of f calls o.
func (f *jitAccessorFn) is(r *Runtime, o Object) bool {
	return f.fn != 0 && f.fn == o || f.byCode && f.sameCode(r, &jitAccessorFn{fn: o})
}

// jitAccessorFns is fns with g, a getter or a setter a site has met, among
// them: by its code where one of them is another closure of it, as a call
// learns a callee made anew (jitRegSameTemplate) -- an object literal's
// getter, of which each object the literal makes has a closure of its own.
// Past jitCallTargets it is left out: the site calls any function through
// its link then (ssa.CallSite's Generic).
func (r *Runtime) jitAccessorFns(fns []jitAccessorFn, g jitAccessorFn) []jitAccessorFn {
	g = g.settled()
	for i := range fns {
		f := &fns[i]
		if f.fn != 0 && f.fn == g.fn {
			f.byCode = f.byCode || g.byCode
			return fns
		}
		if f.sameCode(r, &g) {
			f.byCode = true
			return fns
		}
	}
	if len(fns) == jitCallTargets {
		return fns
	}
	return append(fns, g)
}

// siteFns are the functions the accessors p has met call, getters or, set,
// setters, added to fns (jitAccessorFns).
func (p *jitPolySite) siteFns(r *Runtime, fns []jitAccessorFn, set bool) []jitAccessorFn {
	for i := range p.accessors {
		if k := &p.accessors[i]; k.set == set && r.jitAccessorLive(k, set) {
			fns = r.jitAccessorFns(fns, k.jitAccessorFn)
		}
	}
	for _, f := range p.accessorFns {
		if f.set == set {
			fns = r.jitAccessorFns(fns, f)
		}
	}
	return fns
}

// jitAccessorKnown reports whether the code compiled for what p has met
// calls o, a getter or, set, a setter: one of the functions it met, by its
// object or its code, or, past those it checks, any.
func (r *Runtime) jitAccessorKnown(p *jitPolySite, o Object, set bool) bool {
	fns := p.siteFns(r, nil, set)
	return len(fns) == jitCallTargets || slices.ContainsFunc(fns, func(f jitAccessorFn) bool { return f.is(r, o) })
}

// jitCacheAccessor is the accessor case a property cache's entry holds --
// a getter's, or, write, a setter's (cachedGet, cachedSetter) -- found on a
// prototype, or a getter the receiver has itself, which the site noted as
// it filled the entry (jitNoteOwnAccessor): the entry names no object to read
// the getter from. Or false.
func (r *Runtime) jitCacheAccessor(c *propCache, write bool) (jitAccessorCase, bool) {
	if !c.getter || c.shape == nil || c.shape == noShape || c.idx < 0 || write != (c.next == setterNext) || !write && c.next != nil {
		return jitAccessorCase{}, false
	}
	if c.p1 == 0 {
		if s := c.seenOf(); s != nil {
			for _, a := range s.accessors {
				if a.shape == c.shape && a.idx == c.idx && a.set == write {
					return a, true
				}
			}
		}
		return jitAccessorCase{}, false
	}
	fn := r.jitCacheAccessorUp(c, write)
	if fn == 0 {
		return jitAccessorCase{}, false
	}
	a := jitAccessorCase{jitAccessorFn: jitAccessorFn{fn: fn, set: write}, shape: c.shape, idx: c.idx, up: []Object{c.p1}, shapes: []*shape{c.s1}}
	if c.p2 != 0 {
		a.up, a.shapes = append(a.up, c.p2), append(a.shapes, c.s2)
	}
	return a, true
}

// jitCacheAccessorUp is the function of jitCacheAccessor's case, a getter
// or, write, a setter, where the entry c names a prototype that holds it;
// or 0. It makes no case: asked after every read of the site Go makes.
func (r *Runtime) jitCacheAccessorUp(c *propCache, write bool) Object {
	if !c.getter || c.p1 == 0 || c.shape == nil || c.shape == noShape || c.idx < 0 || write != (c.next == setterNext) || !write && c.next != nil {
		return 0
	}
	holder := c.p1
	if c.p2 != 0 {
		holder = c.p2
	}
	if int(c.idx) >= int(r.objValn(holder)) {
		return 0
	}
	getter, setter, ok := r.accessorOf(r.objVals(holder)[c.idx])
	switch {
	case !ok:
		return 0
	case write:
		return setter
	}
	return getter
}

// jitNoteOwnAccessor notes, for a read's site whose cache c has just
// remembered the getter o has itself at idx of its table, that getter by
// o's shape (propSeen's accessors), up to jitPropertyCases of them: the
// entry names no object, and code compiled for the site then calls the
// getter natively from its first compile (jitCacheAccessor), where it had
// read the property through Go until it learned the getter at that call.
// For a write's site, a private member's, the setter.
func (r *Runtime) jitNoteOwnAccessor(c *propCache, o Object, idx int32, write bool) {
	if int(idx) >= int(r.objValn(o)) {
		return
	}
	fn, setter, ok := r.accessorOf(r.objVals(o)[idx])
	if write {
		fn = setter
	}
	if !ok || fn == 0 {
		return
	}
	s := c.seenOf()
	if s == nil {
		s = &propSeen{}
		c.setSeen(s)
	}
	r.cacheListed(c)
	osh := r.objShape(o)
	for i := range s.accessors {
		if a := &s.accessors[i]; a.shape == osh && a.idx == idx && a.set == write {
			if a.fn == fn {
				return
			}
			// A snapshot shares s.accessors with the runtime, so replacing an
			// accessor function must copy into a new backing array.
			cloned := make([]jitAccessorCase, len(s.accessors))
			copy(cloned, s.accessors)
			cloned[i].fn = fn
			s.accessors = cloned
			return
		}
	}
	if len(s.accessors) >= jitPropertyCases {
		return
	}
	s.accessors = append(s.accessors, jitAccessorCase{jitAccessorFn: jitAccessorFn{fn: fn, set: write}, shape: remember(osh), idx: idx})
}

// jitAccessorLive reports whether a case still holds as it was found: each
// prototype of its shape, and its accessor's function the one it found, or
// another closure of its code where the site calls it so (or, for an own
// accessor with no prototypes, that the shape's slot is still an accessor;
// OpAccessorIs checks the function identity at run time; a private member's
// slot is one only a private member's site meets).
func (r *Runtime) jitAccessorLive(a *jitAccessorCase, write bool) bool {
	if len(a.up) == 0 {
		return a.shape != nil && a.shape != noShape && !a.shape.loose &&
			a.idx >= 0 && int(a.idx) < int(a.shape.n) &&
			a.shape.keys[a.idx].flags&(propAccessor|propDeleted|propUninit) == propAccessor &&
			(a.fn != 0 || a.tmpl != nil)
	}
	if a.shape == nil {
		return false
	}
	for i, p := range a.up {
		// One that lost a prototype is no case, as of a deep read
		// (deepCase).
		if p == 0 || r.objShape(p) == nil || r.objShape(p) != a.shapes[i] {
			return false
		}
	}
	holder := a.up[len(a.up)-1]
	if int(a.idx) >= int(r.objValn(holder)) {
		return false
	}
	getter, setter, ok := r.accessorOf(r.objVals(holder)[a.idx])
	if !ok {
		return false
	}
	fn := getter
	if write {
		fn = setter
	}
	if f := a.settled(); fn != 0 && f.is(r, fn) {
		return true
	}
	return false
}

// accessorOf is Accessor's site, of either form's code: the accessor the
// property site at pc, its cache c, of key, a read or a write, calls, by
// its cases, and its functions (jitAccessorFns): the one it has met, or
// several.
func (fb *jitFeedback) accessorOf(pc int, c *propCache, key Atom, write bool) (ssa.AccessorSite, []jitAccessorFn, bool) {
	var p *jitPolySite
	if fb.e != nil && (fb.root == nil || fb.e.reg) {
		p = jitPolyAt(fb.e.poly, pc)
		if p != nil && p.mega {
			return ssa.AccessorSite{}, nil, false
		}
	}
	if _, ok := fb.r.jitCacheAccessor(c, write); !ok && p != nil && (len(p.cases) != 0 || len(p.reads) != 0 || len(p.adds) != 0) {
		// Data the code met at its exits: a read or a write of data first,
		// whose accessors' receivers leave for Go, as before.
		return ssa.AccessorSite{}, nil, false
	}
	cases, fns := fb.r.jitAccessorsAt(c, p, write)
	a, ok := fb.accessorSiteOf(cases, fns, key, write)
	return a, fns, ok
}

// jitAccessorsAt is what a read or a write whose cache is c and whose
// learned site is p (nil for none) has met of accessors: the live cases it
// is compiled for, a shape each, jitPropertyCases at most, and the
// functions they call (jitAccessorFns).
func (r *Runtime) jitAccessorsAt(c *propCache, p *jitPolySite, write bool) ([]jitAccessorCase, []jitAccessorFn) {
	var cases []jitAccessorCase
	var fns []jitAccessorFn
	add := func(a jitAccessorCase) {
		if a.set != write || !r.jitAccessorLive(&a, write) {
			return
		}
		fns = r.jitAccessorFns(fns, a.jitAccessorFn)
		cases = r.jitAccessorCaseTaken(cases, a)
	}
	if a, ok := r.jitCacheAccessor(c, write); ok {
		add(a)
	}
	if seen := c.seenOf(); seen != nil {
		for i := range seen.entries[:seen.n] {
			if a, ok := r.jitCacheAccessor(&seen.entries[i], write); ok {
				add(a)
			}
		}
		for _, a := range seen.accessors {
			add(a)
		}
	}
	if p != nil {
		for _, a := range p.accessors {
			add(a)
		}
		fns = p.siteFns(r, fns, write)
	}
	return cases, fns
}

// jitPrivateAccessorCases are the accessors a private member's site, its
// cache c, a read's or a write's, met (notePrivateAccessor), that code is
// compiled for, and their key: those of the key it met last. An object
// with another evaluation's member, whose key is another, is Go's.
func (r *Runtime) jitPrivateAccessorCases(c *propCache, write bool) (cases []jitAccessorCase, atom Atom) {
	add := func(a jitAccessorCase) {
		if int(a.idx) >= int(a.shape.n) {
			return
		}
		k := a.shape.keys[a.idx].key
		if len(cases) == 0 {
			atom = k
		}
		if k == atom && a.set == write && r.jitAccessorLive(&a, write) && (len(cases) == 0 || a.fn == cases[0].fn) {
			cases = r.jitAccessorCaseTaken(cases, a)
		}
	}
	if a, ok := r.jitCacheAccessor(c, write); ok {
		add(a)
	}
	if seen := c.seenOf(); seen != nil {
		for _, a := range seen.accessors {
			add(a)
		}
	}
	return cases, atom
}

// privateAccessorAt is the private member's site the program's instruction
// pc reads or writes (get_private, set_private): its register pc and
// whether it is a write.
func (c *jitPropCode) privateAccessorAt(pc int) (rpc int, write, ok bool) {
	w, op, ok := c.at(pc)
	if !ok || !c.cl || !c.p.Code[pc].Private {
		return 0, false, false
	}
	rpc = int(c.p.Origin[pc])
	switch {
	case rpc >= len(c.rc.Aux):
	case w.Op() == bytecode.RGetPrivate && (op == ir.PropertyRead || op == ir.ReferenceRead):
		return rpc, false, true
	case w.Op() == bytecode.RSetPrivate && op == ir.PropertyWrite:
		return rpc, true, true
	}
	return 0, false, false
}

// privateAccessorAt is Accessor's answer for the private member's read or
// write at register pc rpc, whose site met an accessor
// (jitPrivateAccessorCases): called by the code behind a check of the key
// the instruction's register holds (ssa.PropertySite's Private). Where
// neither inlined nor called natively there is none: the operation is
// Go's, whole.
func (f *jitRegFeedback) privateAccessorAt(rpc int, write bool) (ssa.AccessorSite, bool) {
	cl, site := f.fb.cl, int(f.rc.Aux[rpc]>>16)
	if cl == nil || site == 0 || site >= len(cl.ic) || !cl.ic[site].getter {
		return ssa.AccessorSite{}, false
	}
	cases, atom := f.fb.r.jitPrivateAccessorCases(&cl.ic[site], write)
	if len(cases) == 0 {
		return ssa.AccessorSite{}, false
	}
	sym := f.fb.r.atoms.symbol(atom)
	if sym == 0 {
		return ssa.AccessorSite{}, false
	}
	// One member's function: a key is one evaluation's.
	fns := f.fb.r.jitAccessorFns(nil, cases[0].jitAccessorFn)
	a, ok := f.fb.accessorSiteOf(cases, fns, atom, write)
	a.Property.Private = uintptr(sym)
	a, ok = f.accessorCalled(a, fns, ok, write)
	if !ok || a.Inline == nil && a.Call == nil {
		return ssa.AccessorSite{}, false
	}
	return a, true
}

// jitAccessorCaseTaken is cases with a, a live case, among them where a
// site compiled for cases has none of a's shape, while they hold fewer than
// jitPropertyCases.
func (r *Runtime) jitAccessorCaseTaken(cases []jitAccessorCase, a jitAccessorCase) []jitAccessorCase {
	if len(cases) < jitPropertyCases && !slices.ContainsFunc(cases, func(k jitAccessorCase) bool { return k.shape == a.shape }) {
		cases = append(cases, a)
	}
	return cases
}

// accessorSiteOf is the accessor site of a read or a write of key compiled
// for cases, which call fns (accessorOf); none where there is no case.
func (fb *jitFeedback) accessorSiteOf(cases []jitAccessorCase, fns []jitAccessorFn, key Atom, write bool) (ssa.AccessorSite, bool) {
	if len(cases) == 0 || len(fns) == 0 {
		return ssa.AccessorSite{}, false
	}
	k := fb.keep()
	holders := func(a *jitAccessorCase) ([2]ssa.Holder, []ssa.Holder) {
		var hs [2]ssa.Holder
		var more []ssa.Holder
		k.shapes = append(k.shapes, remember(a.shape))
		for i, p := range a.up {
			h := ssa.Holder{Object: uintptr(p), Shape: uintptr(unsafe.Pointer(a.shapes[i]))}
			k.shapes, k.holders = append(k.shapes, remember(a.shapes[i])), append(k.holders, p)
			if i < len(hs) {
				hs[i] = h
			} else {
				more = append(more, h)
			}
		}
		return hs, more
	}
	site := ssa.PropertySite{Key: uint32(key), Shape: uintptr(unsafe.Pointer(cases[0].shape)), Index: cases[0].idx}
	site.Holders, site.More = holders(&cases[0])
	for i := range cases[1:] {
		a := &cases[1+i]
		pc := ssa.PropertyCase{Shape: uintptr(unsafe.Pointer(a.shape)), Index: a.idx}
		pc.Holders, pc.More = holders(a)
		site.Cases = append(site.Cases, pc)
	}
	if !jitAccessorSpread(fns) {
		k.holders = append(k.holders, fns[0].fn)
	}
	jitVerifyChainLayouts(&site)
	a := ssa.AccessorSite{Property: site, Function: uintptr(fns[0].fn), Setter: write}
	if !write && !jitAccessorSpread(fns) && fb.r.jitGetterLeaf(fns[0].fn) {
		a.Leaf = true
		_, a.LeafWrites = fb.LeafKind(a.Function)
	}
	return a, true
}

// jitGetterLeaf reports whether o, a getter, is a leaf native code calls
// without a frame (jitLeafOp), one no memory meter refuses.
func (r *Runtime) jitGetterLeaf(o Object) bool {
	fd := r.objFn(o)
	return fd != nil && fd.native != nil && !fd.bound && (fd.realm == nil || fd.realm == r.Realm) && fd.elemOp < elemNativeFirst && jitLeafOp(fd.elemOp)
}

// jitAccessorSpread reports whether a site that has met fns calls the
// function its accessor has at run time (ssa.AccessorSite's Calls), rather
// than the one function it has met.
func jitAccessorSpread(fns []jitAccessorFn) bool {
	return len(fns) > 1 || len(fns) == 1 && fns[0].byCode
}

// jitAccessorClosure is the closure native code may call or inline f, a
// getter or a setter, as: of the realm's, and called with the receiver as
// its this; nil where Go calls it.
func (r *Runtime) jitAccessorClosure(f *jitAccessorFn) *closure {
	if f.fn != 0 {
		if fd := r.objFn(f.fn); fd == nil || fd.native != nil || fd.bound {
			return nil
		}
	}
	cl := f.closure(r)
	if cl == nil || cl.realm != r.Realm {
		return nil
	}
	if cl.fn.Kind == bytecode.KindArrow && cl.fn.UsesThis || isGeneratorTemplate(cl.fn) || isClassConstructorKind(cl.fn.Kind) {
		// An arrow that reads its this reads the one it captured, not the
		// receiver the call gives it; a generator's call makes its object.
		// An arrow that reads no this -- nor super, nor a direct eval, in
		// itself or an arrow in it (the compiler's usesThis) -- is any
		// getter's call: an export's () => (name) is one. Frames Go makes
		// of its level give it the this it captured (jitRegPushLevel).
		return nil
	}
	return cl
}

// jitCacheMegamorphic reports whether the site whose cache is c has met
// more shapes than a polymorphic site is compiled for, as V8's inline
// caches go megamorphic at their fifth map: the cache's entry and its
// others (maxPolyEntries) hold four, and each fill past them was a shape
// they did not hold. The interpreter's cache fills on, to maxCacheFills,
// before it gives up itself; native code made for such a site reads the
// receiver's own table and the megamorphic cache from its first compile,
// rather than leave at each shape past its cases, compiled again for each.
// A site that has read functions' own names is so too (siteOwnNames): the
// function has them, whatever its layout, and no case holds one.
func jitCacheMegamorphic(c *propCache) bool {
	return int(c.fills) > 1+maxPolyEntries || c.instanceProto == siteOwnNames
}

// megamorphicOf is megamorphic's, of either form's code: the site whose
// learned site is p (nil for none), its cache c (nil for none), a write's
// or a read's, of a feedback as x has it.
func megamorphicOf(x *jitPropCtx, p *jitPolySite, c *propCache, write bool, site ssa.PropertySite) bool {
	if len(site.Cases)+len(site.Adds) >= jitPropertyCases {
		return true
	}
	if c != nil && jitCacheMegamorphic(c) {
		// An inlined callee's write whose cache gave up for additions
		// along chains deeper than it holds, which it noted, is compiled
		// for them (jitSeenSite) -- an initializer a class and its subclasses
		// share -- and is megamorphic all the same, as the callee's own
		// code is: another receiver is Go's from native code, as the
		// root's write's miss is (ssa's OpPropWrite). Typescript's ASTSpan,
		// whose subclasses' constructors call it through _super.call(this),
		// is constructed itself too, new ASTSpan(), inlined: its own
		// objects, of none of the subclasses' shapes, had left native code
		// at each.
		return true
	}
	if c != nil {
		if write && (c.shape == nil || c.shape == noShape) && c.fills != 0 && len(site.Cases)+len(site.Adds) == 0 {
			// A write its cache counted and remembered nothing of: an
			// addition to an object that keeps its prototype in its table,
			// whose layout says none (fillStoreCache refuses it), as
			// Object.create of a prototype made for it makes one. It is
			// not unfed, which would deoptimize at it each time the code
			// ran -- prop_in's three such writes before its loop left the
			// code each run, and its loop ran on from the interpreter --
			// but megamorphic: Go makes what the receiver's table and the
			// megamorphic cache do not, from native code, as main's code
			// did for the fresh prototypes' layouts such writes then met.
			return true
		}
		if c.getter && c.p1 == 0 && c.cell == nil && c.shape != nil && c.shape != noShape && c.shape != dictShape {
			// An accessor the receiver has itself -- an ES module's
			// namespace getter or an object literal's get x() / set x(v):
			// until the site has learned a single own accessor function
			// (p.accessors, !p.mega), treat it as megamorphic so Go makes
			// the first read/write and learns the function without an
			// unguarded deopt; once learned, AccessorSite compiles it with
			// OpAccessorIs, or, once another function appears, a call of
			// the one its accessor has (AccessorSite's Calls).
			if !(x.learned && (!x.callee || x.reg) && p != nil && len(p.accessors) != 0 && !p.mega) {
				return true
			}
		}
		if c.shape == dictShape || c.cell != nil && !(write && site.Add != nil) {
			// A cache of dictionary objects (dictShape), or of a chain's
			// cell (protoCell) -- a property up a long chain, or one
			// nothing has: native code reads the receiver's own table and
			// the megamorphic cache, whose entries name a chain's holder,
			// or that the chain has none (abi.MegaChain, MegaAbsent).
			//
			// Not a write's of one addition past a long chain
			// (fillChainStore), which the site has (Add): one layout, as
			// an addition past two prototypes is, compiled for it alone,
			// the chain's cell the code's dependency (jitChainCells).
			return true
		}
	}
	if x.callee && !x.reg {
		// An inlined callee's whose feedback holds no register entry:
		// nothing its own code learned. A register callee's holds what
		// its code learned (regLearned), which a deoptimization of the
		// code inlining it learns in too.
		return false
	}
	return x.learned && p != nil && p.mega
}

// dataSeen reports whether the property site at pc, its cache c, has met
// data: its cache holds a data property's entry now, or the code met data
// at its exits (jitPolySeenOp, jitPolyWriteSeenOp).
func (fb *jitFeedback) dataSeen(pc int, c *propCache) bool {
	if c.shape != nil && c.shape != noShape && !c.getter && c.idx >= 0 {
		return true
	}
	if fb.e != nil && (fb.root == nil || fb.e.reg) {
		if p := jitPolyAt(fb.e.poly, pc); p != nil && (len(p.cases) != 0 || len(p.reads) != 0 || len(p.adds) != 0) {
			return true
		}
	}
	return false
}

// jitB2i is 1 for true, 0 for false.
func jitB2i(b bool) int {
	if b {
		return 1
	}
	return 0
}
