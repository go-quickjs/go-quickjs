package vm

import (
	"slices"
	"sync/atomic"
	"unsafe"

	"github.com/go-quickjs/go-quickjs/internal/heap"
	weak "github.com/go-quickjs/go-quickjs/internal/weakref"
)

// A shape is an object's layout -- the keys of its property table, their
// attributes and their order -- as an identity that can be compared by
// pointer. Two objects with the same shape have the same keys with the same
// attributes at the same positions, so a property found at one position in one
// of them is at that position in the other: a property access remembers the
// shape it last saw and where the property was, and the next object of that
// shape needs no search. It is what V8 calls a map and QuickJS a shape.
//
// A shape holds its layout's keys and their attributes (keys); the object
// holds only the values, at the same positions (Object.vals). So an object
// with properties always has a shape, and an object's kind of shape is one
// of four.
//
//   - None (nil): the object has no properties, and no identity a cache can
//     use yet.
//   - Loose: the object has no identity a cache can use. An object of a class
//     a cache cannot follow -- a proxy, a typed array, an arguments object --
//     has one, and so does one with no tree to join, such as one whose
//     prototype is null. No cache remembers a loose shape. It is the
//     object's own, changed in place, or a template several objects made
//     alike share until one of them changes (unique says which).
//   - Shared: the object's layout is a node in its runtime's tree of shapes,
//     reached from a root by one transition per property added, in the order
//     they were added. Objects built the same way share the node. An object
//     literal's objects start from its realm's root for the literal's keys,
//     or a root of the literal's own where the compiler says none
//     (literalkeys.go), a constructor's from one of the function's, and
//     any other object from its class's -- when it is given its first
//     property, or when a cache first meets it with none.
//   - Unique: the object has a shape of its own. It is what an object gets
//     whose layout changes other than by adding a property -- a delete, an
//     attribute changed, a table grown past what the tree holds -- and what a
//     prototype made with the runtime has. Once a cache has remembered it,
//     its identity is replaced whenever its layout changes, so that the
//     cache misses; until then it is changed in place, which an object
//     that has properties deleted one after another, and is read by no
//     cache in between, does not then pay a new shape for each.
//
// The table's lookup index, for an object with more properties than are
// scanned, lives in the shape: a shared shape's is shared by every object of
// it, since their layouts are the same, and a unique shape's is the object's.
//
// So do the keys: a shared shape's are never changed, and are a prefix of an
// array its first child extends in place (extendKeys), each child after it
// having a copy of its own; a unique shape's are its object's, which the
// object changes in place, and which a new identity for the object takes
// over (layoutChanged), the old one being no object's shape.
type shape struct {
	tree *shapeTree
	// parent is, on a shared shape, the layout it grew from by its last key,
	// nil on a root. A unique shape grew from none, and the field holds
	// instead, on the layout of an object that is another's prototype --
	// which is unique (ownLayout) -- the first of the empty layouts its
	// objects start from (protoRoot), the rest being on its side
	// (protoRoots). What reads a parent asks for a shared shape's.
	parent *shape
	// proto is the prototype of the layout's objects, which is so a part
	// of it, as of V8's map, that an object holds no pointer to its own: an
	// object with one has a shape, and one with none and no properties
	// none (Object.proto). A shape a cache remembers says the object's
	// prototype with its layout, and a new prototype is a new layout
	// (setProto) -- but for the layouts of the objects that keep their
	// prototype in their table instead, which say none (objPolyProto,
	// polyproto.go).
	proto Object
	// more is the transitions out of the shape past the first (next), by
	// their edges' words (shapeEdge.word).
	more map[uint64]*shape
	// side is what few layouts have, nil on the rest (shapeSide).
	side   *shapeSide
	keys   []propKey
	key    Atom
	flags  propFlags
	unique bool
	// loose says no cache may remember the shape: see the kinds above.
	loose bool
	// generic says, on a root, that it is rootFor's: a class's for a
	// prototype, which sizes no object (outgrowProps), rather than a
	// literal's or a constructor's. rootClass is the class.
	generic   bool
	rootClass Class
	// nextFlags and nextKey are the edge of next (nextEdge), kept apart from
	// it where they leave no padding.
	nextFlags propFlags
	// marks is what is known of the shape's use, a bit each (shapeMarks).
	marks shapeMarks
	// slack is, on a root, how many properties its objects have come to
	// need: the most an object of it has had when it outgrew the room it
	// was made with, or, on a constructor's once its first objects are
	// built (tracked), the most of them had, up to maxRoom. Its next
	// objects are made with that room (roomFor), rather than outgrowing
	// it in turn, as V8's slack tracking sizes a constructor's objects.
	slack uint8
	// used and built are, on a constructor's root, the most properties its
	// objects built so far have had and how many were built, up to
	// slackTracking of them (noteBuilt), after which the room is what they
	// used (tracked).
	used, built uint8
	// borrowed says, on a unique shape, that its index is a shared layout's,
	// which its object left by deleting a key or changing an attribute: the
	// keys it still has are where that layout has them. The index is only
	// read, and may name a key the object has since deleted, which findOwn
	// checks against the table; the object makes an index of its own when it
	// adds a key.
	borrowed bool
	// pristine says, on the layout of RegExp.prototype or of RegExp, that
	// no property of the object has been written or defined since the
	// realm built it (armPristine): what the RegExp methods' fast paths
	// ask of it (propsIntact) is then so without comparing a property, as
	// V8's protectors answer. Only such an object's own layout, unique and
	// remembered, is ever pristine, and it stays so only until a value of
	// its table is written in place or an accessor's pair changed -- every
	// write but through a cache's entry clears it (written): an assignment's
	// to an ordinary object's (setProp, setPropCached, jitStoreProp), a
	// definition's (setFlagsAt, before setOwnRaw's and defineAccessor's) --
	// or its layout changes, which gives the object another, as it does any
	// remembered unique layout (layoutChanged, shapeAdded). No cache's entry
	// writes through it: an entry for a write of a property the object has
	// is made after the first such write, which cleared it, and native
	// code's megamorphic writes find no entry of it they may write through
	// (megaFill). RegExp, a function, whose assignments the walk makes, is
	// armed only for an accessor, which no assignment writes.
	pristine bool
	// n is how many properties the layout has.
	n       int32
	nextKey Atom
	// next is the first transition out of the shape, which is the only one
	// most shapes ever have, by the edge nextKey and nextFlags say; more
	// holds the rest. A shared shape's first child is the one whose keys
	// extend its array in place (extendKeys): the next child's are a copy.
	next  *shape
	index *propIndex
	// weakOut is how many of the transitions out of the shape a sweep made
	// weak are not taken again, of those that lived at the sweep
	// (sweepShapes, weakChild): with next and more, the transitions it has
	// (transitions).
	weakOut int32
	// recSlot is, on a layout with the key of a record of its objects'
	// index keys (atomElemsSlot, ordelems.go), one past the key's place,
	// or 0 until it is asked (recordSlot), on a loose one, and where the
	// place is past what it holds.
	recSlot int16
	// keptOut is how many of the transitions out of the shape lead to
	// layouts something keeps -- a cache, code or a program (shapeSeen,
	// shapeProgram) -- held or made weak, of those that lived at the last
	// sweep and those kept since: what the fanout counts (child). Past what
	// it holds it stays there, past the fanout.
	keptOut int16
	// num is the shape's number in its tree, given as it is made
	// (shapeTree's nextNum), what the caches hash it by in place of its
	// address (megaSet, sharedProp, deepSetOf, jitCopySlot, fwdSite, and
	// native code's probes of them): the same
	// program makes the same shapes in the same order, so its caches fill
	// and evict alike from run to run, wherever the allocator put the
	// shapes.
	// 0 for a shape of no tree -- a loose one, absentHolder's, noShape,
	// dictShape -- which the caches hash alike.
	num uint32
	// apart says, on a shared shape, that some object of it may have its
	// values in a table of its own rather than in its allocation, and so may
	// the objects of every shape grown from it (shapeapart.go).
	apart bool
	// Engine heap RecordShape metadata.
	recordDead bool
	// poolRoom is, on a constructor's root, one more than the room its
	// objects are made with by native code that knows the constructor by
	// its code (the JIT's jitRoomPools), 0 until Go has made one there. In
	// the padding before recordID.
	poolRoom uint8
	recordID uint32
}

// number is s's number (num), 0 for no shape.
func (s *shape) number() uint64 {
	if s == nil {
		return 0
	}
	return uint64(s.num)
}

// untaken reports whether no object has taken a transition out of s: none
// it holds (next, which it has before any other), and none a sweep made
// weak that lived then (weakOut). A sweep clears next, and had made every
// literal's root look untaken, so that each object an interpreted site made
// after it asked the realm for the root it had, until an object made in Go
// took the root's first transition again.
func (s *shape) untaken() bool {
	return s.next == nil && s.weakOut == 0
}

// transitions is how many transitions out of s live: those it holds, next
// and more, and those a sweep made weak that lived then and no object has
// taken since (weakOut). A sweep had cleared next and more and started the
// count again from none.
func (s *shape) transitions() int {
	n := len(s.more) + int(s.weakOut)
	if s.next != nil {
		n++
	}
	return n
}

// protoRoot is the first root kept on ps, the own layout of an object that
// is another's prototype (protoRoots), which its parent field holds: a
// unique shape has no parent.
func (ps *shape) protoRoot() *shape {
	return ps.parent
}

// nextEdge is the edge of s's first transition, next.
func (s *shape) nextEdge() shapeEdge {
	return shapeEdge{s.nextKey, s.nextFlags}
}

// setNext makes c, by e, s's first transition.
func (s *shape) setNext(c *shape, e shapeEdge) {
	s.next, s.nextKey, s.nextFlags = c, e.key, e.flags
	s.namesLayout(c)
}

// namesLayout tells an open mark in steps that s names c, weakly.
func (s *shape) namesLayout(c *shape) {
	if t := s.tree; t != nil && t.rt != nil && t.rt.heap != nil && c != nil {
		t.rt.heap.NamesLayout(heap.RecordShape, s.recordID, c.recordID)
	}
}

// addMore adds c, the transition out of s by e, to s's transitions past
// its first (more), and keeps the one by a record's key on s's side too
// (shapeSide's rec).
func (s *shape) addMore(c *shape, e shapeEdge) {
	if s.more == nil {
		s.more = map[uint64]*shape{}
	}
	s.more[e.word()] = c
	s.namesLayout(c)
	if e == recordEdge {
		sideOf[struct{}](s).rec = c
	}
}

// recordEdge is the edge of the key of an object's record of its index
// keys (atomElemsSlot, ordelems.go).
var recordEdge = shapeEdge{atomElemsSlot, propPrivate}

// recordChild is the transition out of s by its objects' record's key
// (recordEdge), first or not, or nil: of a root, the first transition is
// most often by a name, the one the program first gave an object of its
// prototype.
func (s *shape) recordChild() *shape {
	if s.next == nil {
		return nil
	}
	if s.nextEdge() == recordEdge {
		return s.next
	}
	if s.side != nil {
		return s.side.rec
	}
	return nil
}

// shapeSide is what a shape keeps that few shapes have, read off the paths
// that read a layout: a prototype's roots past the first and its cell, a
// for-in loop's keys. A shape that has none of them has no side, and is 112
// bytes, not 144, which an object made on a prototype of its own pays for
// its layout (firstRoot). A side is its shape's alone: a new identity for a
// prototype's layout takes it over (passSide).
type shapeSide struct {
	// roots are, on the layout of an object that is another's prototype,
	// the roots its objects start from past the first (protoRoots).
	roots []*shape
	// info is, on the layout of an object a cache has found a property
	// past as a prototype, its validity cell and the prototypes below it
	// (protoInfo); such an object's layout is its own, as V8 gives a
	// prototype a map of its own (OptimizeAsPrototype).
	info *protoInfo
	// forIn is what a for-in loop visits on an object of a shared shape,
	// made the first time one is walked; see startForIn.
	forIn *forInKeys
	// json is what JSON.stringify keeps of the layout: see jsonLayout.
	json *jsonLayout
	// programs is, on the layout of a realm's Object.prototype, the roots
	// of the literals of the Programs the realm runs (rerun.go) and of
	// the literals of its code by their keys (literalkeys.go).
	programs *programTable
	// spread is, on a layout shapeKeys has kept the keys of, the layouts
	// object spreads of its objects into empty objects made, by their
	// roots (spreadshape.go).
	spread *spreadLayouts
	// elems is, on the layouts of a realm's Array.prototype and
	// Object.prototype while they are watched (objElemsWatched), the
	// realm's no-elements protector, which elemsBroken breaks.
	elems *elemsWatch
	// recNames is, on the layout of objects with a record of their index
	// keys, the enumerable names of its table, as forIn is a plain
	// layout's keys (recordNames).
	recNames *forInKeys
	// rec is, on a shared layout whose first transition is by another key,
	// its transition by its objects' record's key (recordEdge), which more
	// holds too: found without asking the map (recordChild). It holds
	// nothing more holds not, and a sweep, which makes more's transitions
	// weak, clears it with them; one taken again sets it again (addMore).
	rec *shape
	// inside is, on a shared layout, the compiled code that relies on its
	// objects, or on those of the layouts grown from it, having their
	// values in their allocations (insideDeps), until one of them does not
	// (shapeapart.go).
	inside *insideDeps
	// globals is, on the layouts of a realm's global object and of its
	// script-level lexical bindings, the constant bindings' cells and the
	// names of those that vary (jit_globalcells.go).
	globals *globalCells
	// rest is, on a layout shapeKeys has kept the keys of, the layouts
	// object patterns' rests of its objects made, by the keys they leave
	// out (restshape.go).
	rest *restLayout
}

// protoCell is a prototype chain's validity cell, as V8's: valid while no
// object on the chain from the prototype it is made for up has changed its
// layout or its prototype. A read cache entry for a property found past
// two prototypes, or found nowhere, checks the receiver's layout, its
// prototype and the cell, however long the chain (propCache.holder).
type protoCell struct {
	valid bool
	// deps is the compiled code that takes the chain as it was, its
	// layouts not compared (jit.SSACode's Cells), which the cell's
	// invalidation invalidates (cellBroken); nil for none.
	deps *jitDeps
	// typed says that a typed array of the chain has its length of a realm's
	// own getter (plainLength), which the views' copies go by: the cell's
	// invalidation makes them stale.
	typed bool
}

