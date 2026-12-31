//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"math"
	"math/bits"
	"slices"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
	"github.com/go-quickjs/go-quickjs/internal/jit/abi"
	jitcompile "github.com/go-quickjs/go-quickjs/internal/jit/compile"
	"github.com/go-quickjs/go-quickjs/internal/jit/ir"
	"github.com/go-quickjs/go-quickjs/internal/jit/ssa"
)

// The inline sites' family of a snapshot's derived methods
// (jit_snapderive.go): Inline, ForEach and CalledClosure, derived on the
// worker (jitInlineOf, jitForEachOf, jitCalledClosureOf) from what the
// snapshot's gathers copied, as V8's Warp decides its inlining from the
// feedback its serializer copied. The callees an answer may take are found
// on the runtime's goroutine by Inline's own decision before it lowers
// (jitInlinePrefix), asked of the gathers' copies at each call by its
// register pc once a snapshot's gathers have run (discover) -- its calls'
// targets kept for the derivation, which asks no more of them -- with the
// loops' callbacks and the templates of the closures the function makes.
// Each is a node: what an answer reads of it taken there, what its caches
// have seen taken into its learning, as an answer inlining it takes it
// (jitRegSeenInlined), the hints its program is lowered of copied, and a
// snapshot of its own gathered there of its register code alone, nothing
// of it lowered -- its program made on the worker of those hints, or the
// runtime's where it has one lowered of them -- its answers derived on the
// worker where a derivation first takes it to inline it (calleeOf), as the
// asking had asked a callee where an answer named it (nestReg); its own
// calls asked so in turn, as deep as the builder inlines. What a
// derivation would write of the runtime's is kept for the finish
// (jitFinishEntries): the entry of a callee that had learned nothing, made
// where a derivation took it, and the programs the worker lowered.
//
// A compile whose asking meets what a worker cannot decide -- a forwarder
// inlined with its call's arguments, which reads its frame's receiver of
// the heap; a callee parked as the runtime returned to its host, which the
// asking unparks; the function's typed code, or a call site whose binding
// the facts do not hold, whose calls the asking asks on the runtime's
// goroutine -- asks its inline sites there, as before, its callees lowered
// there (JITGoroutineTimes' Eager counts, by kind). So does a compile while
// a method the build asks at a PC is asked neither by the worker nor by a
// gather (jitSnapNodesBlocked), which a node, its program not lowered on
// the goroutine, could not answer. A callee a derivation takes that the
// gather did not is a miss (jitSnapMiss), the compile built on the
// runtime's goroutine at its install (CalleeMisses).

// jitInlineMethods are the inline sites' methods.
const jitInlineMethods uint64 = 1<<snapInline | 1<<snapInlineTargets | 1<<snapForEach | 1<<snapCalledClosure

// jitSnapInlineDepth is how deep in callees a snapshot's inline sites are
// asked: as deep as the builder inlines (ssa.InlineDepth), whose most
// deeply inlined callees it asks no inline site's question
// (jitInlineData's deep).
func jitSnapInlineDepth() int { return ssa.InlineDepth() }

func init() {
	jitSnapDerived |= jitInlineMethods
	jitSnapFuncGatherers = append(jitSnapFuncGatherers, gatherInline)
	jitSnapDerivers[jitDeriveInline] = append(jitSnapDerivers[jitDeriveInline], deriveInline)
	jitSnapFinishers[jitFinishEntries] = append(jitSnapFinishers[jitFinishEntries], finishInline)
	jitSnapAskedAt = append(jitSnapAskedAt, inlineAskedAt)
}

// jitSnapNodesBlocked are the methods the build asks at a PC that are
// derived on no worker and asked by no gather: the asking asks them at the
// program's PCs, which a node has none of on the runtime's goroutine. While
// any is, a compile's inline sites are asked there (jitWalkBlocked).
func jitSnapNodesBlocked() uint64 {
	var atPC uint64
	for m, at := range jitSnapAtPC {
		if at {
			atPC |= 1 << m
		}
	}
	return jitRegSnapMethods &^ jitRegSnapStatePC &^ jitSnapDerived &^ jitSnapAskedAtGather & atPC
}

// jitWalkEager is why a compile's inline sites are asked on the runtime's
// goroutine, its callees lowered there, 0 for none.
type jitWalkEager uint8

const (
	jitWalkDerived jitWalkEager = iota
	// jitWalkBlocked: a method the build asks at a PC is neither derived
	// nor gathered (jitSnapNodesBlocked).
	jitWalkBlocked
	// jitWalkForwarder: a callee taken hands its arguments on, inlined
	// with them (jitRegForwardsInline).
	jitWalkForwarder
	// jitWalkParked: a callee taken was parked (jitRegUnpark).
	jitWalkParked
	// jitWalkTyped: the function is typed code.
	jitWalkTyped
	// jitWalkSites: the function's calls are asked on the runtime's
	// goroutine (jitTargetsData's eager): no learning, or a site whose
	// facts do not hold what a call's derivation reads.
	jitWalkSites
)

// jitInlineData is a snapshot's own of the inline sites' family: whether
// its answers are derived (derives) or, as deep as the builder inlines,
// none asked (deep); what of its learning ForEach reads that exits write
// in place or that reads the heap, as the gather found it; and its calls'
// targets, found by register pc (kept).
type jitInlineData struct {
	derives, deep, discovered bool
	// atTop are the register pcs of the loops' calls whose site is at the
	// top of its ladder (jitRegSiteAtTop).
	atTop []int32
	// loops are the learning's loops' facts, by their index among its
	// native calls.
	loops []jitLoopFact
	// kept are its calls as Inline's gather found their targets, by
	// register pc, in order; keptTargets the targets, each call's a run of
	// them; keptRuns and keptLists what finding them appended to the keep,
	// each call that appended anything a jitKeptRuns of keptRuns, its runs
	// of keptLists.
	kept        []jitKeptTargets
	keptTargets []jitKeptTarget
	keptRuns    []jitKeptRuns
	keptLists   *jitSnapLists
	// templates maps template constant Values in the closure's consts to their
	// *closure templates so the worker never reads r.templateTable concurrently.
	templates map[Value]*closure
}

// jitKeptTargets is the call at register pc rpc, its window at window
// (ssa.CallSite's Window), as a gather found its native targets
// (callTargets): n of them, from first of its snapshot's keptTargets --
// how many, and each one, all Inline reads of them -- and what finding
// them appended to the keep, runs-1 of its snapshot's keptRuns, 0 for
// nothing: what the derivation of Inline's answer there takes, finding
// none again. A call kept its targets' room whole had cost 2,448 bytes,
// four sites of a polymorphic call's, where most calls have one target
// or none: a third of what a snapshot allocated.
type jitKeptTargets struct {
	rpc, window int32
	first, runs int32
	n           int16
	generic     bool
}

// jitKeptTarget is a target a gather found of a call (jitRegTargets' k-th
// site, object and closure).
type jitKeptTarget struct {
	site ssa.CallSite
	obj  Object
	cl   *closure
}

// jitKeptRuns are the runs of a snapshot's keptLists, by list in
// jitSnapLens' order, from and to, of what finding a call's targets
// appended to the keep (cut).
type jitKeptRuns struct {
	from, to [8]int32
}

// jitLoopFact is what ForEach reads of the i-th of the learning's native
// calls, a loop's: its built-in's kind (jitLoopKind), the index of its
// typed arrays' prototype among the realm's, and its cbLeft.
type jitLoopFact struct {
	i           int
	kind, typed int
	obj, proto  Object
	cbLeft      bool
}

