package ssa

import (
	"math"
	"slices"

	"github.com/go-quickjs/go-quickjs/internal/jit/ir"
)

// Facts across the control flow graph.
//
// What a property operation checked stays true until something changes
// it: an object of the shape one checked is of that shape until a
// transition from that shape or a call that may run code; a value read
// from a place -- a property's cell, an element, a length, a captured
// binding -- or stored there is the value there until a store that may
// write it. knownFacts
// follows those facts in one forward walk of the dominator tree, an undo
// log putting back what a block changed when the walk leaves it: it
// marks each property operation whose object is known to be of the shape
// it names (Value's Known), which checks nothing, and replaces a
// read of a place whose value is known with that value, and a cell found
// again with the one found before.
//
// A block of one predecessor, its dominator, starts with what that one
// ends knowing. A merge starts with what its dominator ended knowing less
// what any path from there to it may kill, and with what every one of its
// predecessors established and holds at its end: the facts meet by
// intersection. A predecessor whose dominator is the merge's -- the arm of
// an if of one block -- is met exactly: what it established, and what the
// dominator knew that the arm does not kill. One of a deeper arm is met by
// what its own block established alone. A loop's header starts with what
// its predecessors from outside the loop give it, less what the loop's
// body may kill (loops.go's effects summary): a fact of an object the
// loop does not touch survives the header, and so the loop. The walk is
// linear in the function: each merge walks its predecessors' dominator
// chains up to its own dominator once, each block of them once, and reads
// each predecessor's own facts once; a block's chain is walked again by
// each merge it is under, as many as the merges around it nest.
//
// What kills what, by class -- the objects of a shape, every object's
// shape, everything -- each with a version that a kill makes new: a fact
// holds while the versions it was found at are its classes' still.
//   - A transition, a write that adds a property along a shape the site
//     met, kills the objects known to be of the shape it adds from, the
//     only ones that may be its object: a transition forgets only its own
//     object. Its object is then of the shape it adds to, where it adds
//     along one transition alone.
//   - A megamorphic write, which may add a property its cache's entry
//     names to an object of any shape, kills every object's shape.
//   - A store to a property kills its cell's class, the cells of its shape
//     at its index: two names of one object have one shape. A store by a
//     key, megamorphic or scanning, or to a global binding kills every
//     property's cell, and every length.
//   - An element store kills the elements of the arrays that may be its
//     own (see elementClasses): an array a call of Go has just made (an
//     allocation's) is no other allocation's, no constant and no value
//     the function was entered with; and at an index that is a constant,
//     into an Array, whose elements no other array shares, it kills no
//     element at another constant index. Any other store into an array
//     that may be the same kills every element of it, as two typed arrays
//     may view one buffer. A store that may grow an Array -- an element
//     written at its length -- kills the lengths of the arrays that may be
//     its own, and the cells of their elements, which growing moves; one
//     into a typed array grows nothing.
//   - A write to a captured binding's cell (OpPropWrite's Upvalue,
//     OpCellNumStore) kills every captured binding's value: closures
//     share their cells, an inlined callee's binding may be the code's
//     own or another closure's, so one class holds them all.
//   - A call kills everything but a call of Go that runs nothing and
//     writes nothing (shapeSafeGo), and a sort's write-back of its copy
//     every element; an allocation kills nothing. A scope's end (GoClose),
//     which gives captured locals fresh cells, kills what a write to a
//     captured binding does. A loop's poll runs no script.
//
// A place's value is replaced only where its object's shape is known,
// the check it would have made made before; an element stored into an
// Array is the value stored, one into a typed array, which converts it,
// is not known. The values' facts meet at a merge as the dominator's,
// less what the paths kill.
//
// A captured binding's place is the binding as its cell names it
// (OpUpvalueCell): the code's own captured binding, its own captured
// local, or an inlined callee's binding of a function that is a
// constant. Its value is what a load of it read or a write to
// it stored, until a write to any captured binding's cell, a call that
// may run script -- which may assign it, through a closure or, where the
// binding is a sloppy function's parameter, its mapped arguments object --
// or an entry: a resumption of a generator or an async function, after
// whatever ran while it was suspended, is an entry, and starts knowing
// nothing. Closing a binding moves it to a cell of its own, its value the
// same: the place is the binding's, not the cell's address, which each
// OpUpvalueCell finds again. A number a load found where a store boxed it
// is the number: its unboxing is none.

// What a value is, of the kinds a tagged word may be -- a number, a
// string, an Array, a typed array, a function... -- is a fact no store or
// call changes: a guard that found it (OpObjectOf, OpArrayOf, OpIndexedOf,
// OpUnboxF64, OpCheckInit) found it for as long as the value is, and a
// branch on typeof (OpTypeIs) found it on each of its edges. The walk
// knows of each value the kinds it may still be, the ones every guard
// and branch on the way to a block left it; a guard whose kinds those are
// all among checks nothing -- replaced by a dominating guard of the same
// value whose pointer it finds (an Array is an object, and an Array or a
// typed array), or, where none dominates it, found Known -- and a typeof
// whose answer they decide is counted. A merge knows a value of every kind
// one of its predecessors left it -- the kinds met by union, so a fact
// every predecessor knows holds -- of the values that dominate it; a
// loop's header keeps them all, since no loop changes them. An object's
// facts -- its shape, its places -- are of the value a guard found it in,
// not of the guard's pointer, so that two guards' pointers of one value
// share them.

// Kill classes: the one a call makes new; the one a megamorphic write
// makes of every shape; the one of every property's cell and length,
// which a write by a key or to a global binding makes; the one of every
// element; the one of every length; the one of every captured binding's
// value; the shapes', the cells' and the elements' classes follow,
// interned.
const (
	memoryClass       = 0
	shapesClass       = 1
	fieldsClass       = 2
	elementsClass     = 3
	lengthsClass      = 4
	bindingsClass     = 5
	anyPropWriteClass = 6
	firstClass        = 7
)

// The groups of arrays an element store tells apart (elementClasses):
// the constants and the values the function was entered with, any other
// value, and each allocation of the function's, by its value's ID past
// these. An index of an element's is a constant integer below 2**32, or
// any (indexAny).
const (
	groupEntered = 0
	groupOther   = 1
	groupFresh   = 2
	indexAny     = 1 << 32
)

// The interned classes' keys' tags, the first word of a key whose second
// is a group, an index or both: below any shape's address.
const (
	tagElements = 1 + iota
	tagIndex
	tagLengths
	tagGroup
	tagPolys
)

// The kinds of value a tagged word may be, a set of them a uint16: the
// primitives by their words, the uninitialized binding's word, an object
// by its class -- an Array, a typed array, an unmapped arguments object,
// a function -- or of any other (a plain object, a proxy, a mapped
// arguments object, one with [[IsHTMLDDA]]), and any other word. kindMet,
// beside them, marks what the walk knows of a value as a merge's meet
// found it, for the counts.
const (
	kindNumber uint16 = 1 << iota
	kindString
	kindBoolean
	kindUndefined
	kindNull
	kindSymbol
	kindBigInt
	kindUninit
	kindArray
	kindTyped
	kindArguments
	kindFunction
	kindObject
	kindOther

	kindAll     = kindOther<<1 - 1
	kindObjects = kindArray | kindTyped | kindArguments | kindFunction | kindObject
	kindMet     = 1 << 15
)

// guardKinds is the kinds a guard takes, its operand of any other failing
// it: OpObjectOf's objects, OpArrayOf's Arrays (and unmapped arguments
// objects for one of ArrayOfArguments), OpIndexedOf's Arrays and typed
// arrays, OpUnboxF64's numbers, OpCheckInit's all but the uninitialized
// binding; 0 for any other value, or OpObjectOf's of ObjectOfTry, which
// fails no operand.
func guardKinds(v *Value) uint16 {
	switch v.Op {
	case OpObjectOf:
		if v.Index != ObjectOfTry {
			return kindObjects
		}
	case OpArrayOf:
		if v.Index == ArrayOfArguments {
			return kindArray | kindArguments
		}
		return kindArray
	case OpIndexedOf:
		return kindArray | kindTyped
	case OpUnboxF64:
		return kindNumber
	case OpCheckInit:
		return kindAll &^ kindUninit
	}
	return 0
}

// typeKinds is, for typeof's answer t (ir.TypeNumber...), the kinds of
// value it may be the answer of, and those it is surely the answer of:
// an object with [[IsHTMLDDA]] is undefined, a proxy -- whose type its
// target decides -- OpTypeIs leaves to Go, and every other object is a
// function if it is of ClassFunction and an object otherwise.
func typeKinds(t int) (may, sure uint16) {
	switch t {
	case ir.TypeNumber:
		return kindNumber, kindNumber
	case ir.TypeString:
		return kindString, kindString
	case ir.TypeBoolean:
		return kindBoolean, kindBoolean
	case ir.TypeSymbol:
		return kindSymbol, kindSymbol
	case ir.TypeBigInt:
		return kindBigInt, kindBigInt
	case ir.TypeUndefined:
		return kindUndefined | kindObject, kindUndefined
	case ir.TypeFunction:
		return kindFunction, kindFunction
	case ir.TypeObject:
		return kindNull | kindArray | kindTyped | kindArguments | kindObject, kindNull | kindArray | kindTyped | kindArguments
	case ir.TypeReceiver:
		return kindObjects, kindObjects
	}
	return 0, 0
}

// root is the value whose object a pointer p is: a guard's operand, the
// object it found; p itself for any other.
func root(p *Value) *Value {
	switch p.Op {
	case OpObjectOf:
		if p.Index != ObjectOfTry {
			return p.Args[0]
		}
	case OpArrayOf, OpIndexedOf:
		return p.Args[0]
	}
	return p
}

// fact is one thing the walk knows, found at versions ver of its class
// cls, mem of memoryClass and wide of the class that kills all of its
// kind: of an object, that it is of shape (0 for nothing known); of a
// place -- a property's cell, an element, a length -- its cell, or the
// value there, v.
type fact struct {
	v              *Value
	shape          uint64
	cls            int32
	ver, mem, wide int32
}

// placeFact is a value found at a place, the cell or the value there,
// found when the classes' versions were at most ver: it holds while none
// of its place's classes (placeInfo) has a later one.
type placeFact struct {
	v   *Value
	ver int32
}

// placeInfo is the classes that kill a place's facts: its own, its
// kind's, its index's and the one of all of it; a cell of an element's
// also grow, of the stores that may grow its array, and the lengths', a
// fixed place -- a string's length -- none.
type placeInfo struct {
	cls, wide, index, all, grow int32
	fixed                       bool
	_                           [0]func() // never compared: no equality function
}

// objFact is what the walk knows of an object, as fact's shape is: by
// value ID, a table of every value's.
type objFact struct {
	shape          uint64
	cls            int32
	ver, mem, wide int32
}

// The walk's tables, for its undo log: by value ID, what is known of an
// object; by class, its version; by place, its cell, the value there as
// it is, and the number there.
const (
	factShapes uint8 = iota
	factVersions
	factCells
	factTagged
	factNumbers
	factKinds
	factGuards
	factIdents
	factNumbered
)

// valueFacts is what the walk knows of a value: of its object, the shape
// (objFact); the kinds it is known not to be; and a dominating guard
// that extracted its object pointer or unboxed its number.
type valueFacts struct {
	shape objFact
	not   uint16
	guard *Value
	// is is the object or symbol the value is known to be, at its address, by a
	// guard of its identity (OpSameObject, OpSameSymbol), or 0.
	is uint64
	_  [0]func() // never compared: no equality function
}

// factUndo is an entry of the walk's tables it changed, and what it was.
type factUndo struct {
	at    int32
	table uint8
	old   fact
	_     [0]func() // never compared: no equality function
}

// factEntry is a fact a predecessor of a merge established and ends with:
// the object's value ID, its shape there, or 0 for none, and the kinds it
// is known not to be.
type factEntry struct {
	obj   int32
	not   uint16
	shape uint64
	_     [0]func() // never compared: no equality function
}

// factGroup is what one predecessor of a merge gives it: its own block's
// facts, entries[start:end], and the next group of the merge, one past its
// index, or 0.
type factGroup struct {
	pred, start, end, next int32
}

