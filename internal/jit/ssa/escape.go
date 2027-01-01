package ssa

import (
	"math"
	"math/bits"
	"slices"

	"github.com/go-quickjs/go-quickjs/internal/jit/abi"
	"github.com/go-quickjs/go-quickjs/internal/jit/ir"
)

// Escape analysis, as V8's TurboFan makes it (escape-analysis.cc): an
// object the code makes that nothing but its own code sees is not made. Its
// properties are the values last stored to them, held in SSA values,
// registers and spill slots, and every read of one is that value. Where
// the code exits, the frame state names the object as V8's deoptimization
// data names a materialized object: by a word no value has, its fields at
// its home past the frame's slots (abi.VirtualBase), and Go makes the
// object of them there, one for every slot naming it (the VM's
// jitRegMaterialize), as V8's deoptimizer materializes it.
//
// An object is a pool's (abi.ObjectPool): an object literal's (CallSite's
// Literal), or a construction's receiver whose constructor the code
// inlines (CallSite's Receiver). It escapes -- is made as before -- where
// anything but its own code may see it and the code cannot make it there:
// a phi merging it with anything but objects not made, and every operation
// that would read it in a way not known here.
//
// Beyond TurboFan's, as Graal's partial escape analysis has it, an object
// lives across a merge and round a loop. A phi merging objects not made of
// one shape at the merge is an object not made of its own (mergeAt), if
// none of them is used past it (liveAt): its properties
// are phis of theirs, at a loop's header of what the body leaves (header,
// backEdges), so an accumulator a loop replaces each turn is its properties
// alone. And a use that needs an object made -- a call's operand, a store
// into an object that is made, a return -- has the code make it there
// (materialize, makeAt): its pool's next object, its properties defined
// along the additions that made its state; past it, it is that object. A
// path that makes it where another has not has it made where it is taken,
// as does an object the code would make on every path anyway (pruneMade),
// which would save nothing.
//
// A phi merging it with the slot an entry loads, at an entry there only for
// Go to go on at after an instruction it ran (Entry's Resume), or a loop's
// header's Go has never needed (Entry's OSR), is the object: the entry is
// dropped, Go going on in the interpreter there instead, to the next loop
// header, as after a guard's exit -- and, where a frame runs a loop long,
// on in code of its own compiled with the loop's entry (the VM's
// jitRegLoopCode), this code keeping the object unmade for every other
// invocation. An entry stays dropped only for objects left unmade in the
// end (syncEntries).
//
// Its stores into it may change its shape only along the shapes its sites'
// caches know, from the shape its pool's objects have, the same shape on
// every path to a merge (TurboFan merges virtual objects of one map), and
// its reads are of the shape it has there: one of its own
// properties is the value stored, one on its prototypes the property's
// cell there, the prototypes checked from its own on (OpHolderCell), a
// getter's or setter's among them, which the code calls or inlines as a
// made object's (OpAccessorIs). What
// it does not make checks what its making did of the heap -- its
// constructor's prototype (OpProtoIs) -- and its additions what theirs did
// (OpChainCheck): every exit is the one the made object's operations had.

// VirtualFeedback is Feedback that knows how Go makes the objects of a pool
// (abi.ObjectPool) the code does not make, at an exit: their shape at the
// start, and their prototype -- an object literal's, the realm's
// Object.prototype; a construction's receiver's, the prototype the pool's
// objects were made with, which the code checks the constructor has
// (OpProtoIs) -- each held alive by the VM, and kept with the code where
// escape analysis takes them (Func's VirtualAsked); false if Go cannot make
// one so. The build asks it of every pool whose take escape analysis may
// leave unmade (poolTake), once each (askVirtualRoots), so that the
// optimization asks the VM nothing.
type VirtualFeedback interface {
	VirtualRoot(pool uintptr) (shape, proto uintptr, ok bool)
}

// virtualRoot is VirtualFeedback's answer for a pool.
type virtualRoot struct {
	shape, proto uintptr
	ok           bool
}

type virtualRootEntry struct {
	_    [0]func()
	pool uintptr
	root virtualRoot
}

func (f *Func) virtualRootOf(pool uintptr) (virtualRoot, bool) {
	for i := range f.virtual {
		if f.virtual[i].pool == pool {
			return f.virtual[i].root, true
		}
	}
	return virtualRoot{}, false
}

// askVirtualRoots asks fb, if it is VirtualFeedback, how Go makes the
// objects of every pool whose take f's escape analysis may leave unmade.
func askVirtualRoots(f *Func, fb Feedback) {
	vf, ok := fb.(VirtualFeedback)
	if !ok {
		return
	}
	for _, b := range f.Blocks {
		for _, v := range b.Values {
			site := poolTake(v)
			if site == nil {
				continue
			}
			if _, asked := f.virtualRootOf(site.Pool); asked {
				continue
			}
			if f.virtual == nil {
				f.virtual = f.virtualBuf[:0]
			}
			shape, proto, ok := vf.VirtualRoot(site.Pool)
			f.virtual = append(f.virtual, virtualRootEntry{pool: site.Pool, root: virtualRoot{shape: shape, proto: proto, ok: ok}})
		}
	}
}

// maxVirtualArrayLen is the longest fixed-size array escape analysis
// takes for a candidate: each element is a value the code holds, in a
// register or a spill slot, and each exit's state names them all.
const maxVirtualArrayLen = 16

// poolTake is v's call, if v takes an object or array from a pool that
// escape analysis may leave unmade: an object literal's, a construction's
// receiver whose constructor the code inlines, or a fixed-size array
// literal or new Array(...) take. Its operands are not looked at, which
// candidates' tests add, so that what the build asks of covers every take
// the optimization finds.
func poolTake(v *Value) *CallSite {
	if v.Op != OpCall || len(v.Calls()) != 1 {
		return nil
	}
	site := v.Calls()[0]
	if site.Pool == 0 {
		return nil
	}
	if site.Literal && site.Alloc && !site.Array && site.Argc == 0 && !site.Shared ||
		site.Receiver && !site.Derived && site.Parent == 0 && site.Via == 0 ||
		site.Array && site.Alloc && site.Argc <= maxVirtualArrayLen {
		return site
	}
	return nil
}

// constArrayLen returns the compile-time constant length of new Array(n) if
// v is an integer constant in [0, maxVirtualArrayLen].
func constArrayLen(v *Value) (int, bool) {
	var bits uint64
	switch v.Op {
	case OpConst:
		if v.Const.Kind != ir.Number {
			return 0, false
		}
		bits = v.Const.Bits
	case OpBoxF64:
		a := v.Args[0]
		switch a.Op {
		case OpConstF64:
			bits = a.Const.Bits
		case OpConstI32:
			n := int(int32(uint32(a.Const.Bits)))
			return n, n >= 0 && n <= maxVirtualArrayLen
		case OpI32ToF64:
			if a.Args[0].Op == OpConstI32 {
				n := int(int32(uint32(a.Args[0].Const.Bits)))
				return n, n >= 0 && n <= maxVirtualArrayLen
			}
			return 0, false
		case OpU32ToF64:
			if a.Args[0].Op == OpConstI32 {
				n := uint32(a.Args[0].Const.Bits)
				return int(n), n <= maxVirtualArrayLen
			}
			return 0, false
		default:
			return 0, false
		}
	default:
		return 0, false
	}
	f := math.Float64frombits(bits)
	if f != math.Trunc(f) || !(f >= 0 && f <= maxVirtualArrayLen) {
		return 0, false
	}
	return int(f), true
}

// constElemIndex returns the compile-time constant non-negative integer
// array element index for key, if known.
func constElemIndex(v *Value) (int, bool) {
	switch v.Op {
	case OpConstF64:
		f := math.Float64frombits(v.Const.Bits)
		if f != math.Trunc(f) || !(f >= 0 && f < 1<<32) {
			return 0, false
		}
		return int(uint32(f)), true
	case OpConstI32:
		n := int(int32(uint32(v.Const.Bits)))
		return n, n >= 0
	case OpI32ToF64:
		if v.Args[0].Op == OpConstI32 {
			n := int(int32(uint32(v.Args[0].Const.Bits)))
			return n, n >= 0
		}
	case OpU32ToF64:
		if v.Args[0].Op == OpConstI32 {
			return int(uint32(v.Args[0].Const.Bits)), true
		}
	}
	return 0, false
}

// arrayCandidateLen returns the compile-time fixed length of an array pool
// take v, or false if its size is not a compile-time constant up to
// maxVirtualArrayLen.
func arrayCandidateLen(f *Func, v *Value, site *CallSite) (int, bool) {
	if !site.Array || !site.Alloc {
		return 0, false
	}
	if site.Literal {
		if site.Shared {
			sh := f.SharedElems(v)
			if len(v.Args) == 0 && sh != nil && len(sh) <= maxVirtualArrayLen {
				return len(sh), true
			}
			return 0, false
		}
		if site.Argc >= 0 && site.Argc <= maxVirtualArrayLen && len(v.Args) == site.Argc {
			return site.Argc, true
		}
		return 0, false
	}
	switch {
	case site.Argc == 0 && len(v.Args) == 1:
		return 0, true
	case site.Argc == 1 && len(v.Args) == 2:
		return constArrayLen(v.Args[1])
	case site.Argc >= 2 && site.Argc <= maxVirtualArrayLen && len(v.Args) == 1+site.Argc:
		return site.Argc, true
	}
	return 0, false
}

// isHoleVal reports whether v is the hole sentinel (OpConst ir.Uninitialized)
// stored in a virtual array's fields slice for an uninitialized element.
func isHoleVal(v *Value) bool {
	return v != nil && v.Op == OpConst && v.Const.Kind == ir.Uninitialized
}

// virtual is an object the code may not make: the pool's take (OpCall), its
// keep cell and its value (OpCallCell, OpKept).
type virtual struct {
	id              int
	call, cell, obj *Value
	site            *CallSite
	shape, proto    uintptr
	escaped         bool
	isArray         bool
	arrayLen        int
	needsNoElems    bool
	initVals        []*Value
	sharedVals      []*Value
	holeVal         *Value
	undefVal        *Value
	// phi, for an object a phi merges of others not made (mergeAt), is
	// that phi, which is the object (obj); the others are its inputs
	// (inputsOf): each is made if it is, and it if any of them is.
	phi *Value
	// holds are the objects stored into this one's properties, which escape
	// if it does; held, whether any object holds this one (liveAt).
	holds []*virtual
	held  bool
	// entries are the entry blocks a phi merges the object with, dropped.
	entries []*Block
	// out is its state at each block's end, by block ID; nil where it is
	// not known (not made yet, or not live at a loop's header: liveIn).
	out []*vstate
	// fields is the most properties it has; home the first of its home's
	// slots (abi.VirtualFields of them, then its properties').
	fields, home int
	// words are the constants its states name it by and its shapes by
	// (ir.Word), by the word.
	words map[uint64]*Value
}

// vstate is an object's state at a point: its shape, and its properties'
// values in its table's order. A state is never changed, but replaced.
type vstate struct {
	shape  uintptr
	fields []*Value
	// keys are the properties' atoms, as the writes that added them name
	// them: what a read that searches the object's own table finds
	// (PropertySite's Scan, Megamorphic). adds are the additions that made
	// them, along the transitions from the pool's objects' shape: what the
	// code that makes the object writes (materialize).
	keys []uint32
	adds []*PropertyAdd
	// real, once the code has made the object (materialize), is it, and
	// ptr its pointer: its code from there is an object's, its uses the
	// object made.
	real, ptr *Value
}

// made is the state of an object made, real, its pointer ptr.
func made(real, ptr *Value) *vstate { return &vstate{real: real, ptr: ptr} }

// sameMade reports whether states a and b are the same object made, or
// both not.
func sameMade(a, b *vstate) bool { return a.real == b.real }

// matPoint is an object the code makes where a use needs it made -- a
// call's operand, a store into an object made, a return -- not where its
// pool's take was, as Graal's partial escape analysis materializes a
// virtual object where it escapes: its pool's next object, as an object
// literal's take (OpCall, its keep cell, OpKept), its properties defined
// along the transitions the code's writes took. obj and ptr are made once
// and kept over the rounds, which rewrite the uses after it to them.
type matPoint struct {
	o        *virtual
	st       *vstate
	pool     uintptr
	obj, ptr *Value
	at       *Value
}

// realArg is an operand a use of an object made is rewritten to.
type realArg struct {
	i int
	x *Value
}

// escMatNode is an entry in escaper's per-value materialization linked list
// (matHead, matNodes).
type escMatNode struct {
	_    [0]func()
	v    *Value
	obj  *virtual
	next int32
}

// Roles of the values escape analysis looks at (escaper's role).
const (
	roleNone = iota
	roleCall
	roleCell
	roleObj
	rolePtr
	rolePropCell
	roleElemCell
	// roleKeep is a keep of an object (OpKeep), whose copy (OpKept) is
	// the object: what keepAcrossStores made of a phi that merges it.
	roleKeep
)

// escPlan is what a value of an object's code becomes.
type escPlan struct {
	kind escKind
	// field is a read's value (escUnbox, escField, escBox, escDynElem,
	// escDynLoad); field2 and key are the second element and index for a
	// dynamic load of a 1- or 2-element virtual array (escDynElem);
	// holders and index a prototype's property's (escHolder) or array
	// length (escLength); add an addition's (escCheck).
	field   *Value
	field2  *Value
	key     *Value
	holders HolderChain
	index   int
	add     *PropertyAdd
}

type escKind uint8

const (
	escDrop    escKind = iota + 1 // nothing
	escUnbox                      // the read's value, unboxed
	escField                      // the value
	escHolder                     // a prototype's cell (OpHolderCell)
	escCheck                      // its prototypes checked (OpChainCheck)
	escLength                     // constant array length (OpConstF64)
	escBox                        // OpElemWrite replaced by OpBoxF64
	escDynElem                    // 1- or 2-element dynamic-index load
	escDynLoad                    // OpLoadCell of an escDynElem OpElemCell
)

// escState is a frame state's use, by a value or a block's exit, at a point
// where it names objects not made: their states there.
type escState struct {
	v    *Value
	b    *Block
	s    *FrameState
	snap []escSnap
	// head marks a loop header's state (Block's Header), not its exit's;
	// mat the state the making of objects before v exits to (matState).
	head, mat bool
}

type escSnap struct {
	o  *virtual
	st *vstate
}

// phiKey is a phi escapeAnalysis made: of object o's property k at block
// b -- by the block, whose ID an entry's dropping changes (reorder).
type phiKey struct {
	b    *Block
	o, k int
}

// edgeCut is an edge cut from block s, the entries' dropping's: its
// index there, where it came from, whether it was a back edge, and what
// s's phis had on it. Undone, last first, the function is as it was
// (syncEntries).
type edgeCut struct {
	s, pred  *Block
	j        int
	backedge bool
	phis     []*Value
	args     []*Value
}

// nodeObjSpan is where the objects not made that a slot node's subtree
// names are listed (escaper's objsInNode): stateObjBuf[start:end], start
// below 0 while not yet found this flow round.
type nodeObjSpan struct {
	start, end int32 // start < 0: uncomputed
}