// jitWalkData is the root's of the inline sites' family: why its compile
// asks them on the goroutine (eager), or the closures its gathers' asking
// looked at (nodes, by closure) -- the callees it took among them, in the
// order it took them (order) -- and what of the heap and the runtime's an
// answer reads, as the gather found it.
type jitWalkData struct {
	eager jitWalkEager
	// nodes are found by a search while they are few, by byCl past
	// jitWalkFew.
	nodes []*jitWalkNode
	// sharecheck: a node is the template's, and keeps a callee for each
	// function whose captures may be its own.
	byCl  map[*closure]*jitWalkNode
	order []*jitWalkNode
	// counts are jitCountedCallee's answers of the closures the gather's
	// asking asked them of (jitRegCallColdOf).
	// sharecheck: calls are counted by the template's code.
	counts map[*closure]bool
	// noInline, global and rootFn are the test's switch of what is never
	// inlined, the realm's global object and the compile's own function.
	noInline func(*bytecode.Function) bool
	global   Value
	rootFn   *bytecode.Function
	// closures marks a compile whose function makes closures, whose
	// builder may inline the calls of what its callees are given
	// (jitRegMakesClosures): a callee's loop does not refuse it there.
	closures bool
	// missed marks a compile whose derivation took a callee its gathers
	// did not (calleeOf).
	missed bool
	// notGathered counts the callees the build would have inlined that the
	// walk prepared and did not gather, its budget run out before them
	// (take): not inlined.
	notGathered int
	// found are the targets a snapshot's discover has found so far, which
	// it keeps at their count when it is done (keptTargets), in the
	// runtime's room (keptFound): grown a target at a time, each
	// snapshot's had been grown again as large.
	found []jitKeptTarget
}

// jitWalkNode is a closure the asking looked at: its key, its register
// code as the gather found it (reg, nil for none yet, and rc, its
// function's), what an answer reads of it, and its learning (e, scratch
// where the runtime has none, made for the gather); and, of one taken
// (taken), its snapshot, of each of its functions the compile knows by its
// object where they may capture different bindings (apart), the first the
// node's own and any others more.
type jitWalkNode struct {
	jitWalkCallee
	more []*jitWalkCallee
	// apart is jitApart's answer as the node was made.
	apart bool
	cl    *closure
	// own is its register code's estimated V8 bytecode size
	// (jitcompile.InlineSize), inlined how many bytes its code inlined
	// (jitRegInlinedOf).
	own     int
	inlined int
	key     jitKey
	reg     *regCode
	rc      *bytecode.RegCode
	e       *jitEntry
	scratch bool
	// inl is what its register code, reg's, alone decides of its inlining
	// (jitRegInlineabilityOf), which an answer naming it gives the build.
	inl ir.Inlineability
	// readsArgs and forwards are jitRegReadsArguments' and jitRegForwards'
	// answers; mega and seenMega
	// jitMegaGetter's before and after its seen feedback was taken
	// (jitRegSeenInlined, megaOf), seen once an answer inlining it took it.
	readsArgs, forwards, argsDone bool
	// notForwarded are the questions of its inlining with a call's
	// arguments that the gather answered no to (forwardsInline).
	notForwarded             []jitForwardAsk
	megaDone, mega, seenMega bool
	seen                     bool
	// merged marks one whose learning its seen feedback changed
	// (JITGoroutineTimes' UntakenLearned, where no derivation takes it).
	merged bool
	// h and cached are the hints its program is lowered with and the
	// runtime's programs of them (jitRegHintsCopy); got what the worker
	// lowered; prog the program the asking on the runtime's goroutine
	// lowered it to, where it asked a site that inlines it (askedAnew).
	h      jitcompile.Hints
	cached *jitLowered
	got    jitLowered
	prog   *ir.Program
	// taken marks one the gather took; touched one a derivation read
	// anything of, whose entry the finish makes.
	taken, touched bool
	// refused is whether the build refuses it for its program, where the
	// walk has the program (refusedByProgram): 0 not yet asked, 1 not, 2
	// refused.
	refused int8
}

// jitWalkCallee is a node's function as a compile inlines it: n the node,
// nil for a node's own not yet used; callee the function, 0 where the node's
// functions are alike or it is known by its code; and its snapshot, s.
type jitWalkCallee struct {
	n      *jitWalkNode
	s      *jitSnapshot
	callee Object
	// shares marks one whose snapshot is another's of the node's, which
	// asked nothing that this function's captured bindings answer otherwise
	// (alike).
	shares bool
	// level is how many callees deep its snapshot is, 0 for one its
	// register code refuses to inline (inl), which no snapshot of its asks
	// anything of.
	level int
}

// decided reports whether a derivation has taken x's snapshot
// (jitSnapData's decided).
func (x *jitWalkCallee) decided() bool { return x.s != nil && x.s.d.decided }

// find is n's callee of the function callee, nil for none.
func (n *jitWalkNode) find(callee Object) *jitWalkCallee {
	if !n.apart {
		callee = 0
	}
	if n.n != nil && n.jitWalkCallee.callee == callee {
		return &n.jitWalkCallee
	}
	for _, x := range n.more {
		if x.callee == callee {
			return x
		}
	}
	return nil
}

// of is n's callee of the function callee, made at its first ask.
func (n *jitWalkNode) of(callee Object) *jitWalkCallee {
	if x := n.find(callee); x != nil {
		return x
	}
	if !n.apart {
		callee = 0
	}
	x := &n.jitWalkCallee
	if n.n != nil {
		x = &jitWalkCallee{}
		n.more = append(n.more, x)
	}
	x.n, x.callee = n, callee
	return x
}

// callees calls f with each callee of n's.
func (n *jitWalkNode) callees(f func(*jitWalkCallee)) {
	if n.n != nil {
		f(&n.jitWalkCallee)
	}
	for _, x := range n.more {
		f(x)
	}
}

// inlineProgram is the program n's callee is inlined as, where the walk
// has it -- the one the asking on the runtime's goroutine lowered it to
// (prog) -- or nil; and whether lowering it failed.
func (n *jitWalkNode) inlineProgram() (*ir.Program, bool) {
	return n.prog, false
}

// refusedByProgram reports whether the build refuses n's callee for its
// program, where the walk has it (inlineProgram): its lowering failed,
// or the build's own tests of a program refuse it -- ssa.NeverInlined,
// and, but where the compile's function makes closures, whose build may
// inline what its callees are given (ssa.InlineCallsGiven), ssa.InlineCalls
// -- so that the walk spends none of its budget on it.
func (n *jitWalkNode) refusedByProgram(closures bool) bool {
	if n.refused == 0 {
		n.refused = 1
		if p, failed := n.inlineProgram(); failed || p != nil && ssa.NeverInlined(p) {
			n.refused = 2
		} else if p != nil && !closures {
			if _, ok := ssa.InlineCalls(p); !ok {
				n.refused = 2
			}
		}
	}
	return n.refused == 2
}

// jitWalkFew is how many nodes a compile's are found among by a search,
// past which they are found by a map (jitWalkData's byCl).
const jitWalkFew = 16

// lookup is cl's node, nil for none.
func (w *jitWalkData) lookup(cl *closure) *jitWalkNode {
	if w.byCl != nil {
		return w.byCl[cl]
	}
	for _, n := range w.nodes {
		if n.cl == cl {
			return n
		}
	}
	return nil
}

// add keeps n among w's nodes.
func (w *jitWalkData) add(n *jitWalkNode) {
	w.nodes = append(w.nodes, n)
	switch {
	case w.byCl != nil:
		w.byCl[n.cl] = n
	case len(w.nodes) > jitWalkFew:
		w.byCl = make(map[*closure]*jitWalkNode, 2*len(w.nodes))
		for _, x := range w.nodes {
			w.byCl[x.cl] = x
		}
	}
}

// node is cl's node, or a miss.
func (w *jitWalkData) node(cl *closure, depth int) *jitWalkNode {
	if n := w.lookup(cl); n != nil {
		n.touched = true
		return n
	}
	w.missed = true
	panic(jitSnapMiss{snapInline, 0, depth})
}

// asked reports whether c, a node's snapshot, was taken by a derivation:
// its questions asked, or left unasked, once.
func (w *jitWalkData) asked(c *jitSnapshot) bool {
	if w == nil {
		return true
	}
	return !c.d.node || c.d.decided
}

