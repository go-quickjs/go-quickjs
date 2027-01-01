//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"slices"
	"unsafe"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
	"github.com/go-quickjs/go-quickjs/internal/jit"
	"github.com/go-quickjs/go-quickjs/internal/jit/abi"
	weak "github.com/go-quickjs/go-quickjs/internal/weakref"
)

// Dependencies: what compiled code assumed in place of checking it.
//
// Code compiled with a check left out -- a prototype's layout, a
// protector's condition -- depends on what the check would have found
// staying so, as V8's optimized code depends on stable maps and protector
// cells (CompilationDependencies). The code is listed on what it depends
// on (jitDeps), as V8 lists it in the object's DependentCode, weakly: a
// dependency never keeps code, or what the code was compiled for, alive.
// The install commits the code's dependencies (jitDepsCommit): each must
// hold still, or the code is invalid at once, as V8's Commit refuses
// code a dependency of which broke while it was compiled. When one
// breaks (jitDepsBreak), each code listed on it is invalidated: its later
// calls go to the interpreter or to code compiled again (jitRegInvalidate),
// and every activation of it under way -- a level waiting for a native
// callee to return -- is sent to Go at the return (jitLazyFrames), as V8's
// Deoptimizer::DeoptimizeMarkedCode replaces a marked activation's return
// pc with its lazy deoptimization exit. So are the levels waiting for a
// callee the handlers run (linkIn's; jitIn's, jitInLeave). A level waiting
// on a call Go makes needs nothing: the call's return path finds its code
// invalid and leaves at the call, its instruction made whole (jitRegWhole
// and the calls').

// jitDeps is a thing compiled code may depend on: the code listed on it,
// and whether it has broken, which it then is for good -- what is depended
// on next is a new one (a chain's new validity cell, a protector's next).
type jitDeps struct {
	// r is the runtime of the code listed, whose JIT invalidates it: a
	// cell's invalidation (cellBroken) has none of its own at hand.
	r      *Runtime
	broken bool
	code   []jitDepCode
}

// jitDepCode is code listed on a dependency, weakly: its entry, and the
// template of the closure it was installed for, which jitRegInvalidate
// resets, and that closure's function. Not the closure: the code is every
// closure's of the template, and outlives the one -- a callback made at each
// call of the function around it -- whose call had it compiled. Listed by the
// closure, code whose closure had been collected was passed over by the
// break, and ran on for every closure made after.
type jitDepCode struct {
	e  weak.Pointer[jitRegEntry]
	cc weak.Pointer[closureCode]
	fn weak.Pointer[bytecode.Function]
}

// closure is a closure of the code's template, for what of it
// jitRegInvalidate reads; of an empty one where the template is gone, and
// with it every closure that could run the code from the start, but not an
// activation of it under way.
func (c jitDepCode) closure() *closure {
	cl := &closure{fn: c.fn.Value(), closureCode: c.cc.Value()}
	if cl.closureCode == nil {
		cl.closureCode = new(closureCode)
	}
	return cl
}

// add lists e, installed for cl, on d: the dead let go of first where the
// list is about to grow, as V8's DependentCode compacts.
func (d *jitDeps) add(e *jitRegEntry, cl *closure) {
	if len(d.code) == cap(d.code) {
		d.code = slices.DeleteFunc(d.code, func(c jitDepCode) bool { return c.e.Value() == nil })
	}
	d.code = append(d.code, jitDepCode{e: weak.Make(e), cc: weak.Make(cl.closureCode), fn: weak.Make(cl.fn)})
}