// protoInfo is what an object used as a prototype by such an entry keeps,
// on its layout: its chain's cell, and the prototypes whose chains go
// through it, whose cells its change invalidates too, weakly held as V8's
// prototype users are.
type protoInfo struct {
	rt    *Runtime
	cell  *protoCell
	users []Object
	up    Object
}

var nullChain = &protoCell{valid: true}

// absentHolder is a sentinel Object ID (never a valid heap.Ref) representing
// a cached property lookup that found no matching property on the prototype chain.
const absentHolder Object = ^Object(0)

func (info *protoInfo) invalidate() {
	r := info.rt
	var buf [8]*protoInfo
	for below := append(buf[:0], info); len(below) != 0; {
		info, below = below[len(below)-1], below[:len(below)-1]
		info.cell.valid = false
		if d := info.cell.deps; d != nil {
			cellBroken[struct{}](d)
		}
		if info.cell.typed && r != nil {
			r.typedEpoch++
		}
		info.cell = &protoCell{valid: true}
		users := info.users
		info.users = nil
		for _, u := range users {
			if u != 0 && r != nil {
				if ui := infoOf[struct{}](r.objShape(u)); ui != nil {
					ui.up = 0
					below = append(below, ui)
				}
			}
		}
		clear(users)
		info.users = users[:0]
	}
}

func (s *shape) protoChanged() {
	if s != nil && s.side != nil && s.side.info != nil {
		s.side.info.invalidate()
	}
}

func (r *Runtime) chainCell(p Object) *protoCell {
	var buf [8]Object
	chain := buf[:0]
	for q := p; q != 0; q = r.objProto(q) {
		if !r.chainLayout(q) {
			return nil
		}
		if info := infoOf[struct{}](r.objShape(q)); info != nil && info.up == r.objProto(q) {
			break
		}
		chain = append(chain, q)
	}
	for i := len(chain) - 1; i >= 0; i-- {
		q := chain[i]
		qs := r.objShape(q)
		info := infoOf[struct{}](qs)
		if info == nil {
			info = r.newProtoInfo(qs)
		}
		up := r.objProto(q)
		if up != 0 {
			u := r.protoUser(up, q)
			ups := r.objShape(up)
			ups.side.info.users = append(ups.side.info.users, u)
			if ups.recordID != 0 {
				r.heap.TouchRecord(heap.RecordShape, ups.recordID)
			}
		}
		info.up = up
	}
	if verifyShapes {
		r.verifyChain(p, nil)
	}
	if p == 0 {
		return nullChain
	}
	return infoOf[struct{}](r.objShape(p)).cell
}

func (r *Runtime) chainLayout(p Object) bool {
	if r.objFlags(p)&objPolyProto != 0 {
		r.depoly(p)
	}
	switch s := r.objShape(p); {
	case s == nil:
		if !shapeClass(r.objClass(p)) || r.shapes.building {
			return false
		}
		r.objSetShape(p, newUniqueShape(r.shapes, 0, nil, nil))
	case s.loose:
		if r.ensureProtoShape(p); r.objShape(p).loose {
			return false
		}
	case !s.unique:
		r.layoutChanged(p)
	}
	return true
}

// forInKeys is the keys a for-in loop visits, as the strings it hands out
// and the atoms they name.
type forInKeys struct {
	keys  []Value
	atoms []Atom
	// slots is each key's place in the table, which the layout fixes.
	slots []int32
	// copyable says that every enumerable property of the layout, string or
	// symbol keyed, is one of these and holds data: what an object spread
	// copies is then the values at slots. getters says that they are these,
	// and that some are accessors (copyGetters).
	copyable, getters bool
}

// shapeEdge is a property added: a transition's key.
type shapeEdge struct {
	key   Atom
	flags propFlags
}

// word is e as one integer, the key of a shape's transitions past its
// first (shape.more): a map by an integer hashes and compares it as one
// word, where a map by the struct, whose padding is not hashed, hashed
// and compared its fields one by one through the map's generic path,
// about 19 ns a lookup against 5. A shape's transitions past its first are
// searched at every addition from it that is not its first: a parse of
// JSON objects whose keys vary, as the tree of their layouts grows, made
// 0.3 to 1 million searches a run of a micro-benchmark.
func (e shapeEdge) word() uint64 { return uint64(e.key)<<8 | uint64(e.flags) }

// shapeTree is a runtime's shapes. It is the runtime's own: atoms are, and
// runtimes run on separate goroutines.
type shapeTree struct {
	roots [ClassJSONObject + 1]*shape
	// count bounds the tree: past maxShapes, an object that would have
	// needed a new shape is given a unique one instead, so that a program
	// making objects with keys of its own invention cannot grow the tree
	// without end. A sweep counts the shapes anew, those no object, cache
	// or code holds collected (sweepShapes).
	count int
	// building says the runtime is making a realm: what is made then is one
	// of a kind, and gets a unique shape, but for a function that is given no
	// property.
	building bool
	// The room of the realm's shared, which was the tree's, so that no field
	// the interpreter reads moves.
	_ uintptr
	// The room of sharedTurn, which said which entry of a shared cache's
	// pair a fill replaced, so that no field the interpreter reads moves.
	_ bool
	// The room of the realm's deep, which was the tree's.
	_ uintptr
	// nums is the number the tree last gave a shape (nextNum).
	nums uint32
	// poly is the root of the layouts of the objects whose prototype is in
	// their table (polyRoot), made when one first is.
	poly *shape
	// keyed is the object a keyed store -- o[k] = v -- is adding to, for
	// the store's length (setIndexed): past fastPropertiesSoftLimit of
	// them beyond its layout's room, the object is a dictionary
	// (shapeAdded).
	keyed Object
	// The room of the realm's has, which was the tree's.
	_ uintptr
	// swept is set once a collection has run since the last sweep, by a
	// cleanup of what that sweep dropped (sweepMark), which nothing
	// asks for and so nothing keeps; nil before the first sweep
	// (shapeRoom).
	swept *atomic.Bool
	// The room of the budgets' chunk and the slots of it given, which were
	// the tree's, so that no field the interpreter reads moves.
	_ uintptr
	_ int
	// settled is how much of count is of shapes grown or kept, or the
	// tree's for good (settleSites): what count is past it is the literals'
	// roots made since it last was, which are not kept in the count.
	settled int
	// globalEpoch counts the changes to a global object's table other
	// than an append (objGlobalBindings, layoutChanged) -- a binding
	// deleted, its attributes changed -- and the script-level lexical
	// bindings declared of a name the global object has, which shadow
	// its binding (declareGlobalLex), and the realms made contexts, whose
	// sandboxes answer first (Contextify). A realm being made counts
	// nothing: no code has met its global object.
	// Native code reads a global's binding at its position while the count
	// is what it was compiled with (abi.Context's GlobalEpoch).
	globalEpoch uint64
	// weakEdges is the transitions a sweep made weak (sweepShapes): the
	// shape each leads to, by the shape it leaves and its edge, until a
	// child of that shape by that edge is asked for again (weakChild).
	weakEdges map[shapeEdgeKey]weak.Pointer[shape]
	// rootsAt is the roots the tree was told of (noteRoot), for its sweeps
	// to walk from, held weakly; rootsRoom is how many it holds before the
	// collected among them are dropped.
	rootsAt   []weak.Pointer[shape]
	rootsRoom int
	// sweeps is how many sweeps the tree has had, and sweepAt the count
	// the next is due at (shapeRoom).
	sweeps, sweepAt int
	// sweepEvery is, for a test of what sweeps change, how many shapes
	// the tree makes between two sweeps, each made without waiting for a
	// collection (shapeRoom), or 0.
	sweepEvery int
	// held is, for a test of a tree with no room, how many shapes a sweep
	// counts beside those it finds.
	held int
	// extending is, while child sweeps the tree, the shape it extends,
	// which the sweep keeps.
	extending *shape
	// stats is what the tree has had to refuse and how full it has been,
	// which a host reads (ShapeStats): apart from the tree, so that a test
	// may hold it to no object given a layout of its own by a full tree
	// without holding the runtime.
	stats *ShapeStats
	// walks counts ApartHeap's walks of the runtime's heap, each of which
	// marks what it has visited by its number (memoryMeter's epoch).
	walks uint16
	// rt is the owning Runtime for RecordShape registration.
	rt *Runtime
	// pendingShapes holds root shapes created on inline hot paths (siteRoot,
	// ctorRoot) awaiting registration into Runtime.heap's RecordShape table.
	pendingShapes []pendingRoot
}

const (
	// maxShapeDepth is the most properties a shared layout has, V8's most
	// descriptors in a map (kMaxNumberOfDescriptors); a larger object's is
	// unique. At 64, an object built alike by a constructor of more -- the
	// 215 of Octane's Gameboy emulator -- had a shape of its own each time,
	// and every cache met a new shape with each.
	maxShapeDepth = 1020
	// maxShapeFanout is the most transitions out of a layout that live: past
	// it an object's next layout is its own (shape.transitions). Objects of
	// many kinds start from one root, JSON.parse's and new Object()'s from
	// the same one, so that its first keys are the kinds of object a program
	// has met, and a layout of one key -- {constructor}, a function's
	// prototype given its methods; {__esModule}, a module's exports given
	// its names -- is the start of as many. A limit of 64 past a root had
	// given 252 such objects of a Web Tooling bundle layouts of their own as
	// it loaded, and a root's limit of 64 had made no shared layout for a
	// program's 65th kind of object.
	maxShapeFanout = 1536
	// maxShapes is the most shapes a tree holds: a guard against a
	// runaway, some 450 MB of layouts, which no program whose live layouts
	// fit comes near. The tree is no bound on what a program's layouts
	// are: those no object, cache or code holds are the collector's once a
	// sweep has made the transitions to them weak (sweepShapes), and a
	// sweep is due as the tree grows. Where a
	// program's own keys call for it, one object, or the next objects of
	// one layout, have a layout of their own: too many properties
	// (maxShapeDepth), too many transitions out of a layout
	// (maxShapeFanout), a table of keys a keyed store makes
	// (fastPropertiesSoftLimit), as in V8. At 1<<16 the cap had been a
	// bound every object in the runtime met: a program whose caches and
	// code held most of it -- Web Tooling's tools, one after another in a
	// runtime, kept 54,000 to 62,000 shapes alive -- filled it again
	// between two collections, and each object made until the next had a
	// layout of its own, which no cache kept (ShapeStats' Full).
	maxShapes = 1 << 22
	// firstSweep is the count a tree's first sweep is due at
	// (sweepShapes); the next is due once as many shapes as the last walked
	// have been made since, or at firstSweep if that is more, as a
	// collector paces its cycles by what the last marked: a sweep walks the
	// shapes it keeps and those it drops, so that its cost over the shapes
	// made since is constant. It needs a collection to have run since the
	// last (shapeRoom); until one has, the tree grows on.
	firstSweep = 49152
	// fastPropertiesSoftLimit is how many properties a keyed store adds
	// to an object beyond its layout's room before the object is a
	// dictionary, V8's fast_properties_soft_limit (Map's
	// TooManyFastProperties, for keyed stores only): an object used as a
	// table of keys of the program's own would otherwise grow a chain of
	// shared layouts for each set of keys, and fill the tree.
	fastPropertiesSoftLimit = 12
)

// noShape is what an empty cache entry holds: no object has it.
var noShape = &shape{}

// dictShape is what a cache remembers for dictionary objects: ordinary
// objects whose layout is their own -- a key deleted, a keyed store past
// the soft limit, a tree full -- or holds no tree, a null prototype's.
// It is V8's normalized map, which such objects share
// (NormalizedMapCache), so that a read meeting many of them stays
// monomorphic: no object has it, so no inline test of a shape takes it,
// and an entry of it answers by a lookup in the object's own table
// (dictRead), as V8's handler for a dictionary-mode receiver does. Each
// had been remembered by its own layout, a site meeting many of them
// polymorphic, then megamorphic, and the layout's identity was replaced
// at each change of a table a cache had remembered.
var dictShape = &shape{}

// dictObject reports whether o is a dictionary object (dictShape). The
// global object is not, whose globals built when first read are not in
// its table until then.
func (r *Runtime) dictObject(o Object) bool {
	h := r.head(o)
	return r.dictHead(o, h, r.headShape(h))
}

// dictHead is dictObject of o, whose header is h and whose layout is s.
func (r *Runtime) dictHead(o Object, h *heap.ObjectHeader, s *shape) bool {
	return s != nil && (s.unique || s.loose) && headClass(h) == ClassObject && o != r.global
}

func (r *Runtime) dictRead(c *propCache, o Object, key Atom) (Value, bool) {
	h := r.head(o)
	s := r.headShape(h)
	if !r.dictHead(o, h, s) && headFlags(h)&objPolyProto == 0 {
		return Undefined, false
	}
	i := s.find(int(r.refs.PropsLen(h)), key)
	if c.p1 == 0 {
		if i < 0 || s.keys[i].flags&(propAccessor|propPrivate|propDeleted|propUninit) != 0 {
			return Undefined, false
		}
		return r.headVal(h, i), true
	}
	if i >= 0 || r.headProto(h, s) != c.p1 {
		return Undefined, false
	}
	uh := r.head(c.p1)
	us := r.headShape(uh)
	if us != c.s1 {
		return Undefined, false
	}
	if c.p2 != 0 {
		if r.headProto(uh, us) != c.p2 {
			return Undefined, false
		}
		if uh = r.head(c.p2); r.headShape(uh) != c.s2 {
			return Undefined, false
		}
	}
	v := r.headVal(uh, c.idx)
	if headFlags(h)&objPolyProto != 0 {
		r.polyReread(c, o)
		r.jitCacheLearned()
	}
	return v, true
}

// dictSite reports whether a read of a dictionary object of the layout os is
// to be remembered at c as one of any such object (dictShape).
func (r *Runtime) dictSite(c *propCache, os *shape) bool {
	if c.shape == nil {
		return false
	}
	if os.loose || c.shape == dictShape {
		return true
	}
	s := c.shape
	return c.fills > 0 && s != noShape && s != os && (s.unique || s.loose)
}