// askedAnew makes c, a snapshot the asking on the runtime's goroutine asked
// of a feedback of cl's (nestReg), its call's callee's, cl's node's, its
// program p, lowered for kind; nothing where cl is none's.
func (w *jitWalkData) askedAnew(cl *closure, callee Object, c *jitSnapshot, p *ir.Program, kind jitLowerKind) {
	if w == nil {
		return
	}
	n := w.lookup(cl)
	if n == nil {
		return
	}
	if !n.taken {
		n.taken = true
		w.order = append(w.order, n)
	}
	c.d.decided = true
	x := n.of(callee)
	old := x.s
	x.s, n.e, n.scratch = c, c.fb.e, false
	if old != nil {
		// Those that share its snapshot, which is dropped, share this one.
		n.callees(func(y *jitWalkCallee) {
			if y.s == old {
				y.s = c
			}
		})
	}
	if kind == jitLowerInline {
		n.prog = p
	}
}

// fact is cl's node, made at its first ask, of what an answer reads of it
// besides its megamorphic getters (megaOf) and its arguments (argsOf), of
// r, the compile's s's.
func (w *jitWalkData) fact(r *Runtime, s *jitSnapshot, cl *closure) *jitWalkNode {
	if n := w.lookup(cl); n != nil {
		return n
	}
	js := r.jitState()
	n := &jitWalkNode{cl: cl, apart: jitApart(cl), key: r.jitRegKeyOf(cl), reg: cl.reg, rc: cl.fn.RegCompiled(), inlined: r.jitRegInlinePrice(s.fb.keep().cl, cl)}
	n.e = js.regLearned[n.key]
	rc, e := n.rc, n.e
	if n.reg != nil && n.reg.rc != nil {
		rc = n.reg.rc
	}
	if n.e == nil {
		n.e, n.scratch = js.jitLearnedScratch(n.key), true
	}
	n.inl = jitRegInlineabilityOf(cl, rc, e)
	w.add(n)
	return n
}

// argsOf takes, once, whether n's function reads its arguments alone and
// whether it hands them on (jitRegReadsArguments, jitRegForwards), which an
// answer asks of a callee that keeps its arguments.
func (n *jitWalkNode) argsOf() {
	if n.argsDone {
		return
	}
	n.argsDone = true
	if n.cl.closureCode != nil {
		n.readsArgs, n.forwards = jitRegReadsArguments(n.cl), jitRegForwards(n.cl)
	}
}

// megaOf takes, once, n's megamorphic getters' answer (jitMegaGetter)
// before and after what its caches have seen is taken into its learning,
// as an answer inlining it takes it (jitRegSeenInlined), which it takes
// here, k the compile's root feedback: into a runtime's entry, the
// compile's asking takes it no more; into a scratch one, the asking of a
// site that inlines it on the runtime's goroutine takes it into the entry
// it makes (askedAnew).
func (n *jitWalkNode) megaOf(r *Runtime, k *jitFeedback) {
	if n.megaDone {
		return
	}
	n.megaDone = true
	if n.reg == nil {
		return
	}
	c := n.cl
	n.mega = r.jitMegaGetterIn(c, n.reg, n.e)
	n.seenMega = n.mega
	// sharecheck: what the caches have seen is the template's, taken once for
	// all its functions, as jitRegSeenInlined takes it; found where it was not
	// taken, it is missed (TestJITSnapshotWalkMissesNothing).
	if n.seen = slices.Contains(k.regSeen, c); !n.seen {
		if !n.scratch {
			k.regSeen = append(k.regSeen, c)
		}
		was := jitPolyWeight(n.e)
		jitSeenFeedbackInto(n.e, n.reg.rc, c.ic, c.names, r.jitDeepAddFrom)
		if n.merged = jitPolyWeight(n.e) != was; n.merged {
			// What it learned changed: its answer after, of that.
			n.seenMega = r.jitMegaGetterIn(c, n.reg, n.e)
		}
	}
}

// gatherInline is the family's gather of s, fb's snapshot: what ForEach
// reads of fb's learning, the targets' facts of its loops' callbacks.
func gatherInline(s *jitSnapshot, fb *jitRegFeedback) {
	d := &s.d.inline
	*d = jitInlineData{}
	root := s.root
	r := fb.fb.r
	t := &s.d.calls.tg
	if root.walk == nil {
		// Made at the compile's first gather, the root's.
		w := &jitWalkData{counts: map[*closure]bool{}, noInline: r.jitTest.noInline, global: r.globalThis, rootFn: fb.fb.keep().fn,
			closures: jitRegMakesClosures(fb.rc)}
		root.walk = w
		if jitSnapNodesBlocked() != 0 {
			root.walkEager(jitWalkBlocked)
		}
	}
	w := root.walk
	if !t.gathered {
		// Asked at the PCs, on the runtime's goroutine (inlineAskedAt):
		// the function's own, its compile's.
		if s == root && w.eager == jitWalkDerived {
			why := jitWalkSites
			if fb.rc.Typed {
				why = jitWalkTyped
			}
			s.walkEager(why)
		}
		return
	}
	if w.eager != jitWalkDerived {
		return
	}
	if s.depth >= jitSnapInlineDepth() {
		// As deep as the builder inlines: none of its inline sites asked.
		d.deep = true
		return
	}
	d.derives = true
	if cl := fb.fb.cl; cl != nil {
		for _, v := range cl.consts {
			if v.templateID() != 0 {
				if d.templates == nil {
					d.templates = map[Value]*closure{}
				}
				d.templates[v] = r.templateOf(v)
			}
		}
	}
	l := fb.fb.e
	for i := range l.nativeCalls {
		x := &l.nativeCalls[i]
		if !x.forEach || !x.cb.set() || x.dead() && !x.retirable() {
			continue
		}
		// Each read once, as the worker's question reads them
		// (jitForEachOf): alive, held from here (t.target's facts), or by
		// its code (target).
		cb, cbObj, _ := x.target()
		obj, proto := x.object(), x.typedProto()
		if cb == nil || obj == 0 {
			continue
		}
		f := jitLoopFact{i: i, kind: r.jitLoopKind(obj), typed: slices.Index(r.typedArrayProtos[:], proto), obj: obj, proto: proto, cbLeft: x.cbLeft}
		d.loops = append(d.loops, f)
		if jitRegSiteAtTop(l, int(x.pc)) && !slices.Contains(d.atTop, x.pc) {
			d.atTop = append(d.atTop, x.pc)
		}
		if cb.reg != nil && f.kind != 0 {
			// The callback's facts and link, which its call site reads
			// (jitCallCtx's callSite), of its argument count.
			argc := 3
			switch f.kind & abi.LoopKindMask {
			case abi.LoopReduce:
				argc = 4
			case abi.LoopSort:
				argc = 2
			}
			t.target(s, r, cbObj, cb, cb.reg, argc)
			if tm := (*closure)(x.tmpl); tm != nil && !x.byCode {
				// Its template's too, which it names once learned by its
				// code (jitLearnedByCode).
				t.target(s, r, 0, tm, tm.reg, argc)
			}
		}
	}
}

// jitWalkCandidate is a call site in a gathered snapshot whose inlineable
// callee(s) may be gathered, ordered by the inliner's own rank
// (ssa.InlineRank, which orders ssa's candidates) and admitted against the
// inliner's own budget (jitWalkBudget).
type jitWalkCandidate struct {
	ssa.InlineRank
	parent        *jitSnapshot
	targets       [jitCallTargets]*jitWalkCallee
	ntargets      int8
	known         bool
	own           int32
	depth         int32
	allSmallOrNum bool
}

// before reports whether x is taken before y, as the inliner takes its
// candidates.
func (x *jitWalkCandidate) before(y *jitWalkCandidate) bool {
	return x.InlineRank.Before(&y.InlineRank)
}

// jitWalkQueue is a min-heap of jitWalkCandidate ordered by before.
type jitWalkQueue struct {
	cands []jitWalkCandidate
	heap  []int32
	seq   int32
}