// factCand is a fact a merge may start with, from its predecessors'
// groups: base if its dominator ended knowing it, cls its shape's class,
// alive while every group knows it; not, the kinds no predecessor leaves
// the value.
type factCand struct {
	obj         int32
	not         uint16
	shape       uint64
	cls         int32
	base, alive bool
	_           [0]func() // never compared: no equality function
}

// factWalk is a block on the walk's path: the block, the undo log's length
// when the walk entered it, and the next of its children to walk (-2 until
// the block is entered).
type factWalk struct {
	b, mark, child, path int32
}

// FactCounts is what knownFacts did in a compile (Func's FactCounts):
// the property operations it found the shape of known, which check
// nothing; the loads it found the value of known, an earlier load's or
// what a store stored; the cells it found again; the stores whose value
// it knew after them; the guards it found the kinds of known, which check
// nothing, and of them those only a merge's meet knew; and the typeof
// answers it found known; and the reads its object's prototypes answered
// (readsHolders) whose object and holders it found known, which check
// nothing, and those that check them; the global bindings' cells it
// found again; the reads of several shapes it found again; the guards
// of an object's identity a dominating one made, which go; and the
// values it numbered that a dominating one of the same operation and
// operands is (gvn.go).
type FactCounts struct {
	Shapes, Loads, Cells, Stores int
	Kinds, KindsMet, Types       int
	Holders, HolderChecks        int
	Globals, Cases, Idents       int
	Numbered                     int
	// Arrays counts the element reads and writes whose receiver is known
	// to be an Array (arrayKnown).
	Arrays int
}

// factScratch is knownFacts' tables, kept in the scratch.
type factScratch struct {
	loops    loopForest
	classes  keyTable
	versions []int32
	next     int32
	// vals is what the walk knows of the values it knows anything of, each
	// one's slot one past its index in vidx, by value ID: Optimize's table
	// of the guards' first, which its rounds are done with, so that a
	// compile grows no table of every value for a few.
	vals []valueFacts
	vidx []int32
	undo []factUndo
	// places interns a place -- an object and a cell's class, an array and
	// an index, a length's operand -- by its key (place); cells, tagged,
	// numbers and info are by place: a property's cell as found with its
	// shape (fact), an element's cell, the value there, the number there,
	// and its classes.
	places          keyTable
	cells           []fact
	tagged, numbers []placeFact
	info            []placeInfo
	// start is the block of the function's entry at its start, whose
	// loaded slots are the values it was entered with, or nil.
	start *Block
	// placeOf is, by the ID of a cell (OpPropCell, OpElemCell), one past
	// its place. For a tagged phi it holds one past the entry left
	// by optionalShape. subst, by value ID, is the value that replaces
	// it. hasSubst says the walk has replaced a value so far: until it
	// has, nothing can name a replacement, and block and value look for
	// none. hasKill is, by block ID, whether the block has an operation
	// that kills what the code knows (killing), whose kills knownFacts
	// gathers of those blocks alone; set for every block at its start.
	placeOf  []int32
	subst    []*Value
	hasSubst bool
	hasKill  []bool
	// polyOps are the reads of several shapes (readsCases), polys their
	// lists of cases by number, polyKeys the numbers by a hash of the
	// list; aliasAt is, by class, one past the index of the first of the
	// classes its kill kills too (aliases).
	polyOps  []*Value
	polys    []polyInfo
	polyKeys keyTable
	aliasAt  []int32
	aliases  []aliasEntry
	// f is the function walked; slotSeen, the nodes of its states' slots
	// rewritten (rewriteState), made when one first is; inSlot, find.
	f        *Func
	slotSeen []bool
	inSlot   func(*Value) *Value
	counts   FactCounts
	// own and region are each block's kills, by block ID the ranges
	// ownAt and regionAt (two entries each) of them: its own, and those of
	// the paths to it from its dominator (a loop's header's, its body's
	// too).
	own, region     []int32
	ownAt, regionAt []int32
	// stamp is, by class, the epoch that listed it last; visit, by block
	// ID, the merge whose chains walked it last; meets, by block ID, its
	// forward predecessors that run.
	stamp, visit, meets []int32
	// numbered is the values available at the walk's block, by a hash of
	// what each computes (gvn.go); numberedN, how many it holds.
	numbered  []*Value
	numberedN int
	// entered is, by block ID, 1 once the walk has entered the block.
	entered []int32
	epoch   int32
	// groupHead is, by block ID, one past the index of a merge's first
	// group (factGroup); seen and seenAt, by value ID, a stamp and an
	// index, of a candidate or an entry, of the walk's dedup.
	groupHead []int32
	groups    []factGroup
	entries   []factEntry
	seen      []int32
	seenAt    []int32
	cands     []factCand
	walk      []factWalk
}

// keyTable is a set of keys, each with a number: a table of open
// addressing, its slots twice as many as the keys it is sized for, which a
// compile clears in a time of its own size, where a map's clear takes the
// time of the most it ever held.
type keyEntry struct {
	_     [0]func()
	key   [2]uint64
	val   int32
	stamp uint32
}

type keyTable struct {
	entries []keyEntry
	n       int
	mask    uint64
	grown   int // the size put last grew it to
	stamp   uint32
	_       [0]func() // never compared: no equality function
}

// reset empties t, sized for about n keys. Where n falls short of what comes,
// put grows t in memory of its own: a table kept from the compile before, or
// from the walk before, that has the memory begins at up to four times the
// size, so that the same keys do not have it grown once more each time.
func (t *keyTable) reset(n int) {
	size := 16
	for size < 2*n {
		size <<= 1
	}
	if t.grown > size && t.grown <= cap(t.entries) {
		size = min(t.grown, 4*size)
	}
	t.n, t.mask = 0, uint64(size-1)
	if cap(t.entries) < size {
		t.entries = make([]keyEntry, size)
		t.stamp = 1
		return
	}
	t.entries = t.entries[:size]
	t.stamp++
	if t.stamp == 0 {
		// Every entry, past this size's too, holds a stamp of before.
		clear(t.entries[:cap(t.entries)])
		t.stamp = 1
	}
}

// find is the slot of key in t, and whether t has it there; or the slot
// it goes in.
func (t *keyTable) find(key [2]uint64) (int, bool) {
	h := key[0]*0x9e3779b97f4a7c15 ^ key[1]*0xc2b2ae3d27d4eb4f
	h ^= h >> 29
	entries, mask, stamp := t.entries, t.mask, t.stamp
	for i := h & mask; ; i = (i + 1) & mask {
		e := &entries[i]
		if e.stamp != stamp {
			return int(i), false
		}
		if e.key == key {
			return int(i), true
		}
	}
}

// put sets key's number, at slot at, which find gave for it, growing t
// past half full.
func (t *keyTable) put(at int, key [2]uint64, v int32) {
	t.entries[at] = keyEntry{key: key, val: v, stamp: t.stamp}
	t.n++
	if 2*t.n <= len(t.entries) {
		return
	}
	old, oldStamp := t.entries, t.stamp
	size := 2 * len(old)
	t.entries, t.mask, t.stamp, t.grown = make([]keyEntry, size), uint64(size-1), 1, size
	for i := range old {
		if e := &old[i]; e.stamp == oldStamp {
			j, _ := t.find(e.key)
			t.entries[j] = keyEntry{key: e.key, val: e.val, stamp: 1}
		}
	}
}

// bytes is what t keeps.
func (t *keyTable) bytes() int { return capBytes(t.entries) }

// class is the class of the objects of shape, interned.
func (k *factScratch) class(shape uint64) int32 {
	return k.intern(shapeKey(shape))
}

// cellClass is the class of the cells at index of the objects of shape,
// interned: two objects that may be one, of one shape at once, have the
// same cells.
func (k *factScratch) cellClass(shape uint64, index int) int32 {
	return k.intern(cellKey(shape, index))
}

// shapeKey is the key class interns for the objects of shape, and
// cellKey cellClass's for their cells at index.
func shapeKey(shape uint64) [2]uint64           { return [2]uint64{shape, 0} }
func cellKey(shape uint64, index int) [2]uint64 { return [2]uint64{shape, uint64(index) + 1} }

func (k *factScratch) intern(key [2]uint64) int32 {
	at, ok := k.classes.find(key)
	if ok {
		return k.classes.entries[at].val
	}
	c := int32(firstClass + k.classes.n)
	k.classes.put(at, key, c)
	k.versions = append(k.versions, 0)
	k.stamp = append(k.stamp, 0)
	k.aliasAt = append(k.aliasAt, 0)
	return c
}

// place is the place of base, a value's ID, and key, its tables grown to
// hold it, the classes that kill it in.
func (k *factScratch) place(base int, key uint64, in placeInfo) int32 {
	return k.placeAt([2]uint64{uint64(base)<<32 | uint64(uint32(in.cls)), key}, in)
}

// placeAt is the place of key pk: place's, or a captured binding's
// (bindingPlace).
func (k *factScratch) placeAt(pk [2]uint64, in placeInfo) int32 {
	at, ok := k.places.find(pk)
	p := int32(len(k.info))
	if ok {
		p = k.places.entries[at].val
	} else {
		k.places.put(at, pk, p)
		k.cells = append(k.cells, fact{})
		k.tagged = append(k.tagged, placeFact{})
		k.numbers = append(k.numbers, placeFact{})
		k.info = append(k.info, in)
	}
	return p
}

// group is the group of the arrays an element store tells apart that
// the object of value x is in (see the file's comment): an allocation's
// own, one of the values the function was entered with or a constant, or
// any other.
func (k *factScratch) group(x *Value) uint64 {
	switch {
	case x.Op == OpKept && len(x.Args) == 2 && x.Args[1].Op == OpCall && allocates(x.Args[1]):
		return groupFresh + uint64(x.ID)
	case x.Op == OpConst, x.Op == OpLoadSlot && x.Block == k.start && k.start != nil:
		return groupEntered
	}
	return groupOther
}

// elemIndex is the index an element store or read tells apart, of value i: a
// constant integer below 2**32, or any.
func elemIndex(i *Value) uint64 {
	if i.Op == OpConstF64 {
		if c := math.Float64frombits(i.Const.Bits); c >= 0 && c < 1<<32 && c == math.Trunc(c) {
			return uint64(c)
		}
	}
	return indexAny
}

// elementClass is the class of the elements at index i of the arrays of
// group g; groupClass, of every element of them; indexClass, of the
// elements at index i of any; lengthClass, of their lengths.
func (k *factScratch) elementClass(g, i uint64) int32 {
	return k.intern([2]uint64{tagElements, g<<33 | i})
}

func (k *factScratch) groupClass(g uint64) int32 {
	return k.intern([2]uint64{tagGroup, g})
}

func (k *factScratch) indexClass(i uint64) int32 {
	return k.intern([2]uint64{tagIndex, i})
}

func (k *factScratch) lengthClass(g uint64) int32 {
	return k.intern([2]uint64{tagLengths, g})
}

// elementKills calls kill with each class an element store v kills, of an
// array of group g, at index i (indexAny for a store into anything but an
// Array), that may grow the array or not. A fresh array -- an allocation's
// -- is no other allocation's, no constant and none of the values the
// function was entered with, which are not each other's; any other array
// may be any of them. A store at a constant index into an Array kills the
// elements at that index and at any index of the arrays that may be its
// own, and none at another constant: an Array's elements are its own,
// where two typed arrays may view one buffer.
func (k *factScratch) elementKills(g, i uint64, grows, bump bool) {
	if g == groupOther {
		if i == indexAny {
			k.kill(elementsClass, bump)
		} else {
			k.kill(k.indexClass(i), bump)
			k.kill(k.indexClass(indexAny), bump)
		}
		if grows {
			k.kill(lengthsClass, bump)
		}
		return
	}
	if i == indexAny {
		k.kill(k.groupClass(g), bump)
		k.kill(k.groupClass(groupOther), bump)
	} else {
		k.kill(k.elementClass(g, i), bump)
		k.kill(k.elementClass(g, indexAny), bump)
		k.kill(k.elementClass(groupOther, i), bump)
		k.kill(k.elementClass(groupOther, indexAny), bump)
	}
	if grows {
		k.kill(k.lengthClass(g), bump)
		k.kill(k.lengthClass(groupOther), bump)
	}
}

