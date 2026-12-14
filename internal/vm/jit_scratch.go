//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"slices"

	"github.com/go-quickjs/go-quickjs/internal/jit/abi"
	"github.com/go-quickjs/go-quickjs/internal/jit/ssa"
)

// jitCalleePair is a callee's jitRegFeedback and its jitFeedback in one
// slab element of a compile's scratch (newCalleePair), as
// jitRegFeedbackWith makes them in one allocation on the heap: valid until
// the scratch's release, which clears it for the next compile.
type jitCalleePair struct {
	_  [0]func()
	f  jitRegFeedback
	fb jitFeedback
}

// jitCompileScratch is the memory a synchronous optimizing compile's
// feedback draws from: the records and lists its questions make --
// callees' feedback, inline sites, call sites, property cases and
// additions, the answers' tables -- and the backing arrays of the root
// feedback's lists. The runtime's jitState owns one (fbScratch), made at
// its first compile, used on the runtime's goroutine alone. A compile
// borrows it (acquireFeedbackScratch) and binds its root feedback to it
// (attachScratch). A compile made while it is borrowed -- a nested one --
// gets none, nor does a compile in the background: their feedback
// allocates on the heap.
//
// Nothing drawn from it may outlive the compile: what the placed code
// keeps of its root feedback's lists is copied out at placement
// (detachScratch), and release clears every pointer the compile left, so
// that the scratch keeps none of its objects alive, and rewinds it for the
// next. What it keeps between compiles is never given back: every slab
// chunk it has made, and the largest of each list it has seen, live as
// long as the runtime's JIT state.
type jitCompileScratch struct {
	_ [0]func() // non-comparable: no compiler-generated equality function
	// inUse marks the scratch borrowed, from acquireFeedbackScratch to
	// release. realm is the runtime's realm's built-ins (realmCallees),
	// taken once at the acquire, which every callsData of the compile
	// points at: right only because a realm's built-ins do not change
	// while a compile runs. attached is the root feedback attachScratch
	// bound to it, until detachScratch or release takes its lists back.
	inUse    bool
	realm    jitRealmCallees
	attached *jitFeedback

	// rootFB and rootRF are the root feedback of a compile made in the
	// scratch whole, as jitRegCompileOnce's are.
	rootFB jitFeedback
	rootRF jitRegFeedback

	// Pointer-stable chunked slabs, each of chunks, CI the chunk being
	// taken from and At the next element in it: every pointer handed out
	// stays valid until release, which clears what was taken and rewinds
	// them for reuse. A chunk is never moved or freed.
	callees   [][]jitCalleePair
	calleesCI int
	calleesAt int

	calls   [][]jitCallsData
	callsCI int
	callsAt int

	nats   [][]jitNativeData
	natsCI int
	natsAt int

	sites   [][]ssa.InlineSite
	sitesCI int
	sitesAt int

	lates   [][]jitLateCallee
	latesCI int
	latesAt int

	fwds   [][]jitForwardFrame
	fwdsCI int
	fwdsAt int

	adds   [][]ssa.PropertyAdd
	addsCI int
	addsAt int

	// Chunked slabs that hand out slices, each capped at its length so
	// that a taker's append past it never writes over the next taker's.
	// A taker larger than what is left of a chunk moves on to the next
	// chunk that holds it, the rest of the one it leaves unused until
	// release. moreHolders and bigMarks hold no pointers and are not
	// cleared: their takers write every element they read (allocHolders,
	// allocUint32). askedAt and found hold none either but are cleared,
	// as their takers read an element never written as zero.
	askedAt    [][]int32
	askedAtCI  int
	askedAtPos int

	asked    [][]jitRegAsked
	askedCI  int
	askedPos int

	callSites   [][]ssa.CallSite
	callSitesCI int
	callSitesAt int

	propCases   [][]ssa.PropertyCase
	propCasesCI int
	propCasesAt int

	propAddPtrs   [][]*ssa.PropertyAdd
	propAddPtrsCI int
	propAddPtrsAt int

	moreHolders   [][]ssa.Holder
	moreHoldersCI int
	moreHoldersAt int

	found   [][]bool
	foundCI int
	foundAt int

	bigMarks   [][]uint32
	bigMarksCI int
	bigMarksAt int

	// seenCallees is the backing array of jitCallLive's seenCallees'
	// answer, which holds until its next call; fwdCache is the cache
	// forwardProperty fills for each of its questions, read by siteOf and
	// not kept.
	seenCallees []jitCallee
	fwdCache    propCache

	// The backing arrays of the root feedback's lists, lent to it empty at
	// attachScratch and taken back, where its own grew larger, when it lets
	// go of them (saveKeepCaps): at placement, which copies the lists the
	// code keeps out to compact ones of their own (detachScratch), or at
	// release. Cleared at release, they keep nothing of a compile alive.
	shapes       []*shape
	holders      []*Object
	cells        []*Value
	chainCells   []*protoCell
	links        []*jitLink
	pools        []*abi.ObjectPool
	inlined      []*closure
	regSeen      []*closure
	regCallees   []*jitRegFeedback
	virtualRoots []jitVirtualRoot
}