func (r *Runtime) fillDictCache(c *propCache, o Object, key Atom, fills uint8) {
	const odd = propAccessor | propPrivate | propDeleted | propUninit
	h := r.head(o)
	s := r.headShape(h)
	if i := s.find(int(r.refs.PropsLen(h)), key); i >= 0 {
		if s.keys[i].flags&odd == 0 {
			r.fillCache(c, propCache{shape: dictShape, idx: -1, fills: fills}, false)
		}
		return
	}
	var up [2]Object
	for depth := range up {
		p := r.headProto(h, s)
		if p == 0 {
			return
		}
		s, h = r.ensureProtoShape(p), r.head(p)
		if s == nil || !shapeClass(headClass(h)) || r.objSynthesizes(p, key) {
			return
		}
		up[depth] = p
		if j := s.find(int(r.refs.PropsLen(h)), key); j >= 0 {
			if s.keys[j].flags&odd != 0 {
				return
			}
			n := propCache{shape: dictShape, idx: j, fills: fills, p1: up[0], s1: r.rememberObj(up[0])}
			if depth == 1 {
				n.p2, n.s2 = up[1], r.rememberObj(up[1])
			}
			r.fillCache(c, n, false)
			return
		}
	}
}

// shapeClass reports whether objects of a class may have a shape: whether a
// cache that has found a property on one can find it on another of the same
// layout without asking the class. The others answer some keys themselves or
// intercept every access. An array and a function synthesize a few keys, which
// synthesized names, and are shaped for the rest.
//
// The classes kept out are the ones whose objects answer keys of their own: a
// String wrapper its length and characters, a typed array its elements and
// numeric strings, a module namespace its exports, which it can be asked to
// evaluate, and a proxy all of them. An arguments object is kept out as well.
// Every other class -- a WeakMap, a generator, an iterator, an ArrayBuffer --
// has nothing for a key but its table, and a method read on one is as worth
// remembering as on a Map.
func shapeClass(c Class) bool {
	switch c {
	case ClassStringWrapper, ClassTypedArray, ClassModuleNamespace, ClassProxy, ClassArguments:
		return false
	}
	return true
}

// root is the empty layout of a class whose objects have no prototype, as
// a cache meets one (ensureShape).
func (t *shapeTree) root(c Class) *shape {
	s := t.roots[c]
	if s == nil {
		s = &shape{tree: t, num: t.nextNum(), generic: true, rootClass: c}
		t.registerNewShape(s)
		t.roots[c] = s
		t.count++
	}
	return s
}

// proto is o's prototype, its layout's: nil for an object with neither
// properties nor a prototype, which has no layout. The first object made on
// a prototype keeps it as its table's first value (objPolyProto), its
// layout's being nil.
func (r *Runtime) objProto(o Object) Object {
	if o == 0 {
		return 0
	}
	h := r.head(o)
	return r.headProto(h, r.headShape(h))
}

func (r *Runtime) rootFor(c Class, p Object) *shape {
	if p != 0 {
		if ps := r.objShape(p); ps != nil && ps.unique {
			if s := ps.protoRoot(); s != nil && s.rootClass == c && (s.tree != nil || !shapeClass(c)) {
				return s
			}
		}
	}
	return r.rootIn(nil, c, p)
}

func (r *Runtime) rootIn(tree *shapeTree, c Class, p Object) *shape {
	if p == 0 {
		return nil
	}
	if r.objFlags(p)&objProtoMet == 0 && c == ClassObject {
		return r.firstRoot(c, p)
	}
	ps := r.ownLayout(p)
	t := ps.tree
	for q := r.objProto(p); t == nil && !ps.loose && q != 0; q = r.objProto(q) {
		t = r.cacheTree(q)
	}
	if t == nil && !ps.loose {
		t = tree
	}
	at := -1
	for i := 0; ; i++ {
		s := rootAt[struct{}](ps, i)
		if s == nil {
			break
		}
		if s.rootClass == c {
			if s.tree == nil && t != nil && shapeClass(c) && !t.building {
				at = i
				break
			}
			return s
		}
	}
	var s *shape
	switch {
	case t != nil && t.building && (c != ClassFunction || p == r.proto.object):
		// So is Function.prototype's: kept on Object.prototype it would be the
		// first of its roots, where the making of each plain object looks
		// for its own (protoRoot).
		return newUniqueShape(t, p, nil, nil)
	case t != nil && t.building:
		// The built-in functions' own, which most of a realm's hundreds of
		// them keep: one that is given a property leaves it (reserveProps,
		// shapeAdded).
		chargeShape[struct{}](t, p)
		s = &shape{tree: t, num: t.nextNum(), proto: p, generic: true, rootClass: c}
		t.registerNewShape(s)
	case t != nil && shapeClass(c) && (r.realmLayout(t, c, p) || takeShape[struct{}](t, p)):
		s = &shape{tree: t, num: t.nextNum(), proto: p, generic: true, rootClass: c}
		t.registerNewShape(s)
	case t != nil && shapeClass(c):
		return newUniqueShape(t, p, nil, nil)
	default:
		s = &shape{proto: p, loose: true, generic: true, rootClass: c}
	}
	setRoot[struct{}](ps, at, s)
	r.keyTold(ps)
	return s
}

// realmLayout counts the layout that the realm's arrays start from as a shape of t,
// and reports whether c and p ask for it: sites and pools of empty arrays keep it, so
// that there is one whatever the tree holds. initRealm asks for it, once a realm, and
// Array.prototype's own layout holds it (setRoot): no sweep and no collection drops it
// while the realm lives, and it goes out of the count with the realm.
//
// It is counted past maxShapes too, as the layout of the realm's built-in functions
// is. What bounds the realms is the memory they take, some 200 KB each, long before
// there are as many as shapes. Past the bound a request for a layout costs what it
// does at the bound (takeShape): a sweep where a collection has run since the last.
func (r *Runtime) realmLayout(t *shapeTree, c Class, p Object) bool {
	if c != ClassArray || p != r.proto.array {
		return false
	}
	chargeShape[struct{}](t, p)
	return true
}

func (r *Runtime) ownLayout(o Object) *shape {
	if r.objFlags(o)&objPolyProto != 0 {
		r.depoly(o)
	}
	s := r.objShape(o)
	switch {
	case s == nil:
		s = newLooseShape(0, nil)
		r.objSetShape(o, s)
	case !s.unique:
		r.layoutChanged(o)
		s = r.objShape(o)
	}
	if p := s.proto; p != 0 && (r.objFlags(p)&objPolyProto != 0 || (r.objShape(p) != nil && !r.objShape(p).unique)) {
		r.optimizeAsPrototype(p)
	}
	return s
}

//go:noinline
func (r *Runtime) optimizeAsPrototype(o Object) {
	for q := o; q != 0; q = r.objProto(q) {
		if r.objFlags(q)&objPolyProto != 0 {
			r.depoly(q)
			continue
		}
		if s := r.objShape(q); s != nil && !s.unique {
			r.layoutChanged(q)
		}
	}
}

func (r *Runtime) objSetProto(o Object, p Object) {
	h := r.head(o)
	if headFlags(h)&objElemsWatched != 0 && r.objProto(o) != p {
		r.elemsBroken(o)
	}
	if headClass(h) == ClassTypedArray {
		r.protoMoved(o)
	}
	s, n := r.headShape(h), r.refs.PropsLen(h)
	switch {
	case (headFlags(h)&objPolyProto != 0 || n == 0) && r.polySetProto(o, p):
	case s == nil && p == 0 || s != nil && s.proto == p:
	case n == 0 && (s == nil || !s.unique):
		if headFlags(h)&objInlineProps == 0 && r.objValc(o) != 0 {
			oh := r.heap.ObjectHeader(heap.Ref(o))
			oh.Vals = heap.RefNull
			oh.Valn = 0
		}
		r.objSetShape(o, r.rootFor(headClass(h), p))
	case !s.unique && r.protoTransition(o, s, p):
	default:
		pristine := s.pristine
		r.layoutChanged(o)
		ns := r.objShape(o)
		ns.proto, ns.pristine = p, pristine
		if ns.recordID != 0 {
			r.heap.TouchRecord(heap.RecordShape, ns.recordID)
		}
		if p != 0 && (r.objFlags(p)&objPolyProto != 0 || (r.objShape(p) != nil && !r.objShape(p).unique)) {
			r.optimizeAsPrototype(p)
		}
	}
}

func (r *Runtime) orRoot(s *shape, c Class, p Object) *shape {
	if s != nil {
		return s
	}
	return r.rootFor(c, p)
}

// siteRoot is the empty shape the objects an object literal makes start from,
// kept in the literal's cache. Objects made at different sites mostly have
// different properties, and a root of their own saves each of them a search
// among the others' transitions out of their class's root. What a literal
// whose keys are known, and {}, start from is had before it asks, its cache
// then holding the realm's root for them (literalkeys.go). It is nil while the
// realm is being made, for a prototype other than the one the literal's
// objects have had, proto (orRoot), and while the tree is full, which the
// site asks again at its next run. A root is counted only until the code
// stops running (settleSites).
func (t *shapeTree) siteRoot(c *propCache, proto Object) *shape {
	if s := c.shape; s != noShape {
		if s != nil && s.proto != proto {
			return nil
		}
		return s
	}
	if t.count >= maxShapes {
		// None for now, and the cache stays as it was, so that the site
		// asks again as it next runs, once a sweep has made room
		// (shapeRoom, which the next shape made asks): kept, the none had
		// had its objects grow from their class's root for as long as its
		// code lived.
		return nil
	}
	var s *shape
	if !t.building {
		s = &shape{tree: t, num: t.nextNum(), proto: proto}
		t.pendingShapes = append(t.pendingShapes, pendingRoot{s, c})
		t.count++
	}
	c.shape = s
	return s
}

// ctorRoot is siteRoot for a constructor, whose objects start from a shape
// other than their class's: functions made from the same code are often
// different classes -- a library's class maker returns one -- whose objects
// have different properties. A constructor given a new prototype object, or
// constructing for a new.target of another prototype, gets a new root, which
// learns its objects' room anew: the first given a property is kept on the
// prototype's own layout, and the objects of any other then grow from that
// one (keptCtorRoot), so that a constructor alternating between prototypes
// adds no shape to the tree after the first of each.
func (t *shapeTree) ctorRoot(o Object, fd *funcData, proto Object) *shape {
	if fd.shared {
		fd = t.rt.objFn(o) // its own since, perhaps
	}
	if s := fd.ctorShape(); s != nil && s.proto == proto {
		return s
	}
	if t.building || t.count >= maxShapes || t.rt.objFlags(proto)&objProtoMet == 0 && fd.closure != nil && fd.closure.freshProtos {
		// None, and the object is made of its class's root, or, on a
		// prototype no object has had, of a class a factory makes, with the
		// prototype in its table (newOrdinary). A full tree has room again
		// once the next shape made has swept it (shapeRoom).
		return nil
	}
	// Its number is had before the function is given it: given one later, the
	// function would name it with nothing written to it, of which no barrier
	// tells. The object to be made of it asks for the number next.
	s := &shape{tree: t, num: t.nextNum(), proto: proto, rootClass: ctorRootClass}
	t.registerNewShape(s)
	t.rt.ownFn(o).setCtorShape(s)
	t.rt.heap.ObjectBarrier(heap.Ref(o))
	return s
}

// targetRoot is where an object the constructor of fd makes for another
// new.target, whose prototype is proto, starts, and the root the constructor
// learns its objects' room on: the root proto's own layout keeps
// (keptCtorRoot), of whatever constructor, and the constructor's own, which
// a constructor called for several new.targets by turns so keeps, its room
// settled once. Where proto keeps none of this tree, or the constructor has
// none yet, both are the constructor's root for proto (ctorRoot).
func (t *shapeTree) targetRoot(o Object, fd *funcData, proto Object) (root, own *shape) {
	if fd.shared {
		fd = t.rt.objFn(o)
	}
	if own = fd.ctorShape(); own != nil && own.proto != proto {
		if ps := t.rt.objShape(proto); ps != nil && ps.unique {
			if k := ps.protoRoot(); k != nil && k.rootClass == ctorRootClass && k.tree == t && k.proto == proto {
				return k, own
			}
		}
	}
	own = t.ctorRoot(o, fd, proto)
	return own, own
}

// targetRoom is the room of an object the constructor of fd makes at root,
// own the constructor's own root (targetRoot): what the constructor's objects
// came to need, or, where more, what root's did, which an object of the same
// prototype is likely given after its constructor too.
func targetRoom(root, own *shape, fd *funcData) int {
	n := own.roomFor(fd)
	if root != own {
		n = max(n, int(root.slack))
	}
	return n
}

// maxSlack is the most room an object of a site that is learned nothing of
// is made with in newShapedLiteral's allocations; room for more is made by
// newWideLiteral.
const maxSlack = 8

// maxRoom is the most room a layout's objects are made with, V8's most
// in-object properties (JSObject::kMaxInObjectProperties).
const maxRoom = 252

// slackTracking is how many of a constructor's objects are built before
// its objects' room is what they used, V8's kSlackTrackingCounterStart.
const slackTracking = 7

// ancestorAt is the shape, of those s grew from or s itself, of n
// properties. s is a shape JSON.parse made, all of whose ancestors are
// shapes of fewer keys; a literal's layout of many keys (literalLayout) has
// none.
func (s *shape) ancestorAt(n int32) *shape {
	for s.n > n {
		s = s.parent
	}
	return s
}

// root is the shape the layout grew from.
func (s *shape) root() *shape {
	for s.parent != nil {
		s = s.parent
	}
	return s
}

// noteGrowth records, on the root of a shared layout, that an object of it
// came to need n properties' room.
func (s *shape) noteGrowth(n int) {
	if s != nil && !s.unique && !s.loose {
		s.root().growRoom(n)
	}
}

// growRoom gives the objects made of root from now on room for n
// properties, which one of its objects came to need, up to roomLimit.
func (root *shape) growRoom(n int) {
	if n = min(n, root.roomLimit()); n > int(root.slack) {
		root.slack = uint8(n)
		if root.poolRoom != 0 {
			root.poolRoom = max(root.poolRoom, uint8(n+1))
			if n > maxBlockRoom {
				root.poolRoom = 0
			}
		}
	}
}