// escaper is escape analysis's work on a function.
type escaper struct {
	f       *Func
	objs    []*virtual
	objsBuf [8]*virtual
	// objSlab is the objects' slab for a Func built without a workspace
	// (newVirtual).
	objSlab []virtual
	role    []uint8
	of      []int32 // by value ID: the object's index, past one
	// planIdx and planList are flow's plans for the values it rewrites
	// (setPlan, getPlan): by value ID, one past the index of its plan in
	// planList, 0 for none; both emptied at each flow round.
	planIdx  []int32 // by value ID: 1-based index into planList
	planList []escPlan
	uses     []escState
	// phis are the phis merging an object's properties at a block, by
	// block, object and property.
	phis   map[phiKey]*Value
	dom    *domTree
	again  bool
	homeAt int
	// loops are the objects' states at loops' headers (header).
	loops []loopState
	// entries are the function's entries as built, unresumed and
	// unentered its Unresumed and Unentered; dropped the blocks of those dropped now, and cuts what
	// dropping them cut (syncEntries).
	entries              []Entry
	unresumed, unentered []int
	dropped              []*Block
	cuts                 []edgeCut
	// useBlocks and phiUses are each object's uses (indexUses).
	useBlocks [][]int32
	phiUses   [][]*Value
	// matHead and matNodes are the uses classify found that need an object
	// made, by user ID into a flat singly-linked list (addMat), which
	// flow makes it at if it is not made yet (materializeAt); points
	// the objects made, by user and object, kept over the rounds; making
	// those flow made at each user, and the user's state there, before;
	// reals the operands rewritten where an object is made already, and
	// controls the controls.
	matHead  []int32
	matNodes []escMatNode
	points   map[[2]int]*matPoint
	making   map[*Value][]*matPoint
	matState map[*Value]*FrameState
	makings  int
	reals    map[*Value][]realArg
	controls map[*Block]*Value
	boxes    map[int]*Value
	// The rounds' tables, kept from round to round, the lists among them
	// taken from the scratch and given back by scalarReplace:
	//   - nodeSeen is, by slot node ID, which kinds of state classify's
	//     state has scanned the node for (scanStateNode), and seenInline,
	//     by frame state ID, the call states inlineCallState has done:
	//     both cleared at each classify.
	//   - nodeObjs is, by slot node ID, where stateObjBuf lists the
	//     objects not made its subtree names (objsInNode), and snapBuf
	//     the objects' states record's uses hold, keyBuf and addBuf the
	//     keys and additions flow's states hold, cur flow's state of each
	//     object: all emptied at each flow round, nodeObjs also whenever a
	//     value's object changes there.
	//   - vstateSlab is the states' slab for a Func built without a
	//     workspace (newVstate); used and seen liveAt's marks by block
	//     ID, and work the stack of its walk and passesUnmade's.
	nodeSeen    []uint8
	seenInline  []bool
	nodeObjs    []nodeObjSpan
	stateObjBuf []*virtual
	snapBuf     []escSnap
	vstateSlab  []vstate
	keyBuf      []uint32
	addBuf      []*PropertyAdd
	cur         []*vstate
	used, seen  []bool
	work        []*Block
	// left is classify's: the values that may take a role and have none.
	left []*Value
}

// scalarReplace is escape analysis (above): it reports whether it left any
// object unmade, and returns the function's dominator tree as its blocks
// are at the end, or nil where dropping entries changed them after the
// last tree was made, for the caller to make again.
// The scratch's lists it uses (escPlans and the rest) are given back at
// its end, cleared where they hold pointers.
func scalarReplace(f *Func, dom *domTree) (bool, *domTree) {
	if len(f.virtual) == 0 || f.Locals+f.StackSize > abi.MaxRecords {
		// A function of more slots than an exit's records name has room
		// for no home past them (homes): every object escapes, which the
		// rounds below found one object a round, the analysis of a
		// function of a thousand slots taking seconds.
		return false, dom
	}
	sc := f.scr()
	e := &escaper{
		f:           f,
		dom:         dom,
		planList:    sc.escPlans[:0],
		uses:        sc.escUses[:0],
		nodeObjs:    sc.escNodeObjs[:0],
		stateObjBuf: sc.escStateObjs[:0],
		snapBuf:     sc.escSnaps[:0],
		keyBuf:      sc.escKeys[:0],
		addBuf:      sc.escAdds[:0],
		cur:         sc.escCur[:0],
		work:        sc.escWork[:0],
		left:        sc.escLeft[:0],
		matNodes:    sc.escMatNodes[:0],
	}
	defer func() {
		clear(e.planList)
		sc.escPlans = e.planList[:0]
		clear(e.uses)
		sc.escUses = e.uses[:0]
		sc.escNodeObjs = e.nodeObjs[:0]
		clear(e.stateObjBuf)
		sc.escStateObjs = e.stateObjBuf[:0]
		clear(e.snapBuf)
		sc.escSnaps = e.snapBuf[:0]
		sc.escKeys = e.keyBuf[:0]
		clear(e.addBuf)
		sc.escAdds = e.addBuf[:0]
		clear(e.cur)
		sc.escCur = e.cur[:0]
		clear(e.work)
		sc.escWork = e.work[:0]
		clear(e.left[:cap(e.left)])
		sc.escLeft = e.left[:0]
		clear(e.entries)
		sc.escEntries = e.entries[:0]
		sc.escUnresumed = e.unresumed[:0]
		sc.escUnentered = e.unentered[:0]
		clear(e.matNodes)
		sc.escMatNodes = e.matNodes[:0]
	}()
	if !e.candidates() {
		return false, dom
	}
	e.entries = append(sc.escEntries[:0], f.Entries...)
	e.unresumed = append(sc.escUnresumed[:0], f.Unresumed...)
	e.unentered = append(sc.escUnentered[:0], f.Unentered...)
	// Each round knows more of what the objects' code is -- a property's
	// read that is another object not made, whose uses are that one's --
	// or that more of them escape, until neither changes.
	for {
		e.again = false
		e.classify()
		if !e.live() {
			// Nothing to leave unmade: the function as it was.
			e.syncEntries()
			e.dropPhis()
			return false, e.dom
		}
		if e.again {
			continue
		}
		if e.keepFrameEntry() {
			e.propagate()
			continue
		}
		e.syncEntries()
		e.flow()
		f.EscapeRounds++
		if e.again {
			e.propagate()
			continue
		}
		if !e.homes() {
			e.propagate()
			continue
		}
		break
	}
	e.transform()
	e.leaveDeep()
	return true, e.dom
}

// keepFrameEntry has the objects made that would have the entry of the
// loop a frame waits at (Func's FrameAt) dropped, and reports whether there
// were any: the code for on-stack replacement is entered there alone.
// Asked before the walk, whose work on a compile that a frame waits for
// would go for nothing: its objects made here, the compile comes to its
// end in two classifications and no walk.
func (e *escaper) keepFrameEntry() bool {
	f := e.f
	if f.FrameAt == 0 {
		return false
	}
	kept := false
	for _, o := range e.objs {
		if o.escaped {
			continue
		}
		for _, b := range o.entries {
			if b.Header != nil && int(b.Header.PC) == f.FrameAt {
				e.escape(o)
				kept = true
				break
			}
		}
	}
	return kept
}

// newVirtual is v, an object the code may not make, in the workspace if
// the Func has one, in the escaper's slab otherwise, not each in an
// allocation of its own.
func (e *escaper) newVirtual(v virtual) *virtual {
	if e.f.ws != nil {
		o := &e.f.ws.escVirtuals.Make(1)[0]
		*o = v
		return o
	}
	if len(e.objSlab) == 0 {
		e.objSlab = make([]virtual, 8)
	}
	o := &e.objSlab[0]
	e.objSlab = e.objSlab[1:]
	*o = v
	return o
}

// newVstate is st, an object's state, in the workspace if the Func has
// one, in the escaper's slab otherwise.
func (e *escaper) newVstate(st vstate) *vstate {
	if e.f.ws != nil {
		p := &e.f.ws.escVstates.Make(1)[0]
		*p = st
		return p
	}
	if len(e.vstateSlab) == 0 {
		e.vstateSlab = make([]vstate, 16)
	}
	p := &e.vstateSlab[0]
	e.vstateSlab = e.vstateSlab[1:]
	*p = st
	return p
}

// setPlan makes p flow's plan for v, replacing any it had this round.
func (e *escaper) setPlan(v *Value, p escPlan) {
	if idx := e.planIdx[v.ID]; idx != 0 {
		e.planList[idx-1] = p
		return
	}
	e.planList = append(e.planList, p)
	e.planIdx[v.ID] = int32(len(e.planList))
}

// getPlan is flow's plan for v this round, and whether it has one.
func (e *escaper) getPlan(v *Value) (escPlan, bool) {
	if v.ID >= len(e.planIdx) {
		return escPlan{}, false
	}
	idx := e.planIdx[v.ID]
	if idx == 0 {
		return escPlan{}, false
	}
	return e.planList[idx-1], true
}

// candidates finds the pools' takes the code may not make.
// objectCandidate reports whether v, a call poolTake gives site of, makes
// an object escape analysis takes up, not an array: an object literal's
// with no operands, or a constructor's receiver (candidates; the peeling
// decision's madeBefore).
func objectCandidate(v *Value, site *CallSite) bool {
	literal := site.Literal && site.Alloc && !site.Array && site.Argc == 0 && !site.Shared && len(v.Args) == 0
	receiver := site.Receiver && !site.Derived && site.Parent == 0 && site.Via == 0 && len(v.Args) >= 1
	return literal || receiver
}

func (e *escaper) candidates() bool {
	f := e.f
	for _, b := range f.Blocks {
		for _, v := range b.Values {
			site := poolTake(v)
			if site == nil {
				continue
			}
			arrLen, isArray := arrayCandidateLen(f, v, site)
			if !objectCandidate(v, site) && !isArray {
				continue
			}
			if e.role == nil {
				e.role = f.bytes(f.nextID)
				e.of = f.int32List(f.nextID)
				e.planIdx = f.int32List(f.nextID)
			}
			o := e.newVirtual(virtual{id: len(e.objs), call: v, site: site, isArray: isArray, arrayLen: arrLen})
			if e.objs == nil {
				e.objs = e.objsBuf[:0]
			}
			e.objs = append(e.objs, o)
			e.set(v, roleCall, o)
		}
	}
	return len(e.objs) != 0
}

func (e *escaper) set(v *Value, role uint8, o *virtual) {
	if !e.madeHere(v) {
		e.role[v.ID], e.of[v.ID] = role, int32(o.id+1)
	}
}

// madeHere reports whether v is a value the walks made, a phi of an
// object's properties (phiOf): one has no role, however it merges objects,
// which then escape (use), a property's phi being no object.
func (e *escaper) madeHere(v *Value) bool { return v.ID >= len(e.role) }

// roleOf is v's role and its object, or roleNone.
func (e *escaper) roleOf(v *Value) (uint8, *virtual) {
	if v == nil || v.ID >= len(e.role) || e.role[v.ID] == roleNone {
		return roleNone, nil
	}
	return e.role[v.ID], e.objs[e.of[v.ID]-1]
}

// escape has o made.
func (e *escaper) escape(o *virtual) {
	if o != nil && !o.escaped {
		o.escaped = true
		e.again = true
	}
}

// entryOf reports whether b is an entry's block escape analysis may drop:
// one Go goes on at only after an instruction it ran (Entry's Resume), or a
// loop's header's, where Go has never gone on (Entry's OSR).
//
// Or b is a deep call's (deepJoin): its path may be dropped as an entry's
// is, the call returning to the code's lazy exit, past which Go goes on in
// the interpreter, rather than to the join.
func (e *escaper) entryOf(b *Block) bool {
	if deepJoin(b) {
		return true
	}
	if len(b.Preds) != 0 {
		return false
	}
	for _, en := range e.f.Entries {
		if en.Block == b {
			return en.Resume || en.OSR
		}
	}
	return false
}

// classify gives each value its role and has an object escape where a use
// of it is not one escape analysis knows. The values' roles come first, in
// the blocks' order, a value's operand being in a block that dominates its
// own; then the phis', which an order with entries inside a loop's body
// meets before their operands, until none changes; then the uses.
func (e *escaper) addMat(v *Value, o *virtual) {
	if e.matHead == nil {
		e.matHead = e.f.int32List(e.f.nextID)
	} else if v.ID >= len(e.matHead) {
		h := e.f.int32List(e.f.nextID)
		copy(h, e.matHead)
		e.matHead = h
	}
	for idx := e.matHead[v.ID]; idx != 0; idx = e.matNodes[idx-1].next {
		if e.matNodes[idx-1].obj == o {
			return
		}
	}
	e.matNodes = append(e.matNodes, escMatNode{v: v, obj: o, next: e.matHead[v.ID]})
	e.matHead[v.ID] = int32(len(e.matNodes))
}

func (e *escaper) classify() {
	f := e.f
	e.dominators()
	if len(e.matNodes) != 0 {
		clear(e.matHead)
		clear(e.matNodes)
		e.matNodes = e.matNodes[:0]
	}
	nn := int(f.nextNode)
	if len(e.nodeSeen) < nn {
		e.nodeSeen = f.bytes(nn)
	} else {
		clear(e.nodeSeen[:nn])
	}
	clear(e.seenInline)
	for _, o := range e.objs {
		o.holds, o.held = o.holds[:0], false
	}
	// The values that may take a role and have none, in the blocks' order:
	// what the scans below look at again, not the whole function.
	left := e.left[:0]
	for _, b := range f.Blocks {
		for _, v := range b.Values {
			if takesRole(v.Op) && v.ID < len(e.role) && e.role[v.ID] == roleNone {
				left = append(left, v)
			}
		}
	}
	e.left = left
	for final := true; final; {
		for changed := true; changed; {
			changed = false
			n := 0
			for _, v := range left {
				if v.Op == OpPhi && e.alias(v, false) || v.Op != OpPhi && e.assign(v) {
					changed = true
				}
				if e.role[v.ID] == roleNone {
					left[n] = v
					n++
				}
			}
			left = left[:n]
		}
		// The phis left: one merging an object with what no entry loads,
		// or a loop's phis merging objects with each other (mergeAt); the
		// values of those that are objects then have their roles too.
		final = false
		for _, v := range left {
			if v.Op == OpPhi && e.role[v.ID] == roleNone && e.alias(v, true) {
				final = true
			}
		}
	}
	for _, b := range f.Blocks {
		var lastState *FrameState
		for _, v := range b.Values {
			for i, a := range v.Args {
				e.use(v, i, a)
			}
			if v.Shadow != nil {
				if r, o := e.roleOf(v.Shadow); r != roleNone {
					if !(v.Op == OpLoadCell && (r == rolePropCell || r == roleElemCell) || v.Op == OpKept && r == roleCell) {
						e.escape(o)
					}
				}
			}
			if v.State != nil && v.State != lastState {
				e.state(v.State, false)
				lastState = v.State
			}
			if v.Op == OpCall && v.State != nil && v.State.Inline != nil && v.Calls()[0].FrameDescribed() {
				// A call of a function from an inlined frame, or of an
				// operator's routine, which may call one: Go makes the
				// frames it is in while the callee runs (abi.CallState's
				// Inlines), an object their slots name made -- but for a
				// call made with its innermost frame left out (LeftOut),
				// whose frames are the others: that frame's slots are no
				// frame's while the callee runs.
				if v.LeavesFrame() {
					e.leftOutState(v)
				} else {
					e.inlineCallState(v.State)
				}
			}
		}
		if r, o := e.roleOf(b.Control); r != roleNone {
			if c := e.returnCheck(b, o); r == roleObj && c != nil {
				// Returned: made where the return's check is, whose state
				// is the return's.
				e.addMat(c, o)
			} else {
				e.escape(o)
			}
		}
		// A yield a loop's step resumed natively writes the generator's
		// frame itself (Block's Yield), where Go makes nothing.
		e.state(b.State, b.Yield)
		// A loop's header's state names what its phis merge, which flow
		// knows; an entry's, what Go gives it.
		e.state(b.Header, !b.LoopHeader)
	}
	for _, o := range e.objs {
		if o.phi == nil && (o.cell == nil || o.obj == nil) {
			e.escape(o)
		}
		for _, h := range o.holds {
			h.held = true
		}
	}
	e.propagate()
	e.pruneMade()
}