// acquireFeedbackScratch borrows s's compile scratch for a synchronous
// optimizing compile of r's, made at the first, with r's realm's built-ins
// as they are now (realm); or nil where a compile already holds it -- a
// compile made during another -- which then allocates on the heap. The
// compile gives it back with release however it ends.
func (s *jitState) acquireFeedbackScratch(r *Runtime) *jitCompileScratch {
	sc := s.fbScratch
	if sc == nil {
		sc = new(jitCompileScratch)
		s.fbScratch = sc
	}
	if sc.inUse {
		return nil
	}
	sc.inUse = true
	sc.realm = r.realmCallees()
	return sc
}

// attachScratch binds f, a root feedback, to sc, so that what its
// questions and its callees' make draws from sc (jitRegFeedback's
// scratch) until detachScratch or release. It lends sc's backing arrays
// only to f's lists that are empty: a list that already holds something
// keeps its own array, which saveKeepCaps may take for sc once f lets go
// of it.
func (f *jitRegFeedback) attachScratch(sc *jitCompileScratch) {
	if sc == nil || f == nil || f.fb == nil {
		return
	}
	fb := f.fb
	fb.scratch = sc
	sc.attached = fb
	if len(fb.shapes) == 0 {
		fb.shapes = sc.shapes[:0]
	}
	if len(fb.holders) == 0 {
		fb.holders = sc.holders[:0]
	}
	if len(fb.cells) == 0 {
		fb.cells = sc.cells[:0]
	}
	if len(fb.chainCells) == 0 {
		fb.chainCells = sc.chainCells[:0]
	}
	if len(fb.links) == 0 {
		fb.links = sc.links[:0]
	}
	if len(fb.pools) == 0 {
		fb.pools = sc.pools[:0]
	}
	if len(fb.inlined) == 0 {
		fb.inlined = sc.inlined[:0]
	}
	if len(fb.regSeen) == 0 {
		fb.regSeen = sc.regSeen[:0]
	}
	if len(fb.regCallees) == 0 {
		fb.regCallees = sc.regCallees[:0]
	}
	if len(fb.virtualRoots) == 0 {
		fb.virtualRoots = sc.virtualRoots[:0]
	}
}

// detachScratch unbinds fb, the keep of code being placed, from its
// scratch: the lists' backing arrays go back to the scratch (saveKeepCaps),
// and the lists the code keeps are copied to compact ones of their own,
// which no compile writes. regSeen and regCallees are not copied: the
// placement drops them (jitRegPlaceWith).
func (fb *jitFeedback) detachScratch() {
	sc := fb.scratch
	if sc == nil {
		return
	}
	fb.scratch = nil
	sc.saveKeepCaps(fb)
	fb.virtualRoots = nil
	sc.attached = nil
	fb.shapes = slices.Clone(fb.shapes)
	fb.holders = slices.Clone(fb.holders)
	fb.cells = slices.Clone(fb.cells)
	fb.chainCells = slices.Clone(fb.chainCells)
	fb.links = slices.Clone(fb.links)
	fb.pools = slices.Clone(fb.pools)
	fb.inlined = slices.Clone(fb.inlined)
}