// jitDepsCommit lists e, installed for cl, on each of its dependencies
// (jitRegEntry's deps), and reports whether all of them hold still: one
// that broke while the code was compiled makes the code invalid at its
// install (jitRegCached), as V8's CompilationDependencies::Commit refuses
// the code. A test's dependency (jitTestConfig's deps) is the code's too.
// From here on the code holds the functions it calls (holdFns); one that
// died while it was compiled makes it invalid as well.
func (r *Runtime) jitDepsCommit(cl *closure, e *jitRegEntry) bool {
	if h := r.jitTest.deps; h != nil {
		if d := h(cl); d != nil {
			e.deps = append(e.deps, d)
		}
	}
	if b := r.jitTest.breaks; b != nil {
		b.depend(r, e)
	}
	ok := e.keep.holdFns(e.key)
	direct, loaded := e.code.InsideCases()
	r.jit.insideDirect += uint64(direct)
	r.jit.insideLoaded += uint64(loaded)
	for _, u := range e.code.Cells() {
		// A prototype chain's validity cell (jit.SSACode's Cells), which
		// the compile's feedback took (jitChainCells) and the code keeps.
		c := *(**protoCell)(unsafe.Pointer(&u))
		if !c.valid {
			ok = false
			continue
		}
		if c.deps == nil {
			c.deps = &jitDeps{r: r}
		}
		e.deps = append(e.deps, c.deps)
	}
	for _, p := range e.code.Bindings() {
		// A constant global binding (jit_globalcells.go).
		c := (*globalCell)(p)
		if !c.valid {
			ok = false
			continue
		}
		if c.deps == nil {
			c.deps = &jitDeps{r: r}
		}
		e.deps = append(e.deps, c.deps)
	}
	if e.code.NoElements() {
		// Its realm's no-elements protector, the realm its key names: the
		// one whose prototypes it was compiled with, on its Array.prototype's
		// layout while it holds.
		if re := e.key.realm.Value(); re == nil || r.objFlags(re.proto.array)&objElemsWatched == 0 {
			ok = false
		} else {
			e.deps = append(e.deps, &r.objShape(re.proto.array).side.elems.deps)
		}
	}
	for _, u := range e.code.Inside() {
		// A layout whose every object has its values in its allocation,
		// where the code takes them (shapeapart.go).
		s := *(**shape)(unsafe.Pointer(&u))
		if !s.valuesInside() {
			ok = false
			continue
		}
		d := r.insideOf(s)
		if !d.relied {
			d.relied = true
			r.jit.insideRelied++
		}
		e.deps = append(e.deps, &d.deps)
	}
	for _, d := range e.deps {
		if d.broken {
			ok = false
			continue
		}
		d.add(e, cl)
	}
	return ok
}

// holdFns has fb, the keep of code being installed for the function whose
// key is own, hold the functions of its links (fns), and reports whether
// each lives. The code compares a callee's register code with the address of
// that of the function it calls by its code (ssa.CallSite's ByCode), which
// the function holds (jitCodeWord), or a generator's function with the one
// it resumes (ssa.GenStep's Fn), and goes on into that one's link: were the
// function collected while the code may run, the address could be that of
// another's, made since, which the link's code is not. Nothing else holds it
// for the code: a link names it weakly, and what a compile learned of its
// callees is the learning function's, let go of when that goes unused
// (regForget). One collected between the compile's questions and the install
// has the code refused: the links' keys, made while the functions were asked
// about (regLinkOf), say so whatever is at the address now.
//
// The code's own function is left out, not forgotten: the frame that runs
// the code holds it, and held by its own code, a recursive function would
// outlive its closures for as long as the cache keeps the code. Nor are the
// environment and the realm held that such a comparison reads too
// (jitRegSameClosureCode), which would keep a dropped realm: code runs in
// the one realm it was compiled for (jitKey), and a function has one
// environment for good, that of the module, the script or the eval it was
// compiled in (prepareIn), so that the function held answers for it. What a
// function holds is code and constants, no object of any realm's.
func (fb *jitFeedback) holdFns(own jitKey) bool {
	if fb == nil || len(fb.links) == 0 {
		return true
	}
	fb.fns = make([]*bytecode.Function, 0, len(fb.links))
	for _, l := range fb.links {
		if l.key.Pointer == own.Pointer {
			continue
		}
		fn := l.key.Value()
		if fn == nil {
			return false
		}
		fb.fns = append(fb.fns, fn)
	}
	return true
}