// returnCheck is the check of the result return block b's code makes
// (the builder's OpCheckInit), if it is of object o and has a state: the
// return's, which a use there may make the object at.
func (e *escaper) returnCheck(b *Block, o *virtual) *Value {
	if b.Kind != BlockReturn {
		return nil
	}
	for i := len(b.Values) - 1; i >= 0; i-- {
		v := b.Values[i]
		if v.Op == OpCheckInit && v.State != nil {
			if r, w := e.roleOf(v.Args[0]); r == roleObj && w == o {
				return v
			}
			return nil
		}
	}
	return nil
}

// takesRole reports whether a value of op may be given a role by a scan of
// classify's: a phi by alias, the others by assign.
func takesRole(op Op) bool {
	switch op {
	case OpPhi, OpCallCell, OpKept, OpObjectOf, OpArrayOf, OpIndexedOf, OpKeep, OpPropCell, OpElemCell:
		return true
	}
	return false
}

// assign gives v, no phi, its role, if it has one, and reports whether it
// gave it one.
func (e *escaper) assign(v *Value) bool {
	switch v.Op {
	case OpCallCell:
		if r, o := e.roleOf(v.Args[0]); r == roleCall {
			if o.cell != nil {
				e.escape(o)
				return false
			}
			o.cell = v
			e.set(v, roleCell, o)
			return true
		}
	case OpKept:
		if r, o := e.roleOf(v.Args[0]); r == roleKeep && v.Args[1] == v.Args[0].Args[0] {
			e.set(v, roleObj, o)
			return true
		}
		if r, o := e.roleOf(v.Args[0]); r == roleCell && v.Args[1] == o.call {
			if o.obj != nil {
				e.escape(o)
				return false
			}
			o.obj = v
			e.set(v, roleObj, o)
			return true
		}
	case OpObjectOf:
		if r, o := e.roleOf(v.Args[0]); r == roleObj {
			e.set(v, rolePtr, o)
			return true
		}
	case OpArrayOf, OpIndexedOf:
		if r, o := e.roleOf(v.Args[0]); r == roleObj && o.isArray {
			e.set(v, rolePtr, o)
			return true
		}
	case OpKeep:
		if r, o := e.roleOf(v.Args[0]); r == roleObj {
			e.set(v, roleKeep, o)
			return true
		}
	case OpPropCell:
		if r, o := e.roleOf(v.Args[0]); r == rolePtr {
			e.set(v, rolePropCell, o)
			return true
		}
	case OpElemCell:
		if r, o := e.roleOf(v.Args[0]); r == rolePtr && o.isArray {
			e.set(v, roleElemCell, o)
			return true
		}
	}
	return false
}

// alias gives phi v the role of the object it merges, if it merges one
// with itself and the slots entries load (virtual's entries), and reports
// whether it did; a phi merging an object with anything else has it
// escape -- but, until final, with a phi that may yet be the object too.
func (e *escaper) alias(v *Value, final bool) bool {
	var obj *virtual
	several := false
	for j, a := range v.Args {
		r, o := e.roleOf(a)
		if r == roleObj {
			several = several || obj != nil && obj != o
			if obj == nil {
				obj = o
			}
		} else if r == roleNone && a != v && !final && (a.Op == OpPhi || e.backedge(v.Block, j)) {
			// A phi with no role yet, or what a loop's back edge brings,
			// which the blocks' order meets after its header: an object
			// its body makes, its accumulator's next, has its role once
			// met.
			return false
		}
	}
	if several || final && obj != nil && e.pendingPhi(v) {
		return e.mergeAt(v, final)
	}
	if obj == nil || obj.escaped {
		return false
	}
	// The object, and, past the others, an entry's slot: the entry
	// dropped.
	var entries []*Block
	for j, a := range v.Args {
		if r, o := e.roleOf(a); r == roleObj && o == obj || a == v {
			continue
		}
		// The slot an entry there for Go to go on at loads, on a path from
		// it alone: the entry dropped, the path goes with it.
		p := v.Block.Preds[j]
		if !e.entryOf(a.Block) || !e.dom.dominates(a.Block, p) {
			e.escape(obj)
			return false
		}
		entries = append(entries, a.Block)
	}
	obj.entries = append(obj.entries, entries...)
	e.set(v, roleObj, obj)
	return true
}

// backedge reports whether b's j'th predecessor reaches it by a loop's
// back edge.
func (e *escaper) backedge(b *Block, j int) bool {
	return b.LoopHeader && j < len(b.Backedge) && b.Backedge[j]
}

// mergeAt has phi v, which merges different objects not made, be an
// object not made of its own, if it merges nothing else: its properties
// those of the object each edge brings, merged by phis (mergeInputs), as
// Graal's partial escape analysis merges virtual objects at a merge. Where
// it merges anything else, every object it merges is made.
//
// A phi a loop's header has may merge one that has none yet, which merges
// it in turn -- the object a loop's body made with the object before it,
// a loop's state -- and the phis left without one once the others have
// theirs (final) are taken to be objects: what they turn out to merge
// decides (flow), every object of the cycle made if one is. An entry's
// slot, as alias has it, has the entry dropped.
func (e *escaper) mergeAt(v *Value, final bool) bool {
	var site *CallSite
	var entries []*Block
	haveKind, isArray := false, false
	for j, a := range v.Args {
		r, o := e.roleOf(a)
		switch {
		case a == v:
		case r == roleObj && !o.escaped:
			if !haveKind {
				haveKind, isArray = true, o.isArray
			} else if isArray != o.isArray {
				for _, a := range v.Args {
					if r, o := e.roleOf(a); r == roleObj {
						e.escape(o)
					}
				}
				return false
			}
			if site == nil {
				site = o.site
			}
		case r == roleNone && a.Op == OpPhi && final:
		case r == roleNone && e.entryOf(a.Block) && e.dom.dominates(a.Block, v.Block.Preds[j]):
			entries = append(entries, a.Block)
		default:
			for _, a := range v.Args {
				if r, o := e.roleOf(a); r == roleObj {
					e.escape(o)
				}
			}
			return false
		}
	}
	m := e.newVirtual(virtual{id: len(e.objs), obj: v, phi: v, site: site, entries: entries, isArray: isArray})
	e.objs = append(e.objs, m)
	e.set(v, roleObj, m)
	return true
}

// pendingPhi reports whether phi v merges a phi with no role yet.
func (e *escaper) pendingPhi(v *Value) bool {
	for _, a := range v.Args {
		if r, _ := e.roleOf(a); r == roleNone && a.Op == OpPhi && a != v {
			return true
		}
	}
	return false
}

// inputsOf is the objects merged object m's phi merges, but m, appended
// to dst.
func (e *escaper) inputsOf(m *virtual, dst []*virtual) []*virtual {
	in := dst[:0]
	for _, a := range m.phi.Args {
		if r, o := e.roleOf(a); r == roleObj && o != m && !slices.Contains(in, o) {
			in = append(in, o)
		}
	}
	return in
}

// defBlock is the block o is made in, or merged in.
func (o *virtual) defBlock() *Block {
	if o.phi != nil {
		return o.phi.Block
	}
	return o.call.Block
}

// use is v's use of a, its operand i: one escape analysis knows, or the
// object a is of escapes.
func (e *escaper) use(v *Value, i int, a *Value) {
	r, o := e.roleOf(a)
	switch r {
	case roleNone:
		return
	case roleCall:
		if v.Op == OpCallCell && i == 0 || v.Op == OpKept && i == 1 && v.Args[0] == o.cell && o.cell != nil {
			return
		}
	case roleCell:
		if v.Op == OpKept && i == 0 && v.Args[1] == o.call {
			return
		}
	case roleObj:
		switch {
		case v.Op == OpObjectOf, v.Op == OpCheckInit, v.Op == OpKeep && i == 0:
			return
		case o.isArray && (v.Op == OpArrayOf || v.Op == OpIndexedOf || v.Op == OpLength && i == 0):
			return
		case v.Op == OpKept && i == 1:
			if kr, ko := e.roleOf(v.Args[0]); kr == roleKeep && ko == o {
				return
			}
		case v.Op == OpPhi:
			if vr, vo := e.roleOf(v); vr == roleObj && (vo == o || vo.phi == v) {
				return
			}
		case v.Op == OpPropWrite && i == 1:
			// Stored into an object not made: one of its properties.
			if wr, w := e.roleOf(v.Args[0]); wr == rolePtr && !w.isArray {
				w.holds = append(w.holds, o)
				return
			}
		case v.Op == OpElemStore && i == 2:
			// Stored into an array not made: one of its elements.
			if wr, w := e.roleOf(v.Args[0]); wr == rolePtr && w.isArray {
				w.holds = append(w.holds, o)
				return
			}
		}
	case rolePtr:
		switch v.Op {
		case OpPropRead, OpPropCell:
			if i == 0 && !v.Upvalue && !v.Global {
				return
			}
		case OpPropWrite:
			if !o.isArray && i == 0 && v.Type == None && !v.Upvalue && !v.Global {
				return
			}
		case OpElemRead, OpElemCell, OpElemWrite, OpElemStore:
			if o.isArray && i == 0 {
				return
			}
		}
	case rolePropCell, roleElemCell:
		if v.Op == OpLoadCell && i == 0 {
			return
		}
		if r == rolePropCell && (v.Op == OpAccessorIs || v.Op == OpAccessorFn) {
			// The accessor of a property its prototypes have (flow).
			return
		}
	case roleKeep:
		if v.Op == OpKept && i == 0 {
			return
		}
	}
	if vr, vo := e.roleOf(v); r == roleObj && vr == roleCall && !vo.escaped {
		if vo.isArray {
			if vo.site.Literal || vo.site.Argc >= 2 && i >= 1 {
				// Element of an array not made: held by it.
				vo.holds = append(vo.holds, o)
				return
			}
		} else if i != 0 {
			// What the constructor of a take not made is given: the take goes,
			// and what its code does with it is its own use. A take found made
			// has it made in turn (flow).
			return
		}
	}
	if r == roleObj && v.State != nil && v.Op != OpPhi && v.Shadow == nil {
		// One that needs it made: made there, unless it is already
		// (flow).
		e.addMat(v, o)
		if deepJoin(v.Block) && !slices.Contains(o.entries, v.Block) {
			// Made on a deep call's path, which would have it made at the
			// join too, where the path meets one it is not made on (merge):
			// the path dropped instead (syncEntries), as one whose call's
			// result meets the object there is.
			o.entries = append(o.entries, v.Block)
		}
		return
	}
	e.escape(o)
}

// state has every object a frame state names escape where Go could not
// make it from the state: a loop's header's, a parameter list's prologue's.
func (e *escaper) state(s *FrameState, header bool) {
	if s == nil || s.slots == nil {
		return
	}
	bit := uint8(1)
	if header || s.Args != 0 || s.Virtual != 0 {
		bit = 2
	}
	if e.nodeSeen[s.slots.id]&bit != 0 {
		return
	}
	e.scanStateNode(s.slots, s.height, bit)
}

// scanStateNode is state's walk of node nd, of height h, and its
// subtree, which has escape what it names: bit 1 for a state where all
// but objects (roleObj) do, 2 for one where everything does, which
// covers 1 too. A node
// scanned for bit this classify (nodeSeen) is not walked again.
func (e *escaper) scanStateNode(nd *slotNode, h int, bit uint8) {
	if e.nodeSeen[nd.id]&bit != 0 {
		return
	}
	if bit == 2 {
		e.nodeSeen[nd.id] |= 3
	} else {
		e.nodeSeen[nd.id] |= 1
	}
	if h == 0 {
		escapeObj := bit == 2
		for _, v := range nd.vals {
			if r, o := e.roleOf(v); r != roleNone {
				if r != roleObj || escapeObj {
					e.escape(o)
				}
			}
		}
		return
	}
	for _, kid := range nd.kids {
		e.scanStateNode(kid, h-1, bit)
	}
}

// inlineCallState has every object the inlined frames' slots of s, a
// call's from the innermost of them, name escape: Go makes their frames of
// those slots while the call is under way, for a stack trace and the
// frames' depth, where it could make no object without making it twice.

func (e *escaper) inlineCallState(s *FrameState) {
	if e.seenInline == nil {
		e.seenInline = e.f.bools(e.f.nextState)
	}
	if s.id < len(e.seenInline) {
		if e.seenInline[s.id] {
			return
		}
		e.seenInline[s.id] = true
	}
	in := s.Inline
	for in.Parent != nil {
		in = in.Parent
	}
	for i, v := range s.All() {
		if i < in.Base {
			continue
		}
		if r, o := e.roleOf(v); r != roleNone {
			e.escape(o)
		}
	}
}

// leftOutState is inlineCallState of v, a call made with its innermost
// inlined frame left out (Value's LeftOut), which never goes on past the
// call (the builder's planInlined): the frames Go makes while the callee
// runs are the others, and an object their slots name is made at the
// call, on its path alone, as an operand is (use), not everywhere.
func (e *escaper) leftOutState(v *Value) {
	s := v.State
	in := s.Inline
	for in.Parent != nil {
		in = in.Parent
	}
	for i, x := range s.All() {
		if i >= in.Base && i < s.Inline.Base && x != nil {
			e.use(v, -1, x)
		}
	}
}

// propagate has an object stored into one that escapes escape too, and
// one Go cannot make.
func (e *escaper) propagate() {
	var inBuf [8]*virtual
	for changed := true; changed; {
		changed = false
		for _, o := range e.objs {
			if o.phi != nil {
				// A merge's object is made with its inputs, and they with
				// it: its phi is a value's if any is; theirs merged by it, if
				// it is.
				inputs := e.inputsOf(o, inBuf[:0])
				if len(inputs) == 0 && !o.escaped {
					o.escaped, changed = true, true
				}
				for _, in := range inputs {
					if in.escaped != o.escaped {
						in.escaped, o.escaped, changed = true, true, true
					}
				}
				if !o.escaped {
					// Of one prototype, as a shape says, which is known
					// before a walk finds their shapes at the merge the
					// same, or has it made (mergeInputs) -- literals' sites
					// have roots of their own, so theirs differ. An input
					// merged in a cycle is known once one of the cycle is.
					for _, in := range inputs {
						if o.shape == 0 && in.shape != 0 {
							o.shape, o.proto, o.site, o.isArray, changed = in.shape, in.proto, in.site, in.isArray, true
						}
					}
					for _, in := range inputs {
						if in.shape != 0 && (in.proto != o.proto || in.isArray != o.isArray) {
							o.escaped, changed = true, true
						}
					}
				}
			} else if !o.escaped && o.shape == 0 {
				a, _ := e.f.virtualRootOf(o.site.Pool)
				shape, proto, ok := a.shape, a.proto, a.ok
				if ok {
					// Kept alive with the code by the VM, as its answer
					// was when asked here.
					e.f.VirtualAsked = e.f.appendUintptr(e.f.VirtualAsked, o.site.Pool)
				}
				if !ok || shape == 0 || proto == 0 {
					o.escaped, changed = true, true
					continue
				}
				o.shape, o.proto = shape, proto
			}
			if !o.escaped {
				continue
			}
			for _, h := range o.holds {
				if !h.escaped {
					h.escaped, changed = true, true
				}
			}
		}
		if !changed {
			// A cycle of merges no object made in the code is of.
			for _, o := range e.objs {
				if !o.escaped && o.shape == 0 {
					o.escaped, changed = true, true
				}
			}
		}
	}
}

