//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"slices"
	"testing"
)

// twinSeenSetup runs asmBothWays's f as typed code and as ordinary code,
// and h, a plain function of two call sites, and keeps the call caches of
// each as the turn filled them (snap).
func twinSeenSetup(t *testing.T) (r *Runtime, cl, tw *closure, filled []regCallCache, plain *closure, plainFilled []regCallCache) {
	t.Helper()
	r = newTestRuntime(t, Config{JIT: true})
	// Under QJS_JIT_STRESS native code polls every few turns of a loop, and a
	// poll after a collection, another test's too, lets the caches go
	// (releaseRegCallsAtCycle), which native code's calls do not fill again.
	jitDefaultsForTest(r)
	t.Cleanup(func() { r.Close() })
	r.objSetOwnRaw(r.global, r.atoms.intern("snap"), Obj(r.newNativeFunc("snap", 2, func(rt *Runtime, _ Value, args []Value) (Value, error) {
		cl = rt.objFn(args[0].Object()).closure
		filled = append([]regCallCache(nil), cl.regCalls...)
		plain = rt.objFn(args[1].Object()).closure
		plainFilled = append([]regCallCache(nil), plain.regCalls...)
		return Undefined, nil
	})), propDefault)
	if _, err := r.Run(compileForTest(t, asmBothWays+`
		function one() { return 1 }
		function two() { return 2 }
		function h(a, b) { return a() + b() }
		for (var i = 0; i < 4; i++) { m.f(5); [5].map(m.f); m.g(5); [5].map(m.g); h(one, two) }
		snap(m.f, h);`)); err != nil {
		t.Fatal(err)
	}
	if cl == nil || cl.regTyped == nil || cl.reg == nil || cl.reg.typed {
		t.Fatal("f has not both codes")
	}
	if tw = cl.regTyped.typedExt().twin; tw == nil {
		t.Fatal("f's typed code has no twin")
	}
	if &tw.regCalls[0] != &cl.regCalls[0] {
		t.Fatal("the twin's call caches are not its closure's")
	}
	return
}

// twinRelease fills the caches of the templates given, all of them, from
// filled where keep says, holds the templates in that order and lets the
// caches go as a turn's end does (releaseRegCalls).
func twinRelease(r *Runtime, calls []regCallCache, filled []regCallCache, keep func(int) bool, held ...*closure) {
	for i := range calls {
		calls[i] = regCallCache{}
		if keep(i) {
			calls[i] = filled[i]
		}
	}
	k := &r.weakMapRegistry().calls
	for _, cc := range k.held {
		cc.regCallsHeld = false
	}
	k.held = k.held[:0]
	for _, c := range held {
		c.regCallsHeld = false
		r.regCallsHold(c.closureCode)
	}
	r.releaseRegCalls()
}

// twinRestoredAll checks that asking ask's caches back (regCallsRestored)
// makes every site filled is filled at again, as the site's own code
// filled it.
func twinRestoredAll(t *testing.T, r *Runtime, what string, ask *closure, filled []regCallCache) {
	t.Helper()
	got := r.regCallsRestored(ask, -1)
	n := 0
	for i, want := range filled {
		if want.callee == 0 {
			continue
		}
		n++
		if g := got[i]; g.callee != want.callee || g.cl != want.cl || g.rc != want.rc || g.kind != want.kind {
			t.Errorf("%s: site %d restored as callee %#x closure %p code %p kind %#x; filled as %#x %p %p %#x",
				what, i, g.callee, g.cl, g.rc, g.kind, want.callee, want.cl, want.rc, want.kind)
		}
	}
	if n == 0 {
		countFatalf(t, "%s: no site filled", what)
	}
}

