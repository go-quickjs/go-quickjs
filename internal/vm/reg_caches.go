package vm

import (
	"fmt"
	"strings"
	"unsafe"
)

// RegCacheDigest describes the inline caches the JIT reads of every
// function reachable from r's global object -- each property site's entry
// and the shapes it met before, each global site's epoch against the
// runtime's, each call site's kind and callee -- in an order and a form
// that two runtimes running one program alike give alike: what a test
// compares between the native handlers and the Go table's
// (TestRegNativeCaches). It is a test's, and slow.
func RegCacheDigest(r *Runtime) string {
	var b strings.Builder
	seenObj := map[Object]bool{}
	seenCode := map[*closureCode]bool{}
	var stack []Object
	push := func(v Value) {
		if v.IsObject() {
			if o := v.Object(); o != 0 && !seenObj[o] {
				seenObj[o] = true
				stack = append(stack, o)
			}
		}
	}
	push(r.globalThis)
	for len(stack) > 0 {
		o := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		if p := r.objProto(o); p != 0 {
			push(Obj(p))
		}
		for _, v := range r.objVals(o) {
			push(v)
		}
		if r.objFlags(o)&objHasExt != 0 {
			for _, v := range r.objElems(o) {
				push(v)
			}
		}
		fd := r.objFn(o)
		if fd == nil || fd.closure == nil {
			continue
		}
		cl := fd.closure
		for _, u := range cl.upvalues {
			if u != 0 {
				push(r.getUpval(u))
			}
		}
		cc := cl.closureCode
		if cc == nil || seenCode[cc] || cl.fn == nil {
			continue
		}
		seenCode[cc] = true
		fmt.Fprintf(&b, "%s:%d\n", cl.fn.Name, len(cc.ic))
		for i := range cc.ic {
			s := &cc.ic[i]
			n := 0
			if s.poly != nil {
				n = int(s.poly.n)
			}
			fmt.Fprintf(&b, " ic%d own=%v shape=%v next=%v p1=%v p2=%v cell=%v idx=%d get=%v fills=%d poly=%d\n", i,
				s.ownShape != nil && s.ownShape != noShape, s.shape != nil && s.shape != noShape, s.next != nil, s.p1 != 0, s.p2 != 0, s.cell != nil, s.idx, s.getter, s.fills, n)
		}
		for i, ep := range cc.regEpochs {
			fmt.Fprintf(&b, " g%d %v\n", i, ep == r.shapes.globalEpoch+1)
		}
		for i := range cc.regCalls {
			e := &cc.regCalls[i]
			callee := ""
			if e.callee != 0 {
				if f := r.objFn(e.callee); f != nil && f.closure != nil && f.closure.fn != nil {
					callee = f.closure.fn.Name
				} else {
					callee = "?"
				}
			}
			fmt.Fprintf(&b, " c%d kind=%d callee=%q\n", i, e.kind, callee)
		}
	}
	return b.String()
}

// regCallKeep is what the register code's call caches (closureCode's
// regCalls) are let go of by at each turn's end and each of the
// collector's cycles (releaseRegCalls, releaseRegCallsAtCycle): the
// templates whose caches were filled since, each once (regCallsHeld),
// and the cycle the caches were last let go of in (epoch). Only those: a
// turn's end that went through every
// template the runtime had made caches for had cost each turn as much as
// the program had templates, and as many again collected but not yet
// found gone -- a host running a script a turn, each its own template,
// spent most of its time there, its turns' ends quadratic in their
// number until the collector came.
type regCallKeep struct {
	held  []*closureCode
	epoch uint32
	// megas are the sites that hold their megaOwn (megaOwnBack).
	megas []*megaSite
}

// regCallSeen is a call site's cache as a turn's end let it go of: the
// function it called, held weakly, and how the site entered it (its kind,
// without regCallMarks), which is all a cache entry is made from again
// (regCallsRestored).
type regCallSeen struct {
	callee Object
	kind   uint8
}