// roomLimit is the most room the objects made of root may come to be made
// with: maxRoom, and less or none for some roots.
//
//   - The realm's root for {} keeps the room it was made with
//     (emptyLiteralRoom).
//   - A class's root for a prototype sizes only the objects Object.create
//     makes (newCreated), which no site tells apart: up to maxSlack. That
//     of another class than Object sizes none.
//   - A constructor's room, once settled (noteBuilt), grows to spareRoom
//     past what its first objects used, or to maxSlack: room for what most
//     are given later, by other code than built them, which each had
//     outgrown in turn, its values allocated a second time; and not for all
//     that one of them, a table of names say, came to, which every later
//     one was then made with -- Octane's Typescript, 55,000 objects of nine
//     properties each with room for 78, 60 MB of it never filled. V8's
//     instance size does not grow once its slack tracking has ended; what
//     an object is given past it is stored out of the object, as here.
func (root *shape) roomLimit() int {
	switch {
	case root.rootClass == emptyRootClass, root.generic && root.rootClass != ClassObject:
		return 0
	case root.generic:
		return maxSlack
	case root.tracked():
		return min(max(int(root.used)+spareRoom, maxSlack), maxRoom)
	}
	return maxRoom
}

// roomFor is the room an object of constructor root is made with, by the
// constructor of fd: what its first objects came to need, once they are
// built (noteBuilt), and until then what fd's body and those of the classes
// it extends name, and spareRoom (firstRoom), as V8 sizes a constructor's
// objects by the expected properties and some to spare until slack tracking
// has measured them.
func (root *shape) roomFor(fd *funcData) int {
	if root != nil && root.tracked() {
		return int(root.slack)
	}
	return firstRoom[struct{}](root, fd)
}

// spareRoom is the room to spare that a constructor's first slackTracking
// objects are made with past what is expected of them, as many as V8 adds
// (JSFunction::CalculateExpectedNofProperties): no count says what a method
// the constructor calls, a field's initializer or the code that made the
// object gives it. An object that outgrows its room has its values in a table
// of its own, and its layout is apart for good (shapeapart.go), so that the
// first ones must not. V8 then takes the room no object used back from the
// first ones too; an allocation here keeps it. It is also the most a settled
// room grows (growRoom), which V8's does not.
const spareRoom = 8

// firstRoom is roomFor before root's first objects are built, or without a
// root, which has nothing to settle: what fd's body and those of the classes
// it extends name. Without a root there is nothing to spare: each object of a
// class made anew each time would have it.
//
//go:noinline
func firstRoom[_ any](root *shape, fd *funcData) int {
	n := int(fd.closure.fn.ThisProps)
	if r := fd.closure.recordRT; fd.ctorKind == ctorDerived && r != nil {
		// Its object is made before super() runs the parent's body, for
		// both to fill.
		for c := fd.superCtor(); c != 0 && n < maxRoom; {
			if c = r.objProto(c); c == 0 {
				break
			}
			p := r.objFn(c)
			if p == nil || p.closure == nil {
				break
			}
			n += int(p.closure.fn.ThisProps)
			if p.ctorKind != ctorDerived {
				break
			}
		}
	}
	if root == nil {
		return min(n, maxRoom)
	}
	return min(max(n, int(root.slack))+spareRoom, maxRoom)
}

// noteBuilt records, on a constructor's root, that one of its objects was
// built with n properties, by the constructor of fd. After slackTracking of
// them its objects' room is settled: the most any had, or has come to since,
// by the deepest layout grown from the root (V8's
// Map::ComputeMinObjectSlack), up to the room the first were made with. A
// body counting more than it assigns -- a property in each branch of a
// switch -- would otherwise have given every object the room for all.
func (root *shape) noteBuilt(fd *funcData, n int) {
	if root == nil || root.tracked() {
		return
	}
	noteFirst[struct{}](root, fd, n)
}

// noteFirst is noteBuilt before the room is settled. A derived class's
// construction calls it with none as it makes its object, whose
// constructors have yet to run.
//
//go:noinline
func noteFirst[_ any](root *shape, fd *funcData, n int) {
	root.used = uint8(max(int(root.used), min(n, maxRoom)))
	if int(root.built)+1 >= slackTracking {
		root.slack = uint8(max(int(root.used), min(root.deepest(), firstRoom[struct{}](root, fd))))
	}
	root.built++
}

// deepest is the most properties of the layouts s's objects, s a
// constructor's root, came to: those grown from s, or, where another root is
// its prototype's kept one (keptCtorRoot), from the kept one's child that s's
// first transition is (ctorChild) -- not all grown from the kept one, which
// other constructors of the prototype's objects come to: a class made as
// TypeScript's __extends makes one has for its prototype an object
// constructed on its parent's, whose methods, ten or twenty, had counted as
// what the parent's instances need. Of those a sweep has made weak it finds
// the ones along the first transitions (firstTransition) alone: an object
// of another that outgrows the room notes it (outgrowProps).
func (s *shape) deepest() int {
	n := 0
	for ; s != nil; s = s.firstTransition() {
		n = max(n, int(s.n))
		for _, c := range s.more {
			n = max(n, c.deepest())
		}
	}
	return n
}

// tracked says, on a constructor's root, that slackTracking of its objects
// have been built: its objects' room is what they used (noteBuilt).
func (root *shape) tracked() bool {
	return root.built >= slackTracking
}

// written is called before v is written at position i of o's table, in
// place, other than through a cache's entry: the object, if pristine, is no
// longer, and a global object's binding, if constant and v another value than
// it has, varies from now on (globalCells).
func (r *Runtime) written(o Object, i int32, v Value) {
	if s := r.objShape(o); s != nil && s.unique && s.side != nil {
		r.writtenSlow(o, i, v)
	}
}

//go:noinline
func (r *Runtime) writtenSlow(o Object, i int32, v Value) {
	s := r.objShape(o)
	s.pristine = false
	if s.side != nil && s.side.globals != nil {
		r.globalWritten(o, i, v)
	}
}

func (r *Runtime) redefined(o Object, i int32) {
	if s := r.objShape(o); s != nil && s.unique && s.side != nil {
		r.redefinedSlow(o, i)
	}
}

//go:noinline
func (r *Runtime) redefinedSlow(o Object, i int32) {
	s := r.objShape(o)
	s.pristine = false
	if s.side != nil && s.side.globals != nil {
		r.globalRedefined(o, i)
	}
}

func remember(s *shape) *shape {
	if verifyShapes && s != nil && s.loose && s.unique {
		panic("vm: a layout that changes in place is kept")
	}
	if s != nil && s.marks&(shapeSeen|shapeDropped) != shapeSeen {
		rememberSlow[struct{}](s)
	}
	return s
}

func (r *Runtime) rememberObj(o Object) *shape {
	s := r.objShape(o)
	if s != nil && s.marks&shapeDropped != 0 {
		r.undropSlow(o)
		s = r.objShape(o)
	}
	return remember(s)
}

func (r *Runtime) undrop(o Object) {
	if s := r.objShape(o); s != nil && s.marks&shapeDropped != 0 {
		r.undropSlow(o)
	}
}

// sharedLayout is s where objects share it, and nil where it is one object's own.
// Whatever keeps a layout to give it to objects made later asks here first, and with
// none asks for a layout as each object is made (internal/cmd/rootcheck's rule of
// layouts kept, heap.OwnLayout).
func sharedLayout(s *shape) *shape {
	if s == nil || s.unique {
		return nil
	}
	return s
}

// markProgram is s, marked as a program's layout -- a literal's, a
// class field's, the realm's for the objects it makes -- which no sweep
// drops (sweepShapes).
func markProgram(s *shape) *shape {
	if s != nil && s.marks&shapeProgram == 0 {
		markProgramSlow[struct{}](s)
	}
	return s
}

// shapeMarks is what is known of a shape's use, a bit each.
type shapeMarks uint8

const (
	// shapeSeen says a cache has remembered the shape: a unique shape that
	// is seen is replaced, rather than changed, when its object's layout
	// changes. Each place that keeps a shape sets it, by remember.
	shapeSeen shapeMarks = 1 << iota
	// shapeJSONMet says, on a shared shape with no jsonLayout, that
	// JSON.stringify has met an object of it (jsonLayoutOf): the next
	// object of it it meets has one made.
	shapeJSONMet
	// shapeKeysRead says, on a shared shape, that its keys have been read
	// for an index (mayHaveIndex), and shapeIndexKey that one of them
	// is one. A shared shape's keys are its own for good: a change to a
	// layout's keys is another layout.
	shapeKeysRead
	shapeIndexKey
	// shapeTaken says a second object took the shape's transition
	// (child), shapeProgram that the shape is a program's or the realm's
	// layout (markProgram): with shapeSeen, what a sweep keeps
	// (sweepShapes). shapeDropped says a sweep dropped the transition to
	// the shape: its objects move to the layout the tree holds for their
	// keys before anything keeps it (undrop).
	shapeTaken
	shapeProgram
	shapeDropped
	// shapeLent says a sweep made the shape's first transition weak, or
	// dropped it: the shape it leads to may live and hold the room past
	// the shape's keys in their array, so that no transition after it
	// extends them in place (extendKeys). The transition's edge stays the
	// shape's (nextEdge), with no next, so that the first transition out
	// of it is the one its objects first took, held or weak
	// (firstTransition). Or it says a collection found the first dead,
	// whose index an object that left its layout may read still
	// (dropDeadTransitions).
	shapeLent
)

// seen reports whether a cache has remembered s (shapeSeen).
func (s *shape) seen() bool { return s.marks&shapeSeen != 0 }

// newUniqueShape makes a shape of its own for an object of the given keys, in
// an array made for it, keeping its index.
func newUniqueShape(t *shapeTree, proto Object, keys []propKey, index *propIndex) *shape {
	u := newUniqueShapeOn(t, proto, keys, index)
	if len(keys) != 0 {
		u.keysMade()
	}
	return u
}

// keysMade counts the array of s's keys, just made (layoutTables): once, however
// many layouts have it one after another.
func (s *shape) keysMade() {
	if s.tree != nil && s.tree.rt != nil {
		s.tree.rt.layoutGrew(uint64(cap(s.keys)) * uint64(unsafe.Sizeof(propKey{})))
	}
}

// newUniqueShapeOn is newUniqueShape for keys in the array of the layout that
// the object leaves, its own too.
func newUniqueShapeOn(t *shapeTree, proto Object, keys []propKey, index *propIndex) *shape {
	u := &shape{tree: t, proto: proto, unique: true, n: int32(len(keys)), keys: keys, index: index}
	if t != nil {
		u.num = t.nextNum()
		t.registerNewShape(u)
	}
	return u
}

// newLooseShape makes a loose shape of its own for an object of the given
// keys.
func newLooseShape(proto Object, keys []propKey) *shape {
	return &shape{proto: proto, unique: true, loose: true, n: int32(len(keys)), keys: keys}
}

// extendKeys is s's keys with k after them, for a child of s: in s's array
// if it is s's first (next), or in a copy -- as it is for a shape whose
// first transition a sweep made weak, whose shape may hold the room past
// s's keys still (shapeLent).
func (s *shape) extendKeys(k propKey) []propKey {
	keys := s.keys[:s.n:s.n]
	if s.next == nil && s.marks&shapeLent == 0 && !s.unique {
		keys = s.keys[:s.n]
	}
	return append(keys, k)
}

// cacheShape is the object's shape as a cache may remember it: nil for
// none, or a loose one.
func (r *Runtime) cacheShape(o Object) *shape {
	if s := r.objShape(o); s != nil && !s.loose {
		return s
	}
	return nil
}

func (r *Runtime) cacheTree(o Object) *shapeTree {
	if s := r.cacheShape(o); s != nil {
		return s.tree
	}
	return nil
}

// child is the shape one property added makes, or nil where the tree will not
// hold it.
func (s *shape) child(e shapeEdge) *shape {
	if s.next != nil {
		if s.nextEdge() == e {
			s.next.marks |= shapeTaken
			return s.next
		}
		if e == recordEdge {
			if c := s.recordChild(); c != nil {
				c.marks |= shapeTaken
				return c
			}
		} else if c := s.more[e.word()]; c != nil {
			c.marks |= shapeTaken
			return c
		}
	}
	if s.marks&shapeDropped != 0 {
		// An object of a layout a sweep dropped: the key takes it on from
		// the layout the tree holds for its keys.
		if c := canonicalShape[struct{}](s); c != s {
			return c.child(e)
		}
	}
	if s.parent == nil && s.rootClass == ctorRootClass {
		if c, ok := ctorChild[struct{}](s, e); ok {
			return c
		}
	}
	t := s.tree
	if s.weakOut != 0 && len(t.weakEdges) != 0 {
		if c := weakChild[struct{}](s, e); c != nil {
			c.marks |= shapeTaken
			return c
		}
	}
	if s.n >= maxShapeDepth {
		t.stats.Depth++
		return nil
	}
	if t.count >= t.sweepAt {
		// A sweep keeps s, which an object is being given a key past
		// (shapeTree.extending): no cache may keep it yet.
		t.extending = s
		room := shapeRoom[struct{}](t)
		t.extending = nil
		if !room {
			return nil
		}
	}
	if int(s.keptOut) >= maxShapeFanout {
		t.stats.Fanout++
		return nil
	}
	if s.next == nil && s.parent == nil && !s.unique {
		// A root's first transition, or its first since a sweep: the
		// sweeps walk from it.
		noteRoot[struct{}](t, s)
	}
	// A constructor's root may have a first transition that is no child of
	// its own (ctorChild), but has no keys to extend. One whose first
	// transition a sweep made weak may have lent its keys' room.
	inPlace := s.next == nil && s.marks&shapeLent == 0
	c := &shape{tree: t, num: t.nextNum(), parent: s, proto: s.proto, key: e.key, flags: e.flags, n: s.n + 1, keys: s.extendKeys(propKey(e))}
	t.registerNewShape(c)
	if inPlace && s.index != nil {
		// Its keys extend s's in place, and its index s's, as V8's maps
		// along a transition chain share one descriptor array, each the
		// prefix of its own count: the index then names keys past a
		// shape's own, which every lookup checks against the table.
		// Built anew for each shape, a 215-property layout's indexes had
		// cost the square of its length.
		c.index = s.index
		c.index.add(e.key, s.n)
	}
	chargeShape[struct{}](t, s.proto)
	s.addTransition(c, e)
	return c
}