// live reports whether any object is left unmade.
func (e *escaper) live() bool {
	for _, o := range e.objs {
		if !o.escaped {
			return true
		}
	}
	return false
}

// syncEntries has the entries dropped be those the objects left unmade
// are merged with (virtual's entries), and reports whether it changed
// them. An object made after all, its entries are put back: the cuts so
// far undone, which is what makes it simple, and those still wanted made
// again. Which is why an entry costs nothing dropped for an object that
// is made in the end -- it had cost a loop its way in. The phis that merge
// an object with an entry's slot are the object still (its role), merging
// it alone.
func (e *escaper) syncEntries() bool {
	f := e.f
	var want []*Block
	for _, en := range e.entries {
		for _, o := range e.objs {
			if !o.escaped && slices.Contains(o.entries, en.Block) {
				want = append(want, en.Block)
				break
			}
		}
	}
	// And the deep calls' paths an object left unmade meets the join of.
	for _, o := range e.objs {
		if o.escaped {
			continue
		}
		for _, b := range o.entries {
			if deepJoin(b) && !slices.Contains(want, b) {
				want = append(want, b)
			}
		}
	}
	if slices.Equal(want, e.dropped) {
		return false
	}
	// What the walks made has an operand for each edge as it was.
	e.dropPhis()
	for i := len(e.cuts) - 1; i >= 0; i-- {
		c := &e.cuts[i]
		c.s.Preds = slices.Insert(c.s.Preds, c.j, c.pred)
		c.s.Backedge = slices.Insert(c.s.Backedge, c.j, c.backedge)
		for n, v := range c.phis {
			v.Args = slices.Insert(v.Args, c.j, c.args[n])
		}
	}
	e.cuts = e.cuts[:0]
	f.Entries = append(f.Entries[:0], e.entries...)
	f.Unresumed = append(f.Unresumed[:0], e.unresumed...)
	f.Unentered = append(f.Unentered[:0], e.unentered...)
	entries := f.Entries[:0]
	for _, en := range f.Entries {
		if !slices.Contains(want, en.Block) {
			entries = append(entries, en)
			continue
		}
		if pc := int(en.Block.Header.PC); en.OSR && !slices.Contains(f.Unentered, pc) {
			// Its loop's header, the interpreter's PC.
			f.Unentered = f.appendInt(f.Unentered, pc)
		}
		for _, s := range en.Block.Succs {
			if j := slices.Index(s.Preds, en.Block); j >= 0 {
				e.cut(s, j)
			}
		}
	}
	for _, b := range want {
		if deepJoin(b) {
			for _, s := range b.Succs {
				if j := slices.Index(s.Preds, b); j >= 0 {
					e.cut(s, j)
				}
			}
		}
	}
	f.Entries = entries
	e.dropped = want
	reorder(f, e.cut)
	e.dom = nil
	return true
}

// deepJoin reports whether b is the block of a call in tail position made
// natively with its inlined frame left out where the stack is deep, which
// goes on at the join with the frame's code where the stack is shallow
// (the builder's planInlined): a path escape analysis may drop, as an
// entry's, where an object it leaves unmade meets the call's result there.
func deepJoin(b *Block) bool {
	if !b.Deferred || b.Kind != BlockPlain || len(b.Succs) != 1 {
		return false
	}
	for i := len(b.Values) - 1; i >= 0; i-- {
		if v := b.Values[i]; v.Op == OpCall {
			return v.LeavesFrame()
		}
	}
	return false
}

// leaveDeep ends each deep call's path dropped (deepJoin, syncEntries):
// the call returns to the code's lazy exit (InlineCache's LazyReturn), Go
// going on in the interpreter at the state the call is described by with
// the callee's answer, and the block ends at an exit nothing reaches,
// which names no value.
func (e *escaper) leaveDeep() {
	for _, b := range e.dropped {
		if deepJoin(b) {
			leaveDeepPath(e.f, b)
		}
	}
}

// leaveDeepPath ends deep call's path b, its edge to the join cut: the
// call returns to the code's lazy exit (InlineCache's LazyReturn), and the
// block ends at an exit nothing reaches, which names no value.
func leaveDeepPath(f *Func, b *Block) {
	for i := len(b.Values) - 1; i >= 0; i-- {
		if v := b.Values[i]; v.Op == OpCall {
			v.IC.LazyReturn = true
			break
		}
	}
	b.Succs = b.Succs[:0]
	b.Kind, b.State, b.ExitKind = BlockExit, f.newState(FrameState{Site: -1}), ir.HostExit
}

// dropDeepJoin cuts deep call's path b's edge to its join, and the join's
// phis' operands from it, for good (leaveDeepPath), as syncEntries cuts
// one for a while.
func dropDeepJoin(b *Block) {
	for _, s := range b.Succs {
		j := slices.Index(s.Preds, b)
		if j < 0 {
			continue
		}
		for _, v := range s.Values {
			if v.Op == OpPhi {
				v.Args = slices.Delete(slices.Clone(v.Args), j, j+1)
			}
		}
		s.Preds = slices.Delete(slices.Clone(s.Preds), j, j+1)
		s.Backedge = slices.Delete(slices.Clone(s.Backedge), j, j+1)
	}
}

// dominators is the function's dominator tree, which only dropping
// entries changes.
func (e *escaper) dominators() *domTree {
	if e.dom == nil {
		e.dom = dominators(e.f)
	}
	return e.dom
}

// cut cuts edge j of block s, for syncEntries to undo.
func (e *escaper) cut(s *Block, j int) {
	c := edgeCut{s: s, pred: s.Preds[j], j: j, backedge: s.Backedge[j]}
	for _, v := range s.Values {
		if v.Op == OpPhi {
			c.phis, c.args = append(c.phis, v), append(c.args, v.Args[j])
			v.Args = slices.Delete(slices.Clone(v.Args), j, j+1)
		}
	}
	s.Preds = slices.Delete(slices.Clone(s.Preds), j, j+1)
	s.Backedge = slices.Delete(slices.Clone(s.Backedge), j, j+1)
	e.cuts = append(e.cuts, c)
}

// dropPhis takes the phis the walks made out of their blocks: unused, as
// no transform has run, and counted in no value's uses.
func (e *escaper) dropPhis() {
	if len(e.phis) == 0 {
		return
	}
	made := make(map[*Value]bool, len(e.phis))
	blocks := map[*Block]bool{}
	for k, p := range e.phis {
		made[p], blocks[k.b] = true, true
	}
	for b := range blocks {
		b.Values = slices.DeleteFunc(b.Values, func(v *Value) bool { return made[v] })
	}
	clear(e.phis)
}

// reorder puts the blocks the entries reach in reverse post-order from
// them again, as the builder ordered them (translate), and numbers them so:
// with an entry gone, a block it had been first met from may be met later
// than a block it dominates now.
func reorder(f *Func, cut func(s *Block, j int)) {
	n := len(f.Blocks)
	// By block: one put back has the ID it had, which another may have now.
	seen := make(map[*Block]bool, n)
	order := make([]*Block, 0, n)
	var visit func(*Block)
	visit = func(b *Block) {
		if seen[b] {
			return
		}
		seen[b] = true
		for i := len(b.Succs) - 1; i >= 0; i-- {
			visit(b.Succs[i])
		}
		order = append(order, b)
	}
	for i := len(f.Entries) - 1; i >= 0; i-- {
		visit(f.Entries[i].Block)
	}
	for i, j := 0, len(order)-1; i < j; i, j = i+1, j-1 {
		order[i], order[j] = order[j], order[i]
	}
	for _, b := range order {
		for j := 0; j < len(b.Preds); {
			if seen[b.Preds[j]] {
				j++
			} else {
				cut(b, j)
			}
		}
	}
	f.Blocks = append(f.Blocks[:0], order...)
	for i, b := range f.Blocks {
		b.ID = i
	}
}