// jitDepsBreak breaks d: every code listed on it invalidated, and its
// activations under way sent to Go at their native callees' returns.
func (r *Runtime) jitDepsBreak(d *jitDeps, why string) {
	if d == nil || d.broken {
		return
	}
	d.broken = true
	code := d.code
	d.code = nil
	s := r.jit
	if s == nil {
		return
	}
	for _, c := range code {
		e := c.e.Value()
		if e == nil {
			continue
		}
		s.depBreaks++
		if b := e.code.Broken(); b != nil {
			b[0] = 1
			if l := r.jitTest.brokenAsked; l != nil {
				*l = append(*l, b)
			}
		}
		if !e.invalid {
			r.jitRegInvalidate(c.closure(), e, why, jitTierSite{nil, -1, -1})
		}
		r.jitLazyFrames(e)
	}
}

// elemsWatch is a realm's no-elements protector: its Array.prototype, ap,
// and Object.prototype, op, hold no element, no sparse elements and no
// index in their tables, and ap's prototype is op, whose is none, for as
// long as they are watched (objElemsWatched) -- V8's
// NoElementsProtector. Code that pushes, appends, stores into a hole or
// answers the in operator of an index without checking them
// (jit.SSACode's NoElements) depends on it (deps). What gives either an
// element, an index or a new prototype breaks it first (elemsBroken),
// for good: the realm's code is compiled after it without the
// prototypes (jitArrayProtos), and its arrays' elements so added in Go.
type elemsWatch struct {
	r      *Runtime
	ap, op Object
	deps   jitDeps
}

// armElemsWatch watches the current realm's Array.prototype and
// Object.prototype, just built, if they hold no element and their chain is
// as the protector says: each on a layout of its own, whose side, which
// goes with the layout's new identities (passSide), finds the protector
// from either.
func (r *Runtime) armElemsWatch() {
	ap, op := r.proto.array, r.proto.object
	if ap == 0 || op == 0 {
		return
	}
	aps, ops := r.objShape(ap), r.objShape(op)
	if aps == nil || ops == nil || !aps.unique || !ops.unique ||
		r.objProto(ap) != op || r.objProto(op) != 0 || len(r.objElems(ap)) != 0 || len(r.objElems(op)) != 0 ||
		(r.objFlags(ap)|r.objFlags(op))&objHasSparseElements != 0 || !r.objNoIndexKeys(ap) || !r.objNoIndexKeys(op) {
		return
	}
	w := &elemsWatch{r: r, ap: ap, op: op, deps: jitDeps{r: r}}
	sideOf[struct{}](aps).elems = w
	sideOf[struct{}](ops).elems = w
	r.objAddFlags(ap, objElemsWatched)
	r.objAddFlags(op, objElemsWatched)
}

// elemsBroken breaks the no-elements protector of o, a watched prototype
// (objElemsWatched) about to be given an element, an index or a new
// prototype: neither prototype is watched after it, and the code that
// depends on it is invalidated, its activations under way sent to Go
// where they go on (jitDepsBreak).
//
//go:noinline
func (r *Runtime) elemsBroken(o Object) {
	w := r.objShape(o).side.elems
	r.objClearFlags(w.ap, objElemsWatched)
	r.objClearFlags(w.op, objElemsWatched)
	w.r.jitDepsBreak(&w.deps, "no elements")
}

// jitBreaksCode reports whether a change of o's layout or elements would
// break code listed on a dependency: o one of the prototypes the realm's
// no-elements protector watches, a global object, or one whose chain's
// cell, or the cell of a chain through it, has code (chainHasCode). A
// call of Go without a frame refuses such a change, which Go's call with a
// frame makes.
func (r *Runtime) jitBreaksCode(o Object) bool {
	if r.objFlags(o)&(objElemsWatched|objGlobalBindings) != 0 {
		return true
	}
	s := r.objShape(o)
	return s != nil && s.side != nil && s.side.info != nil && r.chainHasCode(o)
}

