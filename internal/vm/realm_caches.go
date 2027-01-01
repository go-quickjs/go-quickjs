package vm

import weak "github.com/go-quickjs/go-quickjs/internal/weakref"

// The caches a runtime holds only while turns run.
//
// A realm keeps three caches for the sites that have given up their own:
// of reads (sharedCache), of additions (deepAdds) and of the in operator's
// answers (hasCache); and the JIT keeps one for all its code, the
// megamorphic cache (megaTables). An entry holds a layout and prototypes,
// and a prototype holds its methods and all they captured: a library
// function that a server calls with an object of a class made for the
// request has a site that gives up, and the read cache's 1,024 entries then
// held the last thousand requests' graphs, whatever became of the program
// after. V8 empties its stub caches at every full collection (heap.cc's
// ClearStubCaches). Here:
//
//   - within a turn they are emptied once each of the cycles of Go's
//     collector (turnCachesEmpty; the JIT's by its flush too);
//   - as a turn ends with no frame running, the runtime lets go of them all
//     (turnCachesAway), keeping one weak pointer to what holds them
//     (turnCaches): short turns fill nothing again, and an idle runtime,
//     which no turn's end comes to again, keeps nothing past the next
//     collection.
//
// A turn takes them back as it starts (turnStarts) if a turn asked for one
// lately, which costs the read of a weak pointer; else the first fill of
// the turn does (turnTables), and has the turnWants turns after it take
// them back as they start. Native code that finds nothing does not say so
// but by the fill after its miss, so whether a turn that took them back
// used them is not known: one turn in turnWants asks again. A turn that
// uses none pays for the test of a count.
//
// The tables of own properties that sites keep that Go reads for once they
// have given up (megaOwn), 64 layouts a site, go the same way, but a site
// takes its own back at its next find (megaOwnBack), and all are let go of
// at a cycle's end: a program may have as many as it has sites.

// turnCaches is what the runtime holds only while turns run.
type turnCaches struct {
	// at is the cycle of Go's collector (gcEpoch) they were last known empty in.
	at uint32
	// gen is a number no other turnCaches has or had, nor these before they
	// were last emptied: a site whose gen it is has a slot in owns
	// (megaSite).
	gen uint64
	// realms are the caches of the realms that have filled one.
	realms []*realmTables
	// mega is the JIT's megamorphic cache, or nil until it fills it.
	mega *megaTables
	// owns are the sites' tables, by the sites' slots.
	owns []*megaOwn
}

// realmTables are a realm's caches, each nil until the realm fills it.
type realmTables struct {
	// Compared by nothing: no equality function is made for it.
	_      [0]func()
	re     *Realm
	shared *sharedCache
	deep   *deepAdds
	has    *hasCache
}

// turnKeep is what the runtime keeps of its turnCaches (weakMapRegistry's
// turn).
type turnKeep struct {
	// Compared by nothing: no equality function is made for it.
	_ [0]func()
	// held are the caches while the runtime holds them, else nil.
	held *turnCaches
	// away is the caches as last held, or none.
	away weak.Pointer[turnCaches]
	// want is how many of the turns to come take the caches back as they
	// start.
	want uint8
	// gens counts the gens given out (turnCaches), from 1.
	gens uint64
}

// turnWants is how many turns take the caches back as they start after one
// that asked for them.
const turnWants = 64

// hasNone is the hasCache of a realm that holds none: native code, which
// reads the realm's without asking whether there is one, finds nothing in
// it. Nothing is ever written to it.
var hasNone hasCache

// turnAsked reports whether turnStarts has anything to take back, and
// turnHeld whether turnCachesAway has anything to let go of: a call from Go
// that needs neither makes no call of them.
func (r *Runtime) turnAsked() bool {
	m := r.weakMaps
	return m != nil && m.turn.want != 0 && m.turn.held == nil
}

func (r *Runtime) turnHeld() bool {
	m := r.weakMaps
	return m != nil && (m.turn.held != nil || len(m.calls.megas) != 0)
}

// turnStarts takes the caches back as a turn starts with no frame running,
// if a turn asked for them lately.
func (r *Runtime) turnStarts() {
	if m := r.weakMaps; m != nil && m.turn.want != 0 && m.turn.held == nil {
		m.turn.want--
		r.turnCachesTake(&m.turn)
	}
}

// turnCachesTake has the runtime hold the caches it let go of, unless a
// cycle of the collector's has ended since they were last empty -- the weak
// pointer, asked while the collector marks, keeps them through that cycle
// -- and reports whether it does.
func (r *Runtime) turnCachesTake(k *turnKeep) bool {
	t := k.away.Value()
	if t == nil || t.at != gcEpoch.Load() {
		return false
	}
	k.held = t
	for _, c := range t.realms {
		c.hold()
	}
	if t.mega != nil {
		r.jitMegaHold(t.mega)
	}
	return true
}