// push adds c to the queue, numbered in the order offered.
func (q *jitWalkQueue) push(c jitWalkCandidate) {
	c.Seq = q.seq
	q.seq++
	q.cands = append(q.cands, c)
	q.heap = append(q.heap, int32(len(q.cands)-1))
	for i := len(q.heap) - 1; i > 0; {
		up := (i - 1) / 2
		if !q.cands[q.heap[i]].before(&q.cands[q.heap[up]]) {
			break
		}
		q.heap[i], q.heap[up] = q.heap[up], q.heap[i]
		i = up
	}
}

// pop takes the candidate taken first, by its index in cands.
func (q *jitWalkQueue) pop() int32 {
	top := q.heap[0]
	n := len(q.heap) - 1
	q.heap[0] = q.heap[n]
	q.heap = q.heap[:n]
	for i := 0; ; {
		l, best := 2*i+1, i
		if l < n && q.cands[q.heap[l]].before(&q.cands[q.heap[best]]) {
			best = l
		}
		if r := l + 1; r < n && q.cands[q.heap[r]].before(&q.cands[q.heap[best]]) {
			best = r
		}
		if best == i {
			break
		}
		q.heap[i], q.heap[best] = q.heap[best], q.heap[i]
		i = best
	}
	return top
}

// jitWalkBudget is the inliner's budget (ssa's inlineBudget), by its
// bounds: what the walk has gathered, counted as the inliner counts what
// it inlines -- a small callee's size apart, up to MaxInlineSmallTotal,
// any other's against MaxInlineTotal with InlineReserve to spare, while
// less than MaxInlineAbsolute is inlined. A callee the walk gathers that
// the build turns away spends it all the same, so that the walk may run
// out before a callee the build would inline: one it prepared and did
// not gather, which the build then does not inline (jitInlineSnap's
// take).
type jitWalkBudget struct {
	inlined, smalls int
}

// fits reports whether the budget admits c, as the inliner's fits does.
func (b *jitWalkBudget) fits(c *jitWalkCandidate) bool {
	if c.allSmallOrNum && b.smalls < ssa.MaxInlineSmallTotal {
		return true
	}
	return b.inlined < ssa.MaxInlineAbsolute && b.inlined+int(c.Size)*ssa.InlineReserve/10 <= ssa.MaxInlineTotal
}

// charge counts c gathered, as the inliner's charge counts a callee
// inlined: its own size, apart where it is small.
func (b *jitWalkBudget) charge(c *jitWalkCandidate) {
	if c.Small && b.smalls < ssa.MaxInlineSmallTotal {
		b.smalls += int(c.own)
		return
	}
	if c.allSmallOrNum && b.smalls < ssa.MaxInlineSmallTotal && b.inlined+int(c.Size)*ssa.InlineReserve/10 > ssa.MaxInlineTotal {
		b.smalls += int(c.own)
		return
	}
	b.inlined += int(c.own)
}

// exhausted reports whether the budget admits nothing more.
func (b *jitWalkBudget) exhausted() bool {
	return b.smalls >= ssa.MaxInlineSmallTotal && b.inlined >= ssa.MaxInlineTotal
}

// gatherNodes takes, for s, the root of fb's compile, once its asking is
// done (jitRegSnapshotOf), the callees its snapshots' inline sites may
// inline (discover), bounded by the inliner's own budget in its priority
// order: direct callees of each gathered snapshot are prepared so
// deriveInline can offer them, while only callees admitted by the inliner's
// budget have their own snapshots gathered and discovered.
func (s *jitSnapshot) gatherNodes(fb *jitRegFeedback) {
	w := s.walk
	if w == nil || w.eager != jitWalkDerived {
		return
	}
	r := fb.fb.r
	js := r.jitState()
	w.found = js.keptFound[:0]
	var q jitWalkQueue
	var budget jitWalkBudget
	var nestBuf []int32
	var direct []*jitSnapshot
	discoverSnap := func(c *jitSnapshot, freq float64, known bool, loops int32) {
		d := &c.d.inline
		if !d.derives || d.discovered || c.d.dropped {
			return
		}
		d.discovered = true
		nestBuf, direct = c.discover(r, &q, freq, known, loops, nestBuf, direct)
		if d.derives {
			d.keptTargets = slices.Clone(w.found)
		}
		clear(w.found)
		w.found = w.found[:0]
	}
	// Discover the root and any snapshots already made during askReg (such
	// as accessors via nestReg), plus any snapshots added by nestReg or
	// direct gathers (ForEach callbacks, made closure templates) below.
	nodeIdx := 0
	drainNodes := func() {
		for w.eager == jitWalkDerived {
			if nodeIdx < len(s.nodes) {
				c := s.nodes[nodeIdx]
				nodeIdx++
				if !c.d.inline.discovered {
					discoverSnap(c, 1, true, 0)
				}
				continue
			}
			if len(direct) != 0 {
				c := direct[0]
				direct = direct[1:]
				if !c.d.inline.discovered {
					discoverSnap(c, 1, true, 0)
				}
				continue
			}
			break
		}
	}
	drainNodes()
	for len(q.heap) > 0 && w.eager == jitWalkDerived {
		if budget.exhausted() {
			break
		}
		cand := q.cands[q.pop()]
		if !budget.fits(&cand) {
			continue
		}
		gathered := false
		for k := range int(cand.ntargets) {
			n := cand.targets[k]
			wasNil := n.s == nil
			cs := cand.parent.gatherNode(r, n, int(cand.depth))
			if w.eager != jitWalkDerived {
				break
			}
			if wasNil && n.s != nil && !n.shares {
				gathered = true
			}
			if cs != nil {
				discoverSnap(cs, cand.Freq, cand.known, cand.Loops)
			}
			drainNodes()
		}
		if gathered {
			budget.charge(&cand)
		}
	}
	js.keptFound, w.found = w.found, nil
}