// jitWriteBreaks reports whether writing o's property key would break code
// listed on a dependency: an addition -- a change of o's layout, which
// invalidates the cell of the chain from o and of every chain through it
// (protoChanged), and gives a watched prototype an index (shapeAdded) --
// where it would (jitBreaksCode). A write of a property o has changes no
// layout, and breaks the code that took a global object's to be constant
// (globalCells).
func (r *Runtime) jitWriteBreaks(o Object, key Atom) bool {
	if r.objFindOwn(o, key) >= 0 {
		g := r.globalCellsOf(o)
		return g != nil && g.hasCode(key)
	}
	return r.jitBreaksCode(o)
}

// jitDeleteBreaks reports whether deleting the property key of o, whose
// layout has a protoInfo, would break code listed on a dependency: the
// chain's cell, or that of a chain through o, has code (chainHasCode), and key is
// a property o has, one a function's delete makes to delete it
// (materializeFunctionProp), or one its record of elements may hold.
// Deleting a name o has not changes nothing, however often it is asked, and
// no delete breaks the no-elements protector, which only an addition does:
// refused, either left the code each time, and the code was left to the
// interpreter for the exits.
func (r *Runtime) jitDeleteBreaks(o Object, key Atom) bool {
	switch {
	case r.objFindOwn(o, key) >= 0:
	case r.objClass(o) == ClassFunction && (key == atomPrototype || key == atomCaller || key == atomName || key == atomLength):
	case key.IsIndex() && r.objFlags(o)&objElemRecord != 0:
	default:
		return false
	}
	return r.chainHasCode(o)
}

// chainHasCode reports whether code is listed on the cell of the chain from
// o, whose layout has a protoInfo, or of a chain through it, which its
// invalidation breaks: a list of the objects below, not a recursion, as
// invalidate's is. An object o was the prototype of may be on o's list
// still, and is not below it.
func (r *Runtime) chainHasCode(o Object) bool {
	var buf [8]Object
	for below := append(buf[:0], o); len(below) != 0; {
		o, below = below[len(below)-1], below[:len(below)-1]
		info := infoOf[struct{}](r.objShape(o))
		if info == nil {
			continue
		}
		if d := info.cell.deps; d != nil && !d.broken && slices.ContainsFunc(d.code, func(c jitDepCode) bool { return c.e.Value() != nil }) {
			return true
		}
		for _, u := range info.users {
			if u != 0 && r.objProto(u) == o {
				below = append(below, u)
			}
		}
	}
	return false
}

// cellBroken breaks d, the code of a prototype chain's validity cell just
// invalidated (protoInfo's invalidate): the code took the chain as it was,
// comparing none of its layouts, and one of them changes.
//
//go:noinline
func cellBroken[_ any](d *jitDeps) {
	d.r.jitDepsBreak(d, "chain")
}

// insideDeps is, on a layout's side, the code that takes every object of it
// to have its values in its own allocation (shapeapart.go), and the layouts
// grown from it, one key each, that such code depends on or that lead to
// one it does: an object apart at a layout is apart at each it goes on to,
// so that marking a layout breaks what depends on any past it, found
// without a walk of the tree, whose transitions a sweep may hold weakly.
// The list is weak, so that no layout lives by it.
type insideDeps struct {
	deps   jitDeps
	relied bool
	grown  []weak.Pointer[shape]
}