// allocatesArray reports whether an allocation (allocates) makes an
// Array: new Array(), an array literal with elements or whose elements
// its pool shares -- an object literal's has no operands -- or the Array
// map or filter fills.
func allocatesArray(v *Value) bool {
	for _, s := range v.Calls() {
		switch {
		case s.Alloc && !s.Literal && s.Callee != 0, s.Alloc && s.Literal && (s.Argc > 0 || s.Shared):
		case s.Go == GoNewArray && s.Argc&(NewArrayTyped|NewArraySort|NewArrayFill) == 0:
		default:
			return false
		}
	}
	return true
}

// allocates reports whether a call makes a new object and nothing more:
// a literal's -- one whose elements its pool shares too, a new array
// whose store copies them first -- a built-in's with nothing to run (new
// Array()), a construction's receiver, or the array a loop of map, filter
// or sort fills (GoNewArray, but for the write-back of a sort or a
// filter's elements).
func allocates(v *Value) bool {
	sites := v.Calls()
	if len(sites) == 0 {
		return false
	}
	for _, s := range sites {
		if !(s.Alloc || s.Receiver || s.Go == GoNewArray && s.Argc&NewArrayFill == 0) {
			return false
		}
	}
	return true
}

// slot is the slot of what the walk knows of the value of ID id, made if
// it has none.
func (k *factScratch) slot(id int) int32 {
	i := k.vidx[id]
	if i == 0 {
		k.vals = append(k.vals, valueFacts{})
		k.seen = append(k.seen, 0)
		k.seenAt = append(k.seenAt, 0)
		i = int32(len(k.vals))
		k.vidx[id] = i
	}
	return i - 1
}

// notOf is the kinds the value of ID id is known not to be.
func (k *factScratch) notOf(id int) uint16 {
	if i := k.vidx[id]; i != 0 {
		return k.vals[i-1].not
	}
	return 0
}

// guardOf is the dominating guard that extracted the pointer or double
// from the tagged value of ID id, or nil.
func (k *factScratch) guardOf(id int) *Value {
	if i := k.vidx[id]; i != 0 {
		return k.vals[i-1].guard
	}
	return nil
}

// set makes x what is known of object obj, logged for the walk to undo.
func (k *factScratch) set(obj int, x objFact) {
	k.setAt(k.slot(obj), x)
}

// setAt is set of the value of slot i.
func (k *factScratch) setAt(i int32, x objFact) {
	o := k.vals[i].shape
	k.undo = append(k.undo, factUndo{at: i, table: factShapes, old: fact{shape: o.shape, cls: o.cls, ver: o.ver, mem: o.mem, wide: o.wide}})
	k.vals[i].shape = x
}

// setCell makes x the cell found at place at, logged for the walk to
// undo.
func (k *factScratch) setCell(at int32, x fact) {
	k.undo = append(k.undo, factUndo{at: at, table: factCells, old: k.cells[at]})
	k.cells[at] = x
}

// setIn makes x entry at of table t, factTagged or factNumbers, logged
// for the walk to undo.
func (k *factScratch) setIn(t uint8, at int32, x placeFact) {
	tab := k.numbers
	if t == factTagged {
		tab = k.tagged
	}
	k.undo = append(k.undo, factUndo{at: at, table: t, old: fact{v: tab[at].v, ver: tab[at].ver}})
	tab[at] = x
}

// clearProperty forgets the cell and its contents when a check
// establishes a new shape. A fresh place has nothing to undo.
func (k *factScratch) clearProperty(p int32) {
	if k.cells[p].v != nil {
		k.setCell(p, fact{})
	}
	if k.tagged[p].v != nil {
		k.setIn(factTagged, p, placeFact{})
	}
	if k.numbers[p].v != nil {
		k.setIn(factNumbers, p, placeFact{})
	}
}

// setKinds makes not the kinds the value of ID x is known not to be,
// logged for the walk to undo.
func (k *factScratch) setKinds(x int, not uint16) {
	k.setKindsAt(k.slot(x), not)
}

// setKindsAt is setKinds of the value of slot i.
func (k *factScratch) setKindsAt(i int32, not uint16) {
	k.undo = append(k.undo, factUndo{at: i, table: factKinds, old: fact{cls: int32(k.vals[i].not)}})
	k.vals[i].not = not
}

// setGuard records the guard that extracted x's pointer or double.
func (k *factScratch) setGuard(x int, p *Value) {
	i := k.slot(x)
	k.undo = append(k.undo, factUndo{at: i, table: factGuards, old: fact{v: k.vals[i].guard}})
	k.vals[i].guard = p
}

// bump gives class c a new version: whatever was found at the old one no
// longer holds.
func (k *factScratch) bump(c int32) {
	k.undo = append(k.undo, factUndo{at: c, table: factVersions, old: fact{ver: k.versions[c]}})
	k.next++
	k.versions[c] = k.next
	for a := k.aliasAt[c]; a != 0; a = k.aliases[a-1].next {
		to := k.aliases[a-1].to
		k.undo = append(k.undo, factUndo{at: to, table: factVersions, old: fact{ver: k.versions[to]}})
		k.versions[to] = k.next
	}
}

// undoTo puts back every entry changed since the log was mark long.
func (k *factScratch) undoTo(mark int) {
	for i := len(k.undo) - 1; i >= mark; i-- {
		u := &k.undo[i]
		switch u.table {
		case factVersions:
			k.versions[u.at] = u.old.ver
		case factShapes:
			o := u.old
			k.vals[u.at].shape = objFact{shape: o.shape, cls: o.cls, ver: o.ver, mem: o.mem, wide: o.wide}
		case factKinds:
			k.vals[u.at].not = uint16(u.old.cls)
		case factIdents:
			k.vals[u.at].is = u.old.shape
		case factGuards:
			k.vals[u.at].guard = u.old.v
		case factNumbered:
			k.numbered[u.at] = nil
			k.numberedN--
		case factTagged:
			k.tagged[u.at] = placeFact{v: u.old.v, ver: u.old.ver}
		case factNumbers:
			k.numbers[u.at] = placeFact{v: u.old.v, ver: u.old.ver}
		default:
			k.cells[u.at] = u.old
		}
		u.old.v = nil
	}
	k.undo = k.undo[:mark]
}

// found is the fact that an object is of shape, found now.
func (k *factScratch) found(shape uint64) objFact {
	c := k.shapeClass(shape)
	return objFact{shape: shape, cls: c, ver: k.versions[c], mem: k.versions[memoryClass], wide: k.versions[shapesClass]}
}

// shapeOf is the shape the object of value ID obj is known to be of, or 0.
func (k *factScratch) shapeOf(obj int) uint64 {
	if i := k.vidx[obj]; i != 0 {
		return k.shapeAt(i - 1)
	}
	return 0
}

// shapeAt is shapeOf of the value of slot i.
func (k *factScratch) shapeAt(i int32) uint64 {
	x := k.vals[i].shape
	if x.shape == 0 || x.ver != k.versions[x.cls] || x.mem != k.versions[memoryClass] || x.wide != k.versions[shapesClass] {
		return 0
	}
	return x.shape
}

// at is the fact that v is found at a place, now: as of the latest
// version any class has.
func (k *factScratch) at(v *Value) placeFact {
	return placeFact{v: v, ver: k.next}
}

// holds reports whether x, a fact of place p, holds now: none of its
// classes has a version later than it.
func (k *factScratch) holds(p int32, x placeFact) bool {
	in := &k.info[p]
	return x.v != nil && (in.fixed || k.versions[memoryClass] <= x.ver && k.versions[in.cls] <= x.ver && k.versions[in.wide] <= x.ver &&
		k.versions[in.index] <= x.ver && k.versions[in.all] <= x.ver)
}

// cellHolds is holds of an element's cell, which a store that may grow its
// array, or a write of a length, moves.
func (k *factScratch) cellHolds(p int32, x placeFact) bool {
	in := &k.info[p]
	return k.holds(p, x) && k.versions[in.grow] <= x.ver && k.versions[lengthsClass] <= x.ver && k.versions[fieldsClass] <= x.ver
}

// find is v, or the value found again that replaces it.
func (k *factScratch) find(v *Value) *Value {
	for v.ID < len(k.subst) && k.subst[v.ID] != nil {
		v = k.subst[v.ID]
	}
	return v
}

// killing reports whether an operation of op may kill a class (kills).
func killing(op Op) bool {
	switch op {
	case OpCall, OpElemWrite, OpElemStore, OpBigElemWrite, OpHeapStore, OpCellNumStore, OpPropWrite:
		return true
	}
	return false
}

// kill either bumps class c's version (during the walk, bump=true) or records
// it and its aliases in k.own (when summarizing each block's own kills).
func (k *factScratch) kill(c int32, bump bool) {
	if bump {
		k.bump(c)
		return
	}
	if k.stamp[c] != k.epoch {
		k.stamp[c] = k.epoch
		k.own = append(k.own, c)
	}
	for a := k.aliasAt[c]; a != 0; a = k.aliases[a-1].next {
		if to := k.aliases[a-1].to; k.stamp[to] != k.epoch {
			k.stamp[to] = k.epoch
			k.own = append(k.own, to)
		}
	}
}

// kills applies each class v kills (see the file's comment) via k.kill:
// cellKills', and the elements' and the lengths' an element's store or a
// call that pushes, pops or sorts kills.
func (k *factScratch) kills(v *Value, bump bool) {
	cellKills(v, func(c int32) { k.kill(c, bump) }, func(key [2]uint64) { k.kill(k.intern(key), bump) })
	switch v.Op {
	case OpCall:
		switch {
		case allocates(v):
		case pushOrPop(v):
			if len(v.Args) > 0 {
				k.elementKills(k.group(root(v.Args[0])), indexAny, true, bump)
			} else {
				k.kill(elementsClass, bump)
				k.kill(lengthsClass, bump)
			}
		case !changesShapes(v) && writesElements(v):
			k.kill(elementsClass, bump)
		}
	case OpElemWrite, OpElemStore, OpBigElemWrite:
		// An Array's store at its length grows it; a typed array's grows
		// nothing. What the walk knows of the array's kinds it knows as it
		// walks the block, not before (its own kills, the loops'), where it
		// kills more.
		x := root(v.Args[0])
		is := kindAll &^ k.notOf(x.ID)
		i := uint64(indexAny)
		if v.Args[0].Op == OpArrayOf || is&^kindArray == 0 {
			i = elemIndex(v.Args[1])
		}
		k.elementKills(k.group(x), i, v.Op != OpBigElemWrite && is&^kindTyped != 0, bump)
	case OpHeapStore:
		// A typed code's heap, which typed arrays may view.
		k.kill(elementsClass, bump)
	}
}

// cellKills calls fixed with each fixed class (memoryClass to
// anyPropWriteClass) and keyed with each interned class's key (shapeKey,
// cellKey) v kills of what a property's or a binding's facts are held by:
// a call that may change a shape, everything; a scope's end, the captured
// bindings; a write to a property or a
// binding, its cell's class and what its kind of write may reach. An
// element's store, a push, a pop or a sort kill elements and lengths
// alone, which kills adds. It is the one account of those kills: the
// walk's (kills) and the peeling decision's of what a loop writes
// (loopKills).
func cellKills(v *Value, fixed func(c int32), keyed func(key [2]uint64)) {
	switch v.Op {
	case OpCall:
		switch {
		case allocates(v), pushOrPop(v):
		case changesShapes(v):
			fixed(memoryClass)
		case closesCells(v):
			// Captured locals' cells are others past it, which no property
			// or element is in.
			fixed(bindingsClass)
		}
	case OpCellNumStore:
		// A module's binding, in a cell no property's walk tells apart, and
		// a captured binding, which any other's cell may be.
		fixed(fieldsClass)
		fixed(bindingsClass)
	case OpPropWrite:
		if v.Upvalue {
			// A captured binding's cell, no object's, which any other
			// captured binding's may be: closures share their cells.
			fixed(bindingsClass)
			return
		}
		fixed(anyPropWriteClass)
		if v.Global {
			// A global binding is a property of the global object's.
			fixed(fieldsClass)
			return
		}
		if v.Const.Bits == 0 && v.Add() == nil && len(v.Cases()) == 0 || v.Megamorphic() || v.Scans() {
			// By a key, which may be an array's length.
			fixed(lengthsClass)
		}
		if v.Megamorphic() || v.Scans() || v.Type == Bool || v.Const.Bits == 0 && v.Add() == nil && len(v.Cases()) == 0 {
			// By the key, in any object's table or along a cache's entry,
			// which may add the property.
			fixed(shapesClass)
			fixed(fieldsClass)
		}
		if v.Const.Bits != 0 {
			keyed(cellKey(v.Const.Bits, v.Index))
		}
		for _, c := range v.Cases() {
			keyed(cellKey(uint64(c.Shape), int(c.Index)))
		}
		if add := v.Add(); add != nil {
			keyed(shapeKey(uint64(add.From)))
		}
		for _, add := range v.Adds() {
			keyed(shapeKey(uint64(add.From)))
		}
	}
}