// TestTwinKeepsOneCallRecord lets go of the call caches a function with
// typed code shares with its twin (asmTwin) as a turn's end does, both
// templates held, in either order, and asks them back by either closure:
// every site filled is made again. What a turn's end keeps of the caches
// is one record, the closure's template's (regSeenOf). Each template had
// kept its own: the first the release came to kept every site and emptied
// the shared caches, the second kept nothing, and asked by the other
// closure no site was made again -- its compile saw sites that ran as
// never run. A record still waiting, not asked back, when a release comes
// with other sites, keeps those it had: so for a function with no twin,
// its caches grown between the releases too, and so for the two codes,
// whose sites are apart in the record as in the caches, the ordinary
// code's first.
func TestTwinKeepsOneCallRecord(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	r, cl, tw, filled, plain, plainFilled := twinSeenSetup(t)
	own := cl.reg.rc.CallSites
	all := func(int) bool { return true }
	for _, order := range [][2]*closure{{tw, cl}, {cl, tw}} {
		for _, ask := range []*closure{cl, tw} {
			first, asked := "the closure's", "the closure"
			if order[0] == tw {
				first = "the twin's"
			}
			if ask == tw {
				asked = "the twin"
			}
			cl.closureCode.regSeen, tw.closureCode.regSeen = nil, nil
			twinRelease(r, cl.regCalls, filled, all, order[0], order[1])
			twinRestoredAll(t, r, fmt.Sprintf("%s template first, asked by %s", first, asked), ask, filled)
		}
	}
	// Merged: the ordinary code's sites let go with the twin's template
	// held, then the typed code's with the closure's, nothing asked back
	// between.
	for k, ask := range []*closure{cl, tw} {
		cl.closureCode.regSeen, tw.closureCode.regSeen = nil, nil
		twinRelease(r, cl.regCalls, filled, func(i int) bool { return i < own }, tw)
		twinRelease(r, cl.regCalls, filled, func(i int) bool { return i >= own }, cl)
		twinRestoredAll(t, r, fmt.Sprintf("two releases, asked by %s", [2]string{"the closure", "the twin"}[k]), ask, filled)
	}
	// A function with no twin: its two sites let go one release each.
	if len(plain.regCalls) < 2 {
		t.Fatalf("h has %d call sites", len(plain.regCalls))
	}
	if plain.regSeenOf() != plain.closureCode {
		t.Error("a function with no twin keeps its record elsewhere")
	}
	plain.closureCode.regSeen = nil
	twinRelease(r, plain.regCalls, plainFilled, func(i int) bool { return i == 0 }, plain)
	twinRelease(r, plain.regCalls, plainFilled, func(i int) bool { return i != 0 }, plain)
	twinRestoredAll(t, r, "a function with no twin, two releases", plain, plainFilled)
	// Its caches grown between the two releases, as a link of typed code
	// grows a closure's (asmLink): the record made longer keeps the site
	// the first release kept. Made anew, it had lost it.
	plain.closureCode.regSeen = nil
	twinRelease(r, plain.regCalls, plainFilled, func(i int) bool { return i == 0 }, plain)
	grown := make([]regCallCache, len(plain.regCalls)+2)
	copy(grown, plain.regCalls)
	plain.regCalls = grown
	grownFilled := append(append([]regCallCache(nil), plainFilled...), regCallCache{}, regCallCache{})
	twinRelease(r, plain.regCalls, grownFilled, func(i int) bool { return i != 0 }, plain)
	twinRestoredAll(t, r, "a function with no twin, its caches grown between two releases", plain, grownFilled)
}

// TestTwinCallsSeenIsOne writes the record of a function's let-go calls by
// either of a function and its typed twin (setCallsSeen) and reads it by
// both (callsSeen): what one wrote the other reads, a record made longer
// and one taken away among them, and none is kept at the twin.
func TestTwinCallsSeenIsOne(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	_, cl, tw, _, plain, _ := twinSeenSetup(t)
	cl.closureCode.regSeen, tw.closureCode.regSeen = nil, nil
	n := 0
	for _, w := range []struct {
		name string
		cc   *closureCode
	}{{"the closure", cl.closureCode}, {"the twin", tw.closureCode}, {"the closure, again", cl.closureCode}} {
		for _, k := range []int{2, 5, 0} {
			n++
			var seen []regCallSeen
			for i := range k {
				seen = append(seen, regCallSeen{kind: uint8(n<<3 + i)})
			}
			w.cc.setCallsSeen(seen)
			for name, cc := range map[string]*closureCode{"the closure": cl.closureCode, "the twin": tw.closureCode} {
				if got := cc.callsSeen(); !slices.Equal(got, seen) || (got == nil) != (seen == nil) {
					t.Errorf("%d calls written by %s: %s reads %v, want %v", k, w.name, name, got, seen)
				}
			}
			if tw.closureCode.regSeen != nil {
				t.Errorf("%d calls written by %s: the twin keeps a record of its own", k, w.name)
			}
		}
	}
	if plain.setCallsSeen([]regCallSeen{{kind: 1}}); len(cl.callsSeen()) != 0 || len(plain.callsSeen()) != 1 {
		t.Error("a function with no twin shares its record")
	}
}