// saveKeepCaps takes back for sc the backing array of each of fb's lists
// that grew larger than sc's own, so that the next compile starts with the
// largest seen. It is called only as fb lets go of its lists -- copied
// out by detachScratch, or fb dropped with its compile at release -- so
// that no one else writes or reads an array sc takes, which release then
// clears.
func (sc *jitCompileScratch) saveKeepCaps(fb *jitFeedback) {
	if cap(fb.shapes) > cap(sc.shapes) {
		sc.shapes = fb.shapes[:0]
	}
	if cap(fb.holders) > cap(sc.holders) {
		sc.holders = fb.holders[:0]
	}
	if cap(fb.cells) > cap(sc.cells) {
		sc.cells = fb.cells[:0]
	}
	if cap(fb.chainCells) > cap(sc.chainCells) {
		sc.chainCells = fb.chainCells[:0]
	}
	if cap(fb.links) > cap(sc.links) {
		sc.links = fb.links[:0]
	}
	if cap(fb.pools) > cap(sc.pools) {
		sc.pools = fb.pools[:0]
	}
	if cap(fb.inlined) > cap(sc.inlined) {
		sc.inlined = fb.inlined[:0]
	}
	if cap(fb.regSeen) > cap(sc.regSeen) {
		sc.regSeen = fb.regSeen[:0]
	}
	if cap(fb.regCallees) > cap(sc.regCallees) {
		sc.regCallees = fb.regCallees[:0]
	}
	if cap(fb.virtualRoots) > cap(sc.virtualRoots) {
		sc.virtualRoots = fb.virtualRoots[:0]
	}
}