// cellReads calls fixed and keyed (cellKills') with each class whose kill
// ends what the walk knows of a cell the property or binding operation v
// finds -- the cell itself, and its object's and holders' shapes, which
// find it -- and reports whether the walk gives v's cell a place at all:
// a read of one shape (checksShape, property), with holders (readsHolders,
// holderRead) or of cases (readsCases, casesRead), a megamorphic one
// (readsMega, megaRead), a global or a lexical binding's (globalCell), a
// captured binding's (bindingPlace) or a constant global's, which nothing
// kills (constantLoad). An element's cell is not one: the walk's element
// classes need its groups. Each but a constant global's is held by
// memoryClass, which a call that may run code kills.
func cellReads(v *Value, fixed func(c int32), keyed func(key [2]uint64)) bool {
	if constantGlobal(v) {
		return true
	}
	fixed(memoryClass)
	switch v.Op {
	case OpUpvalueCell:
		if v.Index < 0 || v.Index >= 1<<30 || v.Aux < 0 || v.Aux > 2 {
			return false
		}
		fixed(bindingsClass)
		return true
	case OpLexCell:
		fixed(fieldsClass)
		return true
	case OpGlobalCell:
		if v.Epoch == 0 || v.Holders() == nil {
			return false
		}
		shape := uint64(v.Holders().Holders[0].Shape)
		fixed(fieldsClass)
		fixed(shapesClass)
		keyed(shapeKey(shape))
		keyed(cellKey(shape, v.Index))
		return true
	case OpPropCell, OpPropRead:
	default:
		return false
	}
	switch {
	case readsMega(v):
		fixed(anyPropWriteClass)
		fixed(fieldsClass)
		fixed(shapesClass)
		return true
	case checksShape(v):
		fixed(fieldsClass)
		fixed(shapesClass)
		keyed(shapeKey(v.Const.Bits))
		keyed(cellKey(v.Const.Bits, v.Index))
		return true
	case readsHolders(v), readsCases(v):
		fixed(fieldsClass)
		fixed(shapesClass)
		n := 1
		if readsCases(v) {
			n += len(v.IC.Cases)
		}
		first := firstCase(v)
		for i := range n {
			c := caseOf(v, &first, i)
			keyed(shapeKey(uint64(c.Shape)))
			last := Holder{Shape: c.Shape}
			h := HolderChain{Holders: c.Holders, More: c.More}
			for j := 0; ; j++ {
				x, ok := h.At(j)
				if !ok {
					break
				}
				keyed(shapeKey(uint64(x.Shape)))
				last = x
			}
			keyed(cellKey(uint64(last.Shape), int(c.Index)))
		}
		return true
	}
	return false
}

// writesElements reports whether a call of Go that changes no shape
// writes elements (goCalls): a sort's, which writes its sorted copy back
// to the array (GoNewArray's NewArraySort with NewArrayFill) -- its first,
// which makes the copy, moves them at most, each its value still. The
// other calls of Go that change no shape write only their keep cells, or
// make what is new.
func writesElements(v *Value) bool {
	for _, s := range v.Calls() {
		if s.Go != 0 && s.writes() == WritesElements && !(sortsElements(s) && s.Argc&NewArrayFill == 0) {
			return true
		}
	}
	return false
}

// addedPrefix is a slot's known values captured before a single-transition
// property-adding write (From -> Next) so they can be forwarded to Next.
type addedPrefix struct {
	idx    int
	tagged *Value
	number *Value
}

// propWriteAdded runs kills and added for a single-transition property-adding
// write while preserving known values of prefix slots from add.From on add.Next.
func (k *factScratch) propWriteAdded(v *Value) {
	var prefixBuf [8]addedPrefix
	prefixN := k.snapshotPrefix(v, &prefixBuf)
	k.kills(v, true)
	k.added(v, prefixBuf[:prefixN])
}

// snapshotPrefix captures any known values at indices < add.Index on obj when
// obj is currently known to have shape add.From, before kills() bumps add.From.
func (k *factScratch) snapshotPrefix(v *Value, buf *[8]addedPrefix) int {
	add := v.Add()
	if add == nil || len(v.Adds()) != 0 || v.Upvalue || v.Global || len(v.Args) < 2 ||
		v.Const.Bits != 0 || len(v.Cases()) != 0 || v.Megamorphic() || v.Type == Bool || add.From == 0 || add.Next == 0 {
		return 0
	}
	obj := root(v.Args[0]).ID
	if k.shapeOf(obj) != uint64(add.From) {
		return 0
	}
	limit := min(int(add.Slot-1), len(buf))
	if limit <= 0 {
		return 0
	}
	n := 0
	for i := range limit {
		at, ok := k.classes.find([2]uint64{uint64(add.From), uint64(i) + 1})
		if !ok {
			continue
		}
		ccls := k.classes.entries[at].val
		pat, ok := k.places.find([2]uint64{uint64(obj)<<32 | uint64(uint32(ccls)), 0})
		if !ok {
			continue
		}
		p := k.places.entries[pat].val
		var tv, nv *Value
		if x := k.tagged[p]; k.holds(p, x) {
			tv = x.v
		}
		if x := k.numbers[p]; k.holds(p, x) {
			nv = x.v
		}
		if tv != nil || nv != nil {
			buf[n] = addedPrefix{idx: i, tagged: tv, number: nv}
			n++
		}
	}
	return n
}

// added is what a write that adds a property knows after it, its kills
// made: its object is of the shape it adds to, where it adds along one
// transition and stores to no property it has, with the stored value and
// any preserved prefix slots recorded on the new shape; otherwise of none known.
func (k *factScratch) added(v *Value, prefix []addedPrefix) {
	add := v.Add()
	if add == nil && len(v.Adds()) == 0 || v.Upvalue || v.Global || len(v.Args) == 0 {
		return
	}
	obj := root(v.Args[0]).ID
	if add != nil && len(v.Adds()) == 0 && v.Const.Bits == 0 && len(v.Cases()) == 0 && !v.Megamorphic() && v.Type != Bool && add.Next != 0 {
		next := uint64(add.Next)
		k.set(obj, k.found(next))
		for _, pf := range prefix {
			ccls := k.cellClass(next, pf.idx)
			p := k.place(obj, 0, placeInfo{cls: ccls, wide: fieldsClass, index: memoryClass, all: memoryClass})
			k.setCell(p, fact{})
			if pf.tagged != nil {
				k.setIn(factTagged, p, k.at(pf.tagged))
			} else {
				k.setIn(factTagged, p, placeFact{})
			}
			if pf.number != nil {
				k.setIn(factNumbers, p, k.at(pf.number))
			} else {
				k.setIn(factNumbers, p, placeFact{})
			}
		}
		if len(v.Args) >= 2 && add.Slot > 0 {
			ccls := k.cellClass(next, int(add.Slot-1))
			k.bump(ccls)
			p := k.place(obj, 0, placeInfo{cls: ccls, wide: fieldsClass, index: memoryClass, all: memoryClass})
			k.setCell(p, fact{})
			x := v.Args[1]
			k.setIn(factTagged, p, k.at(x))
			if x.Op == OpBoxF64 {
				k.setIn(factNumbers, p, k.at(x.Args[0]))
			} else {
				k.setIn(factNumbers, p, placeFact{})
			}
			k.counts.Stores++
		}
		return
	}
	k.set(obj, objFact{})
}

// bytes is what the walk's tables keep, but for its maps and the tables
// it takes from Optimize's.
func (k *factScratch) bytes() int {
	return capBytes(k.versions) + capBytes(k.stamp) + capBytes(k.vals) + capBytes(k.undo) + capBytes(k.cells) + capBytes(k.tagged) +
		capBytes(k.numbers) + capBytes(k.info) + capBytes(k.own) + capBytes(k.region) + capBytes(k.ownAt) + capBytes(k.regionAt) +
		capBytes(k.visit) + capBytes(k.meets) + capBytes(k.entered) + capBytes(k.groupHead) + capBytes(k.groups) + capBytes(k.entries) +
		capBytes(k.seen) + capBytes(k.seenAt) + capBytes(k.cands) + capBytes(k.walk) + capBytes(k.hasKill) + capBytes(k.polyOps) +
		k.loops.bytes() + k.classes.bytes() + k.places.bytes() + capBytes(k.numbered)
}