// regSeenDied tags a site's regCallSeen whose function the collector took
// before its cache was made again (regCallsRestored), or while the cache held
// it (regCallDied): the site ran, which the JIT's feedback reads (jitCallDied).
// Past every kind and mark a cache's kind holds.
const regSeenDied = 128

// newRegCalls makes cc's call caches for its register code's n call
// sites. Out of line, where the caches are made, once a template: the
// calls that read them pay nothing for it.
//
//go:noinline
func (r *Runtime) newRegCalls(cc *closureCode, n int) []regCallCache {
	r.templateGrew(cc, n*int(unsafe.Sizeof(regCallCache{})))
	return make([]regCallCache, n)
}

// newRegEpochs gives cc n epochs for its sites of globals, with what it had
// of them.
//
//go:noinline
func (r *Runtime) newRegEpochs(cc *closureCode, n int) {
	e := make([]uint64, n)
	copy(e, cc.regEpochs)
	r.templateGrew(cc, 8*(n-len(cc.regEpochs)))
	cc.regEpochs = e
}

// regCallsHold puts cc, whose call caches a call is about to fill, on the
// list of templates whose caches the turn's end lets go (releaseRegCalls),
// unless it is on it (regCallsHeld), and on that of the caches the next
// minor collection looks through (regCallsYoung, which a collection takes
// back). The paths that fill a cache, misses all, ask it, where the
// template is not on the second list; the calls that read one pay nothing
// for it.
//
//go:noinline
func (r *Runtime) regCallsHold(cc *closureCode) {
	if !cc.regCallsYoung {
		cc.regCallsYoung = true
		r.callsListed(cc)
	}
	if !cc.regCallsHeld {
		cc.regCallsHeld = true
		k := &r.weakMapRegistry().calls
		k.held = append(k.held, cc)
	}
}

// releaseRegCalls empties, as a turn ends with no frame running, the call
// caches of the templates the turn filled (regCallsHold), keeping what each
// site called as a weak pointer (regCallSeen) on its template. An entry
// holds the function its site called last, its closure and its this: one
// of a template the program's code shares -- a library's forEach -- had
// kept the closure a finished program passed it, and with it everything
// the closure captured, the program's whole graph, which every collection
// after marked again: AWFY's DeltaBlue's, 17 MB, all through Havlak. V8's
// call feedback holds its target weakly; here the interpreter's handlers
// read the entries as they are, and so the turn's end lets them go, as it
// does the stack's slots past the frames (endTurn), and keeps their
// targets weakly: the next call at a site fills its entry again, and the
// JIT, which reads the entries as its call feedback, finds a callee still
// alive where it was (regCallsRestored). What a turn's end keeps is the
// template's, and goes with it.
func (r *Runtime) releaseRegCalls() {
	if r.weakMaps == nil || len(r.weakMaps.calls.held) == 0 {
		return
	}
	k := &r.weakMaps.calls
	for _, cc := range k.held {
		cc.regCallsHeld = false
		if cc.regCallsYoung {
			// What is kept of them below may be as young, and the next
			// fill holds them again.
			cc.regCallsYoung = false
			if h := cc.regSeenOf(); h != cc {
				r.callsListed(h)
			}
		}
		var seen []regCallSeen
		for i := range cc.regCalls {
			e := &cc.regCalls[i]
			if e.callee == 0 {
				continue
			}
			if jitBuilt && e.kind&regCallLeaf != 0 && e.cl != nil {
				// The handlers answer its calls without a frame.
				e.cl.jitRanFrameless()
			}
			if seen == nil {
				// Kept where both codes of a function with typed code read
				// it (callsSeen): the twin's caches are its closure's.
				if seen = cc.callsSeen(); len(seen) < len(cc.regCalls) {
					// Made longer, what it kept of other sites copied: the
					// caches grow where typed code is linked after the
					// ordinary code's sites were kept (asmLink), the
					// typed code's sites past them.
					grown := make([]regCallSeen, len(cc.regCalls))
					copy(grown, seen)
					seen = grown
				}
				// A function kept anew: what regCallsRestored left, the
				// sites whose functions died, is restored from again. What
				// an earlier let-go kept of other sites, not restored since,
				// stays with it.
				seen = seen[:len(cc.regCalls)]
				cc.setCallsSeen(seen)
			}
			seen[i] = regCallSeen{callee: e.callee, kind: e.kind &^ regCallMarks}
		}
		clear(cc.regCalls)
	}
	clear(k.held)
	k.held = k.held[:0]
}