// release ends a compile's use of sc: the attached feedback's lists, if
// no placement detached them, are taken back (saveKeepCaps); every
// pointer the compile left in the slabs and the lists is cleared, so that
// nothing it reached stays reachable through sc; every slab is rewound;
// and sc is free for the next acquire. The compile's defer calls it, and
// jitRegCompile calls it as soon as the scratch is done with -- after
// the build again of an ErrKeeps refusal, and after the placement. nil
// does nothing. The chunks and arrays sc keeps stay its own.
func (sc *jitCompileScratch) release() {
	if sc == nil {
		return
	}
	if fb := sc.attached; fb != nil {
		sc.saveKeepCaps(fb)
		fb.scratch = nil
		sc.attached = nil
	}
	sc.realm = jitRealmCallees{}
	sc.rootFB = jitFeedback{}
	sc.rootRF = jitRegFeedback{}
	sc.fwdCache = propCache{}

	for i := 0; i <= sc.calleesCI && i < len(sc.callees); i++ {
		n := len(sc.callees[i])
		if i == sc.calleesCI {
			n = sc.calleesAt
		}
		clear(sc.callees[i][:n])
	}
	sc.calleesCI, sc.calleesAt = 0, 0

	for i := 0; i <= sc.callsCI && i < len(sc.calls); i++ {
		n := len(sc.calls[i])
		if i == sc.callsCI {
			n = sc.callsAt
		}
		clear(sc.calls[i][:n])
	}
	sc.callsCI, sc.callsAt = 0, 0

	for i := 0; i <= sc.natsCI && i < len(sc.nats); i++ {
		n := len(sc.nats[i])
		if i == sc.natsCI {
			n = sc.natsAt
		}
		clear(sc.nats[i][:n])
	}
	sc.natsCI, sc.natsAt = 0, 0

	for i := 0; i <= sc.sitesCI && i < len(sc.sites); i++ {
		n := len(sc.sites[i])
		if i == sc.sitesCI {
			n = sc.sitesAt
		}
		clear(sc.sites[i][:n])
	}
	sc.sitesCI, sc.sitesAt = 0, 0

	for i := 0; i <= sc.latesCI && i < len(sc.lates); i++ {
		n := len(sc.lates[i])
		if i == sc.latesCI {
			n = sc.latesAt
		}
		clear(sc.lates[i][:n])
	}
	sc.latesCI, sc.latesAt = 0, 0

	for i := 0; i <= sc.fwdsCI && i < len(sc.fwds); i++ {
		n := len(sc.fwds[i])
		if i == sc.fwdsCI {
			n = sc.fwdsAt
		}
		clear(sc.fwds[i][:n])
	}
	sc.fwdsCI, sc.fwdsAt = 0, 0

	for i := 0; i <= sc.addsCI && i < len(sc.adds); i++ {
		n := len(sc.adds[i])
		if i == sc.addsCI {
			n = sc.addsAt
		}
		clear(sc.adds[i][:n])
	}
	sc.addsCI, sc.addsAt = 0, 0

	for i := 0; i <= sc.askedAtCI && i < len(sc.askedAt); i++ {
		n := len(sc.askedAt[i])
		if i == sc.askedAtCI {
			n = sc.askedAtPos
		}
		clear(sc.askedAt[i][:n])
	}
	sc.askedAtCI, sc.askedAtPos = 0, 0

	for i := 0; i <= sc.askedCI && i < len(sc.asked); i++ {
		n := len(sc.asked[i])
		if i == sc.askedCI {
			n = sc.askedPos
		}
		clear(sc.asked[i][:n])
	}
	sc.askedCI, sc.askedPos = 0, 0

	for i := 0; i <= sc.callSitesCI && i < len(sc.callSites); i++ {
		n := len(sc.callSites[i])
		if i == sc.callSitesCI {
			n = sc.callSitesAt
		}
		clear(sc.callSites[i][:n])
	}
	sc.callSitesCI, sc.callSitesAt = 0, 0

	for i := 0; i <= sc.propCasesCI && i < len(sc.propCases); i++ {
		n := len(sc.propCases[i])
		if i == sc.propCasesCI {
			n = sc.propCasesAt
		}
		clear(sc.propCases[i][:n])
	}
	sc.propCasesCI, sc.propCasesAt = 0, 0

	for i := 0; i <= sc.propAddPtrsCI && i < len(sc.propAddPtrs); i++ {
		n := len(sc.propAddPtrs[i])
		if i == sc.propAddPtrsCI {
			n = sc.propAddPtrsAt
		}
		clear(sc.propAddPtrs[i][:n])
	}
	sc.propAddPtrsCI, sc.propAddPtrsAt = 0, 0

	sc.moreHoldersCI, sc.moreHoldersAt = 0, 0

	for i := 0; i <= sc.foundCI && i < len(sc.found); i++ {
		n := len(sc.found[i])
		if i == sc.foundCI {
			n = sc.foundAt
		}
		clear(sc.found[i][:n])
	}
	sc.foundCI, sc.foundAt = 0, 0

	sc.bigMarksCI, sc.bigMarksAt = 0, 0

	clear(sc.seenCallees[:cap(sc.seenCallees)])
	sc.seenCallees = sc.seenCallees[:0]

	clear(sc.shapes[:cap(sc.shapes)])
	sc.shapes = sc.shapes[:0]
	clear(sc.holders[:cap(sc.holders)])
	sc.holders = sc.holders[:0]
	clear(sc.cells[:cap(sc.cells)])
	sc.cells = sc.cells[:0]
	clear(sc.chainCells[:cap(sc.chainCells)])
	sc.chainCells = sc.chainCells[:0]
	clear(sc.links[:cap(sc.links)])
	sc.links = sc.links[:0]
	clear(sc.pools[:cap(sc.pools)])
	sc.pools = sc.pools[:0]
	clear(sc.inlined[:cap(sc.inlined)])
	sc.inlined = sc.inlined[:0]
	clear(sc.regSeen[:cap(sc.regSeen)])
	sc.regSeen = sc.regSeen[:0]
	clear(sc.regCallees[:cap(sc.regCallees)])
	sc.regCallees = sc.regCallees[:0]
	clear(sc.virtualRoots[:cap(sc.virtualRoots)])
	sc.virtualRoots = sc.virtualRoots[:0]

	sc.inUse = false
}