// flow finds each object's state at every point the code uses it -- every
// read of it, every frame state naming it -- and what each of its
// operations becomes (plans), as TurboFan's escape analysis follows a
// virtual object's fields through the graph. Each block's state is its
// forward predecessors' -- the same shape, its properties merged by phis
// where they differ, at a loop's header all of them (header). An operation
// it cannot know, a shape it cannot follow, has the object escape (again).
func (e *escaper) flow() {
	f := e.f
	clear(e.planIdx)
	e.planList = e.planList[:0]
	e.uses = e.uses[:0]
	e.loops = e.loops[:0]
	clear(e.making)
	clear(e.reals)
	clear(e.controls)
	nn := int(f.nextNode)
	if cap(e.nodeObjs) < nn {
		e.nodeObjs = make([]nodeObjSpan, nn)
	} else {
		e.nodeObjs = e.nodeObjs[:nn]
	}
	for i := range e.nodeObjs {
		e.nodeObjs[i].start = -1
	}
	e.stateObjBuf = e.stateObjBuf[:0]
	e.snapBuf = e.snapBuf[:0]
	e.keyBuf = e.keyBuf[:0]
	e.addBuf = e.addBuf[:0]
	e.makings = 0
	dom := e.dominators()
	e.indexUses()
	nblks := len(f.Blocks)
	for _, o := range e.objs {
		o.fields = 0
		if !o.escaped {
			if cap(o.out) >= nblks {
				o.out = o.out[:nblks]
				clear(o.out)
			} else if f.ws != nil {
				o.out = f.ws.escVstatePtrs.Make(nblks)
			} else {
				o.out = make([]*vstate, nblks)
			}
		} else {
			o.out = nil
		}
	}
	if cap(e.cur) < len(e.objs) {
		e.cur = make([]*vstate, len(e.objs))
	} else {
		e.cur = e.cur[:len(e.objs)]
	}
	cur := e.cur
	for _, b := range f.Blocks {
		for k, o := range e.objs {
			cur[k] = nil
			if o.escaped {
				continue
			}
			def := o.defBlock()
			if !e.reached(def) {
				// On a path only a dropped entry took, gone with it.
				e.escape(o)
				continue
			}
			if !dom.dominates(def, b) {
				continue
			} else if b == def {
				if o.phi != nil {
					cur[k] = e.mergeInputs(o, b)
				}
				continue
			}
			cur[k] = e.merge(o, b)
		}
		if b.LoopHeader && b.Header != nil {
			e.record(escState{b: b, s: b.Header, head: true}, cur)
		}
		for _, v := range b.Values {
			if v.ID < len(e.matHead) {
				if head := e.matHead[v.ID]; head != 0 {
					e.materializeAt(v, head, cur)
				}
			}
			if v.State != nil {
				e.record(escState{v: v, s: v.State}, cur)
			}
			r, o := e.roleOf(v)
			if r == roleCall && !o.escaped {
				if o.isArray {
					fields := e.initialArrayFields(o)
					cur[o.id] = e.newVstate(vstate{shape: o.shape, fields: fields})
					o.fields = max(o.fields, len(fields))
				} else {
					cur[o.id] = e.newVstate(vstate{shape: o.shape})
				}
				continue
			}
			if (r == roleNone || r == roleCall) && v.Op != OpPhi {
				// An object made already, an operand: the object made -- of
				// a take too, which, made, keeps what it is given. One a
				// take found made only since its uses were classified has
				// not been made for it.
				for i, a := range v.Args {
					ar, ao := e.roleOf(a)
					if ar != roleObj || ao.escaped {
						continue
					}
					if st := cur[ao.id]; st != nil && st.real != nil {
						if e.reals == nil {
							e.reals = map[*Value][]realArg{}
						}
						e.reals[v] = append(e.reals[v], realArg{i, st.real})
					} else if r == roleCall {
						e.escape(ao)
					}
				}
			}
			if v.Op == OpLength && len(v.Args) == 1 {
				if ar, ao := e.roleOf(v.Args[0]); ar == roleObj && !ao.escaped && ao.isArray {
					st := cur[ao.id]
					if st == nil {
						e.escape(ao)
					} else if st.real != nil {
						if e.reals == nil {
							e.reals = map[*Value][]realArg{}
						}
						e.reals[v] = append(e.reals[v], realArg{0, st.real})
					} else {
						e.setPlan(v, escPlan{kind: escLength, index: len(st.fields)})
					}
				}
				continue
			}
			if v.Op == OpLoadCell {
				if r, o := e.roleOf(v.Args[0]); (r == rolePropCell || r == roleElemCell) && !o.escaped {
					if p, ok := e.getPlan(v.Args[0]); ok {
						switch p.kind {
						case escField:
							e.setPlan(v, escPlan{kind: escField, field: p.field})
							if fr, w := e.roleOf(p.field); fr == roleObj && !w.escaped {
								// Another object not made: the read is it, and
								// its uses are that object's.
								if lr, lw := e.roleOf(v); lr != roleObj || lw != w {
									e.set(v, roleObj, w)
									e.again = true
									for i := range e.nodeObjs {
										e.nodeObjs[i].start = -1
									}
								}
							}
						case escDynElem:
							e.setPlan(v, escPlan{kind: escDynLoad, field: v.Args[0]})
						}
					}
				}
				continue
			}
			if v.Op == OpAccessorIs || v.Op == OpAccessorFn {
				// The cell is a prototype's (escHolder), whose accessor
				// the object not made reads as one made does; an accessor
				// of its own is no value the code holds.
				if r, o := e.roleOf(v.Args[0]); r == rolePropCell && !o.escaped {
					if p, ok := e.getPlan(v.Args[0]); ok && p.kind != escHolder {
						e.escape(o)
					}
				}
				continue
			}
			if v.Op == OpElemRead || v.Op == OpElemCell || v.Op == OpElemWrite || v.Op == OpElemStore {
				if len(v.Args) < 2 {
					continue
				}
				pr, o := e.roleOf(v.Args[0])
				if pr != rolePtr || o.escaped || !o.isArray {
					continue
				}
				st := cur[o.id]
				if st == nil {
					e.escape(o)
					continue
				}
				if st.real != nil {
					if e.reals == nil {
						e.reals = map[*Value][]realArg{}
					}
					e.reals[v] = append(e.reals[v], realArg{0, st.ptr})
					if v.Op == OpElemStore {
						if wr, w := e.roleOf(v.Args[2]); wr == roleObj && !w.escaped {
							e.escape(w)
						}
					}
					continue
				}
				idx, isConst := constElemIndex(v.Args[1])
				switch v.Op {
				case OpElemWrite, OpElemStore:
					if !isConst || idx < 0 || idx >= len(st.fields) {
						e.escape(o)
						continue
					}
					if isHoleVal(st.fields[idx]) {
						if f.ArrayProtos[0].Object == 0 {
							e.escape(o)
							continue
						}
						o.needsNoElems = true
					}
					var x *Value
					if v.Op == OpElemWrite {
						x = e.boxFor(v)
						e.setPlan(v, escPlan{kind: escBox, field: x})
					} else {
						x = v.Args[2]
						e.setPlan(v, escPlan{kind: escDrop})
					}
					fields := f.refsOf(len(st.fields))
					copy(fields, st.fields)
					fields[idx] = x
					cur[o.id] = e.newVstate(vstate{shape: st.shape, fields: fields})
				case OpElemRead:
					if isConst {
						if idx < 0 || idx >= len(st.fields) {
							e.escape(o)
							continue
						}
						x := st.fields[idx]
						if isHoleVal(x) {
							e.escape(o)
							continue
						}
						if r, w := e.roleOf(x); r == roleObj && !w.escaped {
							e.escape(w)
							continue
						}
						e.setPlan(v, escPlan{kind: escUnbox, field: x})
						continue
					}
					if (len(st.fields) == 1 || len(st.fields) == 2) && (v.Args[1].Type == Float64 || v.Args[1].Type == Int32) {
						e0 := st.fields[0]
						var e1 *Value
						if len(st.fields) == 2 {
							e1 = st.fields[1]
						}
						if isHoleVal(e0) || e1 != nil && isHoleVal(e1) {
							e.escape(o)
							continue
						}
						if r, w := e.roleOf(e0); r == roleObj && !w.escaped {
							e.escape(w)
							continue
						}
						if e1 != nil {
							if r, w := e.roleOf(e1); r == roleObj && !w.escaped {
								e.escape(w)
								continue
							}
						}
						e.setPlan(v, escPlan{kind: escDynElem, field: e0, field2: e1, key: v.Args[1]})
						continue
					}
					e.escape(o)
				case OpElemCell:
					if isConst {
						if idx < 0 || idx >= len(st.fields) {
							e.escape(o)
							continue
						}
						x := st.fields[idx]
						if isHoleVal(x) {
							if f.ArrayProtos[0].Object == 0 {
								e.escape(o)
								continue
							}
							o.needsNoElems = true
							x = e.undefConst(o)
						}
						e.setPlan(v, escPlan{kind: escField, field: x})
						continue
					}
					if (len(st.fields) == 1 || len(st.fields) == 2) && (v.Args[1].Type == Float64 || v.Args[1].Type == Int32) {
						e0 := st.fields[0]
						var e1 *Value
						if len(st.fields) == 2 {
							e1 = st.fields[1]
						}
						if isHoleVal(e0) {
							if f.ArrayProtos[0].Object == 0 {
								e.escape(o)
								continue
							}
							o.needsNoElems = true
							e0 = e.undefConst(o)
						}
						if e1 != nil && isHoleVal(e1) {
							if f.ArrayProtos[0].Object == 0 {
								e.escape(o)
								continue
							}
							o.needsNoElems = true
							e1 = e.undefConst(o)
						}
						if r, w := e.roleOf(e0); r == roleObj && !w.escaped {
							e.escape(w)
							continue
						}
						if e1 != nil {
							if r, w := e.roleOf(e1); r == roleObj && !w.escaped {
								e.escape(w)
								continue
							}
						}
						e.setPlan(v, escPlan{kind: escDynElem, field: e0, field2: e1, key: v.Args[1]})
						continue
					}
					e.escape(o)
				}
				continue
			}
			if v.Op != OpPropRead && v.Op != OpPropCell && v.Op != OpPropWrite || len(v.Args) == 0 {
				continue
			}
			pr, o := e.roleOf(v.Args[0])
			if pr != rolePtr || o.escaped {
				continue
			}
			st := cur[o.id]
			if st == nil {
				e.escape(o)
				continue
			}
			if st.real != nil {
				// Made: the object's own code, on the object made, what it
				// stores made too.
				if e.reals == nil {
					e.reals = map[*Value][]realArg{}
				}
				e.reals[v] = append(e.reals[v], realArg{0, st.ptr})
				if v.Op == OpPropWrite {
					if wr, w := e.roleOf(v.Args[1]); wr == roleObj && !w.escaped {
						e.escape(w)
					}
				}
				continue
			}
			switch v.Op {
			case OpPropRead:
				if !o.isArray {
					if k, ok := ownField(v, st); ok {
						x := st.fields[k]
						if r, w := e.roleOf(x); r == roleObj && !w.escaped {
							// An object read as a number, which exits: made.
							e.escape(w)
							continue
						}
						e.setPlan(v, escPlan{kind: escUnbox, field: x})
						continue
					}
				}
				e.escape(o)
			case OpPropCell:
				if v.Tries() {
					e.escape(o)
					continue
				}
				if !o.isArray {
					if k, ok := ownField(v, st); ok {
						e.setPlan(v, escPlan{kind: escField, field: st.fields[k]})
						continue
					}
				}
				if chain, k, ok := protoIndex(v, st.shape); ok && chain.Holders[0].Object != 0 && chain.Holders[0].Object == o.proto {
					e.setPlan(v, escPlan{kind: escHolder, holders: chain, index: k})
					continue
				}
				e.escape(o)
			case OpPropWrite:
				x := v.Args[1]
				if k, ok := ownIndex(v, st.shape); ok && k < len(st.fields) {
					fields := f.refsOf(len(st.fields))
					copy(fields, st.fields)
					fields[k] = x
					cur[o.id] = e.newVstate(vstate{shape: st.shape, fields: fields, keys: st.keys, adds: st.adds})
					e.setPlan(v, escPlan{kind: escDrop})
					continue
				}
				add := addFrom(v, st.shape)
				if add == nil {
					e.escape(o)
					continue
				}
				p := escPlan{kind: escDrop}
				if !add.Define {
					var chainBuf [8]Holder
					chain := add.ChainInto(chainBuf[:0])
					if len(chain) == 0 || chain[0].Object != o.proto {
						e.escape(o)
						continue
					}
					p = escPlan{kind: escCheck, add: add}
				}
				fields := f.refsOf(len(st.fields) + 1)
				copy(fields, st.fields)
				fields[len(st.fields)] = x
				kstart := len(e.keyBuf)
				e.keyBuf = append(e.keyBuf, st.keys...)
				e.keyBuf = append(e.keyBuf, v.Key)
				keys := e.keyBuf[kstart:len(e.keyBuf):len(e.keyBuf)]
				astart := len(e.addBuf)
				e.addBuf = append(e.addBuf, st.adds...)
				e.addBuf = append(e.addBuf, add)
				adds := e.addBuf[astart:len(e.addBuf):len(e.addBuf)]
				cur[o.id] = e.newVstate(vstate{shape: add.Next, fields: fields, keys: keys, adds: adds})
				o.fields = max(o.fields, len(fields))
				e.setPlan(v, p)
			}
		}
		if b.State != nil {
			e.record(escState{b: b, s: b.State}, cur)
		}
		if r, o := e.roleOf(b.Control); r == roleObj && !o.escaped {
			if st := cur[o.id]; st != nil && st.real != nil {
				if e.controls == nil {
					e.controls = map[*Block]*Value{}
				}
				e.controls[b] = st.real
			} else {
				e.escape(o)
			}
		}
		for k, o := range e.objs {
			if !o.escaped {
				o.out[b.ID] = cur[k]
			}
		}
	}
	e.backEdges()
}

// reached reports whether b is among the function's blocks: one only a
// dropped entry reached is not (reorder), and has an ID that is another's.
func (e *escaper) reached(b *Block) bool {
	return b.ID < len(e.f.Blocks) && e.f.Blocks[b.ID] == b
}

func (e *escaper) materializeAt(v *Value, head int32, cur []*vstate) {
	var matBuf [8]*virtual
	objs := matBuf[:0]
	for idx := head; idx != 0; idx = e.matNodes[idx-1].next {
		objs = append(objs, e.matNodes[idx-1].obj)
	}
	slices.Reverse(objs)
	e.materialize(v, objs, cur)
}

// materialize has the objects objs that v needs made, and are not yet,
// made before it: its state then, which names them not made, is the
// making's (matState); after it, they are the objects made. An object
// holding another not made, of a state whose additions are not known, or
// past the keep cells, is made where it is taken instead.
func (e *escaper) materialize(v *Value, objs []*virtual, cur []*vstate) {
	f := e.f
	recorded := false
	for _, o := range objs {
		st := cur[o.id]
		if o.escaped || st != nil && st.real != nil {
			continue
		}
		if st == nil {
			// Not known here: made where it is taken.
			e.escape(o)
			continue
		}
		pool := e.poolOf(o, st)
		ok := pool != 0 && (o.isArray || len(st.adds) == len(st.fields))
		for _, x := range st.fields {
			if o.isArray && isHoleVal(x) {
				ok = false
			}
			if r, w := e.roleOf(x); r == roleObj && !w.escaped {
				ok = false
			}
		}
		if !ok {
			e.escape(o)
			continue
		}
		if e.points == nil {
			e.points = map[[2]int]*matPoint{}
		}
		if f.KeepCopies+e.makings >= f.keepLimit() {
			// Past the keeps it may add: each making takes one, numbered
			// when it is made (makeAt).
			e.escape(o)
			continue
		}
		e.makings++
		key := [2]int{v.ID, o.id}
		mp := e.points[key]
		if mp == nil {
			mp = &matPoint{o: o, obj: f.slot(), ptr: f.slot()}
			e.points[key] = mp
		}
		mp.st, mp.pool, mp.at = st, pool, v
		if !recorded {
			// The state before v, v's own being rewritten past the making.
			e.record(escState{v: v, s: v.State, mat: true}, cur)
			recorded = true
		}
		if e.making == nil {
			e.making = map[*Value][]*matPoint{}
		}
		e.making[v] = append(e.making[v], mp)
		cur[o.id] = made(mp.obj, mp.ptr)
	}
}

// pruneMade has an object the code would make on every path anyway, at
// the uses that need it made (mats), made where it is taken instead, as
// it was: left unmade to be made later, it saves nothing, and costs the
// compile a walk of the function, an entry dropped and its every value's
// rewriting. Kept are the objects that some path to a return takes past
// their making -- or round their loop, to be taken again -- and those a
// merge kept needs (mergeAt). It is here, before the walk, so that an
// object not worth it costs no more than one that escapes.
func (e *escaper) pruneMade() {
	if len(e.matNodes) == 0 {
		return
	}
	f := e.f
	nb := len(f.Blocks)
	nObj := len(e.objs)
	hasMade := f.bools(nObj)
	nMade := 0
	for i := range e.matNodes {
		o := e.matNodes[i].obj
		if !hasMade[o.id] {
			hasMade[o.id] = true
			nMade++
		}
	}
	madeFlat := f.bools(nMade * nb)
	made := make([][]bool, nObj)
	off := 0
	for i := range e.matNodes {
		nd := &e.matNodes[i]
		o := nd.obj
		if made[o.id] == nil {
			made[o.id] = madeFlat[off : off+nb]
			off += nb
		}
		made[o.id][nd.v.Block.ID] = true
	}
	seen := f.bools(nb)
	needed := f.bools(nObj)
	var inBuf [8]*virtual
	for changed := true; changed; {
		changed = false
		clear(needed)
		for _, m := range e.objs {
			if m.phi != nil && !m.escaped {
				for _, in := range e.inputsOf(m, inBuf[:0]) {
					needed[in.id] = true
				}
			}
		}
		for _, o := range e.objs {
			if o.escaped || made[o.id] == nil || needed[o.id] || o.phi != nil && o.phi.Block.LoopHeader {
				// A loop's merge saves an object each turn, made once.
				continue
			}
			if !e.passesUnmade(o, made[o.id], seen) {
				e.escape(o)
				changed = true
			}
		}
		if changed {
			e.propagate()
		}
	}
}

// passesUnmade reports whether a path from o's taking reaches a return,
// or its taking again, through no block that makes it (made).
func (e *escaper) passesUnmade(o *virtual, made, seen []bool) bool {
	def := o.defBlock()
	if made[def.ID] {
		return false
	}
	clear(seen)
	work := append(e.work[:0], def)
	seen[def.ID] = true
	for len(work) != 0 {
		b := work[len(work)-1]
		work = work[:len(work)-1]
		if b.Kind == BlockReturn {
			e.work = work
			return true
		}
		for _, s := range b.Succs {
			if s == def {
				e.work = work
				return true
			}
			if !seen[s.ID] && !made[s.ID] {
				seen[s.ID] = true
				work = append(work, s)
			}
		}
	}
	e.work = work
	return false
}

// poolOf is the pool an object of state st is made from: the pool of an
// object it is, or merges, whose objects have the shape its first
// addition is from; 0 if there is none. A construction's pool may be
// filled for another prototype since its take checked it, where it runs
// out (jitRefillPool): the first addition, which compares the shape, then
// exits, and an object with none could not tell, so it has no pool.
func (e *escaper) poolOf(o *virtual, st *vstate) uintptr {
	root := o.shape
	if len(st.adds) != 0 {
		root = st.adds[0].From
	}
	seen := map[*virtual]bool{}
	var find func(o *virtual) uintptr
	find = func(o *virtual) uintptr {
		if seen[o] {
			return 0
		}
		seen[o] = true
		if o.phi == nil {
			if o.isArray {
				if o.shape == root && !o.site.Shared && (len(st.fields) == 0 ||
					len(st.fields) == o.arrayLen && (o.site.Literal || o.site.Argc >= 2 || len(st.fields) <= int(o.site.PoolRoom))) {
					return o.site.Pool
				}
				return 0
			}
			if o.shape == root && (len(st.adds) != 0 || !o.site.Receiver) {
				return o.site.Pool
			}
			return 0
		}
		var inBuf [8]*virtual
		for _, in := range e.inputsOf(o, inBuf[:0]) {
			if p := find(in); p != 0 {
				return p
			}
		}
		return 0
	}
	return find(o)
}

// merge is o's state at b's start: its forward predecessors', which have
// the same shape, the properties that differ merged by phis; nil at a
// loop's header, or where a predecessor's is not known.
func (e *escaper) merge(o *virtual, b *Block) *vstate {
	if b.LoopHeader {
		return e.header(o, b)
	}
	var in *vstate
	same := true
	for j, p := range b.Preds {
		if b.Backedge[j] {
			return nil
		}
		ps := o.out[p.ID]
		if ps == nil {
			return nil
		}
		switch {
		case in == nil:
			in = ps
		case ps == in:
		case !sameMade(ps, in) || ps.shape != in.shape || len(ps.fields) != len(in.fields):
			// Made on one path and not on another, or two made: if o is
			// dead at and past b, no merged state is needed; otherwise
			// make it where it is taken.
			if !e.liveAt(o, nil, b) {
				return nil
			}
			e.escape(o)
			return nil
		case in.real != nil:
		default:
			same = false
		}
	}
	if same || in.real != nil {
		return in
	}
	fields := e.f.refsOf(len(in.fields))
	for k := range fields {
		x := in.fields[k]
		if o.isArray && isHoleVal(x) {
			allHole := true
			for _, p := range b.Preds {
				if !isHoleVal(o.out[p.ID].fields[k]) {
					allHole = false
					break
				}
			}
			if !allHole {
				e.escape(o)
				return nil
			}
			fields[k] = x
			continue
		}
		for _, p := range b.Preds {
			y := o.out[p.ID].fields[k]
			if o.isArray && isHoleVal(y) {
				e.escape(o)
				return nil
			}
			if y != x {
				x = nil
				break
			}
		}
		if x == nil {
			x = e.phi(o, b, k)
		}
		fields[k] = x
	}
	return e.newVstate(vstate{shape: in.shape, fields: fields, keys: in.keys, adds: in.adds})
}