// discover asks s's inline sites, by register pc, as far as Inline decides
// before it lowers (jitInlinePrefix), of the gathers' copies, on the
// runtime's goroutine, preparing each direct callee so deriveInline can
// offer it (prepareNode) and enqueuing inlineable candidates on q in the
// inliner's order; loops' callbacks and templates of closures made by the
// root are gathered directly.
func (s *jitSnapshot) discover(r *Runtime, q *jitWalkQueue, parentFreq float64, parentKnown bool, parentLoops int32, nestBuf []int32, direct []*jitSnapshot) ([]int32, []*jitSnapshot) {
	ctx := *s.callCtx()
	ctx.p = nil
	src := &jitInlineSnap{s: s, gather: true}
	w := s.root.walk
	rc := s.rc
	calls := 0
	for _, wi := range rc.Code {
		switch wi.Op() {
		case bytecode.RCallW, bytecode.RCallMW, bytecode.RNewW, bytecode.RCallWT, bytecode.RCallMWT:
			calls++
		}
	}
	s.d.inline.kept = make([]jitKeptTargets, 0, calls)
	if calls != 0 {
		nestBuf = jitcompile.LoopNesting(rc, nestBuf)
	}
	canRecurse := s.depth < jitSnapInlineDepth()
	enqueue := func(rpc int, construct bool, nodes []*jitWalkCallee) {
		if !canRecurse || len(nodes) == 0 {
			return
		}
		var cand jitWalkCandidate
		cand.parent = s
		cand.depth = int32(s.depth + 1)
		cand.Construct = construct
		cand.Small = true
		cand.allSmallOrNum = true
		for _, x := range nodes {
			if x == nil {
				continue
			}
			n := x.n
			if n.rc == nil || !(n.inl == ir.Inlineable || n.inl == ir.LoopTooLarge && w.closures) || n.refusedByProgram(w.closures) {
				continue
			}
			cand.targets[cand.ntargets] = x
			cand.ntargets++
			cand.own += int32(n.own)
			tot := n.own + n.inlined
			cand.Size += int32(tot)
			if tot > ssa.MaxInlineSmall {
				cand.Small = false
			}
			if n.own > ssa.MaxInlineSmallNumbers {
				cand.allSmallOrNum = false
			}
		}
		if cand.ntargets == 0 {
			return
		}
		localLoops := int32(0)
		if rpc < len(nestBuf) {
			localLoops = nestBuf[rpc]
		}
		cand.Loops = parentLoops + localLoops
		local, counted := s.d.native.frequencyAt(rpc)
		if !counted {
			local = 1
			if localLoops > 0 {
				local = math.Inf(1)
			}
		}
		switch {
		case s == s.root:
			cand.Freq, cand.known = local, counted
		case counted && local == 0:
			cand.Freq, cand.known = 0, parentKnown
		case parentFreq == 0:
			cand.Freq, cand.known = 0, parentKnown
		default:
			cand.Freq, cand.known = parentFreq*local, parentKnown && counted
		}
		if ssa.TooSeldom(cand.Freq, cand.known) {
			// Made too seldom for the inliner to offer it.
			return
		}
		q.push(cand)
	}
	var polyBuf [jitCallTargets]*jitWalkCallee
	for rpc, wi := range rc.Code {
		switch wi.Op() {
		case bytecode.RCallW, bytecode.RCallMW, bytecode.RNewW, bytecode.RCallWT, bytecode.RCallMWT:
		default:
			continue
		}
		if h := r.jitTest.snapWalked; h != nil {
			h(s, rpc)
		}
		pre, t, ok := jitInlineCall(&ctx, rpc, src)
		if w.eager != jitWalkDerived {
			return nestBuf, direct
		}
		if ok && t.n == 1 && !t.generic {
			if pre, ok := jitInlineTarget(&ctx, src, pre, &t, 0); ok {
				n := s.prepareNode(r, pre.cl, jitInlineCallee(&pre))
				if w.eager != jitWalkDerived {
					return nestBuf, direct
				}
				if n != nil {
					polyBuf[0] = n
					enqueue(rpc, pre.construct, polyBuf[:1])
				}
			}
		} else if pres, n, ok := jitInlinePolyOf(&ctx, src, pre, &t, ok); ok {
			// A call of several, each that may be inlined (InlineTargets).
			m := 0
			for _, pre := range pres[:n] {
				if pre.cl == nil {
					continue
				}
				nd := s.prepareNode(r, pre.cl, jitInlineCallee(&pre))
				if w.eager != jitWalkDerived {
					return nestBuf, direct
				}
				if nd != nil {
					polyBuf[m] = nd
					m++
				}
			}
			enqueue(rpc, pre.construct, polyBuf[:m])
		}
	}
	for _, f := range s.d.inline.loops {
		l := s.d.calls.tg.learned
		if f.i < len(l.nativeCalls) {
			if cb, o, byCode := l.nativeCalls[f.i].target(); cb != nil && cb.reg != nil {
				if byCode {
					o = 0
				}
				n := s.prepareNode(r, cb, o)
				if w.eager != jitWalkDerived {
					return nestBuf, direct
				}
				if n != nil && canRecurse {
					if n.n.inl == ir.Inlineable || n.n.inl == ir.LoopTooLarge && w.closures {
						if cs := s.gatherNode(r, n, s.depth+1); cs != nil {
							direct = append(direct, cs)
						}
						if w.eager != jitWalkDerived {
							return nestBuf, direct
						}
					}
				}
			}
		}
	}
	if s == s.root {
		for _, wi := range rc.Code {
			if t, _ := jitCalledTemplate(r, rc, s.d.calls.cl, wi); t != nil {
				t.fn.RegCode()
				n := s.prepareNode(r, t, 0)
				if w.eager != jitWalkDerived {
					return nestBuf, direct
				}
				if n != nil && canRecurse && (n.n.inl == ir.Inlineable || n.n.inl == ir.LoopTooLarge && w.closures) {
					if cs := s.gatherNode(r, n, s.depth+1); cs != nil {
						direct = append(direct, cs)
					}
					if w.eager != jitWalkDerived {
						return nestBuf, direct
					}
				}
			}
		}
	}
	return nestBuf, direct
}

// jitInlineCallee is the function of a target pre decided, 0 where the call
// checks its code alone.
func jitInlineCallee(pre *jitInlinePre) Object {
	if pre.site.ByCode != 0 {
		return 0
	}
	return pre.o
}

// prepareNode prepares cl's lightweight walk node for deriveInline, and is
// its callee of the function callee: its seen feedback taken (megaOf), its
// arguments facts (argsOf), and the hints its program is lowered of copied,
// without allocating or gathering its snapshot until the inliner's budget
// admits it (gatherNode). A parked callee has the compile's inline sites
// asked on the runtime's goroutine.
func (s *jitSnapshot) prepareNode(r *Runtime, cl *closure, callee Object) *jitWalkCallee {
	root := s.root
	w := root.walk
	n := w.fact(r, root, cl)
	if n.rc == nil {
		return n.of(callee)
	}
	k := root.fb.keep()
	if n.taken {
		return s.prepareCallee(n.of(callee))
	}
	if r.jitState().regParked[n.key] != nil {
		root.walkEager(jitWalkParked)
		return nil
	}
	n.taken = true
	n.own = jitcompile.InlineSize(n.rc)
	w.order = append(w.order, n)
	n.megaOf(r, k)
	n.argsOf()
	_, n.h, n.cached = r.jitRegHintsCopy(cl, n.rc)
	return s.prepareCallee(n.of(callee))
}

// prepareCallee is x, its snapshot the one the asking made of it already, of
// a site asked on the runtime's goroutine (an accessor's, nestReg), if it
// did.
func (s *jitSnapshot) prepareCallee(x *jitWalkCallee) *jitWalkCallee {
	if x.s != nil {
		return x
	}
	n, root := x.n, s.root
	// Of no call's arguments: a forwarder inlined with them is none of the
	// walk's (jitWalkForwarder).
	key := jitSnapCallee{cl: n.cl, fn: n.cl.fn, root: root.fb.keep(), callee: x.callee}
	if old := root.callees[key]; old != nil {
		old.d.decided = true
		x.s, n.e, n.scratch = old, old.fb.e, false
		if old.p != nil {
			n.prog = old.p
		}
	}
	return x
}

// alike is a callee of n's whose snapshot answers for x's function too, or
// nil: one of another function of the template, whose captured bindings
// answer what its gathers asked of them as x's do -- the values read of them
// ahead of a call, an instanceof or a read (regDefined), and which of them
// hold typed arrays (jitUpvalueKind). All else a snapshot holds is the
// closure's. A callee known by its code asks the function someCaptures finds,
// and of an instanceof no captured constructor (InstanceOf).
func (n *jitWalkNode) alike(r *Runtime, x *jitWalkCallee) *jitWalkCallee {
	if !n.apart {
		return nil
	}
	var found *jitWalkCallee
	n.callees(func(y *jitWalkCallee) {
		if found != nil || y == x || y.shares || y.s == nil || y.s.rf == nil || y.s.rf.captured == nil {
			return
		}
		for k := range n.cl.fn.Upvalues {
			ka, oka := r.jitUpvalueKind(n.cl, y.callee, k)
			kb, okb := r.jitUpvalueKind(n.cl, x.callee, k)
			if ka != kb || oka != okb {
				return
			}
		}
		fb := jitFeedback{r: r, fn: n.cl.fn, cl: n.cl, callee: x.callee}
		f := jitRegFeedback{fb: &fb, rc: n.rc}
		for _, rpc := range *y.s.rf.captured {
			if (x.callee == 0) != (y.callee == 0) {
				if op := n.rc.Code[rpc].Op(); op == bytecode.RInstanceOf || op == bytecode.RInstanceOfNext {
					return
				}
			}
			reg := int(n.rc.Code[rpc-1].A())
			fb.callee = x.callee
			vx, okx := f.regDefined(int(rpc), reg)
			fb.callee = y.callee
			vy, oky := f.regDefined(int(rpc), reg)
			if okx != oky || vx != vy {
				return
			}
		}
		found = y
	})
	return found
}