// knownFacts marks the property operations whose object's shape is known
// (Value's Known) and replaces the values found again and those a
// dominating value of the same operation and operands is (gvn.go), dom f's
// dominator tree; it reports whether it replaced any, its replacements
// made where they are used.
func knownFacts(f *Func, dom *domTree) bool {
	n := len(f.Blocks)
	k := &f.scr().facts
	// The tables made at the size the function's operations ask, not grown
	// to it: its places and classes, of its property and element
	// operations, and the values it knows of, of those and its guards.
	k.hasKill = growFlags(k.hasKill, n)
	k.polyOps = k.polyOps[:0]
	places, guards, numbers := 0, 0, 0
	for _, b := range f.Blocks {
		kills := false
		for _, v := range b.Values {
			v.Known = false
			if killing(v.Op) {
				kills = true
			}
			if numbered(v.Op) {
				numbers++
				continue
			}
			switch v.Op {
			case OpLoadCell:
				if constantGlobal(v.Args[0]) {
					places++
				}
			case OpPropRead, OpPropCell, OpPropWrite, OpElemRead, OpElemCell, OpElemWrite, OpElemStore, OpBigElemWrite, OpLength, OpUpvalueCell:
				places++
				if readsCases(v) {
					k.polyOps = append(k.polyOps, v)
				}
			case OpObjectOf, OpArrayOf, OpIndexedOf, OpUnboxF64, OpCheckInit, OpKept, OpTypeIs, OpSameObject, OpSameSymbol, OpSameCode, OpUnbound:
				guards++
			}
		}
		k.hasKill[b.ID] = kills
	}
	k.classes.reset(2 * places)
	k.places.reset(places)
	k.resetNumbered(numbers)
	k.cells, k.tagged = slices.Grow(k.cells[:0], places), slices.Grow(k.tagged[:0], places)
	k.numbers, k.info = slices.Grow(k.numbers[:0], places), slices.Grow(k.info[:0], places)
	k.start = nil
	if f.FrameAt == 0 {
		for _, e := range f.Entries {
			if e.PC == 0 && e.Depth == 0 && !e.Resume && !e.OSR {
				k.start = e.Block
			}
		}
	}
	k.counts = FactCounts{}
	k.versions = growInt32(slices.Grow(k.versions[:0], firstClass+2*places), firstClass)
	k.stamp = growInt32(slices.Grow(k.stamp[:0], firstClass+2*places), firstClass)
	k.next, k.epoch = 0, 0
	// The reads of several shapes, each list of cases a class of the
	// objects of one of its shapes, and one of the cells it reads, which
	// the kills of the classes of its shapes and its cells kill too.
	k.aliasAt = growInt32(k.aliasAt, firstClass)
	k.aliases, k.polys = k.aliases[:0], k.polys[:0]
	if len(k.polyOps) != 0 {
		k.polyKeys.reset(len(k.polyOps))
		for _, v := range k.polyOps {
			k.polyOf(v, true)
		}
		clear(k.polyOps)
		k.polyOps = k.polyOps[:0]
	}
	// What the walk knows of each value's kinds, nothing yet while it
	// finds the blocks' own kills.
	sc := f.scr()
	k.vidx = idTable(sc.first, f.nextID)
	sc.first = k.vidx
	k.vals, k.seen, k.seenAt = slices.Grow(k.vals[:0], places+guards), slices.Grow(k.seen[:0], places+guards), slices.Grow(k.seenAt[:0], places+guards)
	// Each block's own kills, before the walk: a loop's header asks those
	// of its body, which the walk has not met.
	k.ownAt = growInt32(k.ownAt, 2*n)
	k.regionAt = growInt32(k.regionAt, 2*n)
	k.own, k.region = k.own[:0], k.region[:0]
	for _, b := range f.Blocks {
		k.ownAt[2*b.ID] = int32(len(k.own))
		if k.hasKill[b.ID] {
			k.epoch++
			for _, v := range b.Values {
				if killing(v.Op) {
					k.kills(v, false)
				}
			}
		}
		k.ownAt[2*b.ID+1] = int32(len(k.own))
	}
	k.loops.build(f, dom)
	k.loops.summarize(f, len(k.versions), func(id int) []int32 { return k.own[k.ownAt[2*id]:k.ownAt[2*id+1]] })
	// Each block's forward predecessors that run, which a merge counts.
	k.meets = growInt32(k.meets, n)
	k.visit = growInt32(k.visit, n)
	k.groupHead = growInt32(k.groupHead, n)
	k.entered = growInt32(k.entered, n)
	for _, b := range f.Blocks {
		if dom.idom[b.ID] < 0 {
			continue
		}
		k.epoch++
		for i, p := range b.Preds {
			if backEdge(dom, b, i) || dom.idom[p.ID] == -2 || k.visit[p.ID] == k.epoch {
				continue
			}
			k.visit[p.ID] = k.epoch
			k.meets[b.ID]++
		}
	}
	// Optimize's tables of the guards' last and of its replacements, which
	// its rounds are done with.
	k.placeOf = idTable(sc.last, f.nextID)
	sc.last = k.placeOf
	k.subst = idTable(sc.subst, f.nextID)
	sc.subst = k.subst
	k.hasSubst = false
	k.undo, k.groups, k.entries = k.undo[:0], k.groups[:0], k.entries[:0]
	k.f, k.slotSeen = f, nil

	// The dominator tree's children, each block's first and the next of
	// its siblings, in the blocks' order: a merge's forward predecessors
	// are walked before it.
	first, next := f.ints(n), f.ints(n)
	for i := range first {
		first[i] = -1
	}
	for id := n - 1; id >= 0; id-- {
		if up := dom.idom[id]; up >= 0 {
			next[id], first[up] = first[up], id
		}
	}
	walk := k.walk[:0]
	for root := range n {
		if dom.idom[root] != -1 {
			continue
		}
		walk = append(walk, factWalk{b: int32(root), mark: int32(len(k.undo)), child: -2})
		for len(walk) > 0 {
			top := &walk[len(walk)-1]
			if top.child == -2 {
				// path is, on entering a block, the replacements of values
				// a state may name that its dominators made, and at its end
				// its own too.
				b := f.Blocks[top.b]
				k.enter(f, dom, b)
				top.path = k.block(b, top.path)
				k.leave(dom, b, int(top.mark))
				top.child = int32(first[b.ID])
			}
			if c := top.child; c >= 0 {
				top.child = int32(next[c])
				walk = append(walk, factWalk{b: int32(c), mark: int32(len(k.undo)), child: -2, path: top.path})
				continue
			}
			k.undoTo(int(top.mark))
			walk = walk[:len(walk)-1]
		}
	}
	k.walk = walk[:0]
	f.FactCounts = k.counts
	replaced := k.counts.Loads+k.counts.Cells+k.counts.Kinds+k.counts.Idents+k.counts.Numbered != 0
	if replaced {
		// What the walk's blocks did not replace: the blocks no entry
		// reaches, which it does not walk, and the operands their
		// successors' phis take from them.
		for _, b := range f.Blocks {
			if dom.idom[b.ID] == -2 {
				k.unwalked(b)
				k.phisFrom(b)
			}
		}
	}
	// What points into the compile goes, as the workspace outlives it.
	k.slotSeen, k.f = nil, nil
	clear(k.subst)
	clear(k.vals)
	clear(k.cells)
	clear(k.tagged)
	clear(k.numbers)
	return replaced
}

// unwalked replaces in b, a block no entry reaches, what the walk
// replaced, as block does.
func (k *factScratch) unwalked(b *Block) {
	kept := b.Values[:0]
	var last *FrameState
	for _, v := range b.Values {
		if k.subst[v.ID] != nil {
			continue
		}
		for i, a := range v.Args {
			if a != nil {
				v.Args[i] = k.find(a)
			}
		}
		if v.Op == OpLoadCell || v.Op == OpKept {
			v.Shadow = v.Args[0]
		}
		if v.State != last {
			k.rewriteState(v.State)
			last = v.State
		}
		kept = append(kept, v)
	}
	b.Values = kept
	if b.Control != nil {
		b.Control = k.find(b.Control)
	}
	k.rewriteState(b.State)
	k.rewriteState(b.Header)
}

// enter makes, at block b, what the walk knows at its start, the tables
// holding what its dominator ended knowing: the kills of the paths to it
// from there are made, and a merge's predecessors' facts met.
func (k *factScratch) enter(f *Func, dom *domTree, b *Block) {
	k.entered[b.ID] = 1
	k.regionAt[2*b.ID] = int32(len(k.region))
	k.regionAt[2*b.ID+1] = int32(len(k.region))
	d := dom.idom[b.ID]
	header := hasBackedge(dom, b)
	if len(b.Preds) == 1 && d >= 0 {
		k.edge(b.Preds[0], b)
	}
	if d < 0 || k.meets[b.ID] <= 1 && !header {
		return
	}
	k.epoch++
	ep := k.epoch
	// add lists a class among b's region's, once: ep is the epoch the
	// region's classes are stamped with.
	add := func(c int32) {
		if k.stamp[c] != ep {
			k.stamp[c] = ep
			k.region = append(k.region, c)
		}
	}
	// The union of the paths' kills: each predecessor's dominator chain
	// up to d, each block of them once.
	for i, p := range b.Preds {
		if backEdge(dom, b, i) || dom.idom[p.ID] == -2 {
			continue
		}
		for x := p.ID; x != d; x = dom.idom[x] {
			if x < 0 {
				// Not dominated by b's dominator: no path is known.
				add(memoryClass)
				break
			}
			if k.visit[x] == ep {
				break
			}
			if k.entered[x] == 0 {
				// A block the walk has not entered, its own paths' kills not
				// found yet: a cycle no back edge closes.
				add(memoryClass)
				break
			}
			k.visit[x] = ep
			for _, c := range k.own[k.ownAt[2*x]:k.ownAt[2*x+1]] {
				add(c)
			}
			for _, c := range k.region[k.regionAt[2*x]:k.regionAt[2*x+1]] {
				add(c)
			}
		}
	}
	paths := len(k.region)
	if k.meets[b.ID] > 1 {
		// meet stamps the paths' kills again, at an epoch of its own.
		k.meet(dom, b, d)
		ep = k.epoch
	}
	for _, c := range k.region[k.regionAt[2*b.ID]:paths] {
		k.bump(c)
	}
	for _, c := range k.cands {
		if c.alive {
			k.setAt(c.obj, k.found(c.shape))
		}
		if not := k.vals[c.obj].not; c.not&kindAll&^not != 0 {
			k.setKindsAt(c.obj, not|c.not|kindMet)
		}
	}
	k.cands = k.cands[:0]
	if header {
		// The body's kills, once the facts the loop is entered with are
		// set: what the loop does not kill holds at its header.
		if l := k.loops.loopOf(b.ID); l >= 0 && int(k.loops.header[l]) == b.ID {
			for _, c := range k.loops.effects(l) {
				add(c)
			}
		} else {
			add(memoryClass)
		}
		for _, c := range k.region[paths:] {
			k.bump(c)
		}
	}
	k.regionAt[2*b.ID+1] = int32(len(k.region))
}

// meet finds, of the facts b's predecessors established, those each of
// them ends with (k.cands' alive), d b's dominator, the walk's tables what
// d ended knowing and k.stamp the kills of the paths, the current epoch's.
func (k *factScratch) meet(dom *domTree, b *Block, d int) {
	k.cands = k.cands[:0]
	// The candidates: every group's facts, each object once.
	k.epoch++
	ep := k.epoch
	groups := 0
	for g := k.groupHead[b.ID]; g != 0; g = k.groups[g-1].next {
		groups++
		gr := k.groups[g-1]
		for _, e := range k.entries[gr.start:gr.end] {
			if k.seen[e.obj] != ep {
				k.seen[e.obj], k.seenAt[e.obj] = ep, int32(len(k.cands))
				c := factCand{obj: e.obj, not: kindAll, shape: e.shape, alive: e.shape != 0}
				if e.shape != 0 {
					c.cls, c.base = k.shapeClass(e.shape), k.shapeAt(e.obj) == e.shape
				}
				k.cands = append(k.cands, c)
			} else if c := &k.cands[k.seenAt[e.obj]]; c.shape != e.shape {
				c.alive = false
			}
		}
	}
	if len(k.cands) == 0 {
		return
	}
	// Every predecessor but d gave a group; d's ends with what it knew.
	direct := false
	for i, p := range b.Preds {
		if p.ID == d && !backEdge(dom, b, i) {
			direct = true
		}
	}
	want := int(k.meets[b.ID])
	if direct {
		want--
		for i := range k.cands {
			c := &k.cands[i]
			if !c.base {
				c.alive = false
			}
			c.not &= k.vals[c.obj].not
		}
	}
	if groups != want {
		k.cands = k.cands[:0]
		return
	}
	for g := k.groupHead[b.ID]; g != 0; g = k.groups[g-1].next {
		gr := k.groups[g-1]
		k.epoch++
		gep := k.epoch
		for j := gr.start; j < gr.end; j++ {
			e := k.entries[j]
			k.seen[e.obj], k.seenAt[e.obj] = gep, j
		}
		// An arm of one block, whose dominator is d: its kills are its own
		// and its paths', which its region lists.
		p := int(gr.pred)
		shallow := dom.idom[p] == d
		if shallow {
			for _, c := range k.own[k.ownAt[2*p]:k.ownAt[2*p+1]] {
				k.stamp[c] = gep
			}
			for _, c := range k.region[k.regionAt[2*p]:k.regionAt[2*p+1]] {
				k.stamp[c] = gep
			}
		}
		for i := range k.cands {
			c := &k.cands[i]
			// A value's kinds: as the group's block left them, or as the
			// merge's dominator did, which every path from it keeps.
			if k.seen[c.obj] == gep {
				c.not &= k.entries[k.seenAt[c.obj]].not
			} else {
				c.not &= k.vals[c.obj].not
			}
			if !c.alive {
				continue
			}
			if k.seen[c.obj] == gep {
				c.alive = k.entries[k.seenAt[c.obj]].shape == c.shape
				continue
			}
			c.alive = shallow && c.base && k.stamp[memoryClass] != gep && k.stamp[shapesClass] != gep && k.stamp[c.cls] != gep
		}
	}
	// The paths' kills, which the stamps above wrote over, again.
	ep = k.epoch + 1
	k.epoch = ep
	for _, c := range k.region[k.regionAt[2*b.ID]:] {
		k.stamp[c] = ep
	}
}

// optionalShape records the shape at the end of the one arm that
// can supply an object. On the other arm a null or undefined value
// cannot pass the object guard. Keep that guard and carry only the
// shape, never the slot or its value, across the join.
func (k *factScratch) optionalShape(s, pred *Block) {
	i := 0
	if s.Preds[0] != pred {
		i = 1
	}
	for _, phi := range s.Values {
		if phi.Op != OpPhi {
			break
		}
		if phi.Type != Tagged {
			continue
		}
		other := phi.Args[1-i]
		if other.Op != OpConst || other.Const.Kind != ir.Null && other.Const.Kind != ir.Undefined {
			continue
		}
		if shape := k.shapeOf(k.find(phi.Args[i]).ID); shape != 0 && shape&polyTag == 0 {
			k.entries = append(k.entries, factEntry{shape: shape})
			k.placeOf[phi.ID] = int32(len(k.entries))
		}
	}
}