// callsSeen is what regCalls held as a turn's end let it go (regSeen), of
// a function and its typed twin the one record they share (regSeenOf).
func (cc *closureCode) callsSeen() []regCallSeen {
	if seen := cc.regSeenOf().regSeen; seen != nil {
		return *seen
	}
	return nil
}

// setCallsSeen makes seen what callsSeen gives, asked of either. The
// slice's place, once made, is kept for the next.
func (cc *closureCode) setCallsSeen(seen []regCallSeen) {
	h := cc.regSeenOf()
	if h.regSeen != nil {
		*h.regSeen = seen
	} else if seen != nil {
		h.regSeen = &seen
	}
}

// regCallDied notes of site i of cc's call caches, which a collection of the
// engine's heap empties as what it held has died, that it ran, as a turn's end
// notes it of a function that dies after (regSeenDied): without the note the
// site is to the JIT one that no run has reached, and a call of a closure made
// anew each time -- the usual one that dies young -- is compiled as a
// deoptimization, or not, by when the last collection came. The function itself
// is gone; what the site called before it is in its feedback.
func (cc *closureCode) regCallDied(i int) {
	seen := cc.callsSeen()
	if i >= len(seen) {
		n := len(cc.regCalls)
		if seen == nil {
			n++ // nothing is left to make again (regCallsRestored)
		}
		grown := make([]regCallSeen, n)
		copy(grown, seen)
		seen = grown
		cc.setCallsSeen(seen)
	}
	seen[i] = regCallSeen{kind: regSeenDied}
}

// releaseRegCallsAtCycle is releaseRegCalls once each of the cycles of Go's
// collector (gcEpoch), mid-turn: an entry holds the function its site called
// last, its closure and its this, and a turn may last as long as the
// program -- a benchmark's runs, a server's loop -- where a site the
// interpreter no longer runs, its calls made by native code, kept what it
// called many runs before: coffeescript run 70 times in one turn with the
// JIT kept 675 MB of earlier runs' graphs through these entries alone at
// its 21st collection. It is asked where a loop's back-edge budget runs
// out, in the interpreter (sweepStaleSlots) and in native code
// (jitState's backEdgeBudget), and not where a compile is asked for (the
// JIT's flush, at age): there a handler's Go reads the entry again after
// the compile (nativeJITCall). Every reader of an entry reads it before
// its callee runs and, after, compares its callee again or reads nothing
// of it, so an entry emptied while its site's call runs is a miss the
// next time, which fills it again. A turn that runs no loop -- recursion
// alone -- reaches neither, and keeps its entries to its end, which lets
// them go (endTurn).
func (r *Runtime) releaseRegCallsAtCycle() {
	if r.weakMaps == nil {
		return
	}
	k := &r.weakMaps.calls
	if e := gcEpoch.Load(); e != k.epoch {
		k.epoch = e
		r.releaseRegCalls()
		if r.weakMaps.turn.held != nil {
			r.turnCachesEmpty(e)
		}
		if len(k.megas) != 0 {
			r.megaOwnsAway()
		}
	}
}