// mergeInputs is merged object m's state at its phi's block: each edge's
// object's state there, which have the same shape, their properties merged
// by phis where they differ; nil, m made, where they do not, or where an
// object merged may be used past the merge (liveAt), whose properties m's
// writes would then change.
func (e *escaper) mergeInputs(m *virtual, b *Block) *vstate {
	var inBuf [8]*virtual
	for _, o := range e.inputsOf(m, inBuf[:0]) {
		if e.liveAt(o, m, b) {
			e.escape(m)
			return nil
		}
	}
	if b.LoopHeader {
		return e.header(m, b)
	}
	var statesBuf [8]*vstate
	var states []*vstate
	if len(b.Preds) <= len(statesBuf) {
		states = statesBuf[:len(b.Preds)]
	} else {
		states = make([]*vstate, len(b.Preds))
	}
	for j, p := range b.Preds {
		_, o := e.roleOf(m.phi.Args[j])
		var ps *vstate
		if !b.Backedge[j] && o != nil && !o.escaped {
			ps = o.out[p.ID]
		}
		if ps == nil || ps.real != nil || j > 0 && (ps.shape != states[0].shape || len(ps.fields) != len(states[0].fields)) {
			e.escape(m)
			return nil
		}
		states[j] = ps
	}
	in := states[0]
	fields := e.f.refsOf(len(in.fields))
	for k := range fields {
		x := in.fields[k]
		if m.isArray && isHoleVal(x) {
			allHole := true
			for _, st := range states {
				if !isHoleVal(st.fields[k]) {
					allHole = false
					break
				}
			}
			if !allHole {
				e.escape(m)
				return nil
			}
			fields[k] = e.holeConst(m)
			continue
		}
		for _, st := range states {
			y := st.fields[k]
			if m.isArray && isHoleVal(y) {
				e.escape(m)
				return nil
			}
			if y != x {
				x = nil
				break
			}
		}
		if x == nil {
			if p := e.phis[phiKey{b, m.id, k}]; p != nil {
				x = p
			} else {
				args := e.f.refsOf(len(states))
				for j, st := range states {
					args[j] = st.fields[k]
				}
				x = e.phiOf(m, b, k, args)
			}
		}
		fields[k] = x
	}
	m.fields = max(m.fields, len(fields))
	return e.newVstate(vstate{shape: in.shape, fields: fields, keys: in.keys, adds: in.adds})
}

// liveAt reports whether object o, merged into m at b, may be used past
// the merge: whether a use of it, but m's phi, is on a path from b that
// does not make it again first -- a value's operand, a control, a frame
// state's slot (useBlocks), another phi's operand at the end of the
// predecessor it comes from -- or an object holds it, whose state names
// it with no use of its own, wherever that goes.
func (e *escaper) liveAt(o, m *virtual, b *Block) bool {
	if o.held {
		return true
	}
	def := o.defBlock()
	if o.phi == nil && def == b {
		// Taken in the merge's own block, past its phis: every path from
		// the merge makes it again first, but for another phi there that
		// merges it as m does, which is the same object. A register
		// loop's header is its body's first block (the compile package's
		// loopTest), where the turn's object is taken anew.
		for _, u := range e.phiUses[o.id] {
			if (m == nil || u != m.phi) && u.Block == b {
				return true
			}
		}
		return false
	}
	f := e.f
	nblks := len(f.Blocks)
	if cap(e.used) < nblks {
		e.used = make([]bool, nblks)
		e.seen = make([]bool, nblks)
	} else {
		e.used = e.used[:nblks]
		e.seen = e.seen[:nblks]
		clear(e.used)
		clear(e.seen)
	}
	used, seen := e.used, e.seen
	for _, id := range e.useBlocks[o.id] {
		used[id] = true
	}
	for _, u := range e.phiUses[o.id] {
		if m != nil && u == m.phi {
			continue
		}
		// A phi uses o at the end of each predecessor o comes in from,
		// not in its block: a register loop's end, where the copy of its
		// test before it ends too (the compile package's loopTest), merges
		// the object the loop began with, from the way round the loop
		// that the loop's merge is not on.
		for j, a := range u.Args {
			if _, x := e.roleOf(a); x == o && j < len(u.Block.Preds) {
				used[u.Block.Preds[j].ID] = true
			}
		}
	}
	work := append(e.work[:0], b)
	seen[b.ID] = true
	for len(work) != 0 {
		blk := work[len(work)-1]
		work = work[:len(work)-1]
		if used[blk.ID] {
			e.work = work
			return true
		}
		for _, s := range blk.Succs {
			if !seen[s.ID] && s != def {
				seen[s.ID] = true
				work = append(work, s)
			}
		}
	}
	e.work = work
	return false
}

// liveIn reports whether object o may be used in or past loop header b: a
// use of it in a block b dominates -- but by b's own phis, which merge it
// as it comes in (mergeAt). One that is not has no state there, and none
// is merged for it round the loop.
func (e *escaper) liveIn(o *virtual, b *Block) bool {
	for _, id := range e.useBlocks[o.id] {
		if e.dom.dominates(b, e.f.Blocks[id]) {
			return true
		}
	}
	for _, u := range e.phiUses[o.id] {
		if u.Block != b && e.dom.dominates(b, u.Block) {
			return true
		}
	}
	return false
}

// indexUses lists, for each object, the blocks its values are used in --
// as an operand but a phi's, a control, a frame state's slot -- and the
// phis that merge them (liveAt, liveIn).
func (e *escaper) indexUses() {
	f := e.f
	if cap(e.useBlocks) < len(e.objs) {
		e.useBlocks, e.phiUses = make([][]int32, len(e.objs)), make([][]*Value, len(e.objs))
	}
	e.useBlocks, e.phiUses = e.useBlocks[:len(e.objs)], e.phiUses[:len(e.objs)]
	for i := range e.useBlocks {
		e.useBlocks[i], e.phiUses[i] = e.useBlocks[i][:0], e.phiUses[i][:0]
	}
	for _, b := range f.Blocks {
		bid := int32(b.ID)
		var last *FrameState
		for _, v := range b.Values {
			if v.Op == OpPhi {
				for _, a := range v.Args {
					if r, o := e.roleOf(a); r != roleNone && !o.escaped {
						e.phiUses[o.id] = append(e.phiUses[o.id], v)
					}
				}
				continue
			}
			for _, a := range v.Args {
				if r, o := e.roleOf(a); r != roleNone && !o.escaped {
					if us := e.useBlocks[o.id]; len(us) == 0 || us[len(us)-1] != bid {
						e.useBlocks[o.id] = append(us, bid)
					}
				}
			}
			if v.State != nil && v.State != last {
				for _, o := range e.objsInState(v.State) {
					if !o.escaped {
						if us := e.useBlocks[o.id]; len(us) == 0 || us[len(us)-1] != bid {
							e.useBlocks[o.id] = append(us, bid)
						}
					}
				}
				last = v.State
			}
		}
		if r, o := e.roleOf(b.Control); r != roleNone && !o.escaped {
			if us := e.useBlocks[o.id]; len(us) == 0 || us[len(us)-1] != bid {
				e.useBlocks[o.id] = append(us, bid)
			}
		}
		if b.State != nil {
			for _, o := range e.objsInState(b.State) {
				if !o.escaped {
					if us := e.useBlocks[o.id]; len(us) == 0 || us[len(us)-1] != bid {
						e.useBlocks[o.id] = append(us, bid)
					}
				}
			}
		}
		if b.Header != nil {
			for _, o := range e.objsInState(b.Header) {
				if !o.escaped {
					if us := e.useBlocks[o.id]; len(us) == 0 || us[len(us)-1] != bid {
						e.useBlocks[o.id] = append(us, bid)
					}
				}
			}
		}
	}
}

// predState is o's state at the end of b's predecessor j: for an object
// b's phi merges (mergeAt), that of the object the phi's operand j is.
func (e *escaper) predState(o *virtual, b *Block, j int) *vstate {
	if o.phi != nil && o.phi.Block == b {
		r, in := e.roleOf(o.phi.Args[j])
		if r != roleObj || in.escaped || in.out == nil {
			return nil
		}
		o = in
	}
	return o.out[b.Preds[j].ID]
}

// loopState is an object's state at a loop's header, whose phis' operands
// on its back edges flow fills in once it has walked the loop (backEdges).
type loopState struct {
	o  *virtual
	b  *Block
	st *vstate
}

// header is o's state at loop header b: its forward predecessors', which
// have the same shape, every property a phi, as TurboFan's and Graal's
// escape analyses give a loop's header a virtual object's fields as phis.
// What its back edges bring is known only after the loop (backEdges): an
// object of another shape there, or one made, has it made. Each phi's
// operands are set anew at each walk.
func (e *escaper) header(o *virtual, b *Block) *vstate {
	if !e.liveIn(o, b) {
		return nil
	}
	// Read once: an object held in a property below escapes, which may be
	// one this merges (x.next = x), whose state is then not known.
	var statesBuf [8]*vstate
	var states []*vstate
	if len(b.Preds) <= len(statesBuf) {
		states = statesBuf[:len(b.Preds)]
	} else {
		states = make([]*vstate, len(b.Preds))
	}
	var in *vstate
	for j := range b.Preds {
		if b.Backedge[j] {
			continue
		}
		ps := e.predState(o, b, j)
		if ps == nil || in != nil && (!sameMade(ps, in) || ps.shape != in.shape || len(ps.fields) != len(in.fields)) ||
			ps.real != nil && o.phi != nil && o.phi.Block == b {
			e.escape(o)
			return nil
		}
		states[j] = ps
		if in == nil {
			in = ps
		}
	}
	if in == nil {
		e.escape(o)
		return nil
	}
	if in.real != nil {
		// Made before the loop: made round it, if its back edges bring
		// the same (backEdges).
		e.loops = append(e.loops, loopState{o, b, in})
		return in
	}
	fields := e.f.refsOf(len(in.fields))
	for k := range fields {
		if o.isArray {
			anyHole, allHole := false, true
			for j := range b.Preds {
				if b.Backedge[j] {
					continue
				}
				if isHoleVal(states[j].fields[k]) {
					anyHole = true
				} else {
					allHole = false
				}
			}
			if anyHole {
				if !allHole {
					e.escape(o)
					return nil
				}
				fields[k] = e.holeConst(o)
				continue
			}
		}
		p := e.phiOf(o, b, k, nil)
		args := p.Args
		if len(args) != len(b.Preds) {
			args = e.f.refsOf(len(b.Preds))
		}
		for j := range b.Preds {
			if b.Backedge[j] {
				args[j] = p
			} else {
				args[j] = states[j].fields[k]
				if r, w := e.roleOf(args[j]); r == roleObj && !w.escaped {
					e.escape(w)
				}
			}
		}
		p.Args = args
		fields[k] = p
	}
	o.fields = max(o.fields, len(fields))
	st := e.newVstate(vstate{shape: in.shape, fields: fields, keys: in.keys, adds: in.adds})
	e.loops = append(e.loops, loopState{o, b, st})
	return st
}

// backEdges sets the operands on the back edges of the phis header made,
// what the loop's body leaves each object as, which must be of the shape
// it had at the header; it is made if not.
func (e *escaper) backEdges() {
	for _, l := range e.loops {
		if l.o.escaped {
			continue
		}
		for j := range l.b.Preds {
			if !l.b.Backedge[j] {
				continue
			}
			ps := e.predState(l.o, l.b, j)
			if ps == nil || !sameMade(ps, l.st) || ps.shape != l.st.shape || len(ps.fields) != len(l.st.fields) {
				e.escape(l.o)
				break
			}
			for k, p := range l.st.fields {
				x := ps.fields[k]
				if l.o.isArray {
					if isHoleVal(p) {
						if !isHoleVal(x) {
							e.escape(l.o)
							break
						}
						continue
					}
					if isHoleVal(x) {
						e.escape(l.o)
						break
					}
				}
				if r, w := e.roleOf(x); r == roleObj && !w.escaped {
					e.escape(w)
				}
				p.Args[j] = x
			}
		}
	}
}

// phi is the phi merging o's property k at b, made the first time it is
// asked for: what o's predecessors' states have there.
func (e *escaper) phi(o *virtual, b *Block, k int) *Value {
	if p := e.phis[phiKey{b, o.id, k}]; p != nil {
		return p
	}
	args := e.f.refsOf(len(b.Preds))
	for j, pred := range b.Preds {
		args[j] = o.out[pred.ID].fields[k]
	}
	return e.phiOf(o, b, k, args)
}

// phiOf is the phi merging o's property k at b of args, by b's
// predecessors, made the first time it is asked for.
func (e *escaper) phiOf(o *virtual, b *Block, k int, args []*Value) *Value {
	key := phiKey{b, o.id, k}
	if e.phis == nil {
		e.phis = map[phiKey]*Value{}
	}
	if p := e.phis[key]; p != nil {
		return p
	}
	f := e.f
	for j := range args {
		if isHoleVal(args[j]) {
			e.escape(o)
		}
		if r, w := e.roleOf(args[j]); r == roleObj && !w.escaped {
			// An object not made, merged with another value: made.
			e.escape(w)
		}
	}
	p := f.slot()
	p.Op, p.Type, p.Args, p.Block = OpPhi, Tagged, f.refsOf(len(args)), b
	copy(p.Args, args)
	b.Values = append([]*Value{p}, b.Values...)
	e.phis[key] = p
	return p
}

// objsInNode is where stateObjBuf lists the objects not made that node
// nd, of height h, and its subtree name, each once, in slot order: found
// the first time a flow round asks (nodeObjs), a node with one kid that
// names any sharing that kid's list. An object that escapes after its
// list is made stays in it, which its readers check.
func (e *escaper) objsInNode(nd *slotNode, h int) nodeObjSpan {
	sp := e.nodeObjs[nd.id]
	if sp.start >= 0 {
		return sp
	}
	if h == 0 {
		start := int32(len(e.stateObjBuf))
		for _, v := range nd.vals {
			if r, o := e.roleOf(v); r == roleObj && !o.escaped {
				dup := false
				for _, prev := range e.stateObjBuf[start:] {
					if prev == o {
						dup = true
						break
					}
				}
				if !dup {
					e.stateObjBuf = append(e.stateObjBuf, o)
				}
			}
		}
		sp = nodeObjSpan{start, int32(len(e.stateObjBuf))}
		e.nodeObjs[nd.id] = sp
		return sp
	}
	var only nodeObjSpan
	nonEmpty := 0
	for _, kid := range nd.kids {
		ksp := e.objsInNode(kid, h-1)
		if ksp.start != ksp.end {
			nonEmpty++
			only = ksp
		}
	}
	if nonEmpty == 0 {
		sp = nodeObjSpan{0, 0}
		e.nodeObjs[nd.id] = sp
		return sp
	}
	if nonEmpty == 1 {
		e.nodeObjs[nd.id] = only
		return only
	}
	start := int32(len(e.stateObjBuf))
	for _, kid := range nd.kids {
		ksp := e.nodeObjs[kid.id]
		for _, o := range e.stateObjBuf[ksp.start:ksp.end] {
			dup := false
			for _, prev := range e.stateObjBuf[start:] {
				if prev == o {
					dup = true
					break
				}
			}
			if !dup {
				e.stateObjBuf = append(e.stateObjBuf, o)
			}
		}
	}
	sp = nodeObjSpan{start, int32(len(e.stateObjBuf))}
	e.nodeObjs[nd.id] = sp
	return sp
}