// addTransition holds c as the transition out of s by e: s's first (next),
// unless s has one, held or weak (firstTransition), which is held again as
// its first, c then among the others (more). So s's first transition is the
// one its objects first took whatever the sweeps, which outgrowProps follows.
func (s *shape) addTransition(c *shape, e shapeEdge) {
	if s.next == nil && s.marks&shapeLent != 0 && s.nextEdge() != e {
		if f := weakChild[struct{}](s, s.nextEdge()); f != nil {
			// weakChild held it again as s's first.
			s.addMore(c, e)
			return
		}
	}
	if s.next == nil {
		s.setNext(c, e)
	} else {
		s.addMore(c, e)
	}
}

// firstTransition is the shape of s's first transition, held or weak, or
// nil, without holding a weak one again.
func (s *shape) firstTransition() *shape {
	if s.next != nil || s.marks&shapeLent == 0 {
		return s.next
	}
	t := s.tree
	if t == nil || len(t.weakEdges) == 0 {
		return nil
	}
	if w, ok := t.weakEdges[shapeEdgeKey{uintptr(unsafe.Pointer(s)), s.nextEdge().word()}]; ok {
		if c := w.Value(); c != nil && !c.recordDead {
			return c
		}
	}
	return nil
}

// reconfigured is the shared layout s would be with the property at
// position i given flags, or nil where the tree will not hold it: the one
// reached from s's ancestor before that key by the key with its new
// flags, then by s's keys after it, as V8's MapUpdater replays a map's
// transitions past the descriptor it reconfigures. The positions are
// s's, so an object's values stay where they are; objects that make the
// same change -- Object.freeze of a class's instances, a defineProperty
// in a constructor -- share the layout it makes, where each had been
// given one of its own, which every cache met anew.
func (s *shape) reconfigured(i int32, flags propFlags) *shape {
	if s.unique || s.loose || s.tree == nil || s.tree.building {
		return nil
	}
	a := s
	for a.n > i {
		if a.parent == nil {
			// A layout that grew from no root, a literal's of many keys
			// (literalLayout): no ancestor to replay from.
			return nil
		}
		a = a.parent
	}
	c := a.child(shapeEdge{key: s.keys[i].key, flags: flags})
	for j := i + 1; c != nil && j < s.n; j++ {
		c = c.child(shapeEdge(s.keys[j]))
	}
	return c
}

// shapeIndex is the lookup index of the object's table, or nil for one small
// enough to scan.
func (r *Runtime) shapeIndex(o Object) *propIndex {
	if s := r.objShape(o); s != nil {
		return s.index
	}
	return nil
}

// shapeAdded brings the layout of o up to the property k, whose value was just
// appended to its table: the last of its values.
//
// The objects a program makes nearly always have a layout of a tree, which
// others share, and take the one it leads to by k. What else there is
// (shapeAddedAlone) is a function of its own, for this one to have a small
// frame.
func (r *Runtime) shapeAdded(o Object, k propKey) {
	h := r.head(o)
	s := r.headShape(h)
	if s == nil || s.unique || s.loose || headFlags(h)&objElemsWatched != 0 || s.tree.building || s.tree.keyed == o {
		if r.shapeAddedAlone(o, k) {
			return
		}
	}
	c := s.child(shapeEdge(k))
	if c == nil {
		r.objSetShape(o, newUniqueShape(s.tree, s.proto, append(s.keys[:s.n:s.n], k), nil))
		if r.objValn(o) > linearScanLimit {
			r.objBuildIndex(o)
		}
		return
	}
	h.Aux32 = r.layoutNumber(c)
	r.layoutTold(o, h)
	if !c.apart && !headHoldsValues(h) {
		r.noteApartSlow(o, apartGrown)
	}
	if c.index == nil && c.n > linearScanLimit {
		r.objBuildIndex(o)
	}
}

// shapeAddedAlone is shapeAdded for an object whose layout is its own or no
// tree's, or whose tree is being made or watches it, and reports whether it
// did all there is to do. Where it did not, o takes the layout its own leads
// to, as any object of a tree's.
//
//go:noinline
func (r *Runtime) shapeAddedAlone(o Object, k propKey) bool {
	h := r.head(o)
	if headFlags(h)&objElemsWatched != 0 && k.key.IsIndex() {
		r.elemsBroken(o)
	}
	s := r.headShape(h)
	n := int(r.refs.PropsLen(h))
	if s == nil {
		r.objSetShape(o, newLooseShape(0, append(make([]propKey, 0, max(n, 2)), k)))
		if n > linearScanLimit {
			r.objBuildIndex(o)
		}
		return true
	}
	if s.loose {
		if !s.unique {
			s = newLooseShape(s.proto, append(s.keys[:s.n:s.n], k))
			r.objSetShape(o, s)
		} else {
			r.keyTold(s)
			s.keys = append(s.keys[:s.n], k)
			s.n = int32(n)
		}
		if s.index != nil && !s.borrowed {
			s.index.add(k.key, int32(n-1))
		} else if s.index != nil || n > linearScanLimit {
			s.loose = false
			r.objBuildIndex(o)
		}
		return true
	}
	if s.unique {
		s.protoChanged()
		if s.seen() && (s.tree == nil || !s.tree.building) {
			ns := newUniqueShapeOn(s.tree, s.proto, s.keys[:s.n], s.index)
			ns.borrowed, ns.parent = s.borrowed, s.protoRoot()
			ns.side, s.side = s.side, nil
			s = ns
			r.objSetShape(o, s)
		}
		r.keyTold(s)
		room := cap(s.keys)
		s.keys = append(s.keys[:s.n], k)
		if cap(s.keys) != room {
			s.keysMade()
		}
		s.n = int32(n)
		if s.index != nil && !s.borrowed {
			s.index.add(k.key, int32(n-1))
		} else if s.index != nil || n > linearScanLimit {
			r.objBuildIndex(o)
		}
		return true
	}
	if s.tree.building {
		r.objSetShape(o, newUniqueShape(s.tree, s.proto, append(s.keys[:s.n:s.n], k), nil))
		return true
	}
	if s.tree.keyed == o && int(s.n) >= fastPropertiesSoftLimit && int(s.n) >= fastPropertiesSoftLimit+int(s.root().slack) {
		s.tree.stats.Dictionary++
		r.objSetShape(o, newUniqueShape(s.tree, s.proto, append(s.keys[:s.n:s.n], k), nil))
		r.objBuildIndex(o)
		return true
	}
	return false
}

func (r *Runtime) objTransition(o Object, key Atom, flags propFlags) *shape {
	if s := r.objShape(o); s != nil && s.next != nil && s.nextEdge() == (shapeEdge{key, flags}) {
		return s.next
	}
	return nil
}

func (r *Runtime) appendTransition(o Object, v Value, next *shape) {
	if sid := next.recordID; sid != 0 {
		if n, ok := r.heap.ObjAppendInlineFast(heap.Ref(o), v.HeapValue(), sid); ok {
			if next.index == nil && int(n) > linearScanLimit {
				r.objBuildIndex(o)
			}
			if verifyShapes {
				r.checkShape(o)
			}
			return
		}
	}
	if r.objValn(o) == r.objValc(o) {
		r.outgrowProps(o)
		if !next.apart {
			r.markApart(next, apartGrown)
		}
	}
	r.objAppendVal(o, v)
	r.objSetShape(o, next)
	if next.index == nil && int(r.objValn(o)) > linearScanLimit {
		r.objBuildIndex(o)
	}
	if verifyShapes {
		r.checkShape(o)
	}
}

func (r *Runtime) layoutChanged(o Object) {
	h := r.head(o)
	s := r.headShape(h)
	if s == nil {
		return
	}
	if headFlags(h)&objGlobalBindings != 0 && s.tree != nil && !s.tree.building {
		s.tree.globalEpoch++
	}
	s.protoChanged()
	if s.loose {
		if !s.unique {
			ns := newLooseShape(s.proto, slices.Clone(s.keys[:s.n]))
			ns.index = s.index
			ns.borrowed = s.index != nil
			r.objSetShape(o, ns)
		}
		return
	}
	n := int(r.refs.PropsLen(h))
	if s.unique && !s.seen() {
		if s.index == nil && n > linearScanLimit {
			r.objBuildIndex(o)
		}
		return
	}
	index := s.index
	var ns *shape
	if s.unique {
		ns = newUniqueShapeOn(s.tree, s.proto, s.keys[:s.n], index)
	} else {
		ns = newUniqueShape(s.tree, s.proto, slices.Clone(s.keys[:s.n]), index)
	}
	ns.borrowed = s.borrowed || !s.unique && index != nil
	if s.unique {
		passSide[struct{}](ns, s)
	}
	r.objSetShape(o, ns)
	if index == nil && n > linearScanLimit {
		r.objBuildIndex(o)
	}
}

// propCache is a property read's memory of where it last found its property:
// the shape of the object it read, and the table position, in that object or
// in a prototype one or two up, that the property was at. An object of that
// shape, whose prototypes are the same objects with the same shapes, has the
// property at that position -- its layout says it has no property of the name
// itself, or has it there -- so the read is a comparison or three and a load.
//
// Only a plain data property is remembered: an accessor's getter is called,
// which a cache would not save much of.
//
// A write's cache is either of a property the object has, at idx, or of one
// it adds: next is then the shape the addition makes, and p1 and p2 are the
// whole prototype chain -- none, one or two objects -- with the shapes that
// said none of them has a setter or a read-only property of the name to
// intercept the write.
//
// A global name's site keeps idx, where in the environment's table the name
// last was, and p1, the environment itself once a fill has found it there
// (see noteGlobalSlot): every closure that shares a site's caches shares its
// environment, and a table position once given to a name holds that name or
// a tombstone for good, so the interpreter reads the slot without asking the
// closure for its scope or comparing the key.
type propCache struct {
	shape  *shape
	next   *shape
	p1, p2 Object
	s1, s2 *shape
	// cell is, for a read found past two prototypes or found nowhere, the
	// validity cell of the chain from p1, o's prototype, up (protoCell);
	// p2 is then the object holding the property, or absentHolder, and s1
	// and s2 are nil. Native code is compiled for no such entry.
	cell *protoCell
	// poly holds the entries the site remembered before for objects of
	// other shapes, up to maxPolyEntries: V8's polymorphic inline cache,
	// of four maps (polyEntry). Made when a site first meets a second
	// shape.
	poly *propPoly
	idx  int32
	// getter marks an entry for an accessor: a read's, whose getter is
	// called, which only cachedGet fills, for OpGetProp; or a write's, whose
	// setter is called, which setPropCached fills.
	getter bool
	// fills counts the times the entry has been filled. A site that keeps
	// meeting new shapes stops trying: filling costs a lookup of its own. A
	// read then uses the realm's shared cache.
	fills uint8
	// instanceProto is an instanceof site's constructor's own prototype
	// data slot plus one, or zero before noteInstanceOfSite proves it.
	// Its shape proves the inherited Symbol.hasInstance is immutable, or,
	// where siteDerived marks the slot, its shape and what the entry says
	// of the chain past the constructor's prototype; the
	// native handler still checks that the function is not bound. These
	// two bytes occupy the entry's padding. A property read's site has no
	// such slot, and siteOwnNames there once it has read the name of a
	// function that answers it itself.
	instanceProto siteSlot
	// ownShape is shape where the entry is of a plain data property the
	// object has itself and keeps -- not a prototype's, not an accessor, not
	// one a write adds -- and noShape otherwise: what own, rhGetProp and
	// rhSetProp compare an object's shape with, so that their test is one
	// comparison rather than four. refill sets it from the entry as a whole,
	// and newPropCaches to noShape: the zero value's nil would match an
	// object with no shape.
	ownShape *shape
	// ownShapeID and shapeID mirror ownShape.recordID and shape.recordID for
	// direct 32-bit comparisons in native handlers without dereferencing *shape.
	ownShapeID uint32
	shapeID    uint32
}

// siteSlot is propCache.instanceProto's: a position in a table plus one, 0
// for none, with siteDerived or without, or siteOwnNames.
type siteSlot uint16

// siteDerived marks the slot of a constructor that inherits
// Symbol.hasInstance from past its own prototype: a derived class. It is the
// type's sign bit, by which the native handlers tell the slots apart, and no
// position with it is siteOwnNames (noteInstanceOfSite).
const siteDerived siteSlot = 1 << 15

// siteOwnNames marks a site that has read the name of a function that
// answers it itself (funcData's propsMaterialized). Such a function's name
// is in the function, whatever its layout, so that the site keeps no entry
// for it: the mark tells the code of every tier to look there, for a
// function, before anything the entries say. It is the site's for good
// (refill keeps it).
//
// It is a mark of the site, of a type of its own, and no kind of entry: an
// entry's getter flag has readers in every tier, and each would have had to
// tell such an entry from a getter's and a data property's. What reads
// getter, or an entry at all, needs to know nothing of the mark: the entries
// of a marked site are as any site's. What does look for functions' own
// names asks for siteOwnNames by its name.
const siteOwnNames siteSlot = 1<<16 - 1

// ownOf is the ownShape of a cache entry n: see propCache.
func ownOf(n *propCache) *shape {
	if n.shape != nil && n.p1 == 0 && n.cell == nil && !n.getter && n.next == nil {
		return n.shape
	}
	return noShape
}

// refill makes c n, what the site now remembers; with the JIT on, what it
// remembered before is kept among the entries it has seen (jitNoteSeen).
func (c *propCache) refill(n propCache, jit bool) {
	poly := notePoly(c.poly, *c, n)
	if jit && c.shape != dictShape && c.cell == nil {
		// Not an entry for dictionary objects, which no code is compiled
		// for.
		poly = jitNoteSeen(poly, *c, n)
	}
	n.ownShape = ownOf(&n)
	if c.instanceProto == siteOwnNames {
		n.instanceProto = siteOwnNames
	}
	if n.ownShape != nil {
		n.ownShapeID = n.ownShape.recordID
	}
	if n.shape != nil {
		n.shapeID = n.shape.recordID
	}
	*c = n
	c.poly = poly
}