// gatherNode allocates and gathers x's snapshot at depth, if not yet
// gathered, returning it for discovery (or nil if already gathered or
// refused by its register code).
func (s *jitSnapshot) gatherNode(r *Runtime, x *jitWalkCallee, depth int) *jitSnapshot {
	if x == nil || x.n.rc == nil {
		return nil
	}
	n := x.n
	root := s.root
	w := root.walk
	if !(n.inl == ir.Inlineable || n.inl == ir.LoopTooLarge && w.closures) {
		return nil
	}
	if x.s == nil {
		if y := n.alike(r, x); y != nil {
			x.s, x.shares = y.s, true
		}
	}
	if c := x.s; c != nil {
		// Already gathered: if it was gathered at max depth (deep) and is
		// now reached shallower, allow discovery now.
		if depth < c.depth {
			c.depth = depth
			x.level = depth
			if c.d.inline.deep && depth < jitSnapInlineDepth() {
				c.d.inline.deep = false
				c.d.inline.derives = c.d.calls.tg.gathered
				return c
			}
		}
		return nil
	}
	cl := n.cl
	k := root.fb.keep()
	x.level = depth
	key := jitSnapCallee{cl: cl, fn: cl.fn, root: k, callee: x.callee}
	// Its snapshot and its feedback, one allocation.
	m := &struct {
		s  jitSnapshot
		rs jitRegSnapshot
		f  jitRegFeedback
		fb jitFeedback
	}{}
	if jitGatheredCheck != nil {
		jitGatheredCheck(r.jit, n.key)
	}
	m.fb = jitFeedback{r: r, fn: cl.fn, cl: cl, callee: x.callee, e: n.e, root: k}
	m.f = jitRegFeedback{fb: &m.fb, rc: n.rc}
	f, cs := &m.f, &m.s
	if n.apart {
		f.captured = new([]int32)
	}
	cs.root, cs.fb, cs.depth = root, f.fb, x.level
	cs.d.node = true
	m.rs = jitRegSnapshot{s: cs, regs: len(n.rc.Code)}
	cs.reg = &m.rs
	x.s = cs
	root.callees[key] = cs
	cs.rf, cs.rc = f, n.rc
	cs.askOnceReg(f)
	cs.gather(f)
	tg := &cs.d.calls.tg
	if tg.gathered {
		tg.late(f)
		return cs
	}
	// Its calls' targets asked at its PCs (jitTargetsData's eager): lowered
	// here, and asked at them what the worker does not derive.
	r.jit.goroutineTimes.EagerLate++
	p, err := r.jitRegLower(cl, n.rc, jitLowerInline)
	if err != nil || ssa.NeverInlined(p) {
		return nil
	}
	n.prog = p
	f.p = p
	cs.bindProgram(p)
	cs.bind()
	cs.askPCs(f, 0)
	f.snapshotStatePCs(cs)
	return nil
}

// walkEager marks s's compile's inline sites asked on the runtime's
// goroutine, for why, and asks them at the PCs of the snapshots gathered
// before, whose derivations would have answered them: the function's,
// and the callees' the asking made (an accessor's, nestReg); a node's,
// its program not lowered, is dropped, asked anew where a site inlines it.
func (s *jitSnapshot) walkEager(why jitWalkEager) {
	w := s.walk
	if w.eager != jitWalkDerived {
		return
	}
	w.eager = why
	if r := s.d.rt; r != nil && r.jit != nil {
		e := &r.jit.goroutineTimes
		switch why {
		case jitWalkForwarder:
			e.EagerForwarders++
		case jitWalkParked:
			e.EagerParked++
		case jitWalkTyped:
			e.EagerTyped++
		case jitWalkSites:
			e.EagerSites++
		}
	}
	for _, c := range s.nodes {
		d := &c.d.inline
		if !d.derives {
			continue
		}
		d.derives, d.kept, d.keptTargets, d.keptRuns = false, nil, nil, nil
		if c.p == nil || c.rf == nil {
			c.d.dropped = true
			continue
		}
		c.askPCs(c.rf, jitInlineMethods)
		// The learning as those questions left it (jitTargetsData's late).
		c.rf.snapshotStatePCs(c)
	}
}

// inlineAskedAt is which of the inline sites' methods the asking asks at
// the program's instruction pc of s, on the runtime's goroutine: all of
// them where its answers are not derived (jitInlineData's derives), but
// for a snapshot as deep as the builder inlines.
func inlineAskedAt(s *jitSnapshot, pc int) uint64 {
	if s.d.inline.derives || s.d.inline.deep {
		return 0
	}
	return jitInlineMethods
}

// deriveInline puts s's answers of the inline sites' methods, at every PC
// whose op asks each, in the asking's order of the methods there, from
// what the gathers took; their effects appended to the snapshot's sink.
func deriveInline(s *jitSnapshot) {
	if !s.d.inline.derives || s.p == nil {
		return
	}
	q := s.callCtx()
	src := &jitInlineSnap{s: s}
	sink := s.sinkOf()
	a := &s.a
	for pc, op := range s.ops {
		asks := jitSnapAsks[op] & jitInlineMethods
		for asks != 0 {
			m := jitSnapMethod(bits.TrailingZeros64(asks))
			asks &= asks - 1
			at := int64(pc)
			before := s.begin(sink)
			switch m {
			case snapCalledClosure:
				r0, r1, r2 := jitCalledClosureOf(q, pc, src)
				eff := s.endDerived(sink, before)
				if h := s.d.asked; h != nil {
					h(s, m, at, r2, []any{r0, r1, r2})
				}
				if r2 || eff != 0 {
					a.CalledClosure.reserve(s, m)
					a.CalledClosure.put(at, eff, r2, jitSnapAnsCalledClosure{r0: r0, r1: r1, r2: r2})
				}
			case snapInline:
				r0, r1 := jitInlineOf(q, pc, src)
				eff := s.endDerived(sink, before)
				if h := s.d.asked; h != nil {
					h(s, m, at, r1, []any{r0, r1})
				}
				if r1 || eff != 0 {
					a.Inline.reserve(s, m)
					a.Inline.put(at, eff, r1, jitSnapAnsInline{r0: r0, r1: r1})
				}
			case snapInlineTargets:
				r0 := jitInlineTargetsOf(q, pc, src, nil)
				eff := s.endDerived(sink, before)
				if h := s.d.asked; h != nil {
					h(s, m, at, r0 != nil, []any{r0})
				}
				if r0 != nil || eff != 0 {
					a.InlineTargets.reserve(s, m)
					a.InlineTargets.put(at, eff, r0 != nil, jitSnapAnsInlineTargets{r0: r0})
				}
			case snapForEach:
				r0, r1 := jitForEachOf(q, pc, src)
				eff := s.endDerived(sink, before)
				if h := s.d.asked; h != nil {
					h(s, m, at, r1, []any{r0, r1})
				}
				if r1 || eff != 0 {
					a.ForEach.reserve(s, m)
					a.ForEach.put(at, eff, r1, jitSnapAnsForEach{r0: r0, r1: r1})
				}
			}
		}
	}
}

// finishInline is the family's finish of s, the compile's root, for its
// nodes, before what the later finishes write into what they learned
// (jitFinishEntries): the entry of each callee a derivation read that had
// learned nothing, made of what its gather took into its scratch one, and
// the programs the worker lowered, kept as the runtime's where they are of
// its hints still (regKeepLoweredAt).
func finishInline(s *jitSnapshot) {
	if s != s.root || s.walk == nil {
		return
	}
	w := s.walk
	r := s.d.rt
	if r.jit == nil {
		return
	}
	js := r.jit
	t := &js.goroutineTimes
	if w.missed {
		t.CalleeMisses++
	}
	js.notGathered += w.notGathered
	for _, n := range w.order {
		took := false
		n.callees(func(x *jitWalkCallee) {
			if x.s == nil {
				return
			}
			took = took || x.decided()
			if x.shares {
				return
			}
			t.GatheredCallees++
			if x.decided() {
				t.TakenCallees++
			}
		})
		switch {
		case took:
		case n.merged && !n.scratch:
			t.UntakenLearned++
		}
		if n.scratch && n.touched {
			if l := js.regLearned[n.key]; l == nil {
				js.regLearnedAdopt(n.key, n.e)
			} else {
				// Made meanwhile: the callee's targets' appends written into
				// it, its seen feedback taken anew.
				n.callees(func(x *jitWalkCallee) {
					if x.s != nil {
						if tg := &x.s.d.calls.tg; tg.live == n.e {
							tg.live = l
						}
					}
				})
				if n.reg != nil {
					r.jitRegSeenFeedback(n.cl, n.reg)
				}
			}
		}
		if slices.Contains(n.got.done[:], true) {
			r.regKeepLoweredAt(n.cl, n.rc, &n.h, &n.got)
		}
	}
}