// insideOf is s's insideDeps, listed on those of the layouts it grew from,
// each made where it is not yet: one that is has been listed.
func (r *Runtime) insideOf(s *shape) *insideDeps {
	side := sideOf[struct{}](s)
	if side.inside == nil {
		side.inside = &insideDeps{deps: jitDeps{r: r}}
		for c := s; c.parent != nil; c = c.parent {
			up := sideOf[struct{}](c.parent)
			listed := up.inside != nil
			if !listed {
				up.inside = &insideDeps{deps: jitDeps{r: r}}
			}
			g := up.inside.grown
			if len(g) == cap(g) {
				g = slices.DeleteFunc(g, func(w weak.Pointer[shape]) bool { return w.Value() == nil })
			}
			up.inside.grown = append(g, weak.Make(c))
			if listed {
				break
			}
		}
	}
	return side.inside
}

// insideBroken breaks the code that takes the objects of s, or of a layout
// grown from it, to have their values in them: an object of s has them in a
// table of its own.
//
//go:noinline
func insideBroken[_ any](s *shape) {
	d := s.side.inside
	s.side.inside = nil
	r := d.deps.r
	if d.relied && r.jit != nil {
		r.jit.insideBroken++
	}
	r.jitDepsBreak(&d.deps, "values apart")
	for _, w := range d.grown {
		if c := w.Value(); c != nil && c.side != nil && c.side.inside != nil {
			insideBroken[struct{}](c)
		}
	}
}

// hasCode reports whether code is listed on d, or on a layout grown from
// d's: what marking d's layout apart would break.
func (d *insideDeps) hasCode() bool {
	if !d.deps.broken && slices.ContainsFunc(d.deps.code, func(c jitDepCode) bool { return c.e.Value() != nil }) {
		return true
	}
	return slices.ContainsFunc(d.grown, func(w weak.Pointer[shape]) bool {
		c := w.Value()
		return c != nil && c.side != nil && c.side.inside != nil && c.side.inside.hasCode()
	})
}

// A call of Go without a frame must not break its caller's code, which goes
// on after it as it was (jitBreaksCode), so that one that would give a
// layout code relies on its first object with a table apart is refused
// before it changes anything, and made by the call with a frame. Each asks
// one of these of the layout its object comes to: what it does later marks
// a layout no code relies on, which breaks nothing.

// jitApartBreaks reports whether marking s apart would break code: code
// that relies on s, or on a layout grown from it.
func jitApartBreaks(s *shape) bool {
	return s != nil && s.side != nil && s.side.inside != nil && s.side.inside.hasCode()
}

// jitAddApart reports whether giving o a property by the edge e would.
func (r *Runtime) jitAddApart(o Object, e shapeEdge) bool {
	s := r.objShape(o)
	valn, valc := r.objValn(o), r.objValc(o)
	flags := r.objFlags(o)
	if s == nil || s.unique || s.loose || valn != valc && (flags&objInlineProps != 0 || valc == 0) {
		// Of a layout of its own, or the property goes to the room o has.
		return false
	}
	if s.marks&shapeDropped != 0 {
		// It comes to a layout grown from another than s (canonicalShape).
		return true
	}
	if c := s.peek(e); c != nil {
		return jitApartBreaks(c)
	}
	if s.parent == nil && s.rootClass == ctorRootClass && s.proto != 0 {
		ps := r.objShape(s.proto)
		if ps != nil && ps.unique {
			// Or to one grown from the root its prototype keeps (ctorChild).
			for i := 0; ; i++ {
				k := rootAt[struct{}](ps, i)
				if k == nil {
					return false
				}
				if k != s && k.rootClass == ctorRootClass && k.tree == s.tree {
					return jitApartBreaks(k)
				}
			}
		}
	}
	return false
}

// jitGrowBreaks reports whether giving o n properties, of keys not said,
// may.
func (r *Runtime) jitGrowBreaks(o Object, n int) bool {
	s := r.objShape(o)
	if s == nil || s.unique || s.loose || int(r.objValn(o))+n <= int(r.objValc(o)) && r.objFlags(o)&objInlineProps != 0 {
		return false
	}
	return jitApartBreaks(s)
}