// fillCache makes c n (refill), a site's fill, what c learns by it counted
// with the JIT's feedback on (jitFillCache).
func (r *Runtime) fillCache(c *propCache, n propCache, jit bool) {
	if jitBuilt && r.jitOn() {
		r.jitFillCache(c, n, jit)
	} else {
		c.refill(n, jit)
	}
	r.cacheTook(c)
}

// countFill counts a fill of c, a named site's, that made no entry: a
// miss no entry can hold. The one that takes the site past its cases is a
// learning (jitCacheLearned): from it the site is compiled megamorphic
// (jitCacheMegamorphic), and no later fill changes its code's compile.
func (r *Runtime) countFill(c *propCache) {
	c.fills++
	if jitBuilt && c.fills == 2+maxPolyEntries && r.jitOn() {
		r.jitCacheLearned()
	}
}

// countKeyedFill is countFill for a keyed site, compiled from its entries
// until it gives up: the fill that gives it up is the learning.
func (r *Runtime) countKeyedFill(c *propCache) {
	c.fills++
	if jitBuilt && c.fills == maxCacheFills && r.jitOn() {
		r.jitCacheLearned()
	}
}

// propPoly is a site's entries for objects of shapes other than its
// entry's (propCache.poly).
type propPoly struct {
	n uint8
	// seen, with the JIT on, holds the entries the site had before, the
	// last few, of other shapes, which no read or write here uses: the
	// shapes the optimizing tier compiles the site for besides this one,
	// as V8's inline caches keep up to four maps for its optimizing
	// compiler, so that it knows them when it first compiles rather than
	// at the exits of code compiled without them (jitNoteSeen). A build
	// without the JIT has nothing here. It is the poly's, not the
	// propCache's, which every closure has one of for each of its sites:
	// a pointer more there had made the JIT build's entry 88 bytes, the
	// other's 80, and pureCallAt's index of its sites, cl.ic[k], a
	// multiplication, the code around it given other registers and
	// spills, and a pure body's call slower than without the JIT.
	seen    jitCacheSeen
	entries [maxPolyEntries]propCache
	// mega is, for a site that has given up (maxCacheFills), the slots of
	// the plain own properties it has found, by the objects' shapes
	// (megaOwn), or nil before it finds one.
	mega *megaSite
}

// megaSite is a site's megaOwn, or none between turns and once a cycle of
// the collector's has ended (realm_caches.go), the site's next find
// taking it back (megaOwnBack).
type megaSite struct {
	// Compared by nothing: no equality function is made for it.
	_   [0]func()
	own *megaOwn
	// gen and slot say which of the runtime's tables is the site's while
	// the runtime's have this gen (turnCaches' owns).
	gen  uint64
	slot uint32
}

// megaOwn is a site's own table of where the property it reads is in
// objects of each shape it has met, once it has met too many for its
// entries: a read of ast.nodeType over Typescript's AST nodes of every
// class, which had found the key in each node's layout's index -- the
// layout, its index, the index's recent keys and the layout's keys, four
// loads apart in memory -- a table the site keeps in the processor's cache.
// An entry is checked against the object's shape, as an entry of the
// site's own is, and remembers it (remember), so that a layout that would
// change in place gets another identity instead. Its entries are in sets
// of megaWays, a shape's set by its address (megaSet), the newest first: a
// new one takes the first way, the others each moving one way on and the
// oldest leaving, so that up to megaWays shapes of one set keep their
// entries wherever they lie. Direct-mapped, 16 entries, a read of o.y
// over 24 classes' objects had found a shape's entry taken by another's
// from 1 in 3 to 9 in 10 of the time, by where the layouts were.
type megaOwn [1 << (megaSetsLog + megaWaysLog)]megaEntry

// megaOwn's sets, 1<<megaSetsLog of 1<<megaWaysLog entries each.
const (
	megaSetsLog = 4
	megaWaysLog = 2
	megaWays    = 1 << megaWaysLog
)

type megaEntry struct {
	shape *shape
	idx   int32
}

// nextNum is the number t gives the shape it makes next (shape's num).
// Past 2^32 shapes the numbers go round, which only has shapes hash
// alike.
func (t *shapeTree) nextNum() uint32 {
	t.nums++
	return t.nums
}

// megaSet is the index of the first entry of the set of a megaOwn s goes
// in.
func megaSet(s *shape) uintptr {
	return uintptr(s.number()*0x9e3779b97f4a7c15>>(64-megaSetsLog)) << megaWaysLog
}

// megaNote remembers in m that objects of shape s have the property at i:
// see megaOwn.
func megaNote(m *megaOwn, s *shape, i int32) {
	ways := (*[megaWays]megaEntry)(m[megaSet(s):])
	for j := range ways {
		if ways[j].shape == s {
			// There still, in a table taken back (megaOwnBack).
			return
		}
	}
	copy(ways[1:], ways[:megaWays-1])
	ways[0] = megaEntry{shape: remember(s), idx: i}
}

// maxPolyEntries is how many shapes a site remembers besides its entry's:
// V8's polymorphic inline caches hold four maps (DEFAULT_MAX_POLYMORPHIC_
// MAP_COUNT) before they are megamorphic.
const maxPolyEntries = 3

// notePoly keeps old, the entry a site remembered before it remembers n,
// among its others, if it was of another shape: replacing the one of its
// shape, or the oldest when they are full. An entry for dictionary
// objects is kept by none: it is the entry of every such object.
func notePoly(p *propPoly, old, n propCache) *propPoly {
	if old.shape == nil || old.shape == noShape || old.shape == dictShape || old.shape == n.shape {
		return p
	}
	old.poly = nil
	if p == nil {
		p = &propPoly{}
	}
	for i := range p.n {
		if p.entries[i].shape == old.shape && p.entries[i].next == old.next {
			p.entries[i] = old
			return p
		}
	}
	if int(p.n) < len(p.entries) {
		p.entries[p.n] = old
		p.n++
		return p
	}
	copy(p.entries[:], p.entries[1:])
	p.entries[len(p.entries)-1] = old
	return p
}

// polyEntry is the entry among the site's others (poly) that answers a
// read of o, of the layout s, or nil: a site whose objects are of a few shapes in turn --
// a list's two node classes -- reads each from its entry, rather than
// filling again at each, which had counted as a fill each time, the site
// giving up its cache (maxCacheFills) after sixteen.
func (r *Runtime) polyEntry(c *propCache, o Object, s *shape) (*propCache, Object) {
	if p := c.poly; p != nil {
		for i := range p.n {
			if e := &p.entries[i]; e.shape == s {
				if h := r.cacheHeld(e, o); h != 0 {
					return e, h
				}
			}
		}
	}
	return nil, 0
}

func (r *Runtime) holderVal(h Object, idx int32) Value {
	if h == absentHolder {
		return Undefined
	}
	return r.objValAt(h, int(idx))
}

func (r *Runtime) cachedProp(c *propCache, o Object, key Atom) (Value, bool) {
	s := r.objShape(o)
	if verifyShapes && c.shape == nil {
		panic("a read's empty cache has no layout, as an empty object of no prototype has none: it begins with noShape")
	}
	if s == c.shape {
		if h := r.cacheHeld(c, o); h != 0 {
			if verifyShapes {
				r.verifyPropCache(o, h, c, key)
			}
			return r.holderVal(h, c.idx), true
		}
	}
	if c.shape == dictShape {
		if v, ok := r.dictRead(c, o, key); ok {
			return v, true
		}
	}
	if c.fills >= maxCacheFills {
		return r.sharedProp(o, key, true)
	}
	if e, h := r.polyEntry(c, o, s); e != nil && !e.getter {
		if verifyShapes {
			r.verifyPropCache(o, h, e, key)
		}
		return r.holderVal(h, e.idx), true
	}
	r.fillPropCache(c, o, key, false)
	return Undefined, false
}

func (r *Runtime) cachedGet(c *propCache, o Object, key Atom) (Value, bool, error) {
	s := r.objShape(o)
	var h Object
	if s == c.shape {
		h = r.cacheHeld(c, o)
	}
	if h != 0 {
		v := r.holderVal(h, c.idx)
		if !c.getter {
			if verifyShapes {
				r.verifyPropCache(o, h, c, key)
			}
			return v, true, nil
		}
		if verifyShapes {
			r.checkShape(o)
			r.checkShape(h)
			if k := r.objShape(h).keys[c.idx]; k.key != key || k.flags&propAccessor == 0 {
				panic("property cache's accessor is not where it was for " + r.atoms.name(key))
			}
		}
		g, _, ok := r.accessorOf(v)
		if !ok || g == 0 {
			return Undefined, true, nil
		}
		v, err := r.callDirect(Obj(g), Obj(o), nil)
		return v, true, err
	}
	if c.shape == dictShape {
		if v, ok := r.dictRead(c, o, key); ok {
			return v, true, nil
		}
	}
	if c.fills >= maxCacheFills {
		v, ok := r.sharedProp(o, key, true)
		return v, ok, nil
	}
	if e, h := r.polyEntry(c, o, s); e != nil {
		v := r.holderVal(h, e.idx)
		if !e.getter {
			if verifyShapes {
				r.verifyPropCache(o, h, e, key)
			}
			return v, true, nil
		}
		g, _, ok := r.accessorOf(v)
		if !ok || g == 0 {
			return Undefined, true, nil
		}
		v, err := r.callDirect(Obj(g), Obj(o), nil)
		return v, true, err
	}
	r.fillPropCache(c, o, key, true)
	return Undefined, false, nil
}

func (r *Runtime) cacheOwn(c *propCache, o Object) (Value, bool) {
	if r.objShape(o) == c.ownShape {
		return r.objValAt(o, int(c.idx)), true
	}
	return Undefined, false
}

func (r *Runtime) noteOwn(c *propCache, o Object, i int32) {
	h := r.head(o)
	s := r.headShape(h)
	if s == nil {
		return
	}
	if s.marks&shapeDropped != 0 {
		r.undropSlow(o)
		s = r.headShape(h)
	}
	if c.fills < maxCacheFills {
		if (s.unique || s.loose) && r.dictSite(c, s) {
			if c.shape != dictShape {
				r.fillCache(c, propCache{shape: dictShape, idx: -1, fills: c.fills + 1}, false)
			}
		} else if !s.loose {
			r.fillCache(c, propCache{shape: remember(s), idx: i, fills: c.fills + 1}, false)
		}
		return
	}
	if !s.loose && headClass(h) == ClassObject {
		if c.poly == nil {
			c.poly = &propPoly{}
		}
		m := c.poly.mega
		if m == nil || m.own == nil {
			m = r.megaOwnBack(c.poly)
		}
		megaNote(m.own, s, i)
	}
}

func (r *Runtime) ownScan(c *propCache, o Object, key Atom) (Value, bool) {
	if p := c.poly; p != nil {
		if c.fills < maxCacheFills {
			if e, h := r.polyEntry(c, o, r.objShape(o)); h == o && !e.getter {
				return r.objValAt(o, int(e.idx)), true
			}
		} else if m := p.mega; m != nil && m.own != nil {
			h := r.head(o)
			if s := r.headShape(h); s != nil && headClass(h) == ClassObject {
				ways := (*[megaWays]megaEntry)(m.own[megaSet(s):])
				for i := range ways {
					if ways[i].shape == s {
						return r.headVal(h, ways[i].idx), true
					}
				}
			}
		}
	}
	v, i, ok := r.plainOwnAt(o, key)
	if ok {
		r.noteOwn(c, o, i)
	}
	return v, ok
}

func (r *Runtime) cacheHolder(c *propCache, o Object) Object {
	if r.objShape(o) != c.shape {
		return 0
	}
	return r.cacheHeld(c, o)
}

// cacheHeld is cacheHolder for o of the shape of the entry c.
func (r *Runtime) cacheHeld(c *propCache, o Object) Object {
	if c.cell != nil {
		if !c.cell.valid {
			return 0
		}
		if verifyShapes {
			r.verifyChain(r.objProto(o), c.cell)
		}
		return c.p2
	}
	p := c.p1
	if p == 0 {
		return o
	}
	if r.objShape(p) != c.s1 {
		return 0
	}
	q := c.p2
	if q == 0 {
		return p
	}
	if r.objShape(q) != c.s2 {
		return 0
	}
	return q
}

// sharedCache is a realm's cache for the reads whose own caches have given
// up, which meet objects of many shapes: one read of a method every class
// calls, say. It is what V8 calls the megamorphic stub cache: an entry is
// found by the shape and the key together, so it serves every such read.
type sharedCache [sharedCacheSize]sharedEntry

// sharedCacheSize is the entries of a realm's shared cache, in pairs: a
// key is looked for in the two of its pair, the one found last first.
const (
	sharedCacheBits = 10
	sharedCacheSize = 1 << sharedCacheBits
)

// sharedEntry is where the cache says a key is for objects of shape: as a
// propCache's holder says, from the same fields, without the rest of one,
// so that the cache is a few pages, not a few hundred kilobytes, and an
// entry two cache lines at most.
type sharedEntry struct {
	shape  *shape
	p1, p2 Object
	s1, s2 *shape
	cell   *protoCell
	key    Atom
	idx    int32
}

// holder is propCache.holder of the entry's fields, for o of its shape.
func (r *Runtime) sharedHolder(e *sharedEntry, o Object) Object {
	if e.cell != nil {
		if !e.cell.valid {
			return 0
		}
		if verifyShapes {
			r.verifyChain(r.objProto(o), e.cell)
		}
		return e.p2
	}
	p := e.p1
	if p == 0 {
		return o
	}
	if r.objShape(p) != e.s1 {
		return 0
	}
	q := e.p2
	if q == 0 {
		return p
	}
	if r.objShape(q) != e.s2 {
		return 0
	}
	return q
}