// leave records, at the end of block b, what it gives each merge it is a
// forward predecessor of, mark the undo log's length when the walk
// entered it: the facts its own block established, each object's once,
// as it ends with them. A merge's dominator gives none: it ends with what
// the merge starts from.
func (k *factScratch) leave(dom *domTree, b *Block, mark int) {
	for si, s := range b.Succs {
		if k.meets[s.ID] <= 1 || dom.idom[s.ID] == b.ID || slices.Contains(b.Succs[:si], s) {
			continue
		}
		back := false
		for i, p := range s.Preds {
			if p == b && backEdge(dom, s, i) {
				back = true
			}
		}
		if back {
			continue
		}
		if len(s.Preds) == 2 && !s.LoopHeader && k.entered[s.ID] == 0 && len(s.Values) != 0 && s.Values[0].Op == OpPhi {
			k.optionalShape(s, b)
		}
		k.epoch++
		ep := k.epoch
		start := int32(len(k.entries))
		for _, u := range k.undo[mark:] {
			if u.table != factShapes && u.table != factKinds || k.seen[u.at] == ep {
				continue
			}
			k.seen[u.at] = ep
			k.entries = append(k.entries, factEntry{obj: u.at, not: k.vals[u.at].not, shape: k.shapeAt(u.at)})
		}
		k.groups = append(k.groups, factGroup{pred: int32(b.ID), start: start, end: int32(len(k.entries)), next: k.groupHead[s.ID]})
		k.groupHead[s.ID] = int32(len(k.groups))
	}
}

// block walks b's values (value), and makes the replacements known
// where they are used: the frame states that may name a value replaced
// -- those of the values a replacement dominates -- rewritten, the values
// replaced taken out of the block, and its control replaced. A state names
// only values that dominate it, so one no replacement dominates names none;
// and only values a slot may hold, never a pointer or a cell (Ptr,
// Source), so the replacements of guards' pointers and of cells found
// again rewrite no state.
func (k *factScratch) block(b *Block, path int32) int32 {
	if path > 0 {
		k.rewriteState(b.Header)
	}
	subst := k.subst
	kept := 0
	var last *FrameState
	for i, v := range b.Values {
		k.value(v)
		if subst[v.ID] != nil {
			k.hasSubst = true
			// A state names tagged values alone (Check): a number, a
			// pointer or a cell replaced is in none.
			if v.Type == Tagged {
				path++
			}
			continue
		}
		if v.State != last {
			if path > 0 {
				k.rewriteState(v.State)
			}
			last = v.State
		}
		if kept != i {
			b.Values[kept] = v
		}
		kept++
	}
	if kept != len(b.Values) {
		b.Values = b.Values[:kept]
	}
	if k.hasSubst {
		if b.Control != nil {
			b.Control = k.find(b.Control)
		}
		if path > 0 {
			k.rewriteState(b.State)
		}
		k.phisFrom(b)
	}
	return path
}

// phisFrom replaces the operands that the phis of b's successors the walk
// has entered take from b, b's values walked: a loop's header, whose phis'
// operands along its back edges the walk meets before the values replaced
// there, and a block the walk entered before b though b is not on a back
// edge to it -- an entry's, one of a function's several, which another
// entry's blocks reach after (the blocks' reverse post-order puts a block
// first met from an earlier entry before those of a later one). A
// successor not entered yet replaces them itself (value), as it does every
// operand. Left to a rewrite after the walk, the header's alone, a phi of
// TypeScript's Parser.parseExpr at an entry kept a read the walk had found
// again in a later entry's block, taken out of its block: no value of the
// function, which the backend refused the compile for.
func (k *factScratch) phisFrom(b *Block) {
	for _, s := range b.Succs {
		if k.entered[s.ID] == 0 {
			continue
		}
		for i, p := range s.Preds {
			if p != b {
				continue
			}
			for _, v := range s.Values {
				if v.Op != OpPhi {
					break
				}
				if a := v.Args[i]; a != nil {
					v.Args[i] = k.find(a)
				}
			}
		}
	}
}

// rewriteState replaces in s's slots the values replaced, each node of
// them once (rewriteSlots).
func (k *factScratch) rewriteState(s *FrameState) {
	if s == nil {
		return
	}
	if k.slotSeen == nil {
		k.slotSeen = k.f.bools(int(k.f.nextNode))
	}
	if k.inSlot == nil {
		k.inSlot = k.find
	}
	rewriteSlots(s, k.slotSeen, k.inSlot)
}

// value is block's walk of v: its operands replaced by what replaces them,
// what it finds known, then what it kills and makes known.
func (k *factScratch) value(v *Value) {
	if k.hasSubst {
		subst := k.subst
		for i, a := range v.Args {
			if a != nil && a.ID < len(subst) && subst[a.ID] != nil {
				v.Args[i] = k.find(a)
				if i == 0 && (v.Op == OpLoadCell || v.Op == OpKept) {
					v.Shadow = v.Args[0]
				}
			}
		}
	}
	if v.Op == OpUnboxF64 || v.Op == OpNumberF64 {
		if v.Args[0].Op == OpBoxF64 {
			// A number a load found where a store boxed it (OpLoadCell's).
			k.subst[v.ID] = v.Args[0].Args[0]
			k.counts.Kinds++
			return
		}
	}
	if numbered(v.Op) {
		k.number(v)
		return
	}
	switch v.Op {
	case OpPhi:
		if at := k.placeOf[v.ID]; at != 0 && v.Type == Tagged {
			k.set(v.ID, k.found(k.entries[at-1].shape))
		}
		return
	case OpUpvalueCell:
		if p := k.bindingPlace(v); p >= 0 {
			k.placeOf[v.ID] = p + 1
		}
		return
	case OpLoadCell:
		if c := v.Args[0]; v.Aux == 0 && constantGlobal(c) {
			k.constantLoad(v, c)
			return
		}
		if p := k.placeOf[v.Args[0].ID] - 1; p >= 0 {
			if x := k.tagged[p]; k.holds(p, x) {
				k.subst[v.ID] = x.v
				k.counts.Loads++
				return
			}
			if x := k.numbers[p]; k.holds(p, x) {
				// The load is a number even where its use expects a tagged
				// value. Give it the box of the number we already have.
				// It needs no cell as a shadow, and numberEqualities can
				// compare it without the box.
				v.Op, v.Args[0], v.Shadow = OpBoxF64, x.v, nil
				k.counts.Loads++
			}
			k.setIn(factTagged, p, k.at(v))
		}
		return
	case OpElemRead, OpElemCell, OpLength:
		k.element(v)
		return
	case OpGlobalCell, OpLexCell:
		k.globalCell(v)
		return
	case OpObjectOf, OpArrayOf, OpIndexedOf, OpUnboxF64, OpCheckInit:
		if guardKinds(v) != 0 {
			k.kindGuard(v)
			return
		}
	case OpKept:
		// An Array an allocation made.
		if len(v.Args) == 2 && v.Args[1].Op == OpCall && allocates(v.Args[1]) && allocatesArray(v.Args[1]) {
			k.setKinds(v.ID, kindAll&^kindArray)
		}
	case OpSameObject:
		if v.Index == 0 {
			k.sameObject(v)
		}
		return
	case OpSameSymbol:
		k.sameObject(v)
		return
	case OpTypeIs:
		if may, sure := typeKinds(v.Index); may != 0 {
			if is := kindAll &^ k.notOf(v.Args[0].ID); is&^sure == 0 || is&may == 0 {
				k.counts.Types++
			}
		}
		return
	case OpPropRead, OpPropCell, OpPropWrite:
		if checksShape(v) {
			k.property(v)
			return
		}
		if readsHolders(v) {
			k.holderRead(v)
			return
		}
		if readsCases(v) {
			k.casesRead(v)
			return
		}
		if readsMega(v) {
			k.megaRead(v)
			return
		}
	}
	if !killing(v.Op) {
		return
	}
	if v.Op == OpPropWrite && !v.Upvalue && !v.Global && v.Add() != nil && len(v.Adds()) == 0 {
		k.propWriteAdded(v)
		return
	}
	if v.Op == OpCall && pushOrPop(v) && len(v.Args) > 0 {
		id := root(v.Args[0]).ID
		if (kindAll&^k.notOf(id))&^kindArray == 0 {
			v.Known = true
			k.counts.Kinds++
		}
	}
	if v.Op == OpElemWrite || v.Op == OpElemStore {
		k.arrayKnown(v)
	}
	k.kills(v, true)
	switch v.Op {
	case OpCall:
		if pushOrPop(v) && len(v.Args) > 0 {
			k.setKinds(root(v.Args[0]).ID, kindAll&^kindArray)
		}
	case OpPropWrite:
		if v.Upvalue {
			k.bindingStored(v)
			break
		}
		k.added(v, nil)
	case OpCellNumStore:
		k.bindingStored(v)
	case OpElemWrite, OpElemStore:
		k.stored(v)
	}
}

// bindingBase is the base of the captured bindings' places, where no
// value is.
const bindingBase = math.MaxInt32 - 2

// bindingPlace is the place of the captured binding whose cell v
// (OpUpvalueCell) is, by what names it -- its index, whose cells (Aux),
// the closure's cells' address of an inlined callee's -- or -1.
func (k *factScratch) bindingPlace(v *Value) int32 {
	if v.Index < 0 || v.Index >= 1<<30 || v.Aux < 0 || v.Aux > 2 {
		return -1
	}
	pk := [2]uint64{uint64(bindingBase)<<32 | uint64(v.Index)<<2 | uint64(v.Aux), v.Const.Bits}
	return k.placeAt(pk, placeInfo{cls: bindingsClass, wide: bindingsClass, index: memoryClass, all: memoryClass})
}

// bindingStored is what a write to a captured binding's cell knows after
// it, its kills made: the binding is the value stored, a number's box of
// OpCellNumStore's.
func (k *factScratch) bindingStored(v *Value) {
	if p := k.placeOf[v.Args[0].ID] - 1; p >= 0 && v.Args[0].Op == OpUpvalueCell {
		k.setIn(factTagged, p, k.at(v.Args[1]))
		k.counts.Stores++
	}
}

// property is block's walk of a property operation of one shape
// (checksShape): what its object is known to be of, and its place's cell
// and value.
func (k *factScratch) property(v *Value) {
	obj, shape := root(v.Args[0]).ID, v.Const.Bits
	i := k.slot(obj)
	known := k.shapeAt(i) == shape
	if known {
		v.Known = true
		k.counts.Shapes++
	} else {
		k.setAt(i, k.found(shape))
	}
	ccls := k.cellClass(shape, v.Index)
	p := k.place(obj, 0, placeInfo{cls: ccls, wide: fieldsClass, index: memoryClass, all: memoryClass})
	if !known {
		// Checked here: what was known of the place, under a shape the
		// object may not have kept, is what is found now.
		k.clearProperty(p)
	}
	switch v.Op {
	case OpPropCell:
		// The cell found before, of the same object and shape: the object's
		// table moves only where something adds to it, which kills the
		// shape.
		if x := k.cells[p]; known && x.v != nil && k.shapeHeld(x) {
			k.subst[v.ID] = x.v
			k.counts.Cells++
			return
		}
		o := k.vals[i].shape
		k.setCell(p, fact{v: v, shape: shape, cls: o.cls, ver: o.ver, mem: o.mem, wide: o.wide})
		k.placeOf[v.ID] = p + 1
	case OpPropRead:
		if known {
			if x := k.numbers[p]; k.holds(p, x) {
				k.subst[v.ID] = x.v
				k.counts.Loads++
				return
			}
			if x := k.tagged[p]; k.holds(p, x) && x.v.Op == OpBoxF64 {
				k.subst[v.ID] = x.v.Args[0]
				k.counts.Loads++
				return
			}
		}
		k.setIn(factNumbers, p, k.at(v))
	case OpPropWrite:
		k.bump(ccls)
		k.bump(anyPropWriteClass)
		x := v.Args[1]
		k.setIn(factTagged, p, k.at(x))
		if x.Op == OpBoxF64 {
			k.setIn(factNumbers, p, k.at(x.Args[0]))
		} else {
			k.setIn(factNumbers, p, placeFact{})
		}
		k.counts.Stores++
	}
}