// regCallsRestored is cl's call caches for the JIT to read as its call
// feedback, the entry of site i -- or, for i < 0, every entry -- made
// again, where empty, from what a turn's end kept of it (regSeen) if the
// function it called is alive still: a function warmed in one turn and
// compiled in the next is compiled for its calls' targets, as V8's weakly
// held call feedback has them while they live. Only where the entry is
// empty, and a turn's end kept some: an entry read as filled costs nothing
// more. The entries made again are the turn's, which its end lets go.
//
// A site whose function died since keeps its note that it ran, tagged
// (regSeenDied), and the rest are dropped: regSeen is kept then, a slot
// longer than the sites, which says nothing is left to make again until a
// turn's end keeps a function anew (releaseRegCalls), so that a site's ask
// costs no walk of the sites again. What the JIT compiles from a site that
// ran does not depend on whether the collector took its function
// (jitCallDied).
func (r *Runtime) regCallsRestored(cl *closure, i int) []regCallCache {
	calls := cl.regCalls
	seen := cl.callsSeen()
	if seen == nil || len(seen) > len(calls) || i >= len(calls) || i >= 0 && calls[i].callee != 0 {
		return calls
	}
	cl.setCallsSeen(nil)
	if !cl.regCallsYoung {
		r.regCallsHold(cl.closureCode)
	}
	// The code whose site each is: of a function with typed code, whose two
	// codes' closures (asmTwin) run by the same caches, the first are the
	// ordinary code's and those past them the typed code's.
	ordinary, own := cl.reg, len(calls)
	typed := cl.regTyped
	if typed == nil && ordinary != nil && ordinary.typed {
		typed = ordinary
	}
	if typed != nil {
		own = typed.typedExt().ownSites
		if ordinary.typed {
			ordinary = nil
		}
	}
	died := false
	for j := range seen {
		x := seen[j]
		if x.kind&regSeenDied != 0 {
			died = true
			continue
		}
		seen[j] = regCallSeen{}
		if j >= len(calls) || calls[j].callee != 0 || x.kind == 0 {
			continue
		}
		o := x.callee
		if o == 0 {
			seen[j].kind, died = regSeenDied, true
			continue
		}
		fd := r.objFn(o)
		switch x.kind {
		case regCallNative, regCallMarked:
			calls[j] = regCallCache{callee: o, kind: x.kind}
		case regCallGen:
			if fd != nil && fd.closure != nil {
				calls[j] = regCallCache{callee: o, cl: fd.closure, this: Undefined, kind: regCallGen}
			}
		case regCallThis, regCallObjThis, regCallEnter:
			if fd == nil || fd.closure == nil || fd.bound {
				continue
			}
			// As the site's own code fills it (regCallSlow), its crossing
			// from ordinary code to typed or back marked as that code's
			// calls are: made as no code's, a typed site's entry had been
			// an ordinary call's, whose code its next call ran in the
			// typed table; made as the typed code's, an ordinary site's
			// had been a typed call's, whose code its next call ran in the
			// ordinary table where the callee had no native code left.
			caller := ordinary
			if j >= own {
				caller = typed
			}
			if ecl, rc, kind, this, enter := r.regCallKind(o, fd, x.kind != regCallThis, caller); kind != 0 && enter {
				regCacheCallee(&calls[j], o, ecl, rc, this, kind, caller)
			}
		case regCallConstruct:
			// A construction's entry is the construction's to fill again
			// (regConstruct); that it ran is kept on the site's feedback
			// (regNewRan), so that a construction a turn's end let go of
			// does not look to the JIT as if no run had made it.
			r.regNewRan(cl, cl.reg, uint16(j))
		}
	}
	if died {
		n := len(calls)
		if len(seen) < n {
			seen = append(seen, make([]regCallSeen, n-len(seen))...)
		}
		cl.setCallsSeen(append(seen[:n], regCallSeen{}))
	}
	return calls
}

// regSeenOf is the template whose regSeen keeps what a turn's end let go
// of cc's call caches: cc, but for the twin of a function with typed code
// (asmTwin), whose caches are its closure's, that closure's template, so
// that both codes' compiles and the restores of either read one record,
// whichever template the turn's end came to first -- the second finds the
// shared caches empty and writes nothing. The two codes' sites are apart
// in it as in the caches: the ordinary code's first, the typed code's past
// them (regTypedCode's ownSites). The way there is the typed code's own
// asmCl, which the typed code holds already: nothing new is kept alive.
func (cc *closureCode) regSeenOf() *closureCode {
	if t := cc.reg; t != nil && t.typed {
		if x := t.typedExt(); x.twin != nil && x.twin.closureCode == cc && x.asmCl != nil {
			return x.asmCl.closureCode
		}
	}
	return cc
}