// askPCs asks fb, at each of s's program's PCs, the methods the register
// feedback has of its op that the worker does not derive, those the
// families ask there all the same (jitSnapAskedAt), and those of also.
func (s *jitSnapshot) askPCs(fb *jitRegFeedback, also uint64) {
	for pc, op := range s.ops {
		asks := jitSnapAsks[op] & (jitRegSnapMethods&^jitRegSnapStatePC&^jitSnapDerived | also)
		for _, at := range jitSnapAskedAt {
			asks |= at(s, pc) & jitSnapAsks[op]
		}
		for asks != 0 {
			m := jitSnapMethod(bits.TrailingZeros64(asks))
			asks &= asks - 1
			if ask := jitRegSnapAskers[m]; ask != nil {
				ask(s, fb, pc)
			}
		}
	}
}

// jitPolyWeight is how much e's learning of its property sites' shapes
// holds (jitLearned's poly), which taking what a callee's caches have seen
// grows (jitSeenFeedbackInto) where it learns anything.
func jitPolyWeight(e *jitEntry) int {
	n := len(e.poly)
	for i := range e.poly {
		n += len(e.poly[i].cases) + len(e.poly[i].adds)
	}
	return n
}

// jitInlineSnap is the snapshot s's source of the inline sites' answers
// (jitInlineSrc): what its gathers and its root's took; of its gather's
// asking by register pc (discover) where gather says, which reads the
// closures it looks at on the runtime's goroutine.
type jitInlineSnap struct {
	s      *jitSnapshot
	gather bool
}

func (q jitInlineSnap) w() *jitWalkData { return q.s.root.walk }

// fact is cl's node: made at the gather, looked up at the derivation.
func (q jitInlineSnap) fact(cl *closure) *jitWalkNode {
	if q.gather {
		return q.w().fact(q.s.d.rt, q.s.root, cl)
	}
	return q.w().node(cl, q.s.depth)
}

func (q jitInlineSnap) forward(int) (ssa.InlineSite, bool, bool) {
	// No forwarded callee's snapshot is derived (jitWalkForwarder).
	return ssa.InlineSite{}, false, false
}

func (q jitInlineSnap) callee() bool               { return q.s != q.s.root }
func (q jitInlineSnap) rootFn() *bytecode.Function { return q.w().rootFn }

func (q jitInlineSnap) frequency(pc int) (float64, bool) {
	if q.gather {
		return q.s.d.native.frequencyAt(pc)
	}
	return q.s.d.native.frequency(pc)
}

func (q jitInlineSnap) noInlined(fn *bytecode.Function) bool {
	n := q.w().noInline
	return n != nil && n(fn)
}

func (q jitInlineSnap) megaGetter(cl *closure) bool {
	n := q.fact(cl)
	if q.gather {
		// Its answer before its seen feedback or after, as a derivation
		// takes it first: a callee either may be taken.
		n.megaOf(q.s.d.rt, q.s.root.fb.keep())
		return n.mega && n.seenMega
	}
	if !n.megaDone {
		panic(jitSnapMiss{snapInline, 0, q.s.depth})
	}
	if n.seen {
		return n.seenMega
	}
	return n.mega
}

func (q jitInlineSnap) forwardsInline(cl *closure, ctor Object, argc int) bool {
	n := q.fact(cl)
	if q.gather {
		if q.s.d.rt.jitRegForwardsInline(cl, ctor, argc, jitInlineDepth) {
			// A forwarder inlined with its call's arguments: asked on the
			// goroutine.
			q.s.root.walkEager(jitWalkForwarder)
			return true
		}
		n.notForwarded = append(n.notForwarded, jitForwardAsk{ctor, argc})
		return false
	}
	if slices.Contains(n.notForwarded, jitForwardAsk{ctor, argc}) {
		return false
	}
	panic(jitSnapMiss{snapInline, 0, q.s.depth})
}

// jitForwardAsk is a question of a forwarder's inlining with its call's
// arguments (jitRegForwardsInline): constructed with ctor, or called, of
// argc arguments.
type jitForwardAsk struct {
	ctor Object
	argc int
}

func (q jitInlineSnap) reg(cl *closure) *regCode { return q.fact(cl).reg }

func (q jitInlineSnap) code(fn *bytecode.Function) *bytecode.RegCode {
	// Made by the gather where an answer makes it (discover).
	return fn.RegCompiled()
}

func (q jitInlineSnap) readsArgs(cl *closure) bool { return q.args(cl).readsArgs }
func (q jitInlineSnap) forwards(cl *closure) bool  { return q.args(cl).forwards }

// args is cl's node, whose arguments' answers are taken (argsOf): at the
// gather, or by its taking (takeNode).
func (q jitInlineSnap) args(cl *closure) *jitWalkNode {
	n := q.fact(cl)
	if q.gather {
		n.argsOf()
	} else if !n.argsDone {
		panic(jitSnapMiss{snapInline, 0, q.s.depth})
	}
	return n
}

func (q jitInlineSnap) counted(cl *closure) bool {
	w := q.w()
	c, ok := w.counts[cl]
	if !ok {
		if !q.gather {
			panic(jitSnapMiss{snapInline, 0, q.s.depth})
		}
		// Of no code (closureCode) only where a test made it.
		c = cl.closureCode != nil && jitCountedCallee(cl)
		w.counts[cl] = c
	}
	return c
}

func (q jitInlineSnap) lower(cl *closure, rc *bytecode.RegCode, kind jitLowerKind) (*ir.Program, error) {
	n := q.w().node(cl, q.s.depth)
	if rc != n.rc || !n.taken {
		panic(jitSnapMiss{snapInline, 0, q.s.depth})
	}
	if kind == jitLowerInline && n.prog != nil {
		// Lowered on the runtime's goroutine, which a node's snapshot is
		// asked of (askedAnew).
		return n.prog, nil
	}
	if c := n.cached; c != nil && c.done[kind] {
		return c.progs[kind], c.errs[kind]
	}
	if !n.got.done[kind] {
		got := jitRegLowerKinds(rc, cl.fn, kind, n.h)
		for i := range got.done {
			if got.done[i] && !n.got.done[i] {
				n.got.done[i], n.got.progs[i], n.got.errs[i] = true, got.progs[i], got.errs[i]
			}
		}
	}
	return n.got.progs[kind], n.got.errs[kind]
}

func (q jitInlineSnap) inlinedOf(cl *closure) int { return q.w().node(cl, q.s.depth).inlined }

func (q jitInlineSnap) inlineability(cl *closure) ir.Inlineability { return q.fact(cl).inl }

func (q jitInlineSnap) seenInlined(cl *closure) {
	// Taken at the gather (megaOf); its megamorphic getters' answer is the
	// one after it from here.
	q.w().node(cl, q.s.depth).seen = true
}

func (q jitInlineSnap) calleeOf(cl *closure, callee Object, p *ir.Program, fwd *jitForwardFrame) ssa.Feedback {
	if fwd != nil {
		panic(jitSnapMiss{snapInline, 0, q.s.depth})
	}
	return q.take(cl, callee, p, true)
}

func (q jitInlineSnap) madeOf(cl *closure, callee Object, rc *bytecode.RegCode, p *ir.Program) ssa.Feedback {
	return q.take(cl, callee, p, false)
}