// peek is the shape of s's transition by e, held or weak, or nil, holding
// no weak one again (transitionTo).
func (s *shape) peek(e shapeEdge) *shape {
	if s.next != nil {
		if s.nextEdge() == e {
			return s.next
		}
		if c := s.more[e.word()]; c != nil {
			return c
		}
	}
	if s.tree != nil {
		if w, ok := s.tree.weakEdges[shapeEdgeKey{uintptr(unsafe.Pointer(s)), e.word()}]; ok {
			if c := w.Value(); c != nil && !c.recordDead {
				return c
			}
		}
	}
	return nil
}

// JITInsideCounts is what compiled code relied on objects' values being in
// them for: the layouts it did, those of them an object of which then had
// its values apart, and the cases of its operations that load no pointer to
// the values and those that do.
func (r *Runtime) JITInsideCounts() (relied, broken, direct, loaded uint64) {
	if s := r.jit; s != nil {
		return s.insideRelied, s.insideBroken, s.insideDirect, s.insideLoaded
	}
	return
}

// jitLazyFrames sends each activation of e's code under way to Go where it
// goes on: every native callee whose return goes into e's code (its
// caller's frame record's continuation: jitCallBack) returns instead to
// its call's lazy prefix, a jump to the code's lazy exit (jit.SSACode's
// LazyExit, abi.ExitLazy), where Go writes
// the level's frame from its call's state and finishes the call in the
// interpreter: the record names the call's state still (jitRegWalk).
func (r *Runtime) jitLazyFrames(e *jitRegEntry) {
	s := r.jit
	if e.code == nil {
		return
	}
	// 0 for code that makes no native call: none returns to it, but the
	// handlers may run the callee of a call of Go it makes (jitInLeave).
	lazy := e.code.LazyExit()
	if lazy != 0 {
		// Each to its call's own lazy prefix, by which its record still names
		// its state (jit's SSACode.CallAt).
		ps := r.jitLazyPatches(e, lazy)
		if h := r.jitTest.scanCheck; h != nil {
			h(r, jitScan{kind: jitScanLazyFrames, e: e, patches: ps})
		}
		for _, p := range ps {
			*p.at = p.to
			s.lazyPatched++
		}
	}
	// And the continuations of the native calls whose callees linkIn runs
	// (their levels' In words' InLinkRet), which linkBack returns to and
	// Go's end of the callee goes on at (jitLinkInEnd).
	for at := s.jitInL; at != 0; {
		in := (*abi.InWords)(nativePtr(&at))
		at = in.InPrevL
		back := in.InLinkRet
		if back == 0 {
			r.jitInLeave(in, e)
			continue
		}
		if !e.code.Contains(back) {
			continue
		}
		to := lazy
		if st := e.code.CallAt(back); st != nil {
			to = e.code.Start() + uintptr(st.Lazy)
		}
		if back != to {
			in.InLinkRet = to
			s.lazyPatched++
		}
	}
	if h := r.jitTest.walkCheck; h != nil {
		h(r, jitWalkPatch)
	}
}

// jitInLeft is a call of Go of code a broken dependency made invalid, whose
// callee the handlers run (jitIn): its level's In words, the call's
// description, where the call went on before jitInLeave sent it to its
// refusal, and what an answer pending for it says of it (jitGoPending): the
// register pc of the code's own call, whether it is made from a callee the
// code inlined, and the call's keep cell, where jitBack writes the callee's
// answer.
type jitInLeft struct {
	in           *abi.InWords
	resume, site uintptr
	pc           int
	inline       bool
	// compare is a comparison's (abi.GoCallCompare), a branch's, whose
	// answer is where it goes; operate an operator's (abi.GoCallOperate),
	// whose answer is its register's.
	compare, operate bool
	// inC and inPC are, of either made from a callee the code inlined, its place
	// there: the callee's code and its register pc.
	inC  *regCode
	inPC int
	cell *Value
	v    Value
	_    [0]func()
}