// scratch is the compile scratch f's root feedback is bound to
// (attachScratch), the callees' feedback drawing from it too; nil where
// there is none, as for a background compile.
func (f *jitRegFeedback) scratch() *jitCompileScratch {
	if f == nil || f.fb == nil {
		return nil
	}
	return f.fb.keep().scratch
}

// newCalleePair is room for a callee's feedback, zero, from sc's slab of
// them: jitRegCalleeOf's, forwardInline's and the inlining's callees,
// each the compile's alone.
func (sc *jitCompileScratch) newCalleePair() *jitCalleePair {
	if len(sc.callees) == 0 {
		sc.callees = append(sc.callees, make([]jitCalleePair, 16))
	} else if sc.calleesAt == len(sc.callees[sc.calleesCI]) {
		sc.calleesCI++
		sc.calleesAt = 0
		if sc.calleesCI == len(sc.callees) {
			sc.callees = append(sc.callees, make([]jitCalleePair, min(len(sc.callees[sc.calleesCI-1])*2, 128)))
		}
	}
	p := &sc.callees[sc.calleesCI][sc.calleesAt]
	sc.calleesAt++
	return p
}

// newCallsData is room for a feedback's record of its calls (callsData),
// zero, from sc's slab of them.
func (sc *jitCompileScratch) newCallsData() *jitCallsData {
	if len(sc.calls) == 0 {
		sc.calls = append(sc.calls, make([]jitCallsData, 16))
	} else if sc.callsAt == len(sc.calls[sc.callsCI]) {
		sc.callsCI++
		sc.callsAt = 0
		if sc.callsCI == len(sc.calls) {
			sc.calls = append(sc.calls, make([]jitCallsData, min(len(sc.calls[sc.callsCI-1])*2, 128)))
		}
	}
	p := &sc.calls[sc.callsCI][sc.callsAt]
	sc.callsAt++
	return p
}

// newNativeData is room for a feedback's record of its learning and marks
// (native), zero, from sc's slab of them.
func (sc *jitCompileScratch) newNativeData() *jitNativeData {
	if len(sc.nats) == 0 {
		sc.nats = append(sc.nats, make([]jitNativeData, 16))
	} else if sc.natsAt == len(sc.nats[sc.natsCI]) {
		sc.natsCI++
		sc.natsAt = 0
		if sc.natsCI == len(sc.nats) {
			sc.nats = append(sc.nats, make([]jitNativeData, min(len(sc.nats[sc.natsCI-1])*2, 128)))
		}
	}
	p := &sc.nats[sc.natsCI][sc.natsAt]
	sc.natsAt++
	return p
}

// newInlineSite is room for an inline site Inline found (newSite), zero,
// from sc's slab of them.
func (sc *jitCompileScratch) newInlineSite() *ssa.InlineSite {
	if len(sc.sites) == 0 {
		sc.sites = append(sc.sites, make([]ssa.InlineSite, 16))
	} else if sc.sitesAt == len(sc.sites[sc.sitesCI]) {
		sc.sitesCI++
		sc.sitesAt = 0
		if sc.sitesCI == len(sc.sites) {
			sc.sites = append(sc.sites, make([]ssa.InlineSite, min(len(sc.sites[sc.sitesCI-1])*2, 128)))
		}
	}
	p := &sc.sites[sc.sitesCI][sc.sitesAt]
	sc.sitesAt++
	return p
}