func (r *Runtime) sharedProp(o Object, key Atom, named bool) (Value, bool) {
	h := r.head(o)
	s := r.headShape(h)
	if s == nil || s.loose {
		s = r.ensureShape(o)
	}
	if s == nil || key.IsIndex() || headFlags(h)&objPolyProto != 0 || r.dictHead(o, h, s) {
		return Undefined, false
	}
	if r.shared == nil {
		r.sharedMade()
	}
	mix := (s.number() ^ uint64(key)<<24) * 0x9e3779b97f4a7c15
	i := uintptr(mix>>(64-sharedCacheBits)) &^ 1
	e := &r.shared[i]
	if e.shape == s && e.key == key {
		if h := r.sharedHolder(e, o); h != 0 {
			return r.holderVal(h, e.idx), true
		}
	}
	f := &r.shared[i+1]
	if f.shape == s && f.key == key {
		if h := r.sharedHolder(f, o); h != 0 {
			return r.holderVal(h, f.idx), true
		}
	}
	c := r.scratchOf(propCache{shape: noShape, ownShape: noShape})
	learns := r.jitLearnsNow()
	r.fillCacheOf(c, o, key, false, named)
	r.jitLearnsBack(learns)
	if c.fills == 0 {
		return Undefined, false
	}
	holder := r.cacheHolder(c, o)
	if verifyShapes {
		r.verifyPropCache(o, holder, c, key)
	}
	if !(e.shape == s && e.key == key) {
		*f = *e
	}
	*e = sharedEntry{shape: c.shape, p1: c.p1, p2: c.p2, s1: c.s1, s2: c.s2, cell: c.cell, key: key, idx: c.idx}
	return r.holderVal(holder, c.idx), true
}

// deepAdd is an addition of key along the shared transition from from to
// next, to an object whose prototype chain is the n objects of up, each
// with the shape in shapes, none of which intercepts the write: what
// fillStoreCache keeps in a site's cache, for a chain of up to
// deepAddDepth, which a site's, holding two, cannot.
type deepAdd struct {
	key        Atom
	n          int32
	from, next *shape
	up         [deepAddDepth]Object
	shapes     [deepAddDepth]*shape
}

// deepAddDepth is how deep a prototype chain deepAdds holds additions past.
const deepAddDepth = 8

// deepAdds is a realm's cache of additions, by the shape added to and the
// key, as sharedCache is of reads: in sets of deepWays entries, the set
// the shape's and the key's (deepSetOf), the newest entry first. A new one
// takes the first way, the others each moving one way on and the oldest
// leaving; one noted again replaces its own, the newer ones moving past
// it. Up to deepWays additions whose shapes and keys share a set so keep
// their entries, wherever the shapes lie. Direct-mapped, the 72 additions
// of 24 classes' three stores each had shared slots from 1 in 35 to 3 in
// 4 of the time, by where the classes' layouts were, each such store the
// long way.
type deepAdds [sharedCacheSize]deepAdd

// deepWays is how many entries a set of deepAdds has, 1<<deepWaysLog.
const (
	deepWaysLog = 2
	deepWays    = 1 << deepWaysLog
)

// deepSetOf is the index of the first entry of the set of deepAdds an
// addition of key to objects of shape s is in, mixed by a multiplication
// whose top bits are the set, as sharedProp's.
func deepSetOf(s *shape, key Atom) uintptr {
	return uintptr((s.number()^uint64(key)<<24)*0x9e3779b97f4a7c15>>(64-sharedCacheBits+deepWaysLog)) << deepWaysLog
}

// deepStore is an addition of v as o's key at a site whose cache has given
// up, made as the realm's cache of additions says (deepAdds), or false
// where it says nothing of o's shape and key, or o's prototypes are not
// the ones it says. An object of a class of a hierarchy three to seven
// deep -- each of Typescript's syntax tree's nodes -- had been given each
// property the long way, every prototype asked for the name, and the
// prototypes asked again by the site's cache, which could not hold the
// chain.
func (r *Runtime) deepStore(o Object, key Atom, v Value) bool {
	h, t := r.head(o), r.deep
	s := r.headShape(h)
	if s == nil || t == nil {
		return false
	}
	ways := (*[deepWays]deepAdd)(t[deepSetOf(s, key):])
	var e *deepAdd
	for i := range ways {
		if ways[i].key == key && ways[i].from == s {
			e = &ways[i]
			break
		}
	}
	if e == nil || headFlags(h)&objExtensible == 0 {
		return false
	}
	p := r.headProto(h, s)
	for i := range int(e.n) {
		if p != e.up[i] {
			return false
		}
		ph := r.head(p)
		ps := r.headShape(ph)
		if ps != e.shapes[i] {
			return false
		}
		p = r.headProto(ph, ps)
	}
	if p != 0 {
		return false
	}
	if verifyShapes {
		r.verifyStoreCache(&propCache{shape: s, next: e.next}, o, key)
	}
	r.appendTransition(o, v, e.next)
	return true
}

func (r *Runtime) fillDeepStore(o Object, before *shape, key Atom) {
	r.fillDeepAdd(o, before, key, propWritable)
}

// fillDeepAdd is fillDeepStore's for an addition with attributes want, of
// those that make a property no plain writable one: a private field's, as
// a class's initializer adds it (siteDefine), or an assignment's.
func (r *Runtime) fillDeepAdd(o Object, before *shape, key Atom, want propFlags) {
	const plain = propAccessor | propPrivate | propDeleted | propUninit | propWritable
	h := r.head(o)
	next := r.headShape(h)
	if before.unique || next == nil || next == before || next.unique || next.loose || next.parent != before ||
		next.key != key || next.flags&plain != want&plain || headFlags(h)&objPolyProto != 0 {
		return
	}
	var e deepAdd
	for p := r.headProto(h, next); p != 0; {
		if e.n == deepAddDepth {
			return
		}
		ps := r.passesAdd(p, key)
		if ps == nil {
			return
		}
		e.up[e.n], e.shapes[e.n] = p, r.rememberObj(p)
		e.n++
		p = r.headProto(r.head(p), ps)
	}
	e.key, e.from, e.next = key, remember(before), remember(next)
	if r.deep == nil {
		r.deepMade()
	}
	ways := (*[deepWays]deepAdd)(r.deep[deepSetOf(before, key):])
	last := deepWays - 1
	for i := range ways {
		if ways[i].key == key && ways[i].from == before {
			last = i
			break
		}
	}
	copy(ways[1:last+1], ways[:last])
	ways[0] = e
}

// maxCacheFills is how many times a cache is filled before it gives up.
const maxCacheFills = 16

// newPropCaches makes the caches of a function's n property reads and writes
// and object literals, which are numbered from 1.
func newPropCaches(n int) []propCache {
	ic := make([]propCache, n+1)
	for i := range ic {
		ic[i].shape, ic[i].ownShape = noShape, noShape
	}
	return ic
}

// objSynthesizes reports whether o answers a key itself, before its table: an
// array its length; a function its caller and its prototype, and its name
// and length while they are no properties of its table (funcData's
// propsMaterialized). A function that has made those two is as any object
// is for them, one of them deleted included: its layout says it has them, or
// is its own (deleteOwn), so that what a cache remembers of its layout is
// never met by a function that still answers them itself.
func (r *Runtime) objSynthesizes(o Object, key Atom) bool {
	switch r.objClass(o) {
	case ClassArray:
		return key == atomLength
	case ClassFunction:
		switch key {
		case atomLength, atomName:
			fd := r.objFn(o)
			return fd == nil || !fd.propsMaterialized
		case atomPrototype, atomCaller:
			return true
		}
	}
	return false
}

// scratchOf is a cache of no site's that holds n, for a question a fill answers
// (fillScratch), good until the next is asked for: the runtime's one, since a
// fill may list its cache for the next minor collection (cacheTook), which
// would have each question's made in Go's heap.
func (r *Runtime) scratchOf(n propCache) *propCache {
	r.scratch = n
	return &r.scratch
}

// fillScratch is fillPropCache for a cache of no site's -- one a
// question of the JIT's or a runtime's shared cache fills to learn where
// o has key -- whose learning teaches no function anything
// (jitLearnsBack).
func (r *Runtime) fillScratch(c *propCache, o Object, key Atom, accessors bool) {
	learns := r.jitLearnsNow()
	r.fillPropCache(c, o, key, accessors)
	r.jitLearnsBack(learns)
}

// fillPropCache remembers where a property read found key on o, where the
// read can be remembered: o and the prototypes searched have shapes of
// classes whose tables are all there is to them for the key, and what is
// found is a plain data property no more than two prototypes up. It only
// looks; the read itself is done by the caller.
//
// With accessors set, an accessor property is remembered too, for cachedGet.
func (r *Runtime) fillPropCache(c *propCache, o Object, key Atom, accessors bool) {
	r.fillCacheOf(c, o, key, accessors, true)
}

// fillCacheOf is fillPropCache for a read whose site names key (named), or
// one that computes it. What a read finds up o's chain, or nowhere, is put
// in the JIT's megamorphic cache too (jitNoteChainRead), but not a computed
// key's: native code probes that cache for the names its sites have alone,
// and a program that looks every word it meets up in a table of the few it
// knows filled the cache with the others, where they pushed out what sites
// do read.
func (r *Runtime) fillCacheOf(c *propCache, o Object, key Atom, accessors, named bool) {
	h := r.head(o)
	s := r.headShape(h)
	if s != nil && s.marks&shapeDropped != 0 {
		r.undropSlow(o)
		s = r.headShape(h)
	}
	if c.fills >= maxCacheFills || key.IsIndex() {
		return
	}
	if r.dictHead(o, h, s) && r.dictSite(c, s) {
		r.fillDictCache(c, o, key, c.fills+1)
		return
	}
	if headClass(h) == ClassTypedArray {
		if jitBuilt && r.jitOn() {
			r.jitNoteDeepRead(c, o, key)
		}
		return
	}
	if s == nil || s.loose {
		if s = r.ensureShape(o); s == nil {
			return
		}
	}
	var up [2]Object
	p := o
	for depth := 0; ; depth++ {
		if cls := headClass(h); cls != ClassObject &&
			(!shapeClass(cls) || r.objSynthesizes(p, key) && (depth != 0 || !r.ownProto(p, key))) {
			return
		}
		if i := s.find(int(r.refs.PropsLen(h)), key); i >= 0 {
			flags := s.keys[i].flags
			getter := flags&propAccessor != 0
			if flags&(propPrivate|propDeleted|propUninit) != 0 || getter && !accessors {
				return
			}
			n := propCache{shape: r.rememberObj(o), idx: i, fills: c.fills + 1, getter: getter}
			if depth >= 1 {
				n.p1, n.s1 = up[0], r.rememberObj(up[0])
			}
			if depth == 2 {
				n.p2, n.s2 = up[1], r.rememberObj(up[1])
			}
			r.fillCache(c, n, jitBuilt && r.jitOn())
			if getter && depth == 0 && jitBuilt && r.jitOn() {
				// The getter the entry names no object to read from,
				// noted for the JIT's code.
				r.jitNoteOwnAccessor(c, o, i, false)
			}
			return
		}
		if depth == 0 && headFlags(h)&objPolyProto != 0 {
			if c.shape != nil && c.shape != dictShape {
				r.fillDictCache(c, o, key, c.fills)
			} else if c.shape == dictShape {
				r.countFill(c)
			}
			return
		}
		q := r.headProto(h, s)
		if depth == 2 || q == 0 {
			r.fillChainCache(c, o, p, depth, key, named)
			if depth == 2 && r.objProto(p) != 0 && jitBuilt && r.jitOn() {
				r.jitNoteDeepRead(c, o, key)
			}
			return
		}
		p, h = q, r.head(q)
		if named && headClass(h) == ClassFunction {
			r.settleOwnNames(p, key)
		}
		if s = r.ensureProtoShape(p); s == nil {
			return
		}
		up[depth] = p
	}
}

// settleOwnNames makes the name and length of a function h properties of its
// table, where a read of key, one of the two, has gone up to it from another
// object: a cache's entry can then name h as the holder of any property. The
// objects such a read meets are few -- a parent class, Function.prototype --
// and each is settled once. It moves the values h's table has, so only a read
// whose site names key settles (fillCacheOf's named): one that computes it may
// be a call of native code's taken to write nothing (ssa.GoIndex), across which
// that code reads again the cells of values it has read (ssa's allocOnly).
func (r *Runtime) settleOwnNames(h Object, key Atom) {
	if r.objClass(h) == ClassFunction && (key == atomName || key == atomLength) {
		r.materializeFunctionProp(h, key)
	}
}

// ownProto reports whether key is the prototype a function o has made in
// its table, which its layout then says it has: synthesized for a
// function that still owes it (funcData's protoPending), whose read makes
// it, and an own data property from then on, which a cache remembers as
// any other -- a read of F.prototype for each of Class.create's classes, or
// each component a render meets, had gone the long way every time.
func (r *Runtime) ownProto(o Object, key Atom) bool {
	if key != atomPrototype || r.objClass(o) != ClassFunction {
		return false
	}
	if fd := r.objFn(o); fd == nil || fd.protoPending {
		return false
	}
	return r.objFindOwn(o, key) >= 0
}

const maxChainDepth = 32

func (r *Runtime) fillChainCache(c *propCache, o Object, h Object, depth int, key Atom, named bool) {
	r.undrop(o)
	if c.shape == nil {
		return
	}
	holder := absentHolder
	idx := int32(0)
	ph := r.head(h)
	for p := r.headProto(ph, r.headShape(ph)); p != 0; {
		if depth++; depth > maxChainDepth {
			return
		}
		ph = r.head(p)
		if named && headClass(ph) == ClassFunction {
			r.settleOwnNames(p, key)
		}
		s := r.ensureProtoShape(p)
		if cls := headClass(ph); s == nil || cls != ClassObject && (!shapeClass(cls) || r.objSynthesizes(p, key)) {
			return
		}
		if i := s.find(int(r.refs.PropsLen(ph)), key); i >= 0 {
			if s.keys[i].flags&(propAccessor|propPrivate|propDeleted|propUninit) != 0 {
				return
			}
			holder, idx = p, i
			break
		}
		p = r.headProto(ph, s)
	}
	first := r.objProto(o)
	cell := r.chainCell(first)
	if cell == nil {
		return
	}
	n := propCache{shape: r.rememberObj(o), idx: idx, fills: c.fills + 1, p1: first, p2: holder, cell: cell}
	r.fillCache(c, n, false)
	if named && jitBuilt && r.jitOn() {
		r.jitNoteChainRead(o, key)
	}
}