// objsInState is the objects not made that s names, each once
// (objsInNode): a list in stateObjBuf, for indexUses and record to read,
// not write, which lasts until the flow round's end.
func (e *escaper) objsInState(s *FrameState) []*virtual {
	if s.slots == nil {
		return nil
	}
	sp := e.objsInNode(s.slots, s.height)
	if sp.start == sp.end {
		return nil
	}
	return e.stateObjBuf[sp.start:sp.end]
}

// addSnap appends o's state from cur (and any non-escaped objects its
// properties hold) to e.snapBuf[start:] if not already recorded there.
func (e *escaper) addSnap(o *virtual, cur []*vstate, start int) {
	for _, x := range e.snapBuf[start:] {
		if x.o == o {
			return
		}
	}
	st := cur[o.id]
	if st == nil {
		e.escape(o)
		return
	}
	e.snapBuf = append(e.snapBuf, escSnap{o, st})
	if st.real != nil {
		return
	}
	for _, x := range st.fields {
		if r, w := e.roleOf(x); r == roleObj && !w.escaped {
			e.addSnap(w, cur, start)
		}
	}
}

// record notes u, a frame state's use at a point, if the state names objects
// not made there: their states, and those of the objects their properties
// hold, which Go makes with them. An object whose state is not known there
// escapes.
func (e *escaper) record(u escState, cur []*vstate) {
	objs := e.objsInState(u.s)
	if len(objs) == 0 {
		return
	}
	start := len(e.snapBuf)
	for _, o := range objs {
		if !o.escaped {
			e.addSnap(o, cur, start)
		}
	}
	if len(e.snapBuf) != start {
		u.snap = e.snapBuf[start:len(e.snapBuf):len(e.snapBuf)]
		e.uses = append(e.uses, u)
	}
}

// ownIndex is the index of the property v, a read or a write of an object
// of shape, finds in its own table, if v's cache knows that shape so.
func ownIndex(v *Value, shape uintptr) (int, bool) {
	if v.Const.Bits == uint64(shape) && v.Holders() == nil && shape != 0 {
		return v.Index, true
	}
	for _, c := range v.Cases() {
		if c.Shape == shape && c.Holders[0].Object == 0 {
			return int(c.Index), true
		}
	}
	return 0, false
}

// ownField is the index of the property v, a read of an object of state
// st, finds in its own table: where its cache knows st's shape so, or
// where it searches the table (Scans, Megamorphic) and the object has its
// key.
func ownField(v *Value, st *vstate) (int, bool) {
	if k, ok := ownIndex(v, st.shape); ok {
		return k, k < len(st.fields)
	}
	if v.Scans() || v.Megamorphic() {
		for k, key := range st.keys {
			if key == v.Key {
				return k, true
			}
		}
	}
	return 0, false
}

// protoIndex is where v, a read of an object of shape, finds its property
// on its prototypes, if v's cache knows that shape so: the prototypes,
// from the object's own, and the index in the last one's table.
func protoIndex(v *Value, shape uintptr) (HolderChain, int, bool) {
	if v.Const.Bits == uint64(shape) && v.Holders() != nil && shape != 0 {
		return *v.Holders(), v.Index, true
	}
	for _, c := range v.Cases() {
		if c.Shape == shape && c.Holders[0].Object != 0 {
			return HolderChain{Holders: c.Holders, More: c.More}, int(c.Index), true
		}
	}
	return HolderChain{}, 0, false
}

// addFrom is the addition v, a write, makes to an object of shape, if its
// cache knows one.
func addFrom(v *Value, shape uintptr) *PropertyAdd {
	if a := v.Add(); a != nil && a.From == shape {
		return a
	}
	for _, a := range v.Adds() {
		if a.From == shape {
			return a
		}
	}
	return nil
}

// homes gives each object left unmade its home, past every slot the
// function's states have, and reports whether they fit the slots an exit
// may write (abi.MaxRecords). Where they do not, the objects with the most
// properties escape, the first of those with as many first, until the rest
// fit, all in this round. One a round, a function of a few hundred objects
// alive at once (TestJITKeepsBuiltAgainHoldLinks' 276 arrays, where its
// slots left room for about 15) had the analysis run again once for each
// object it made: about 260 rounds of the walk, 19 s of one compile.
func (e *escaper) homes() bool {
	f := e.f
	at := f.slotCount
	for _, b := range f.Blocks {
		if b.State != nil {
			at = max(at, b.State.Own())
		}
		if b.Header != nil {
			at = max(at, b.Header.Own())
		}
		for _, v := range b.Values {
			if v.State != nil {
				at = max(at, v.State.Own())
			}
		}
	}
	at = max(at, f.Locals+f.StackSize)
	for _, o := range e.objs {
		if o.escaped {
			continue
		}
		o.home = at
		at += abi.VirtualFields + o.fields
	}
	if at <= abi.MaxRecords {
		e.homeAt = at
		return true
	}
	// The objects left unmade, the most properties first and the first of
	// equals first (a stable sort), escape until the rest fit. Escaping is
	// a mark here: what an escaped object holds escapes with it at the
	// next round's propagation, which can only leave more room.
	big := make([]*virtual, 0, len(e.objs))
	for _, o := range e.objs {
		if !o.escaped {
			big = append(big, o)
		}
	}
	slices.SortStableFunc(big, func(a, b *virtual) int { return b.fields - a.fields })
	for _, o := range big {
		if at <= abi.MaxRecords {
			break
		}
		e.escape(o)
		at -= abi.VirtualFields + o.fields
	}
	return false
}

// word is the constant word w, which o's states name, made at o's take.
func (e *escaper) word(o *virtual, w uint64) *Value {
	if c := o.words[w]; c != nil {
		return c
	}
	if o.words == nil {
		o.words = map[uint64]*Value{}
	}
	c := e.f.slot()
	c.Op, c.Type, c.Block = OpConst, Tagged, o.defBlock()
	c.Const = ir.Value{Kind: ir.Word, Bits: w}
	o.words[w] = c
	return c
}

// transform makes the code of what flow found: each object not made, its
// take the checks its making made of the heap; its operations their plans;
// and its frame states naming it by its word, its fields at its home.
func (e *escaper) transform() {
	f := e.f
	// The states, rewritten: one for each set of the objects' states a
	// state is used at, indexed by FrameState.id with a flat linked slab.
	type rewritten struct {
		snap []escSnap
		s    *FrameState
		next int32
	}
	var doneHead []int32
	var doneList []rewritten
	if len(e.uses) != 0 {
		doneHead = f.int32List(f.nextState)
		doneList = make([]rewritten, 0, min(len(e.uses), f.nextState))
	}
	// A making exits to its user's state as it is, unless that names
	// objects not made, which the uses below rewrite.
	if len(e.making) != 0 {
		e.matState = make(map[*Value]*FrameState, len(e.making))
		for v := range e.making {
			e.matState[v] = v.State
		}
	}
	for _, u := range e.uses {
		var s *FrameState
		for idx := doneHead[u.s.id]; idx != 0; idx = doneList[idx-1].next {
			r := &doneList[idx-1]
			if sameSnap(r.snap, u.snap) {
				s = r.s
				break
			}
		}
		if s == nil {
			s = e.rewriteState(u.s, u.snap)
			doneList = append(doneList, rewritten{snap: u.snap, s: s, next: doneHead[u.s.id]})
			doneHead[u.s.id] = int32(len(doneList))
		}
		switch {
		case u.mat:
			e.matState[u.v] = s
		case u.v != nil:
			u.v.State = s
		case u.head:
			u.b.Header = s
		default:
			u.b.State = s
		}
	}
	oldNextID := f.nextID
	subst := f.refsOf(oldNextID)
	drop := f.bools(oldNextID)
	var words map[*Block][]*Value
	for _, o := range e.objs {
		if !o.escaped {
			if o.needsNoElems {
				f.NoElements = true
			}
			if o.cell != nil && o.cell.ID < oldNextID {
				drop[o.cell.ID] = true
			}
			if o.obj != nil && o.obj.ID < oldNextID {
				drop[o.obj.ID] = true
			}
			if o.phi != nil {
				ws := sortedWords(o)
				if len(o.initVals) != 0 || len(ws) != 0 {
					if words == nil {
						words = map[*Block][]*Value{}
					}
					words[o.phi.Block] = append(words[o.phi.Block], o.initVals...)
					words[o.phi.Block] = append(words[o.phi.Block], ws...)
				}
			}
		}
	}
	hasChecks := false
	splitAny := false
	var dynResult map[int]*Value
	origBlocks := slices.Clone(f.Blocks)
	for _, b := range origBlocks {
		curBlk := b
		pending := words[b]
		out := 0
		var grew []*Value
		origVals := b.Values
		for i, v := range origVals {
			if pending != nil && v.Op != OpPhi {
				for _, w := range pending {
					w.Block = curBlk
					grew, out = f.escEmit(curBlk, grew, out, i, w)
				}
				pending = nil
			}
			for _, mp := range e.making[v] {
				if !mp.o.escaped {
					for _, x := range e.makeAt(curBlk, v, mp) {
						grew, out = f.escEmit(curBlk, grew, out, i, x)
					}
				}
			}
			for _, ra := range e.reals[v] {
				v.Args[ra.i] = ra.x
			}
			r, o := e.roleOf(v)
			if o != nil && o.escaped {
				r, o = roleNone, nil
			}
			switch {
			case v.ID < oldNextID && drop[v.ID]:
				continue
			case r == roleCall:
				for _, x := range e.take(o, curBlk) {
					grew, out = f.escEmit(curBlk, grew, out, i, x)
				}
				continue
			case r == rolePtr:
				continue
			case v.Op == OpCheckInit:
				if ar, ao := e.roleOf(v.Args[0]); ar == roleObj && !ao.escaped {
					continue
				}
			}
			p, ok := e.getPlan(v)
			if !ok {
				if r == roleObj || r == roleKeep {
					// Another value of the object -- a phi merging it with
					// itself, a keep's copy -- whose uses are all its own
					// code's, made into what they are.
					continue
				}
				v.Block = curBlk
				grew, out = f.escEmit(curBlk, grew, out, i, v)
				continue
			}
			switch p.kind {
			case escDrop:
			case escField:
				if v.Op == OpLoadCell {
					// An own property's or element's cell's read: the value;
					// the cell, which only such reads use, goes.
					subst[v.ID] = p.field
				}
			case escUnbox:
				u := e.guard(curBlk, v, OpUnboxF64, Float64, p.field)
				subst[v.ID] = u
				grew, out = f.escEmit(curBlk, grew, out, i, u)
			case escHolder:
				c := e.guard(curBlk, v, OpHolderCell, Source)
				c.Key, c.Index = v.Key, p.index
				f.cache(c).Holders = f.holderChain(p.holders)
				subst[v.ID] = c
				grew, out = f.escEmit(curBlk, grew, out, i, c)
			case escCheck:
				c := e.guard(curBlk, v, OpChainCheck, None)
				f.cache(c).Add = p.add
				hasChecks = true
				grew, out = f.escEmit(curBlk, grew, out, i, c)
			case escLength:
				c := f.slot()
				c.Op, c.Type, c.Block, c.Const = OpConstF64, Float64, curBlk, ir.Float(float64(p.index))
				subst[v.ID] = c
				grew, out = f.escEmit(curBlk, grew, out, i, c)
			case escBox:
				p.field.Block = curBlk
				grew, out = f.escEmit(curBlk, grew, out, i, p.field)
			case escDynElem:
				if grew != nil {
					curBlk.Values = grew
				} else {
					curBlk.Values = slices.Clone(curBlk.Values[:out])
				}
				cont, res := e.splitDynElem(curBlk, v, p)
				if v.Op == OpElemRead {
					subst[v.ID] = res
				} else {
					if dynResult == nil {
						dynResult = map[int]*Value{}
					}
					dynResult[v.ID] = res
				}
				curBlk = cont
				grew = cont.Values
				if grew == nil {
					grew = f.refsOf(4)[:0]
				}
				out = len(grew)
				splitAny = true
			case escDynLoad:
				subst[v.ID] = dynResult[p.field.ID]
			}
		}
		for _, w := range pending {
			w.Block = curBlk
			grew, out = f.escEmit(curBlk, grew, out, len(origVals)-1, w)
		}
		if grew != nil {
			curBlk.Values = grew
		} else {
			clear(curBlk.Values[out:])
			curBlk.Values = curBlk.Values[:out]
		}
		if x := e.controls[b]; x != nil {
			curBlk.Control = x
		}
	}
	if len(subst) < f.nextID {
		s2 := f.refsOf(f.nextID)
		copy(s2, subst)
		subst = s2
	}
	find := func(v *Value) *Value {
		for v.ID < len(subst) {
			w := subst[v.ID]
			if w == nil {
				return v
			}
			v = w
		}
		return v
	}
	// The phis the walks made that merge one value are that value, as the
	// rounds' simplification makes them (simplify), here so that the pass
	// leaves none: a loop header's phi of an object made after all keeps
	// itself as its back edges' operand (header), which only an object
	// left unmade has set (backEdges), and a back edge from an entry into
	// the loop's body is one its header does not dominate.
	for _, b := range f.Blocks {
		for _, v := range b.Values {
			if v.Op != OpPhi {
				break
			}
			if !e.madeHere(v) {
				continue
			}
			for i, a := range v.Args {
				v.Args[i] = find(a)
			}
			if w := simplify(f, v); w != nil {
				subst[v.ID] = w
			}
		}
	}
	rewriteChain(f, subst, true)
	if hasChecks {
		chainChecks(f)
	}
	if splitAny {
		reorder(f, func(s *Block, j int) {})
		e.dom = nil
	}
	for _, o := range e.objs {
		if !o.escaped {
			f.Virtuals++
		}
	}
	f.HomesEnd = max(f.HomesEnd, f.SlotAt(e.homeAt))
	recount(f)
}

// holeConst returns a cached OpConst(ir.Uninitialized) sentinel for o.
func (e *escaper) holeConst(o *virtual) *Value {
	if o.holeVal != nil {
		return o.holeVal
	}
	c := e.f.slot()
	c.Op, c.Type, c.Block = OpConst, Tagged, o.defBlock()
	c.Const = ir.Value{Kind: ir.Uninitialized}
	o.holeVal = c
	o.initVals = append(o.initVals, c)
	return c
}

// undefConst returns a cached OpConst(ir.Undefined) for o.
func (e *escaper) undefConst(o *virtual) *Value {
	if o.undefVal != nil {
		return o.undefVal
	}
	c := e.f.slot()
	c.Op, c.Type, c.Block = OpConst, Tagged, o.defBlock()
	c.Const = ir.Value{Kind: ir.Undefined}
	o.undefVal = c
	o.initVals = append(o.initVals, c)
	return c
}