// newInlineSites is room for n contiguous inline sites (jitInlineTargetsOf),
// zero, from sc's slab of them.
func (sc *jitCompileScratch) newInlineSites(n int) []ssa.InlineSite {
	if len(sc.sites) == 0 {
		sc.sites = append(sc.sites, make([]ssa.InlineSite, max(16, n)))
	} else if sc.sitesAt+n > len(sc.sites[sc.sitesCI]) {
		sc.sitesCI++
		sc.sitesAt = 0
		if sc.sitesCI == len(sc.sites) || len(sc.sites[sc.sitesCI]) < n {
			sz := max(min(len(sc.sites[sc.sitesCI-1])*2, 128), n)
			if sc.sitesCI == len(sc.sites) {
				sc.sites = append(sc.sites, make([]ssa.InlineSite, sz))
			} else {
				sc.sites[sc.sitesCI] = make([]ssa.InlineSite, sz)
			}
		}
	}
	s := sc.sites[sc.sitesCI][sc.sitesAt : sc.sitesAt+n : sc.sitesAt+n]
	sc.sitesAt += n
	return s
}

// newLateCallee is room for an inline site's callee whose feedback is
// made once the build inlines it (ssa.InlineSite's Late), zero, from sc's
// slab of them.
func (sc *jitCompileScratch) newLateCallee() *jitLateCallee {
	if len(sc.lates) == 0 {
		sc.lates = append(sc.lates, make([]jitLateCallee, 32))
	} else if sc.latesAt == len(sc.lates[sc.latesCI]) {
		sc.latesCI++
		sc.latesAt = 0
		if sc.latesCI == len(sc.lates) {
			sc.lates = append(sc.lates, make([]jitLateCallee, min(len(sc.lates[sc.latesCI-1])*2, 256)))
		}
	}
	p := &sc.lates[sc.latesCI][sc.latesAt]
	sc.latesAt++
	return p
}

// newForwardFrame is room for the frame of a forwarder inlined with its
// call's arguments (jitForwardFrame), zero, from sc's slab of them.
func (sc *jitCompileScratch) newForwardFrame() *jitForwardFrame {
	if len(sc.fwds) == 0 {
		sc.fwds = append(sc.fwds, make([]jitForwardFrame, 16))
	} else if sc.fwdsAt == len(sc.fwds[sc.fwdsCI]) {
		sc.fwdsCI++
		sc.fwdsAt = 0
		if sc.fwdsCI == len(sc.fwds) {
			sc.fwds = append(sc.fwds, make([]jitForwardFrame, min(len(sc.fwds[sc.fwdsCI-1])*2, 128)))
		}
	}
	p := &sc.fwds[sc.fwdsCI][sc.fwdsAt]
	sc.fwdsAt++
	return p
}

// newPropAdd is room for a property addition a write's site makes (add,
// deepAdd), zero, from sc's slab of them.
func (sc *jitCompileScratch) newPropAdd() *ssa.PropertyAdd {
	if len(sc.adds) == 0 {
		sc.adds = append(sc.adds, make([]ssa.PropertyAdd, 32))
	} else if sc.addsAt == len(sc.adds[sc.addsCI]) {
		sc.addsCI++
		sc.addsAt = 0
		if sc.addsCI == len(sc.adds) {
			sc.adds = append(sc.adds, make([]ssa.PropertyAdd, min(len(sc.adds[sc.addsCI-1])*2, 256)))
		}
	}
	p := &sc.adds[sc.addsCI][sc.addsAt]
	sc.addsAt++
	return p
}

// allocInt32 is n int32s, all zero, from sc's slab of them: askedOf's
// table of its answers by pc. nil for none.
func (sc *jitCompileScratch) allocInt32(n int) []int32 {
	if n == 0 {
		return nil
	}
	if len(sc.askedAt) == 0 {
		sc.askedAt = append(sc.askedAt, make([]int32, max(256, n)))
	} else if sc.askedAtPos+n > len(sc.askedAt[sc.askedAtCI]) {
		sc.askedAtCI++
		sc.askedAtPos = 0
		for sc.askedAtCI < len(sc.askedAt) && len(sc.askedAt[sc.askedAtCI]) < n {
			sc.askedAtCI++
		}
		if sc.askedAtCI == len(sc.askedAt) {
			sc.askedAt = append(sc.askedAt, make([]int32, max(min(len(sc.askedAt[sc.askedAtCI-1])*2, 4096), n)))
		}
	}
	a := sc.askedAtPos
	sc.askedAtPos = a + n
	return sc.askedAt[sc.askedAtCI][a : a+n : a+n]
}