// pending is l's answer as the exit of its call, of the level in context
// idx, whose register code is c, takes it.
func (l *jitInLeft) pending(r *Runtime, idx int, c *regCode) jitGoPending {
	if (l.compare || l.operate) && l.inline {
		x := jitInlineOperated{pc: l.inPC, at: l.pc}
		if x.w, x.operate, x.v = regAt(l.inC.code, l.inPC), l.operate, l.v; l.compare {
			x.res = l.v.BoolValue()
		}
		return x.pending(r, idx)
	}
	if l.compare && l.pc < len(c.rc.Code) {
		return jitComparePending(regAt(c.code, l.pc), l.pc, idx, l.v.BoolValue(), nil)
	}
	if l.operate && l.pc < len(c.rc.Code) {
		return r.jitOperatorPending(regAt(c.code, l.pc), l.pc, idx, l.v, nil)
	}
	return jitGoPending{set: true, pc: l.pc, ctx: idx, v: l.v, inline: l.inline, step: true}
}

// jitLeftAt is the call of Go st describes, made by the level whose In words
// are in, its operands' first at stack and its own call's state call, 0 for
// none: staged a comparison's or an operator's (abi.GoCallCompare,
// abi.GoCallOperate), whose operands' conversions the routine calls.
func jitLeftAt(in *abi.InWords, st *abi.GoCallState, stack, call uintptr, staged bool) jitInLeft {
	l := jitInLeft{in: in, pc: int(st.PC), inline: st.Inline != 0,
		compare: staged && !jitGoOperates(st.Op), operate: staged && jitGoOperates(st.Op),
		cell: (*Value)(unsafe.Add(nativePtr(&stack), uintptr(st.Keep)*unsafe.Sizeof(Value(0))))}
	if l.inline && call != 0 {
		// The code's own call the frames are inlined at (jit.CallPC).
		l.pc = int((*abi.CallState)(nativePtr(&call)).PC)
	}
	if l.inline && staged {
		l.inC, l.inPC = (*closure)(nativePtr(&st.Inline)).reg, int(st.InlinePC)
	}
	return l
}

// jitInLeave sends the level of e's code whose In words are in, if it is
// one, whose call of Go's callee the handlers run (jitIn), to the call's
// refusal at the callee's return: jitBack, which answers the call and goes
// on in the level's code, asks nothing of the code, so that a level whose
// callee broke what the code depends on had gone on in it. Where the call
// goes on is among the words of the level's its In words keep, which
// jitBack writes back (abi.InWords' InLevel); its refusal's exit then
// finishes the call with the answer (jitInAnswered). A comparison or an
// operator whose operand's valueOf the handlers run (jitCompare) goes on
// with the rest of it, and to its refusal once that is answered.
func (r *Runtime) jitInLeave(in *abi.InWords, e *jitRegEntry) {
	s := r.jit
	w := &in.InLevel
	at := &w[0]
	staged := in.InCmpStage != 0
	if staged {
		at = &in.InCmpSt
	}
	if *at == 0 || !e.code.Contains(w[2]) || slices.ContainsFunc(s.inLeft, func(l jitInLeft) bool { return l.in == in }) {
		return
	}
	st := (*abi.GoCallState)(nativePtr(at))
	l := jitLeftAt(in, st, w[5], w[7], staged)
	l.resume, l.site = w[1], w[2]
	s.inLeft = append(s.inLeft, l)
	w[2] += uintptr(int64(st.Fail))
	if w[1] == l.site {
		// One that came by jitInFast goes on there itself.
		w[1] = w[2]
	}
	s.lazyPatched++
}

// jitInUnleave takes back jitInLeave's of the level in context ctx, whose
// callee Go ended: it goes on where the call did before, for Go to say
// where from there. It reports whether there was one.
func (r *Runtime) jitInUnleave(ctx *abi.Context) bool {
	s := r.jit
	for i := range s.inLeft {
		if l := &s.inLeft[i]; ctx.In != 0 && l.in == ctx.Ins() {
			ctx.GoResume, ctx.GoSite = l.resume, l.site
			s.inLeft = slices.Delete(s.inLeft, i, i+1)
			return true
		}
	}
	return false
}

