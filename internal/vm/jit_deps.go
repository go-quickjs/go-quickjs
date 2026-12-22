//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"slices"
	"unsafe"
	"weak"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
	"github.com/go-quickjs/go-quickjs/internal/jit"
	"github.com/go-quickjs/go-quickjs/internal/jit/abi"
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
// pc with its lazy deoptimization exit. A level waiting on a call of Go
// needs nothing: the call's return path finds its code invalid and leaves
// at the call, its instruction made whole (jitRegWhole and the calls').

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
func (r *Runtime) jitDepsCommit(cl *closure, e *jitRegEntry) bool {
	if h := r.jitTest.deps; h != nil {
		if d := h(cl); d != nil {
			e.deps = append(e.deps, d)
		}
	}
	ok := true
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
	if e.code.NoElements() {
		// Its realm's no-elements protector, the realm its key names: the
		// one whose prototypes it was compiled with, on its Array.prototype's
		// layout while it holds.
		if re := e.key.realm.Value(); re == nil || re.proto.array.flags&objElemsWatched == 0 {
			ok = false
		} else {
			e.deps = append(e.deps, &re.proto.array.shape.side.elems.deps)
		}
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
	ap, op *Object
	deps   jitDeps
}

// armElemsWatch watches the current realm's Array.prototype and
// Object.prototype, just built, if they hold no element and their chain is
// as the protector says: each on a layout of its own, whose side, which
// goes with the layout's new identities (passSide), finds the protector
// from either.
func (r *Runtime) armElemsWatch() {
	ap, op := r.proto.array, r.proto.object
	if ap == nil || op == nil || ap.shape == nil || op.shape == nil || !ap.shape.unique || !op.shape.unique ||
		ap.proto() != op || op.proto() != nil || len(ap.elemsOf()) != 0 || len(op.elemsOf()) != 0 ||
		(ap.flags|op.flags)&objHasSparseElements != 0 || !ap.noIndexKeys() || !op.noIndexKeys() {
		return
	}
	w := &elemsWatch{r: r, ap: ap, op: op, deps: jitDeps{r: r}}
	sideOf[struct{}](ap.shape).elems = w
	sideOf[struct{}](op.shape).elems = w
	ap.flags |= objElemsWatched
	op.flags |= objElemsWatched
}

// elemsBroken breaks the no-elements protector of o, a watched prototype
// (objElemsWatched) about to be given an element, an index or a new
// prototype: neither prototype is watched after it, and the code that
// depends on it is invalidated, its activations under way sent to Go
// where they go on (jitDepsBreak).
//
//go:noinline
func elemsBroken[_ any](o *Object) {
	w := o.shape.side.elems
	w.ap.flags &^= objElemsWatched
	w.op.flags &^= objElemsWatched
	w.r.jitDepsBreak(&w.deps, "no elements")
}

// jitBreaksCode reports whether a change of o's layout or elements would
// break code listed on a dependency: o one of the prototypes the realm's
// no-elements protector watches, or one whose chain's cell, or the cell of
// a chain through it, has code (protoInfo.hasCode). A call of Go without a
// frame refuses such a change, which Go's call with a frame makes.
func jitBreaksCode(o *Object) bool {
	if o.flags&objElemsWatched != 0 {
		return true
	}
	s := o.shape
	return s != nil && s.side != nil && s.side.info != nil && s.side.info.hasCode()
}

// jitWriteBreaks reports whether writing o's property key would break code
// listed on a dependency: an addition -- a change of o's layout, which
// invalidates the cell of the chain from o and of every chain through it
// (protoChanged), and gives a watched prototype an index (shapeAdded) --
// where it would (jitBreaksCode). A write of a property o has changes no
// layout.
func jitWriteBreaks(o *Object, key Atom) bool {
	if o.findOwn(key) >= 0 {
		return false
	}
	return jitBreaksCode(o)
}

// hasCode reports whether code is listed on the cell of the chain from
// info's object, or of a chain through it, which its invalidation breaks.
func (info *protoInfo) hasCode() bool {
	if d := info.cell.deps; d != nil && !d.broken && slices.ContainsFunc(d.code, func(c jitDepCode) bool { return c.e.Value() != nil }) {
		return true
	}
	for _, w := range info.users {
		if u := w.Value(); u != nil {
			if ui := infoOf[struct{}](u.shape); ui != nil && ui.hasCode() {
				return true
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
	lazy := e.code.LazyExit()
	if lazy == 0 {
		return
	}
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
	// And the continuations of the native calls whose callees linkIn runs
	// (their levels' In words' InLinkRet), which linkBack returns to and
	// Go's end of the callee goes on at (jitLinkInEnd).
	for at := s.jitInL; at != 0; {
		in := (*abi.InWords)(nativePtr(&at))
		at = in.InPrevL
		back := in.InLinkRet
		if back == 0 || !e.code.Contains(back) {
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
	jit.ExpandCall(ctx)
	err := s.linkThrow
	s.linkThrow = nil
	if err != nil {
		v = Undefined
	}
	run := ctx
	if ctx.ViewOf != 0 {
		// A view has not the word, which the run's levels share.
		run = s.ssaCtxs[ctx.ViewOf-1]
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
		if !v.IsObject() {
			if at := (uintptr(run.ResumeBase)-uintptr(unsafe.Pointer(&r.stack[0])))/unsafe.Sizeof(Value{}) + 1; at < uintptr(len(r.stack)) {
				s.lazyRecv = r.stack[at]
			}
		}
	}
	s.regPending = jitGoPending{set: true, pc: int(rpc), ctx: idx, v: v, err: err, step: true, lazy: lazy}
	s.lazyExits++
}