// allocAsked is room for n answers (askedOf), empty, with room for n
// appended in place, from sc's slab of them. nil for none.
func (sc *jitCompileScratch) allocAsked(n int) []jitRegAsked {
	if n == 0 {
		return nil
	}
	if len(sc.asked) == 0 {
		sc.asked = append(sc.asked, make([]jitRegAsked, max(64, n)))
	} else if sc.askedPos+n > len(sc.asked[sc.askedCI]) {
		sc.askedCI++
		sc.askedPos = 0
		for sc.askedCI < len(sc.asked) && len(sc.asked[sc.askedCI]) < n {
			sc.askedCI++
		}
		if sc.askedCI == len(sc.asked) {
			sc.asked = append(sc.asked, make([]jitRegAsked, max(min(len(sc.asked[sc.askedCI-1])*2, 1024), n)))
		}
	}
	a := sc.askedPos
	sc.askedPos = a + n
	return sc.asked[sc.askedCI][a : a : a+n]
}

// allocCallSites is n call sites from sc's slab of them, for
// NativeCalls' answers, which its takers write whole (singleCallSite,
// callSites). nil for none.
func (sc *jitCompileScratch) allocCallSites(n int) []ssa.CallSite {
	if n == 0 {
		return nil
	}
	if len(sc.callSites) == 0 {
		sc.callSites = append(sc.callSites, make([]ssa.CallSite, max(32, n)))
	} else if sc.callSitesAt+n > len(sc.callSites[sc.callSitesCI]) {
		sc.callSitesCI++
		sc.callSitesAt = 0
		for sc.callSitesCI < len(sc.callSites) && len(sc.callSites[sc.callSitesCI]) < n {
			sc.callSitesCI++
		}
		if sc.callSitesCI == len(sc.callSites) {
			sc.callSites = append(sc.callSites, make([]ssa.CallSite, max(min(len(sc.callSites[sc.callSitesCI-1])*2, 512), n)))
		}
	}
	a := sc.callSitesAt
	sc.callSitesAt = a + n
	return sc.callSites[sc.callSitesCI][a : a+n : a+n]
}

// allocPropCases is room for n property cases, empty, with room for n
// appended in place, from sc's slab of them (cases, writeCases). nil for
// none.
func (sc *jitCompileScratch) allocPropCases(n int) []ssa.PropertyCase {
	if n == 0 {
		return nil
	}
	if len(sc.propCases) == 0 {
		sc.propCases = append(sc.propCases, make([]ssa.PropertyCase, max(32, n)))
	} else if sc.propCasesAt+n > len(sc.propCases[sc.propCasesCI]) {
		sc.propCasesCI++
		sc.propCasesAt = 0
		for sc.propCasesCI < len(sc.propCases) && len(sc.propCases[sc.propCasesCI]) < n {
			sc.propCasesCI++
		}
		if sc.propCasesCI == len(sc.propCases) {
			sc.propCases = append(sc.propCases, make([]ssa.PropertyCase, max(min(len(sc.propCases[sc.propCasesCI-1])*2, 512), n)))
		}
	}
	a := sc.propCasesAt
	sc.propCasesAt = a + n
	return sc.propCases[sc.propCasesCI][a : a : a+n]
}

// allocPropAddPtrs is room for n property additions' pointers, empty,
// with room for n appended in place, from sc's slab of them (writeCases).
// nil for none.
func (sc *jitCompileScratch) allocPropAddPtrs(n int) []*ssa.PropertyAdd {
	if n == 0 {
		return nil
	}
	if len(sc.propAddPtrs) == 0 {
		sc.propAddPtrs = append(sc.propAddPtrs, make([]*ssa.PropertyAdd, max(32, n)))
	} else if sc.propAddPtrsAt+n > len(sc.propAddPtrs[sc.propAddPtrsCI]) {
		sc.propAddPtrsCI++
		sc.propAddPtrsAt = 0
		for sc.propAddPtrsCI < len(sc.propAddPtrs) && len(sc.propAddPtrs[sc.propAddPtrsCI]) < n {
			sc.propAddPtrsCI++
		}
		if sc.propAddPtrsCI == len(sc.propAddPtrs) {
			sc.propAddPtrs = append(sc.propAddPtrs, make([]*ssa.PropertyAdd, max(min(len(sc.propAddPtrs[sc.propAddPtrsCI-1])*2, 512), n)))
		}
	}
	a := sc.propAddPtrsAt
	sc.propAddPtrsAt = a + n
	return sc.propAddPtrs[sc.propAddPtrsCI][a : a : a+n]
}