// holderBase is the base of the places of the prototypes a read's
// holders are, by address, where no value is: a holder's own, whose cell
// is what it is known to be of (a fact's shape), and the cells of its
// table.
const holderBase = math.MaxInt32

// polyTag marks what the walk knows of an object's shape where it is one
// of a read's cases' (casesRead), the number of the list of cases below
// it: no shape's address has the bit.
const polyTag uint64 = 1 << 63

// polyInfo is a list of a read's cases (readsCases), as a value whose
// cases they are: its class, of the objects of one of its shapes, and its
// cells', of the cells it reads.
type polyInfo struct {
	first     PropertyCase
	rest      []PropertyCase
	cls, cell int32
}

// aliasEntry is a class a kill of another kills too, and the next of
// them, one past its index, or 0.
type aliasEntry struct{ to, next int32 }

// shapeClass is the class of the objects of shape, or of one of a list of
// cases' shapes (polyTag).
func (k *factScratch) shapeClass(shape uint64) int32 {
	if shape&polyTag != 0 {
		return k.polys[shape&^polyTag].cls
	}
	return k.class(shape)
}

// alias makes a kill of class c kill class to too.
func (k *factScratch) alias(c, to int32) {
	k.aliases = append(k.aliases, aliasEntry{to: to, next: k.aliasAt[c]})
	k.aliasAt[c] = int32(len(k.aliases))
}

// readsCases reports whether v is a read of several shapes (Cases), each
// with its index and holders, and nothing more: it exits unless its object
// is of one of them, with the holders that one's case names.
func readsCases(v *Value) bool {
	if v.Op != OpPropRead && v.Op != OpPropCell || v.Const.Bits == 0 || v.Upvalue || v.Global || len(v.Args) == 0 {
		return false
	}
	ic := v.IC
	return ic != nil && len(ic.Cases) != 0 && ic.Add == nil && len(ic.Adds) == 0 && !ic.Mega && !ic.Scan && !ic.Try
}

// firstCase gathers the first case from the read itself. The others
// already have PropertyCase records. Walk them in place.
func firstCase(v *Value) PropertyCase {
	c := PropertyCase{Shape: uintptr(v.Const.Bits), Index: int32(v.Index)}
	if h := v.Holders(); h != nil {
		c.Holders, c.More, c.Table, c.Method = h.Holders, h.More, h.Table, h.Method
	}
	return c
}

func caseOf(v *Value, first *PropertyCase, i int) *PropertyCase {
	if i == 0 {
		return first
	}
	return &v.IC.Cases[i-1]
}

// sameCase reports whether two cases are one: a shape, an index, holders.
func sameCase(a, b *PropertyCase) bool {
	return a.Shape == b.Shape && a.Index == b.Index && a.Holders == b.Holders && slices.Equal(a.More, b.More)
}

// polyOf is the number of v's list of cases (readsCases), made with its
// classes and their kills if make says so and none is, or -1: two reads
// whose cases are the same, in the same order, have one.
func (k *factScratch) polyOf(v *Value, make bool) int {
	if !make && len(k.polys) == 0 {
		return -1
	}
	n := 1 + len(v.IC.Cases)
	first := firstCase(v)
	h := uint64(n)
	for i := range n {
		c := caseOf(v, &first, i)
		h = (h ^ uint64(c.Shape) ^ uint64(uint32(c.Index))<<40 ^ uint64(c.Holders[0].Shape)) * 0x9e3779b97f4a7c15
	}
	key := [2]uint64{tagElements, h}
	at, ok := k.polyKeys.find(key)
	if ok {
		id := int(k.polyKeys.entries[at].val)
		pi := &k.polys[id]
		if 1+len(pi.rest) != n {
			return -1
		}
		if !sameCase(&pi.first, &first) {
			return -1
		}
		for i := 1; i < n; i++ {
			if !sameCase(&pi.rest[i-1], &v.IC.Cases[i-1]) {
				return -1
			}
		}
		return id
	}
	if !make {
		return -1
	}
	id := len(k.polys)
	k.polyKeys.put(at, key, int32(id))
	cls, cell := k.intern([2]uint64{tagPolys, uint64(id) << 1}), k.intern([2]uint64{tagPolys, uint64(id)<<1 | 1})
	k.polys = append(k.polys, polyInfo{first: first, rest: v.IC.Cases, cls: cls, cell: cell})
	for i := range n {
		c := caseOf(v, &first, i)
		k.alias(k.class(uint64(c.Shape)), cls)
		last := Holder{Shape: c.Shape}
		h := HolderChain{Holders: c.Holders, More: c.More}
		for j := 0; ; j++ {
			x, ok := h.At(j)
			if !ok {
				break
			}
			k.alias(k.class(uint64(x.Shape)), cls)
			last = x
		}
		k.alias(k.cellClass(uint64(last.Shape), int(c.Index)), cell)
	}
	return id
}

// casesRead is block's walk of a read of several shapes (readsCases):
// what its object is known to be of -- one of its shapes -- and its cell
// and the value there. A read whose object a read of the same cases, in
// the same order, found of one of them, nothing since changing the shape
// of an object of one of them or of their holders, finds the cell found
// before, each shape's case naming one; and its load the value read
// there before, nothing since writing a cell of one of the cases', of any
// object of its shape, or by a key, or calling.
// megaTag marks a megamorphic or scanning property read place's key.
const megaTag uint64 = 1 << 62

// readsMega reports whether v is a megamorphic or scanning property read
// without Try that can reuse a dominating read of the same (object, key)
// when no property write or shape change occurred between them.
func readsMega(v *Value) bool {
	if v.Op != OpPropRead && v.Op != OpPropCell || v.Upvalue || v.Global || len(v.Args) == 0 || v.Key == 0 {
		return false
	}
	ic := v.IC
	return ic != nil && (ic.Mega || ic.Scan) && !ic.Try && len(v.Args) == 1
}

// megaRead reuses a dominating megamorphic/scan read of the same (object, key)
// when no property write, global binding store, shape change, or JS call has
// intervened.
func (k *factScratch) megaRead(v *Value) {
	obj := root(v.Args[0]).ID
	key := megaTag | uint64(uint32(v.Key))
	p := k.place(obj, key, placeInfo{cls: anyPropWriteClass, wide: fieldsClass, index: shapesClass, all: memoryClass})
	switch v.Op {
	case OpPropCell:
		if x := k.cells[p]; x.v != nil &&
			x.ver == k.versions[anyPropWriteClass] &&
			x.wide == k.versions[shapesClass] &&
			x.mem == k.versions[memoryClass] {
			k.subst[v.ID] = x.v
			k.counts.Cells++
			return
		}
		k.setCell(p, fact{
			v:    v,
			cls:  anyPropWriteClass,
			ver:  k.versions[anyPropWriteClass],
			mem:  k.versions[memoryClass],
			wide: k.versions[shapesClass],
		})
		k.placeOf[v.ID] = p + 1
	case OpPropRead:
		if x := k.numbers[p]; k.holds(p, x) {
			k.subst[v.ID] = x.v
			k.counts.Loads++
			return
		}
		if x := k.tagged[p]; k.holds(p, x) && x.v.Op == OpBoxF64 {
			k.subst[v.ID] = x.v.Args[0]
			k.counts.Loads++
			return
		}
		k.setIn(factNumbers, p, k.at(v))
	}
}

func (k *factScratch) casesRead(v *Value) {
	obj := root(v.Args[0]).ID
	if s := k.shapeOf(obj); s != 0 && s&polyTag == 0 {
		// The object's concrete shape is already known: narrow this
		// polymorphic read to the matching case so it checks no shape
		// and participates in monomorphic load/store forwarding.
		first := firstCase(v)
		for i := range 1 + len(v.IC.Cases) {
			c := caseOf(v, &first, i)
			if uint64(c.Shape) != s {
				continue
			}
			v.Const.Bits = s
			v.Index = int(c.Index)
			if c.Holders[0].Object == 0 {
				v.IC = nil
				k.property(v)
			} else {
				v.IC.Cases = nil
				if i != 0 {
					v.IC.Holders = k.f.holderChain(HolderChain{Holders: c.Holders, More: c.More, Table: c.Table, Method: c.Method})
				}
				k.holderRead(v)
			}
			return
		}
		return
	}
	id := k.polyOf(v, false)
	if id < 0 {
		return
	}
	tag := polyTag | uint64(id)
	i := k.slot(obj)
	s := k.shapeAt(i)
	known := s == tag
	p := k.place(obj, tag, placeInfo{cls: k.polys[id].cell, wide: fieldsClass, index: memoryClass, all: memoryClass})
	if !known {
		if s != 0 {
			return
		}
		k.setAt(i, k.found(tag))
		k.clearProperty(p)
	}
	switch v.Op {
	case OpPropCell:
		if x := k.cells[p]; known && x.v != nil && k.shapeHeld(x) {
			k.subst[v.ID] = x.v
			k.counts.Cells++
			k.counts.Cases++
			return
		}
		o := k.vals[i].shape
		k.setCell(p, fact{v: v, shape: tag, cls: o.cls, ver: o.ver, mem: o.mem, wide: o.wide})
		k.placeOf[v.ID] = p + 1
	case OpPropRead:
		if known {
			if x := k.numbers[p]; k.holds(p, x) {
				k.subst[v.ID] = x.v
				k.counts.Loads++
				k.counts.Cases++
				return
			}
		}
		k.setIn(factNumbers, p, k.at(v))
	}
}

// globalBase is the base of the places of the global bindings' cells, by
// the binding's index, where no value is: the global object's
// (OpGlobalCell), and the script-level lexical bindings' (OpLexCell), the
// index's 33rd bit set.
const globalBase = math.MaxInt32 - 1

// globalCell is block's walk of a global binding's cell: the cell found
// before, or the place whose value the cell's load reads. A global
// object's binding, read at its position while the object's bindings
// have changed but by appends (Value's Epoch), is its property at its
// index: a write of a property of the global object's shape there, which
// is its own, kills its value, as a write to a binding or by a key, which
// kills every property's, and a call do; its cell, where the object's
// table is, moves only in Go. A lexical binding is no object's property:
// a write to a binding, or by a key, and a call kill its value.
func (k *factScratch) globalCell(v *Value) {
	var in placeInfo
	var o objFact
	key := uint64(uint32(v.Index))
	switch {
	case v.Op == OpGlobalCell && v.Epoch != 0 && v.Holders() != nil:
		shape := uint64(v.Holders().Holders[0].Shape)
		in = placeInfo{cls: k.cellClass(shape, v.Index), wide: fieldsClass, index: memoryClass, all: memoryClass}
		o = k.found(shape)
	case v.Op == OpLexCell:
		key |= 1 << 32
		in = placeInfo{cls: fieldsClass, wide: fieldsClass, index: memoryClass, all: memoryClass}
		o = objFact{cls: memoryClass, ver: k.versions[memoryClass], mem: k.versions[memoryClass], wide: k.versions[shapesClass]}
	default:
		return
	}
	p := k.place(globalBase, key, in)
	if x := k.cells[p]; x.v != nil && k.shapeHeld(x) {
		k.subst[v.ID] = x.v
		k.counts.Cells++
		k.counts.Globals++
		return
	}
	// Found here: what was known of the value there, of a cell the code
	// may since have found elsewhere, is what is found now.
	k.setIn(factTagged, p, placeFact{})
	k.setCell(p, fact{v: v, cls: o.cls, ver: o.ver, mem: o.mem, wide: o.wide})
	k.placeOf[v.ID] = p + 1
}

// constantGlobal reports whether c is the cell of a constant global's
// value (InlineCache's Global).
func constantGlobal(c *Value) bool {
	return c.Op == OpConstCell && c.IC != nil && c.IC.Global
}