// take is the feedback of cl's node, its snapshot of the function callee,
// taken to inline as p: at its first take, its program bound and its answers
// derived, where a callee's are asked (nestReg) -- not for a program no site
// inlines (ssa.NeverInlined) -- and no more after. Its depth is its gather's, no
// more than any depth it is taken at. A callee the walk prepared and did
// not gather is none, not inlined, for a site whose callee the build
// admits by its budget (late, an inline site's ssa.LateSite); any other
// site's is a miss.
func (q jitInlineSnap) take(cl *closure, callee Object, p *ir.Program, late bool) ssa.Feedback {
	n := q.w().node(cl, q.s.depth)
	x := n.find(callee)
	var c *jitSnapshot
	if x != nil {
		c = x.s
	}
	if c == nil {
		if n.taken && !(n.inl == ir.Inlineable || n.inl == ir.LoopTooLarge && q.w().closures) {
			// Refused by its register code (e.g. TooLarge): the build checks
			// Inlineability before asking its feedback, as takeNode's level-0
			// shell snapshot did without gathering.
			return &jitRegSnapshot{s: &jitSnapshot{root: q.s.root, fb: &jitFeedback{fn: cl.fn, cl: cl}}}
		}
		if n.taken && x != nil && late {
			// Prepared, its snapshot never gathered: the walk's budget ran
			// out before it (gatherNodes). The build does not inline it --
			// what the walk gathered is what a background compile has to
			// inline, and a compile on the spot asks the live state, which
			// it may inline -- rather than building the whole compile again
			// on the runtime's goroutine.
			q.w().notGathered++
			return nil
		}
		// Looked at, not taken: the gather's decision was otherwise.
		q.w().missed = true
		panic(jitSnapMiss{snapInline, 0, q.s.depth})
	}
	if c.d.decided {
		return c.reg
	}
	c.d.decided = true
	if c.d.gathered && c.depth < jitSnapDepth() && !ssa.NeverInlined(p) {
		c.d.node = false
		if c.p == nil {
			c.bindProgram(p)
		}
		c.deriveOne()
	}
	return c.reg
}

func (q jitInlineSnap) siteAtTop(rpc int) bool {
	return slices.Contains(q.s.d.inline.atTop, int32(rpc))
}

func (q jitInlineSnap) loopKind(o Object) int {
	for _, f := range q.s.d.inline.loops {
		if f.obj == o {
			return f.kind
		}
	}
	panic(jitSnapMiss{snapForEach, 0, q.s.depth})
}

func (q jitInlineSnap) typedProto(proto Object) int {
	for _, f := range q.s.d.inline.loops {
		if f.proto == proto {
			return f.typed
		}
	}
	panic(jitSnapMiss{snapForEach, 0, q.s.depth})
}

func (q jitInlineSnap) cbLeft(i int, _ *jitInline) bool {
	for _, f := range q.s.d.inline.loops {
		if f.i == i {
			return f.cbLeft
		}
	}
	panic(jitSnapMiss{snapForEach, 0, q.s.depth})
}

func (q jitInlineSnap) global() Value { return q.w().global }

func (q jitInlineSnap) templateOf(v Value) *closure {
	if q.gather {
		return q.s.d.rt.templateOf(v)
	}
	return q.s.d.inline.templates[v]
}

// kept is the call's targets at c's program's instruction pc kept by the
// gather (jitKeptTargets), what finding them appended put back in c's
// source's keep.
func (q jitInlineSnap) kept(c jitCallCtx, pc int) (jitRegTargets, bool) {
	if q.gather {
		return jitRegTargets{}, false
	}
	d := &q.s.d.inline
	rpc := int32(c.rpcOf(pc))
	i, ok := slices.BinarySearchFunc(d.kept, rpc, func(x jitKeptTargets, rpc int32) int { return int(x.rpc - rpc) })
	if !ok || int(d.kept[i].window) != c.window(pc) {
		// A call given a literal's copy (RMarkLitArg), whose window is its
		// own: found again.
		return jitRegTargets{}, false
	}
	x := &d.kept[i]
	var t jitRegTargets
	t.n, t.generic = int(x.n), x.generic
	for k, y := range d.keptTargets[x.first : x.first+int32(x.n)] {
		t.sites[k], t.objs[k], t.cls[k] = y.site, y.obj, y.cl
	}
	if x.runs != 0 {
		r := &d.keptRuns[x.runs-1]
		d.keptLists.appendRuns(c.src.keep(), &r.from, &r.to)
	}
	return t, true
}

// found keeps, at the gather, the targets found of the call at register
// pc pc, what finding them appended to c's source's keep past before taken
// back.
func (q jitInlineSnap) found(c jitCallCtx, pc int, before jitSnapLens, t jitRegTargets) {
	if !q.gather {
		return
	}
	d := &q.s.d.inline
	// The targets a call of one may inline, or of several each
	// (jitInlinePolyOf).
	w := q.w()
	x := jitKeptTargets{rpc: int32(pc), window: int32(c.window(pc)), first: int32(len(w.found)), n: int16(t.n), generic: t.generic}
	for k := range t.n {
		w.found = append(w.found, jitKeptTarget{t.sites[k], t.objs[k], t.cls[k]})
	}
	k := c.src.keep()
	if now := jitSnapLensOf(k); !jitSnapSame(&now, &before) {
		if d.keptLists == nil {
			// Made where a call's finding appends, which few do.
			d.keptLists = &jitSnapLists{}
		}
		from, to := d.keptLists.cut(k, before)
		d.keptRuns = append(d.keptRuns, jitKeptRuns{from, to})
		x.runs = int32(len(d.keptRuns))
	}
	d.kept = append(d.kept, x)
}

// cut moves what f's lists gained past the lengths n to the ends of l's,
// f's cut back to them: the runs of l's, by list in jitSnapLens' order,
// from and to, that it moved.
func (l *jitSnapLists) cut(f *jitFeedback, n jitSnapLens) (from, to [8]int32) {
	if now := jitSnapLensOf(f); jitSnapSame(&now, &n) {
		return from, to
	}
	from = [8]int32{int32(len(l.shapes)), int32(len(l.holders)), int32(len(l.cells)), int32(len(l.links)),
		int32(len(l.inlined)), int32(len(l.made)), int32(len(l.linked)), int32(len(l.pools))}
	l.shapes, f.shapes = append(l.shapes, f.shapes[n[0]:]...), f.shapes[:n[0]]
	l.holders, f.holders = append(l.holders, f.holders[n[1]:]...), f.holders[:n[1]]
	l.cells, f.cells = append(l.cells, f.cells[n[2]:]...), f.cells[:n[2]]
	l.links, f.links = append(l.links, f.links[n[3]:]...), f.links[:n[3]]
	l.inlined, f.inlined = append(l.inlined, f.inlined[n[4]:]...), f.inlined[:n[4]]
	l.made, f.made = append(l.made, f.made[n[5]:]...), f.made[:n[5]]
	l.linked, f.linked = append(l.linked, f.linked[n[6]:]...), f.linked[:n[6]]
	l.pools, f.pools = append(l.pools, f.pools[n[7]:]...), f.pools[:n[7]]
	to = [8]int32{int32(len(l.shapes)), int32(len(l.holders)), int32(len(l.cells)), int32(len(l.links)),
		int32(len(l.inlined)), int32(len(l.made)), int32(len(l.linked)), int32(len(l.pools))}
	return from, to
}

// appendRuns appends to f's lists the runs of l's from and to (cut), each
// as it was appended.
func (l *jitSnapLists) appendRuns(f *jitFeedback, from, to *[8]int32) {
	if *from == *to {
		return
	}
	f.shapes = append(f.shapes, l.shapes[from[0]:to[0]]...)
	f.holders = append(f.holders, l.holders[from[1]:to[1]]...)
	f.cells = append(f.cells, l.cells[from[2]:to[2]]...)
	f.links = append(f.links, l.links[from[3]:to[3]]...)
	f.inlined = append(f.inlined, l.inlined[from[4]:to[4]]...)
	f.made = append(f.made, l.made[from[5]:to[5]]...)
	f.linked = append(f.linked, l.linked[from[6]:to[6]]...)
	f.pools = append(f.pools, l.pools[from[7]:to[7]]...)
}