// turnTables are the caches, held, for a fill.
func (r *Runtime) turnTables() *turnCaches {
	k := &r.weakMapRegistry().turn
	if k.held == nil {
		k.want = turnWants
		if !r.turnCachesTake(k) {
			k.gens++
			t := &turnCaches{at: gcEpoch.Load(), gen: k.gens}
			k.held, k.away = t, weak.Make(t)
		}
	}
	return k.held
}

// hold has c's realm hold c.
func (c *realmTables) hold() {
	re := c.re
	re.caches, re.shared, re.deep = c, c.shared, c.deep
	if c.has != nil {
		re.has = c.has
	}
}

// away has c's realm let go of c.
func (c *realmTables) away() {
	re := c.re
	re.caches, re.shared, re.deep, re.has = nil, nil, nil, &hasNone
}

// realmTables are the current realm's caches, held, for a fill.
func (r *Runtime) realmTables() *realmTables {
	if r.caches == nil {
		if t := r.turnTables(); r.caches == nil {
			r.caches = &realmTables{re: r.Realm}
			t.realms = append(t.realms, r.caches)
		}
	}
	return r.caches
}

// sharedMade has the realm hold a cache of reads, for a fill.
//
//go:noinline
func (r *Runtime) sharedMade() {
	t := r.realmTables()
	if t.shared == nil {
		t.shared = new(sharedCache)
	}
	r.shared = t.shared
}

// deepMade has the realm hold a cache of additions, for a fill.
//
//go:noinline
func (r *Runtime) deepMade() {
	t := r.realmTables()
	if t.deep == nil {
		t.deep = new(deepAdds)
	}
	r.deep = t.deep
}

// hasMade has the realm hold a cache of the in operator's answers, for a
// fill.
//
//go:noinline
func (r *Runtime) hasMade() {
	t := r.realmTables()
	if t.has == nil {
		t.has = new(hasCache)
	}
	r.has = t.has
}

// turnCachesAway lets go of what a turn holds only while it runs, as it
// ends with no frame running.
func (r *Runtime) turnCachesAway() {
	m := r.weakMaps
	if m == nil {
		return
	}
	if t := m.turn.held; t != nil {
		m.turn.held = nil
		for _, c := range t.realms {
			c.away()
		}
		if t.mega != nil {
			r.jitMegaAway()
		}
	}
	if len(m.calls.megas) != 0 {
		r.megaOwnsAway()
	}
}

// turnCachesEmpty empties the caches in place, the collector having ended
// cycle e: a turn may last as long as the program. Realms but the current
// are let go of with theirs: one no program has any more, taken back a turn
// after another, had been kept for good.
func (r *Runtime) turnCachesEmpty(e uint32) {
	k := &r.weakMaps.turn
	t := k.held
	if t.at == e {
		return
	}
	k.gens++
	t.at, t.gen = e, k.gens
	clear(t.owns)
	t.owns = t.owns[:0]
	if t.mega != nil {
		r.jitMegaClear()
	}
	for _, c := range t.realms {
		if c != r.caches {
			c.away()
		}
	}
	clear(t.realms)
	t.realms = t.realms[:0]
	if c := r.caches; c != nil {
		t.realms = append(t.realms, c)
		if c.shared != nil {
			clear(c.shared[:])
		}
		if c.deep != nil {
			clear(c.deep[:])
		}
		if c.has != nil {
			clear(c.has[:])
		}
	}
}

// megaOwnBack has a site's others, p, hold the site's megaOwn, for a fill:
// as it was let go of, or a new one where a collection took it or a cycle
// has ended since it was made.
//
//go:noinline
func (r *Runtime) megaOwnBack(p *propPoly) *megaSite {
	m := p.mega
	if m == nil {
		m = new(megaSite)
		p.mega = m
	}
	t := r.turnTables()
	if m.gen != t.gen {
		m.gen, m.slot = t.gen, uint32(len(t.owns))
		t.owns = append(t.owns, new(megaOwn))
	}
	m.own = t.owns[m.slot]
	k := &r.weakMaps.calls
	k.megas = append(k.megas, m)
	return m
}

// megaOwnsAway lets go of the megaOwns the sites hold: a reader has read
// what it wanted of one before anything else runs.
//
//go:noinline
func (r *Runtime) megaOwnsAway() {
	k := &r.weakMaps.calls
	for _, m := range k.megas {
		m.own = nil
	}
	clear(k.megas)
	k.megas = k.megas[:0]
}