// allocHolders is room for n holders, empty, with room for n appended in
// place, from sc's slab of them: the holders of a case or an addition past
// those it holds itself (ssa.PropertyCase's and PropertyAdd's More). nil
// for none.
func (sc *jitCompileScratch) allocHolders(n int) []ssa.Holder {
	if n == 0 {
		return nil
	}
	if len(sc.moreHolders) == 0 {
		sc.moreHolders = append(sc.moreHolders, make([]ssa.Holder, max(32, n)))
	} else if sc.moreHoldersAt+n > len(sc.moreHolders[sc.moreHoldersCI]) {
		sc.moreHoldersCI++
		sc.moreHoldersAt = 0
		for sc.moreHoldersCI < len(sc.moreHolders) && len(sc.moreHolders[sc.moreHoldersCI]) < n {
			sc.moreHoldersCI++
		}
		if sc.moreHoldersCI == len(sc.moreHolders) {
			sc.moreHolders = append(sc.moreHolders, make([]ssa.Holder, max(min(len(sc.moreHolders[sc.moreHoldersCI-1])*2, 512), n)))
		}
	}
	a := sc.moreHoldersAt
	sc.moreHoldersAt = a + n
	return sc.moreHolders[sc.moreHoldersCI][a : a : a+n]
}

// allocBool is n bools, all false, from sc's slab of them: the marks of
// the calls whose targets a compile has found (jitFeedback's found). nil
// for none.
func (sc *jitCompileScratch) allocBool(n int) []bool {
	if n == 0 {
		return nil
	}
	if len(sc.found) == 0 {
		sc.found = append(sc.found, make([]bool, max(128, n)))
	} else if sc.foundAt+n > len(sc.found[sc.foundCI]) {
		sc.foundCI++
		sc.foundAt = 0
		for sc.foundCI < len(sc.found) && len(sc.found[sc.foundCI]) < n {
			sc.foundCI++
		}
		if sc.foundCI == len(sc.found) {
			sc.found = append(sc.found, make([]bool, max(min(len(sc.found[sc.foundCI-1])*2, 2048), n)))
		}
	}
	a := sc.foundAt
	sc.foundAt = a + n
	return sc.found[sc.foundCI][a : a+n : a+n]
}

// allocUint32 is n uint32s from sc's slab of them, not cleared, which
// its taker writes whole: a BigInt mark's words (jitBigMarkWordsInto).
// nil for none.
func (sc *jitCompileScratch) allocUint32(n int) []uint32 {
	if n == 0 {
		return nil
	}
	if len(sc.bigMarks) == 0 {
		sc.bigMarks = append(sc.bigMarks, make([]uint32, max(64, n)))
	} else if sc.bigMarksAt+n > len(sc.bigMarks[sc.bigMarksCI]) {
		sc.bigMarksCI++
		sc.bigMarksAt = 0
		for sc.bigMarksCI < len(sc.bigMarks) && len(sc.bigMarks[sc.bigMarksCI]) < n {
			sc.bigMarksCI++
		}
		if sc.bigMarksCI == len(sc.bigMarks) {
			sc.bigMarks = append(sc.bigMarks, make([]uint32, max(min(len(sc.bigMarks[sc.bigMarksCI-1])*2, 1024), n)))
		}
	}
	a := sc.bigMarksAt
	sc.bigMarksAt = a + n
	return sc.bigMarks[sc.bigMarksCI][a : a+n : a+n]
}