// boxFor returns a cached OpBoxF64 wrapping v.Args[2] for OpElemWrite v.
func (e *escaper) boxFor(v *Value) *Value {
	if e.boxes == nil {
		e.boxes = map[int]*Value{}
	}
	if b := e.boxes[v.ID]; b != nil {
		return b
	}
	b := e.f.slot()
	b.Op, b.Type, b.Block, b.Args = OpBoxF64, Tagged, v.Block, e.f.refsOf(1)
	b.Args[0] = v.Args[2]
	e.boxes[v.ID] = b
	return b
}

// initialArrayFields returns the initial element values of virtual array o.
func (e *escaper) initialArrayFields(o *virtual) []*Value {
	f := e.f
	site := o.site
	if site.Literal {
		if site.Shared {
			if o.sharedVals == nil {
				sh := f.SharedElems(o.call)
				vals := f.refsOf(len(sh))
				def := o.defBlock()
				for i, el := range sh {
					if el.Cell != 0 {
						cell := f.slot()
						cell.Op, cell.Type, cell.Block, cell.Const = OpConstCell, Source, def, ir.Value{Bits: el.Cell}
						ld := f.slot()
						ld.Op, ld.Type, ld.Block, ld.Args, ld.Shadow = OpLoadCell, Tagged, def, f.refsOf(1), cell
						ld.Args[0] = cell
						o.initVals = append(o.initVals, cell, ld)
						vals[i] = ld
					} else {
						c := f.slot()
						c.Op, c.Type, c.Block, c.Const = OpConst, Tagged, def, el.Val
						o.initVals = append(o.initVals, c)
						vals[i] = c
					}
				}
				o.sharedVals = vals
			}
			fields := f.refsOf(len(o.sharedVals))
			copy(fields, o.sharedVals)
			return fields
		}
		fields := f.refsOf(len(o.call.Args))
		copy(fields, o.call.Args)
		return fields
	}
	switch {
	case site.Argc == 0:
		return nil
	case site.Argc == 1:
		fields := f.refsOf(o.arrayLen)
		h := e.holeConst(o)
		for i := range fields {
			fields[i] = h
		}
		return fields
	default:
		fields := f.refsOf(site.Argc)
		copy(fields, o.call.Args[1:])
		return fields
	}
}

// splitDynElem splits curBlk at v to implement a dynamic-index load on a 1-
// or 2-element virtual array, returning the continuation block and result.
func (e *escaper) splitDynElem(curBlk *Block, v *Value, p escPlan) (*Block, *Value) {
	f := e.f
	oldKind, oldCtrl, oldSuccs := curBlk.Kind, curBlk.Control, curBlk.Succs
	oldState, oldExitKind, oldDeferred := curBlk.State, curBlk.ExitKind, curBlk.Deferred
	cont := f.newBlock(curBlk.PC)
	cont.Kind, cont.Control, cont.Succs = oldKind, oldCtrl, oldSuccs
	cont.State, cont.ExitKind, cont.Deferred = oldState, oldExitKind, oldDeferred
	// A generator's yield ends the block (Yield), its value in register
	// YieldSlot: both go with the block's end.
	cont.Yield, cont.YieldSlot = curBlk.Yield, curBlk.YieldSlot
	for _, s := range oldSuccs {
		for j, pred := range s.Preds {
			if pred == curBlk {
				s.Preds[j] = cont
			}
		}
	}
	curBlk.State, curBlk.Yield = nil, false

	cmpIndex := func(b *Block, idx int) *Value {
		if p.key.Type == Int32 {
			k := f.newValue(b, OpConstI32, Int32)
			k.Const = ir.Value{Bits: uint64(uint32(idx))}
			c := f.newValue(b, OpCmpI32, Bool, p.key, k)
			c.Aux = int(ir.Eq)
			return c
		}
		k := f.newValue(b, OpConstF64, Float64)
		k.Const = ir.Float(float64(idx))
		c := f.newValue(b, OpCmpF64, Bool, p.key, k)
		c.Aux = int(ir.Eq)
		return c
	}
	c0 := cmpIndex(curBlk, 0)

	if p.field2 == nil {
		exitBlk := f.newBlock(curBlk.PC)
		exitBlk.Kind, exitBlk.State, exitBlk.ExitKind = BlockExit, v.State, ir.ExitKind(v.Aux)
		exitBlk.Preds, exitBlk.Backedge = []*Block{curBlk}, []bool{false}
		if v.State != nil {
			v.State.addUse()
		}
		curBlk.Kind, curBlk.Control, curBlk.Succs = BlockIf, c0, []*Block{cont, exitBlk}
		cont.Preds, cont.Backedge = []*Block{curBlk}, []bool{false}
		if v.Op == OpElemRead {
			u := e.guard(cont, v, OpUnboxF64, Float64, p.field)
			cont.Values = append(cont.Values, u)
			return cont, u
		}
		return cont, p.field
	}

	b0 := f.newBlock(curBlk.PC)
	b0.Kind, b0.Preds, b0.Backedge, b0.Succs = BlockPlain, []*Block{curBlk}, []bool{false}, []*Block{cont}
	b1 := f.newBlock(curBlk.PC)
	b1.Kind, b1.Preds, b1.Backedge = BlockIf, []*Block{curBlk}, []bool{false}
	b1ok := f.newBlock(curBlk.PC)
	b1ok.Kind, b1ok.Preds, b1ok.Backedge, b1ok.Succs = BlockPlain, []*Block{b1}, []bool{false}, []*Block{cont}
	b1exit := f.newBlock(curBlk.PC)
	b1exit.Kind, b1exit.State, b1exit.ExitKind = BlockExit, v.State, ir.ExitKind(v.Aux)
	b1exit.Preds, b1exit.Backedge = []*Block{b1}, []bool{false}
	if v.State != nil {
		v.State.addUse()
	}

	curBlk.Kind, curBlk.Control, curBlk.Succs = BlockIf, c0, []*Block{b0, b1}
	c1 := cmpIndex(b1, 1)
	b1.Control, b1.Succs = c1, []*Block{b1ok, b1exit}

	r0, r1 := p.field, p.field2
	typ := Tagged
	if v.Op == OpElemRead {
		typ = Float64
		r0 = e.guard(b0, v, OpUnboxF64, Float64, p.field)
		b0.Values = append(b0.Values, r0)
		r1 = e.guard(b1ok, v, OpUnboxF64, Float64, p.field2)
		b1ok.Values = append(b1ok.Values, r1)
	}
	cont.Preds, cont.Backedge = []*Block{b0, b1ok}, []bool{false, false}
	res := f.newValue(cont, OpPhi, typ, r0, r1)
	return cont, res
}

// escEmit writes x into b.Values in place at out while out <= i, and
// switches once to a workspace-backed slice when a block expands.
func (f *Func) escEmit(b *Block, grew []*Value, out, i int, x *Value) ([]*Value, int) {
	if grew != nil {
		return f.appendValue(grew, x), out
	}
	if out <= i {
		b.Values[out] = x
		return nil, out + 1
	}
	grew = f.refsOf(len(b.Values) + 4)[:0]
	grew = append(grew, b.Values[:out]...)
	return f.appendValue(grew, x), out
}

// makeAt is the code that makes mp's object before v: its pool's next
// object, as an object literal's take is made, and its properties defined
// on it along the additions its state was made by, each exiting, where it
// cannot, to the state before v, which names the object not made.
func (e *escaper) makeAt(b *Block, v *Value, mp *matPoint) []*Value {
	f := e.f
	s := e.matState[v]
	at := func(g *Value) *Value {
		g.Block, g.Aux, g.State = b, int(ir.HostExit), s
		s.addUse()
		return g
	}
	call := f.slot()
	call.Op, call.Type = OpCall, Tagged
	at(call)
	if mp.o.isArray {
		call.Args = f.refsOf(len(mp.st.fields))
		copy(call.Args, mp.st.fields)
		f.cache(call).Calls = f.oneSite(CallSite{Pool: mp.pool, Alloc: true, Literal: true, Array: true, Argc: len(mp.st.fields), ThisSlot: -1})
	} else {
		f.cache(call).Calls = f.oneSite(CallSite{Pool: mp.pool, Alloc: true, Literal: true, ThisSlot: -1})
	}
	call.Index = f.Keeps
	f.Keeps++
	f.KeepCopies++
	cell := f.slot()
	cell.Op, cell.Type, cell.Block, cell.Args = OpCallCell, Source, b, f.refsOf(1)
	cell.Args[0] = call
	obj := mp.obj
	obj.Op, obj.Type, obj.Block, obj.Args, obj.Shadow = OpKept, Tagged, b, f.refsOf(2), cell
	obj.Args[0], obj.Args[1] = cell, call
	ptr := mp.ptr
	ptrOp := OpObjectOf
	if mp.o.isArray {
		ptrOp = OpArrayOf
	}
	ptr.Op, ptr.Type, ptr.Args = ptrOp, Ptr, f.refsOf(1)
	ptr.Args[0] = obj
	at(ptr)
	vs := []*Value{call, cell, obj, ptr}
	if mp.o.isArray {
		return vs
	}
	for k, x := range mp.st.fields {
		add := *mp.st.adds[k]
		add.Define, add.Key = true, mp.st.keys[k]
		w := f.slot()
		w.Op, w.Type, w.Args, w.Key = OpPropWrite, None, f.refsOf(2), mp.st.keys[k]
		w.Args[0], w.Args[1] = ptr, x
		at(w)
		f.cache(w).Add = &add
		vs = append(vs, w)
	}
	return vs
}

// chainChecks drops a check of prototypes (OpChainCheck) another in its
// block made before it, nothing between them that may change a shape
// (changesShapes): a constructor's additions, each of which checks the
// same chain.
func chainChecks(f *Func) {
	for _, b := range f.Blocks {
		var known [][]Holder
		values := b.Values[:0]
		for _, v := range b.Values {
			if changesShapes(v) {
				known = known[:0]
			}
			if v.Op == OpChainCheck {
				chain := v.Add().Chain()
				if slices.ContainsFunc(known, func(k []Holder) bool { return slices.Equal(k, chain) }) {
					continue
				}
				known = append(known, chain)
			}
			values = append(values, v)
		}
		b.Values = values
	}
}

// take is what o's take becomes: for a construction's receiver, its
// constructor's prototype checked as the take checked it; then the words
// its states name. Its home's room in the VM's stack is the frame's, past
// its homes' end (Func's HomesEnd), which the VM keeps room for wherever
// the code is entered.
func (e *escaper) take(o *virtual, b *Block) []*Value {
	call := o.call
	var vs []*Value
	if o.site.Receiver {
		ptr := e.guard(b, call, OpObjectOf, Ptr, call.Args[0])
		// A prototype replaced since deoptimizes, as V8's code does where a
		// map it depends on changes: compiled again, the code checks the
		// new one.
		is := e.guard(b, call, OpProtoIs, None, ptr)
		is.Index, is.Key = o.site.ProtoIndex, o.site.ProtoKey
		is.Const = ir.Value{Bits: uint64(o.proto) | uint64(o.site.ProtoShape)<<32}
		is.Aux = int(ir.GuardExit)
		vs = append(vs, ptr, is)
	} else if o.isArray && !o.site.Literal && o.site.Alloc {
		// new Array(...): preserve the constructor identity check.
		ptr := e.guard(b, call, OpObjectOf, Ptr, call.Args[0])
		same := e.guard(b, call, OpSameObject, None, ptr)
		same.Const = ir.Value{Bits: uint64(o.site.Callee)}
		vs = append(vs, ptr, same)
	}
	for _, x := range o.initVals {
		x.Block = b
		vs = append(vs, x)
	}
	for _, x := range sortedWords(o) {
		x.Block = b
		vs = append(vs, x)
	}
	return vs
}

// sortedWords is o's words in the order they were made: values, and so
// code, must not vary from one compile to the next.
func sortedWords(o *virtual) []*Value {
	var vs []*Value
	for _, c := range o.words {
		vs = append(vs, c)
	}
	slices.SortFunc(vs, func(x, y *Value) int { return x.ID - y.ID })
	return vs
}

// guard is a value of op at v's place, exiting where v exits.
func (e *escaper) guard(b *Block, v *Value, op Op, t Type, args ...*Value) *Value {
	f := e.f
	g := f.slot()
	g.Op, g.Type, g.Block, g.Args = op, t, b, f.refsOf(len(args))
	copy(g.Args, args)
	g.Aux, g.State = v.Aux, v.State
	if g.State != nil {
		g.State.addUse()
	}
	return g
}

// sameSnap reports whether two sets of objects' states are the same.
func sameSnap(a, b []escSnap) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// namedVal is what a rewritten state names in place of x: x itself
// unless it is an object not made, else the object made where snap's
// state of it has it, or its word (word) naming it by its home and its
// properties' count. An object not made with no state in snap is a bug.
func (e *escaper) namedVal(x *Value, snap []escSnap) *Value {
	r, o := e.roleOf(x)
	if r != roleObj || o.escaped {
		return x
	}
	for _, y := range snap {
		if y.o == o {
			if y.st.real != nil {
				return y.st.real
			}
			if o.isArray {
				return e.word(o, abi.VirtualArrayWord(e.f.SlotAt(o.home), len(y.st.fields)))
			}
			return e.word(o, abi.VirtualWord(e.f.SlotAt(o.home), len(y.st.fields)))
		}
	}
	panic("ssa: an object not made with no state")
}

// rewriteSlotNode is rewriteState's rewrite of n's slots below own that
// node nd, of height h, with first slot base, holds: each value named by
// namedVal. A subtree the last flow round found names no object not made
// (nodeObjs) is skipped.
func (e *escaper) rewriteSlotNode(n *FrameState, nd *slotNode, h, base, own int, snap []escSnap) {
	if int(nd.id) < len(e.nodeObjs) {
		if sp := e.nodeObjs[nd.id]; sp.start >= 0 && sp.start == sp.end {
			return
		}
	}
	f := e.f
	m := nd.mask
	if h == 0 {
		for _, x := range nd.vals {
			k := bits.TrailingZeros64(m)
			m &= m - 1
			slot := base + k
			if slot >= own {
				return
			}
			if y := e.namedVal(x, snap); y != x {
				f.setSlot(n, slot, y)
			}
		}
		return
	}
	for _, kid := range nd.kids {
		k := bits.TrailingZeros64(m)
		m &= m - 1
		childBase := base + k<<(slotShift*h)
		if childBase >= own {
			return
		}
		e.rewriteSlotNode(n, kid, h-1, childBase, own, snap)
	}
}

// rewriteState is s with the objects snap has the states of named by their
// words, their homes holding their shapes and their properties, which name
// the objects not made among them so too.
func (e *escaper) rewriteState(s *FrameState, snap []escSnap) *FrameState {
	f := e.f
	end := s.Own()
	for _, x := range snap {
		if x.st.real == nil {
			end = max(end, x.o.home+abi.VirtualFields+x.o.fields)
		}
	}
	n := f.newState(*s)
	n.shareSlots(s)
	n.n = end
	n.Virtual = end - s.Own()
	f.openEdit()
	if s.slots != nil {
		e.rewriteSlotNode(n, s.slots, s.height, 0, s.Own(), snap)
	}
	for _, y := range snap {
		o := y.o
		if y.st.real != nil {
			continue
		}
		f.setSlot(n, o.home, e.word(o, uint64(y.st.shape)))
		for k, x := range y.st.fields {
			f.setSlot(n, o.home+abi.VirtualFields+k, e.namedVal(x, snap))
		}
	}
	return n
}