// jitInAnswered is the call jitInLeave sent to its refusal whose level has
// just left there, if one has, with its answer: the one whose callee the
// handlers run no more (jitState's jitInL). It is read before anything
// readies the level's frame for Go, whose slot it is in.
func (r *Runtime) jitInAnswered() *jitInLeft {
	s := r.jit
next:
	for i := range s.inLeft {
		l := s.inLeft[i]
		for at := s.jitInL; at != 0; {
			in := (*abi.InWords)(nativePtr(&at))
			if at = in.InPrevL; in == l.in {
				continue next
			}
		}
		s.inLeft = slices.Delete(s.inLeft, i, i+1)
		s.lazyExits++
		l.v = *l.cell
		return &l
	}
	return nil
}

// jitLazyLeft makes the exit of a level whose native call returned to its
// code's lazy exit (abi.ExitLazy), in ctx, the level's context -- the
// run's, or Go's view of the level (jitLevelViews), which holds what the
// exit left -- a host exit at the call that the callee answered: the
// level's frame written from the call's state (jit.ExpandCall), and the
// answer, which the lazy exit left in the context's RetValue, pending for
// the call (regPending), which Go finishes the call's instruction with.
// idx is the level's context's index. ctx's CallState is the call's own,
// which the caller found by where the return went (jitTopCall): the
// run's context's is the last call any of its levels made, the callee's
// own native calls' among them. A deep call's path's check that
// failed (abi.ExitJoinLeft) leaves there as such a return does. A callee
// linkIn ran that threw, which Go ended (jitLinkInEnd), sends its call's
// level there with what it threw (jitState's linkThrow), the call's to
// throw.
func (r *Runtime) jitLazyLeft(idx int, ctx *abi.Context) {
	s := r.jit
	v := *(*Value)(unsafe.Pointer(&ctx.RetValue))
	rpc, _ := jit.CallPC(ctx)
	returned := ctx.ExitKind == abi.ExitLazy
	run := ctx
	if ctx.ViewOf != 0 {
		// A view has not the word, which the run's levels share.
		run = s.ssaCtxs[ctx.ViewOf-1]
	}
	if returned && !v.IsObject() {
		// The receiver, from the window that ended, before the level's
		// frame is written over it (jit.ExpandCall).
		if at := (uintptr(run.ResumeBase)-uintptr(unsafe.Pointer(&r.stack[0])))/unsafe.Sizeof(Value(0)) + 1; at < uintptr(len(r.stack)) {
			s.lazyRecv = r.stack[at]
		}
	}
	if jitLazyCheck != nil {
		jitLazyCheck(r, ctx)
	}
	jit.ExpandCall(ctx)
	err := s.linkThrow
	s.linkThrow = nil
	if err != nil {
		v = Undefined
	}
	lazy := jitNotLazy
	if returned {
		// What the code past the call would have made of the answer, Go
		// makes (jitPendingAnswer): not of a deep path's (ExitJoinLeft),
		// which is past it.
		switch run.GenObject {
		case 0:
			lazy = jitLazyDone
		case 1:
			lazy = jitLazyMade
		default:
			lazy = jitLazyYielded
		}
	}
	s.regPending = jitGoPending{set: true, pc: int(rpc), ctx: idx, v: v, err: err, step: true, lazy: lazy}
	s.lazyExits++
	if run != ctx {
		// The exit is taken: its kind, which the view has a copy of, is the
		// run's no more. It would stand until the levels below left or
		// ended, over every call of Go they make meanwhile, which writes
		// none, and name the exit's call as the one the calling level is at
		// (jitTopCall). ExpandCall wrote a host exit's kind over it in ctx:
		// the view's, or, for the run's own level, the run's.
		run.ExitKind = abi.ExitReturn
	}
}