// constantLoad is block's walk of v, the load of a constant global's value
// from its cell c: the value loaded before, which nothing kills, or one
// known to be the object the global is.
func (k *factScratch) constantLoad(v, c *Value) {
	p := k.place(globalBase, 1<<63|c.Const.Bits, placeInfo{fixed: true})
	if x := k.tagged[p]; k.holds(p, x) {
		k.subst[v.ID] = x.v
		k.counts.Loads++
		return
	}
	k.setIn(factTagged, p, k.at(v))
	if c.IC.Object == 0 {
		return
	}
	i := k.slot(v.ID)
	k.undo = append(k.undo, factUndo{at: i, table: factIdents, old: fact{shape: k.vals[i].is}})
	k.vals[i].is = uint64(c.IC.Object)
	if c.IC.Function {
		k.setKinds(v.ID, kindAll&^kindFunction)
	}
}

// holderPlace is the place of what the walk knows of holder x's shape.
func (k *factScratch) holderPlace(x Holder) int32 {
	return k.place(holderBase, uint64(x.Object), placeInfo{cls: memoryClass, wide: memoryClass, index: memoryClass, all: memoryClass})
}

// holderRead is block's walk of a read its object's prototypes answered
// (readsHolders): what its object and each holder are known to be of,
// and the last holder's cell and value there. Where the object and every
// holder are known to be of the shapes the read names, it checks nothing
// (Known), or is the cell or the value found before. Each holder is of
// its shape until something changes its shape -- a transition from it, a
// megamorphic write, a call -- and its cell's value is what it was until
// a store to the cell's class, which a write to the prototype of its
// shape kills, as one to any object of it does.
func (k *factScratch) holderRead(v *Value) {
	obj, shape := root(v.Args[0]).ID, v.Const.Bits
	h := v.Holders()
	receiverKnown := k.shapeOf(obj) == shape
	known := receiverKnown
	var last Holder
	for i := 0; ; i++ {
		x, ok := h.At(i)
		if !ok {
			break
		}
		last = x
		if c := k.cells[k.holderPlace(x)]; c.shape != uint64(x.Shape) || !k.shapeHeld(c) {
			known = false
		}
	}
	ccls := k.cellClass(uint64(last.Shape), v.Index)
	p := k.place(holderBase, uint64(last.Object), placeInfo{cls: ccls, wide: fieldsClass, index: memoryClass, all: memoryClass})
	if known {
		k.counts.Holders++
	} else {
		// Checked here: the object, each holder, and the place as found
		// now.
		k.counts.HolderChecks++
		if !receiverKnown {
			k.set(obj, k.found(shape))
		}
		for i := 0; ; i++ {
			x, ok := h.At(i)
			if !ok {
				break
			}
			o := k.found(uint64(x.Shape))
			k.setCell(k.holderPlace(x), fact{shape: uint64(x.Shape), cls: o.cls, ver: o.ver, mem: o.mem, wide: o.wide})
		}
		k.clearProperty(p)
	}
	// A protected table needs only the receiver's check. Leave the
	// lookup above intact: only a read we emit takes the dependency,
	// so it cannot justify reusing an earlier value here.
	checked := known || receiverKnown && h.Table != 0 && h.Holders[0].Cell != 0
	switch v.Op {
	case OpPropCell:
		if x := k.cells[p]; known && x.v != nil && k.shapeHeld(x) {
			k.subst[v.ID] = x.v
			k.counts.Cells++
			return
		}
		v.Known = checked
		o := k.found(uint64(last.Shape))
		k.setCell(p, fact{v: v, shape: uint64(last.Shape), cls: o.cls, ver: o.ver, mem: o.mem, wide: o.wide})
		k.placeOf[v.ID] = p + 1
	case OpPropRead:
		if known {
			if x := k.numbers[p]; k.holds(p, x) {
				k.subst[v.ID] = x.v
				k.counts.Loads++
				return
			}
			if x := k.tagged[p]; k.holds(p, x) && x.v.Op == OpBoxF64 {
				k.subst[v.ID] = x.v.Args[0]
				k.counts.Loads++
				return
			}
		}
		v.Known = checked
		k.setIn(factNumbers, p, k.at(v))
	}
}

// shapeHeld reports whether x, a fact found with an object's shape (found),
// holds: no transition of its shape, megamorphic write or call since.
func (k *factScratch) shapeHeld(x fact) bool {
	return x.ver == k.versions[x.cls] && x.mem == k.versions[memoryClass] && x.wide == k.versions[shapesClass]
}

// elementPlace is the place of an element's read or store, its array and
// index, or of a length's operand.
func (k *factScratch) elementPlace(v *Value) int32 {
	if v.Op == OpLength {
		// A string's length is fixed; an array's moves with the stores
		// that may grow it and the writes by a key.
		x := v.Args[0]
		if kindAll&^k.notOf(x.ID)&^kindString == 0 {
			return k.place(x.ID, 1, placeInfo{fixed: true})
		}
		if len(v.Cases()) != 0 || v.Index&LengthOfFunction != 0 {
			// Or an arguments object's or a plain object's own length
			// property, in the shapes of its cases (ArgumentsSite), or a
			// function's, which
			// a property's write moves as well: by its shape's cell, which
			// is no array's length class, and any write kills
			// anyPropWriteClass.
			return k.place(x.ID, 1, placeInfo{cls: k.lengthClass(k.group(x)), wide: fieldsClass, index: lengthsClass, all: anyPropWriteClass})
		}
		return k.place(x.ID, 1, placeInfo{cls: k.lengthClass(k.group(x)), wide: fieldsClass, index: lengthsClass, all: memoryClass})
	}
	x := root(v.Args[0])
	g, i := k.group(x), elemIndex(v.Args[1])
	// By the index's value: a constant's, or the value's ID.
	key := uint64(v.Args[1].ID) + 2
	if i != indexAny {
		key = 1<<63 | i
	}
	return k.place(x.ID, key, placeInfo{cls: k.elementClass(g, i), wide: k.groupClass(g), index: k.indexClass(i), all: elementsClass, grow: k.lengthClass(g)})
}

// element is block's walk of an element's read, an element's cell or a
// length.
func (k *factScratch) element(v *Value) {
	p := k.elementPlace(v)
	switch v.Op {
	case OpElemRead, OpLength:
		if x := k.numbers[p]; k.holds(p, x) {
			k.subst[v.ID] = x.v
			k.counts.Loads++
			return
		}
		if x := k.tagged[p]; v.Op == OpElemRead && k.holds(p, x) && x.v.Op == OpBoxF64 {
			k.subst[v.ID] = x.v.Args[0]
			k.counts.Loads++
			return
		}
		k.setIn(factNumbers, p, k.at(v))
		k.arrayKnown(v)
	case OpElemCell:
		// The cell found before, of the same array and index: no store to
		// an element since, nor one that may have grown the array, moving
		// its elements.
		if x := k.cells[p]; k.cellHolds(p, placeFact{v: x.v, ver: x.ver}) && x.v.Index == v.Index {
			k.subst[v.ID] = x.v
			k.counts.Cells++
			return
		}
		k.setCell(p, fact{v: v, ver: k.next})
		k.placeOf[v.ID] = p + 1
	}
}

// arrayKnown marks v, an element's read or write (OpElemRead, OpElemWrite,
// OpElemStore), whose receiver is known to be an Array: it tells it from a
// typed array no more (Value's Known).
func (k *factScratch) arrayKnown(v *Value) {
	if v.Op != OpLength && (kindAll&^k.notOf(root(v.Args[0]).ID))&^kindArray == 0 {
		v.Known = true
		k.counts.Arrays++
	}
}

// stored is what an element's store knows after it, its kills made: the
// element is the value stored, in an Array; a typed array's store
// converts it to the element's type, which a read gives back instead.
func (k *factScratch) stored(v *Value) {
	if v.Op == OpElemWrite && v.Args[0].Op != OpArrayOf && (kindAll&^k.notOf(root(v.Args[0]).ID))&^kindArray != 0 {
		return
	}
	p := k.elementPlace(v)
	x := v.Args[2]
	k.counts.Stores++
	if v.Op == OpElemWrite {
		k.setIn(factNumbers, p, k.at(x))
		k.setIn(factTagged, p, placeFact{})
		return
	}
	k.setIn(factTagged, p, k.at(x))
	if x.Op == OpBoxF64 {
		k.setIn(factNumbers, p, k.at(x.Args[0]))
	} else {
		k.setIn(factNumbers, p, placeFact{})
	}
}

// kindGuard is block's walk of a guard of what its operand is
// (guardKinds): known where every kind the operand may be is one it
// takes -- an unboxing then a number's word, an initialization check
// none, a guard of a pointer the dominating one's of the same value or,
// where none dominates, Known -- and the kinds it leaves the operand
// otherwise.
func (k *factScratch) kindGuard(v *Value) {
	x := v.Args[0].ID
	takes, not := guardKinds(v), k.notOf(x)
	g := k.guardOf(x)
	if (kindAll&^not)&^takes == 0 {
		k.counts.Kinds++
		if not&kindMet != 0 {
			k.counts.KindsMet++
		}
		switch {
		case v.Op == OpCheckInit:
			v.Op, v.Args, v.State = OpInvalid, nil, nil
		case g != nil && g.Type == v.Type:
			k.subst[v.ID] = g
			return
		case v.Op == OpUnboxF64:
			v.Op, v.State, v.Aux = OpNumberF64, nil, 0
		default:
			v.Known = true
		}
	} else {
		k.setKinds(x, not|kindAll&^takes)
	}
	if (v.Type == Ptr || v.Type == Float64) && g == nil {
		k.setGuard(x, v)
	}
}

// sameObject is block's walk of a guard that a value is the object or the
// symbol at an address (OpSameObject, OpSameSymbol): none where a
// dominating guard found the value to be that one -- what a value is, no
// store or call changes -- and otherwise what it makes known.
func (k *factScratch) sameObject(v *Value) {
	x := root(v.Args[0]).ID
	if i := k.vidx[x]; i != 0 && k.vals[i-1].is == v.Const.Bits {
		v.Op, v.Args, v.State = OpInvalid, nil, nil
		k.counts.Idents++
		return
	}
	i := k.slot(x)
	k.undo = append(k.undo, factUndo{at: i, table: factIdents, old: fact{shape: k.vals[i].is}})
	k.vals[i].is = v.Const.Bits
}

// methodEdge records the receiver's shape on entry to an inlined
// method. The dispatch identifies one case only if every case protects
// its method and just one has this target. The receiver and the load
// must still be as the lookup found them, even after argument evaluation.
func (k *factScratch) methodEdge(c *Value) {
	load := c.Args[0]
	if load.Op != OpLoadCell {
		return
	}
	cell := load.Args[0]
	if !readsCases(cell) {
		return
	}
	p := k.placeOf[cell.ID] - 1
	if p < 0 || k.cells[p].v != cell || !k.shapeHeld(k.cells[p]) ||
		k.tagged[p].v != load || !k.holds(p, k.tagged[p]) {
		return
	}
	obj := root(cell.Args[0]).ID
	if k.shapeOf(obj) != k.cells[p].shape {
		return
	}
	var shape uint64
	first := firstCase(cell)
	for i := range 1 + len(cell.IC.Cases) {
		x := caseOf(cell, &first, i)
		if x.Method == 0 || x.Holders[0].Cell == 0 || x.Table == 0 {
			return
		}
		if uint64(x.Method) == c.Const.Bits {
			if shape != 0 {
				return
			}
			shape = uint64(x.Shape)
		}
	}
	if shape != 0 {
		k.set(obj, k.found(shape))
	}
}

// edge is what b knows from p's branch: the receiver of a particular
// method, or the kinds a typeof test admits or rules out.
func (k *factScratch) edge(p, b *Block) {
	c := p.Control
	if p.Kind != BlockIf || c == nil || len(p.Succs) != 2 || p.Succs[0] == p.Succs[1] {
		return
	}
	if c.Op != OpTypeIs {
		if c.Op == OpObjectIs && p.Succs[0] == b {
			k.methodEdge(c)
		}
		return
	}
	may, sure := typeKinds(c.Index)
	if may == 0 {
		return
	}
	x := c.Args[0].ID
	not := k.notOf(x)
	if (p.Succs[0] == b) == (c.Const.Bits == 0) {
		not |= kindAll &^ may
	} else {
		not |= sure
	}
	if not != k.notOf(x) {
		k.setKinds(x, not)
	}
}
