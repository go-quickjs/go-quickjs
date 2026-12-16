//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import "fmt"

// Every test of the package runs with the entry words checked
// (jitBridgeWordsCheck): each code the cache holds has the word its state
// makes (jitBridgeEnters, the predicate setBridgeWord sets it by), and
// each it has parked none. A word an event left stale -- the bridge
// entering code invalidated, judged slow or let go of, or declining code
// it may enter -- panics where it is found.
func init() {
	jitBridgeWordsCheck = func(s *jitState) {
		if s == nil {
			return
		}
		check := func(e *jitRegEntry, where string) {
			want := uintptr(0)
			if jitBridgeEnters(e) {
				want = e.inEntry
			}
			if e.bridgeWord != want {
				l := e.life
				panic(fmt.Sprintf("jit: %s code's entry word %#x, its state makes %#x: link %v, code %v, parked %v, invalid %v, frameOnly %v, cached %v, slow %v, reopt %v, notNative %v",
					where, e.bridgeWord, want, e.in != nil, e.code != nil, e.parked != nil, e.invalid, e.frameOnly, e.cached,
					l != nil && l.entrySlow, l != nil && l.reopt, l != nil && l.notNative))
			}
		}
		for _, e := range s.regCache {
			check(e, "cached")
		}
		for _, e := range s.regParked {
			check(e, "parked")
		}
		for _, e := range s.regRetired {
			check(e, "retired")
		}
	}
}

// jitBridgeWordsForTest sets the entry word of every code r's cache holds
// from its state (setBridgeWord): what a test that writes the state of a
// code or its function itself -- a slow judgment, a callee left to Go --
// calls after, as the event that writes it in production does.
func (r *Runtime) jitBridgeWordsForTest() {
	if s := r.jit; s != nil {
		for _, e := range s.regCache {
			e.setBridgeWord()
		}
	}
}

// Every test of the package runs with the bridge's kept bounds checked
// (jitBoundsCheck): where the bridge's entry kept the contexts' bounds for
// a level and a frame depth (jitState's boundsKey), they are what that
// level and depth make (jitBoundsFor) -- a write of Go's that left the key
// panics where it is found.
func init() {
	jitBoundsCheck = func(r *Runtime) {
		// And the level's context no view: the bridge's entry, native
		// code, writes no ViewOf, and Go takes each of its levels
		// (jitBridgeTake) before it reads or writes a word of it.
		if r.jitTest.walkCheck != nil {
			if err := jitRunsNotViews(r); err != nil {
				panic("vm: " + err.Error())
			}
		}
		s := r.jit
		if s == nil || s.boundsKey[0] < 0 {
			return
		}
		b, lb := r.jitBoundsFor(int(s.boundsKey[0]), int(s.boundsKey[1]))
		if b != s.bounds || lb != s.levelBound {
			panic(fmt.Sprintf("jit: the bridge's bounds %+v (level bound %d) kept for level %d at depth %d, which make %+v (%d)",
				s.bounds, s.levelBound, s.boundsKey[0], s.boundsKey[1], b, lb))
		}
	}
}