func (r *Runtime) setPropCached(c *propCache, o Object, key Atom, v Value, strict bool) error {
	const plain = propAccessor | propPrivate | propDeleted | propUninit | propWritable
	h := r.head(o)
	os := r.headShape(h)
	if os != nil && os.marks&shapeDropped != 0 {
		r.undropSlow(o)
		os = r.headShape(h)
	}
	if os == c.shape {
		if done, err := r.storeCached(c, o, key, v); done {
			return err
		}
	}
	if p := c.poly; p != nil && os != nil {
		for i := range p.n {
			if e := &p.entries[i]; e.shape == os {
				if done, err := r.storeCached(e, o, key, v); done {
					return err
				}
			}
		}
	}
	gaveUp := c.fills >= maxCacheFills
	if c.shape == dictShape && r.dictHead(o, h, os) || gaveUp && os != nil && headClass(h) == ClassObject {
		i := os.find(int(r.refs.PropsLen(h)), key)
		if i >= 0 && os.keys[i].flags&plain == propWritable {
			if os.unique {
				r.written(o, i, v)
			}
			r.storeProp(o, i, v)
			return nil
		}
		if gaveUp && headFlags(h)&objPolyProto != 0 {
			// What setProp does of a name, but for the look for it in o's
			// table that setProp begins with, and that is made above.
			if headClass(h) == ClassObject && !key.IsIndex() {
				if i < 0 && headFlags(h)&objExtensible != 0 && r.noneHas(r.headProto(h, os), key) {
					r.objAppendProp(o, Property{key: key, flags: propDefault, value: v})
					return nil
				}
				_, err := r.setPropWalk(o, key, v, Obj(o), strict)
				return err
			}
			_, err := r.setProp(o, key, v, Obj(o), strict)
			return err
		}
	}
	if gaveUp && !key.IsIndex() && r.deepStore(o, key, v) {
		return nil
	}
	before := os
	if !gaveUp && (before == nil || before.loose) {
		before = storeShape[struct{}](r, o, key)
	}
	if _, err := r.setProp(o, key, v, Obj(o), strict); err != nil {
		return err
	}
	if cls := headClass(h); before != nil && !key.IsIndex() && (cls == ClassObject || shapeClass(cls) && !r.objSynthesizes(o, key)) {
		if gaveUp {
			r.fillDeepStore(o, before, key)
			return nil
		}
		now := r.headShape(h)
		if r.dictHead(o, h, now) && r.dictSite(c, now) {
			if i := now.find(int(r.refs.PropsLen(h)), key); i >= 0 && now.keys[i].flags&plain == propWritable {
				r.fillCache(c, propCache{shape: dictShape, idx: -1, fills: c.fills + 1}, false)
			}
			return nil
		}
		if now == before && r.fillSetterCache(c, o, key, before) {
			return nil
		}
		if fillStoreAt(r, c, o, before, key) {
			r.countFill(c)
		}
	}
	return nil
}

func (r *Runtime) storeCached(c *propCache, o Object, key Atom, v Value) (bool, error) {
	if c.next == nil {
		if verifyShapes {
			r.checkShape(o)
		}
		r.storeProp(o, c.idx, v)
		return true, nil
	}
	if c.next == setterNext {
		return r.cachedSetter(c, o, key, v)
	}
	if r.objFlags(o)&objExtensible != 0 && (c.p1 == 0 || r.objShape(c.p1) == c.s1 || c.cell != nil && c.cell.valid) &&
		(c.p2 == 0 || r.objShape(c.p2) == c.s2) {
		if verifyShapes {
			r.verifyStoreCache(c, o, key)
		}
		r.appendTransition(o, v, c.next)
		return true, nil
	}
	return false, nil
}

func (r *Runtime) cacheAdds(c *propCache, o Object) bool {
	return r.objFlags(o)&objExtensible != 0 && (c.p1 == 0 || r.objShape(c.p1) == c.s1) && (c.p2 == 0 || r.objShape(c.p2) == c.s2)
}

func (r *Runtime) verifyStoreCache(c *propCache, o Object, key Atom) {
	r.checkShape(o)
	if c.next == nil {
		if k := r.objShape(o).keys[c.idx]; k.key != key || k.flags&(propAccessor|propPrivate|propDeleted|propUninit|propWritable) != propWritable {
			panic("write cache's property is not a plain writable " + r.atoms.name(key))
		}
		return
	}
	for p := r.objProto(o); p != 0; p = r.objProto(p) {
		r.checkShape(p)
		if !r.passesWrite(p, key) {
			panic("write cache adds " + r.atoms.name(key) + " past a prototype that intercepts it")
		}
	}
}

func (r *Runtime) cachedData(c *propCache, o Object, key Atom) (Value, bool) {
	s := r.objShape(o)
	if s == c.shape {
		if h := r.cacheHeld(c, o); h != 0 {
			if c.getter {
				return Undefined, false
			}
			if verifyShapes {
				r.verifyPropCache(o, h, c, key)
			}
			return r.holderVal(h, c.idx), true
		}
	}
	if c.shape == dictShape {
		if v, ok := r.dictRead(c, o, key); ok {
			return v, true
		}
	}
	if e, h := r.polyEntry(c, o, s); e != nil && !e.getter {
		if verifyShapes {
			r.verifyPropCache(o, h, e, key)
		}
		return r.holderVal(h, e.idx), true
	}
	if c.fills >= maxCacheFills {
		return r.sharedProp(o, key, true)
	}
	return Undefined, false
}

// ensureShape gives an object with an empty table, of a class that may have a
// shape, its class's empty shape, which is its layout, so that a cache can
// remember it: most arrays and functions never have a property of their own
// added, which is what gives an object a shape otherwise. It returns the
// object's shape, or nil.
func (r *Runtime) ensureShape(o Object) *shape {
	h := r.head(o)
	s := r.headShape(h)
	if s != nil && !s.loose {
		return s
	}
	cls := headClass(h)
	if !shapeClass(cls) || r.shapes.building {
		return nil
	}
	switch {
	case s == nil:
		r.objSetShape(o, r.shapes.root(cls))
	case s.generic && r.refs.PropsLen(h) == 0:
		r.objSetShape(o, r.rootIn(r.shapes, cls, s.proto))
	}
	return r.cacheShape(o)
}

//go:noinline
func storeShape[_ any](r *Runtime, o Object, key Atom) *shape {
	s := r.objShape(o)
	if s == nil || s.generic {
		return r.ensureShape(o)
	}
	cls := r.objClass(o)
	if cls != ClassObject && shapeClass(cls) && !key.IsIndex() && r.objFindOwn(o, key) >= 0 {
		if s := r.ensureProtoShape(o); s != nil {
			return s
		}
	}
	return s
}

func (r *Runtime) ensureProtoShape(o Object) *shape {
	h := r.head(o)
	if headFlags(h)&objPolyProto != 0 {
		r.depoly(o)
	}
	s := r.headShape(h)
	if s != nil {
		if !s.loose {
			return s
		}
		if shapeClass(headClass(h)) && !r.shapes.building {
			return keptShape[struct{}](r, o)
		}
	}
	return r.ensureShape(o)
}

//go:noinline
func keptShape[_ any](r *Runtime, o Object) *shape {
	s := r.objShape(o)
	keys := s.keys[:s.n]
	if !s.unique {
		keys = slices.Clone(keys)
	}
	ns := newUniqueShape(r.shapes, s.proto, keys, s.index)
	ns.borrowed = s.borrowed || !s.unique && s.index != nil
	if s.unique {
		ns.parent, ns.side = s.protoRoot(), s.side
	}
	r.objSetShape(o, ns)
	return ns
}

// passesAdd is the layout of p, a prototype, where an addition of key to an
// object p is up the chain of goes past it as long as p has that layout, or
// nil: where p answers the key itself, or has it as an accessor or read-only.
func (r *Runtime) passesAdd(p Object, key Atom) *shape {
	s, h := r.ensureProtoShape(p), r.head(p)
	if cls := headClass(h); s == nil || cls != ClassObject && (!shapeClass(cls) || r.objSynthesizes(p, key)) {
		return nil
	}
	if i := s.find(int(r.refs.PropsLen(h)), key); i >= 0 &&
		s.keys[i].flags&(propAccessor|propPrivate|propDeleted|propUninit|propWritable) != propWritable {
		return nil
	}
	return s
}

// passesWrite reports whether p has no property key, or one a write finds
// nothing in the way at: a plain writable one.
func (r *Runtime) passesWrite(p Object, key Atom) bool {
	h := r.head(p)
	s := r.headShape(h)
	i := s.find(int(r.refs.PropsLen(h)), key)
	return i < 0 || s.keys[i].flags&(propAccessor|propPrivate|propDeleted|propUninit|propWritable) == propWritable
}

func (r *Runtime) fillStoreCache(c *propCache, o Object, before *shape, key Atom) {
	const plain = propAccessor | propPrivate | propDeleted | propUninit
	h := r.head(o)
	next := r.headShape(h)
	if next == before {
		if i := before.find(int(r.refs.PropsLen(h)), key); i >= 0 && !before.loose && before.keys[i].flags&(plain|propWritable) == propWritable {
			if jitBuilt && !r.globalVaries(o, key) {
				return
			}
			r.fillCache(c, propCache{shape: remember(before), idx: i, fills: c.fills + 1}, jitBuilt && r.jitOn())
		}
		return
	}
	if before.unique || next == nil || next.unique || next.loose || next.parent != before || next.key != key ||
		next.flags&(plain|propWritable) != propWritable || headFlags(h)&objPolyProto != 0 {
		return
	}
	var up [2]Object
	first := r.headProto(h, next)
	p := first
	for depth := 0; p != 0; depth++ {
		if depth == 2 {
			if jitBuilt && r.jitOn() {
				r.jitNoteDeepAdd(c, before, remember(next), first)
			}
			return
		}
		ps := r.passesAdd(p, key)
		if ps == nil {
			return
		}
		up[depth] = p
		p = r.headProto(r.head(p), ps)
	}
	n := propCache{shape: remember(before), next: remember(next), fills: c.fills + 1, p1: up[0], p2: up[1]}
	if up[0] != 0 {
		n.s1 = r.rememberObj(up[0])
	}
	if up[1] != 0 {
		n.s2 = r.rememberObj(up[1])
	}
	r.fillCache(c, n, jitBuilt && r.jitOn())
}

func (r *Runtime) verifyPropCache(o, h Object, c *propCache, key Atom) {
	r.checkShape(o)
	if h != absentHolder {
		r.checkShape(h)
	}
	if r.objSynthesizes(o, key) && key != atomPrototype {
		panic("property cache answers what the object answers itself: " + r.atoms.name(key))
	}
	want, err := r.getValueProp(Obj(o), key)
	got := r.holderVal(h, c.idx)
	if err != nil || !want.sameBits(got) {
		panic("property cache disagrees with lookup for " + r.atoms.name(key))
	}
}

func (r *Runtime) checkShape(o Object) {
	s := r.objShape(o)
	vn := int(r.objValn(o))
	if s == nil {
		if vn != 0 {
			panic("properties without a shape")
		}
		return
	}
	if int(s.n) != vn || len(s.keys) < vn {
		panic("shape size disagrees with table")
	}
	if r.objFlags(o)&objPolyProto != 0 && (s.proto != 0 || s.n == 0 || s.keys[0].key != atomProtoSlot) {
		panic("an object that keeps its prototype in its table has a layout that says another")
	}
	if s.side != nil && s.side.globals != nil {
		r.checkGlobalCells(o)
	}
	if x := s.index; x != nil {
		keys := s.keys[:s.n]
		for i, k := range keys {
			if j, ok := x.slots.get(k.key); k.flags&propDeleted == 0 && (!ok || j != int32(i)) {
				panic("index disagrees with table")
			}
		}
		// An own index names keys of the table alone. One borrowed from a shared
		// layout names what the object has deleted since as well: find compares the
		// key at the place and looks whether it is deleted, and an addition makes the
		// object an index of its own.
		own := s.unique && !s.borrowed
		x.slots.all(func(key Atom, j int32) {
			if j < s.n && keys[j].key != key && keys[j].flags&propDeleted == 0 {
				panic("index names another key in the table")
			}
			if own && (j >= s.n || keys[j].key != key || keys[j].flags&propDeleted != 0) {
				panic("an own index names a key that is not in the table")
			}
		})
		// The keys asked for last: what is said of a name the index has is its place,
		// never that it is absent nor another place. find believes the first unseen,
		// and compiled stores the second too: they take a name they do not meet at
		// the place said for one to be added, and do not ask the index. One deleted
		// since still has its place there, where the names are compared, and one that
		// was not there has none. That is no name anyone keeps: the next to have its
		// number is not in the table either until it is added, which writes it here.
		//
		// A name has one entry, by its last bits. The others begin as the empty
		// string's at 0, whose own is the first, and no lookup reads them as such.
		for i, c := range x.recent {
			if int(c.key&15) != i {
				if c != (recentKey{}) {
					panic("a key asked for last is where no lookup reads it")
				}
				continue
			}
			if j, ok := x.slots.get(c.key); ok && j != c.idx {
				panic("index disagrees with the keys asked for last")
			}
		}
	}
	if s.unique || s.loose {
		return
	}
	if err := r.checkApart(o); err != nil {
		panic(err)
	}
	if fd := r.objFn(o); fd != nil && fd.propsMaterialized && (r.objFindOwn(o, atomLength) < 0 || r.objFindOwn(o, atomName) < 0) {
		// A function that answers them itself may have the layout too, and
		// a cache's entry for one is taken for the other's (objSynthesizes).
		panic("a function without its name or length in a layout it shares")
	}
	for i := vn - 1; i >= 0; i-- {
		if s == nil || s.keys[i] != (propKey{s.key, s.flags}) {
			panic("shape disagrees with table")
		}
		if s.parent == nil && int(s.n) == i+1 {
			return
		}
		s = s.parent
	}
	if s == nil || s.parent != nil {
		panic("shape deeper than table")
	}
}
