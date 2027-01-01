package vm

import weak "github.com/go-quickjs/go-quickjs/internal/weakref"

// The sites' caches of functions that no longer run.
//
// A site's own entries hold the layouts it met last, and so their
// prototypes, the prototypes' methods and all that those captured, for as
// long as its function lives: a library function a server called once for a
// request kept that request's graph, whether it ran again or not. V8's
// feedback holds its layouts weakly. Here the caches of a function that
// did not run between two looks are emptied, as V8 drops the bytecode and
// feedback of a function that has gone unused through a number of
// collections. A look comes as a turn ends with no frame running, once each
// of the collector's cycles (idleLook), so that a function called every
// turn always runs between two.
//
// Whether a function ran is not counted where it runs. Without the JIT a
// look takes the register code back from the templates that ran
// (closureCode's reg): the call caches are empty then too
// (releaseRegCalls), so the function's next call, wherever it is made,
// finds its code as its first call did (regOf), which notes it again
// (idleNote). The JIT reads a template's code to learn from it and to
// compile it, and the tiers count each run toward their budgets: there a
// look compares those counts, and comes idleAge or longer after the last
// (jitIdleLook).

// idleKeep is what the runtime keeps to tell which templates' functions
// ran since the last look.
type idleKeep struct {
	// Compared by nothing: no equality function is made for it.
	_ [0]func()
	// at is the cycle of Go's collector (gcEpoch) of the last look.
	at uint32
	// ran are the templates with property sites whose functions were
	// given their register code since the last look, or, with the JIT, all
	// such with what their counts were (jitIdleSeen). Held weakly: a
	// program's functions go with it.
	ran []weak.Pointer[closureCode]
	// taken are those whose code the last look took back.
	taken []weak.Pointer[closureCode]
	jitIdleKeep
}

// idleNote notes that cc's function is given its register code, to run.
func (r *Runtime) idleNote(cc *closureCode) {
	if len(cc.ic) <= 1 {
		// No site: nothing to let go of.
		return
	}
	cc.regTaken = false
	k := &r.weakMapRegistry().idle
	if jitBuilt && r.jitCounting() {
		k.jitNote(r, cc)
		return
	}
	if len(k.ran) == cap(k.ran) && !r.heap.GoMarks() {
		// A turn that goes on and on takes no look: what it made and
		// dropped meanwhile is let go of here. Not while Go's collector marks,
		// where the list grows: who reads a weak pointer as the marking is about
		// to end waits for that end, and a turn had stood still for 30 ms and more.
		k.ran = idleLive(k.ran)
	}
	k.ran = append(k.ran, weak.Make(cc))
}

// idleLive is l without the templates that are gone.
func idleLive(l []weak.Pointer[closureCode]) []weak.Pointer[closureCode] {
	live := l[:0]
	for _, w := range l {
		if w.Value() != nil {
			live = append(live, w)
		}
	}
	clear(l[len(live):])
	return live
}

// idleLook is a look, as a turn ends with no frame running, if one of the
// collector's cycles has ended since the last. While the next one marks it is put off, as it
// reads a weak pointer for each function (package weakref), but once two have ended: near
// a memory limit Go marks all the time, and there the looks are for.
func (r *Runtime) idleLook() {
	m := r.weakMaps
	if m == nil {
		return
	}
	k := &m.idle
	e := gcEpoch.Load()
	if e == k.at || e-k.at == 1 && r.heap.GoMarks() {
		return
	}
	k.at = e
	if jitBuilt && r.jitCounting() {
		r.jitIdleLook(k)
		return
	}
	for _, w := range k.taken {
		if cc := w.Value(); cc != nil && cc.reg == nil {
			cc.sitesForget()
		}
	}
	clear(k.taken)
	k.ran, k.taken = k.taken[:0], k.ran
	for _, w := range k.taken {
		if cc := w.Value(); cc != nil && cc.reg != nil && cc.regTyped == nil {
			// Not typed code, whose calls enter it by itself.
			cc.reg, cc.regTaken = nil, true
		}
	}
}

// sitesForget empties the caches of cc's property sites, as they were
// before the function first ran, and reports whether one held anything.
func (cc *closureCode) sitesForget() bool {
	held := cc.fwd != nil
	cc.fwd = nil
	for i := range cc.ic {
		if c := &cc.ic[i]; c.shape != noShape || c.poly != nil || c.fills != 0 {
			*c = propCache{shape: noShape, ownShape: noShape}
			held = true
		}
	}
	return held
}
