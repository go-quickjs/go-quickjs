package vm

import (
	"slices"
	"sync/atomic"
	"unsafe"
	"weak"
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
	proto *Object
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
	// address (megaSet, sharedProp, deepSetOf, jitCopySlot, fwdSite,
	// abi.MegaSet, and native code's probes of them): the same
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
}

// addMore adds c, the transition out of s by e, to s's transitions past
// its first (more), and keeps the one by a record's key on s's side too
// (shapeSide's rec).
func (s *shape) addMore(c *shape, e shapeEdge) {
	if s.more == nil {
		s.more = map[uint64]*shape{}
	}
	s.more[e.word()] = c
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
}

// protoInfo is what an object used as a prototype by such an entry keeps,
// on its layout: its chain's cell, and the prototypes whose chains go
// through it, whose cells its change invalidates too, weakly held as V8's
// prototype users are.
type protoInfo struct {
	cell  *protoCell
	users []weak.Pointer[Object]
	// up is the prototype the object is registered with as a user, nil for
	// none: a change of its prototype leaves it behind, and one on the
	// chain above ends the registration (invalidate). While it is the
	// object's prototype, every object further up is registered too, so
	// that a change of any reaches the object's cell.
	up *Object
}

// nullChain is the cell of the empty chain, a receiver's with no
// prototype, which nothing invalidates.
var nullChain = &protoCell{valid: true}

// absentHolder holds what an entry for a property found nowhere on the
// chain answers: a read of it is undefined. Its one key is a tombstone, so
// that what reads an entry's holder for the key finds it is not there.
//
// It is made statically, as a literal, as main made it, rather than by a
// function at the package's initialization: a variable so made goes to the
// binary's initialized data rather than to its zeroed data, and moving its
// 8 bytes from one to the other had moved the Go runtime's hot variables
// (runtime.writeBarrier, gcController) in their cache lines.
var absentHolder = &Object{
	valp: &[]Value{Undefined}[0], valn: 1, valc: 1, mark: processMark,
	shape: &shape{unique: true, n: 1, keys: []propKey{{key: atomEmpty, flags: propDeleted}}},
}

// invalidate makes the cell of the chain from info's object, and of every
// chain through it, invalid, each object given a new one: what an entry
// checked no longer holds. The chains through it are registered no more, as
// they go on from the object by what it comes to be: chainCell registers
// each again as it is next asked for, up to the first object whose own
// registration holds. Each list is emptied as it is read, so that objects
// each once on the other's chain end there; and the objects below are a list,
// not a recursion, as a chain is as long as a program makes it.
func (info *protoInfo) invalidate() {
	var buf [8]*protoInfo
	for below := append(buf[:0], info); len(below) != 0; {
		info, below = below[len(below)-1], below[:len(below)-1]
		info.cell.valid = false
		if d := info.cell.deps; d != nil {
			cellBroken[struct{}](d)
		}
		info.cell = &protoCell{valid: true}
		users := info.users
		info.users = nil
		for _, w := range users {
			if u := w.Value(); u != nil {
				if ui := infoOf[struct{}](u.shape); ui != nil {
					ui.up = nil
					below = append(below, ui)
				}
			}
		}
		clear(users)
		info.users = users[:0]
	}
}

// protoChanged is called before o's layout or prototype changes: the cells
// of the chains through o, if any, are invalid.
func (s *shape) protoChanged() {
	if s != nil && s.side != nil && s.side.info != nil {
		s.side.info.invalidate()
	}
}

// chainCell is the validity cell of the prototype chain from p up, or nil
// if one cannot be kept: each object on it given a layout of its own and
// its info, and registered with the one above it, up to one registered
// already (protoInfo's up).
func (r *Runtime) chainCell(p *Object) *protoCell {
	var buf [8]*Object
	chain := buf[:0]
	for q := p; q != nil; q = q.proto() {
		if !r.chainLayout(q) {
			return nil
		}
		if info := infoOf[struct{}](q.shape); info != nil && info.up == q.proto() {
			break
		}
		chain = append(chain, q)
	}
	for i := len(chain) - 1; i >= 0; i-- {
		q := chain[i]
		info := infoOf[struct{}](q.shape)
		if info == nil {
			info = newProtoInfo[struct{}](q.shape)
		}
		up := q.proto()
		if up != nil {
			u := protoUser[struct{}](up, q)
			up.shape.side.info.users = append(up.shape.side.info.users, u)
		}
		info.up = up
	}
	if verifyShapes {
		verifyChain[struct{}](p, nil)
	}
	if p == nil {
		return nullChain
	}
	return infoOf[struct{}](p.shape).cell
}

// chainLayout gives p, an object of a chain chainCell is asked for, a layout
// of its own that holds its prototype, and reports whether it can.
func (r *Runtime) chainLayout(p *Object) bool {
	if p.flags&objPolyProto != 0 {
		depoly[struct{}](p)
	}
	switch s := p.shape; {
	case s == nil:
		if !shapeClass(p.class) || r.shapes.building {
			return false
		}
		p.shape = newUniqueShape(r.shapes, nil, nil, nil)
	case s.loose:
		if r.ensureProtoShape(p); p.shape.loose {
			return false
		}
	case !s.unique:
		p.layoutChanged()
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
	// copies is then the values at slots.
	copyable bool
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
	// of a kind, and gets a unique shape.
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
	keyed *Object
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
func (r *Runtime) dictObject(o *Object) bool {
	s := o.shape
	return s != nil && (s.unique || s.loose) && o.class == ClassObject && o != r.global
}

// dictRead is the read of key from dictionary object o that c's entry for
// dictionary objects answers: an own plain data property, found in o's
// table; or, where the entry names prototypes, the property it found on
// them, o having none of the name.
func (r *Runtime) dictRead(c *propCache, o *Object, key Atom) (Value, bool) {
	if !r.dictObject(o) && o.flags&objPolyProto == 0 {
		return Undefined, false
	}
	i := o.findOwn(key)
	if c.p1 == nil {
		if i < 0 || o.shape.keys[i].flags&(propAccessor|propPrivate|propDeleted|propUninit) != 0 {
			return Undefined, false
		}
		return o.vals()[i], true
	}
	if i >= 0 || o.proto() != c.p1 || c.p1.shape != c.s1 {
		return Undefined, false
	}
	h := c.p1
	if c.p2 != nil {
		if h.proto() != c.p2 || c.p2.shape != c.s2 {
			return Undefined, false
		}
		h = c.p2
	}
	v := h.vals()[c.idx]
	if o.flags&objPolyProto != 0 {
		// The entry forgotten: what the cache holds changed, a learning
		// the read's caller tells (regFilled).
		polyReread[struct{}](c, o)
		r.jitCacheLearned()
	}
	return v, true
}

// dictSite reports whether a site's cache c, meeting dictionary object o,
// is to remember dictionary objects rather than o's layout: it already
// does, or it remembers another such layout -- a second dictionary object,
// or o's own replaced -- or o's layout no cache may hold.
func dictSite(c *propCache, o *Object) bool {
	if c.shape == nil {
		// A cache of no site's, which the JIT fills to learn o's layout:
		// a site's starts at noShape (newPropCaches).
		return false
	}
	if o.shape.loose || c.shape == dictShape {
		return true
	}
	s := c.shape
	return c.fills > 0 && s != nil && s != noShape && s != o.shape && (s.unique || s.loose)
}

// fillDictCache is fillPropCache for a dictionary object at a site that
// remembers them (dictSite): an own plain data property, or one found on
// its first two prototypes, which the entry checks as any entry does,
// with fills its count of fills. The entry is no shape the JIT's code is
// compiled for.
func (r *Runtime) fillDictCache(c *propCache, o *Object, key Atom, fills uint8) {
	if i := o.findOwn(key); i >= 0 {
		if o.shape.keys[i].flags&(propAccessor|propPrivate|propDeleted|propUninit) == 0 {
			r.fillCache(c, propCache{shape: dictShape, idx: -1, fills: fills}, false)
		}
		return
	}
	var up [2]*Object
	h := o
	for depth := 0; depth < 2; depth++ {
		if h = h.proto(); h == nil {
			return
		}
		r.ensureProtoShape(h)
		if h.cacheShape() == nil || !shapeClass(h.class) || h.synthesizes(key) {
			return
		}
		up[depth] = h
		if j := h.findOwn(key); j >= 0 {
			if h.shape.keys[j].flags&(propAccessor|propPrivate|propDeleted|propUninit) != 0 {
				return
			}
			n := propCache{shape: dictShape, idx: j, fills: fills, p1: up[0], s1: rememberObj(up[0])}
			if depth == 1 {
				n.p2, n.s2 = up[1], rememberObj(up[1])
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
		t.roots[c] = s
		t.count++
	}
	return s
}

// proto is o's prototype, its layout's: nil for an object with neither
// properties nor a prototype, which has no layout. The first object made on
// a prototype keeps it as its table's first value (objPolyProto), its
// layout's being nil.
func (o *Object) proto() *Object {
	if o.flags&objPolyProto != 0 {
		return (*Object)(o.valp.ref)
	}
	if s := o.shape; s != nil {
		return s.proto
	}
	return nil
}

// layoutProto is proto for an object that cannot keep its prototype in its
// table, which only an ordinary object does (objPolyProto): its layout's.
// It is smaller where it is inlined -- plainArray, which its callers then
// inline.
func (o *Object) layoutProto() *Object {
	if s := o.shape; s != nil {
		return s.proto
	}
	return nil
}

// rootFor is the layout an object of class c with prototype p starts from,
// with no properties: nil for no prototype. Objects of a class and a
// prototype share it, kept on the prototype's own layout (roots) -- a node
// of its tree, or, for a class whose objects join none or a prototype in
// no tree, a loose template its objects leave as they are given a property
// (shapeAdded). While the realm is being made, or once the tree is full,
// each object gets one of its own. A prototype whose layout is in no tree --
// a dictionary's, which a cache may remember and no tree made -- has its
// objects join the tree of the chain above it, its runtime's, or a cache's
// (rootIn).
func rootFor(c Class, p *Object) *shape {
	// The first root a prototype's layout keeps, a tree's, is most often
	// the one: small enough to be made where an object is.
	if p != nil && p.shape != nil && p.shape.unique {
		if s := p.shape.protoRoot(); s != nil && s.rootClass == c && s.tree != nil {
			return s
		}
	}
	return rootIn(nil, c, p)
}

// rootIn is rootFor with tree, where the prototype's chain has none: the
// runtime's, as a cache meets an object (ensureShape).
func rootIn(tree *shapeTree, c Class, p *Object) *shape {
	if p == nil {
		return nil
	}
	if p.flags&objProtoMet == 0 && c == ClassObject {
		return firstRoot[struct{}](c, p)
	}
	ps := p.ownLayout()
	t := ps.tree
	for q := p.proto(); t == nil && !ps.loose && q != nil; q = q.proto() {
		t = q.cacheTree()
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
				// A template made while p's layout was in no tree, which
				// it has since joined (ensureProtoShape): its objects join
				// it as well.
				at = i
				break
			}
			return s
		}
	}
	var s *shape
	switch {
	case t != nil && t.building:
		return newUniqueShape(t, p, nil, nil)
	case t != nil && shapeClass(c) && takeShape[struct{}](t, p):
		s = &shape{tree: t, num: t.nextNum(), proto: p, generic: true, rootClass: c}
	case t != nil && shapeClass(c):
		return newUniqueShape(t, p, nil, nil)
	default:
		s = &shape{proto: p, loose: true, generic: true, rootClass: c}
	}
	setRoot[struct{}](ps, at, s)
	return s
}

// ownLayout is o's layout, made its own first if it is shared -- a node of
// a tree, a loose template -- or if o has none: what keeps the roots of
// the objects o is the prototype of, as V8 gives a prototype a map of its
// own (OptimizeAsPrototype).
func (o *Object) ownLayout() *shape {
	if o.flags&objPolyProto != 0 {
		depoly[struct{}](o)
	}
	s := o.shape
	switch {
	case s == nil:
		s = newLooseShape(nil, nil)
		o.shape = s
	case !s.unique:
		o.layoutChanged()
		s = o.shape
	}
	if p := s.proto; p != nil && (p.flags&objPolyProto != 0 || p.shape != nil && !p.shape.unique) {
		optimizeAsPrototype(p)
	}
	return s
}

// optimizeAsPrototype gives o, as it becomes a prototype, and each object
// on its prototype chain a layout of its own: one that keeps its prototype
// in its table (objPolyProto) its prototype in its layout again (depoly),
// one of a shared layout a copy (layoutChanged). A chain through o then
// takes its validity cell (chainCell) with no layout changed, as a compile
// asks for it (jitStableCell). A loose layout stays loose until a cell is
// taken for its chain (chainCell's ensureProtoShape); an object with no
// layout, no properties and no prototype, is given one then too.
//
//go:noinline
func optimizeAsPrototype(o *Object) {
	for q := o; q != nil; q = q.proto() {
		if q.flags&objPolyProto != 0 {
			depoly[struct{}](q)
			continue
		}
		if s := q.shape; s != nil && !s.unique {
			q.layoutChanged()
		}
	}
}

// setProto makes p o's prototype, which is its layout's: an object with no
// properties takes the root its class's objects with that prototype share,
// one of a shared layout the shared layout of p with its keys at their
// positions (protoTransition), and any other a layout of its own, changed
// in place if no cache has remembered it and a new one otherwise
// (layoutChanged), so that no cache takes the object for what it was. The
// caller has done what
// a prototype's change asks of the chains through o (setProtoOf).
func (o *Object) setProto(p *Object) {
	if o.flags&objElemsWatched != 0 && o.proto() != p {
		elemsBroken[struct{}](o)
	}
	s := o.shape
	switch {
	case (o.flags&objPolyProto != 0 || o.valn == 0) && polySetProto[struct{}](o, p):
	case s == nil && p == nil || s != nil && s.proto == p:
	case o.valn == 0 && (s == nil || !s.unique):
		if o.flags&objInlineProps == 0 && o.valc != 0 {
			// Emptied, in a table of its own, which it gives up rather
			// than have the root of every object made on p apart
			// (shapeapart.go).
			o.setVals(nil)
		}
		o.shape = rootFor(o.class, p)
	case !s.unique && protoTransition[struct{}](o, s, p):
	default:
		// Its table is as it was: what was pristine of it still is.
		pristine := s.pristine
		o.layoutChanged()
		o.shape.proto, o.shape.pristine = p, pristine
		if p != nil && (p.flags&objPolyProto != 0 || p.shape != nil && !p.shape.unique) {
			optimizeAsPrototype(p)
		}
	}
}

// orRoot is s, or, where s is nil -- a literal's or a constructor's root
// that cannot be had (siteRoot, ctorRoot) -- the root of class c and
// prototype p.
func (s *shape) orRoot(c Class, p *Object) *shape {
	if s != nil {
		return s
	}
	return rootFor(c, p)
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
func (t *shapeTree) siteRoot(c *propCache, proto *Object) *shape {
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
func (t *shapeTree) ctorRoot(fd *funcData, proto *Object) *shape {
	if s := fd.ctorShape(); s != nil && s.proto == proto {
		return s
	}
	if t.building || t.count >= maxShapes || proto.flags&objProtoMet == 0 && fd.closure != nil && fd.closure.freshProtos {
		// None, and the object is made of its class's root, or, on a
		// prototype no object has had, of a class a factory makes, with the
		// prototype in its table (newOrdinary). A full tree has room again
		// once the next shape made has swept it (shapeRoom).
		return nil
	}
	s := &shape{tree: t, num: t.nextNum(), proto: proto, rootClass: ctorRootClass}
	fd.setCtorShape(s)
	return s
}

// targetRoot is where an object the constructor of fd makes for another
// new.target, whose prototype is proto, starts, and the root the constructor
// learns its objects' room on: the root proto's own layout keeps
// (keptCtorRoot), of whatever constructor, and the constructor's own, which
// a constructor called for several new.targets by turns so keeps, its room
// settled once. Where proto keeps none of this tree, or the constructor has
// none yet, both are the constructor's root for proto (ctorRoot).
func (t *shapeTree) targetRoot(fd *funcData, proto *Object) (root, own *shape) {
	if own = fd.ctorShape(); own != nil && own.proto != proto {
		if ps := proto.shape; ps != nil && ps.unique {
			if k := ps.protoRoot(); k != nil && k.rootClass == ctorRootClass && k.tree == t && k.proto == proto {
				return k, own
			}
		}
	}
	own = t.ctorRoot(fd, proto)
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
// root, which has nothing to settle: what fd's body names.
//
//go:noinline
func firstRoom[_ any](root *shape, fd *funcData) int {
	n := int(fd.closure.fn.ThisProps)
	if root == nil {
		return n
	}
	if fd.ctorKind == ctorDerived {
		// Its object is made before super() runs the parent's body, for
		// both to fill.
		for c := fd.superCtor(); c != nil && n < maxRoom; {
			if c = c.proto(); c == nil {
				break
			}
			p := c.fn()
			if p == nil || p.closure == nil {
				break
			}
			n += int(p.closure.fn.ThisProps)
			if p.ctorKind != ctorDerived {
				break
			}
		}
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
func (o *Object) written(i int32, v Value) {
	if s := o.shape; s.unique && s.side != nil {
		writtenSlow[struct{}](o, i, v)
	}
}

// writtenSlow is written's for the few layouts that may be either's: an
// object's own, with a side, as a pristine one (armObject) and a global
// object's have. A shared layout may have a side too, of the code that
// relies on it (inside), and is neither.
//
//go:noinline
func writtenSlow[_ any](o *Object, i int32, v Value) {
	s := o.shape
	s.pristine = false
	if s.side != nil && s.side.globals != nil {
		globalWritten(o, i, v)
	}
}

// redefined is written for a property at position i of o that is about to be
// defined again: a binding there varies from now on whatever it has. One
// deleted is told by the object's flags (tombstone), a pristine object's
// layout being replaced (layoutChanged).
func (o *Object) redefined(i int32) {
	if s := o.shape; s.unique && s.side != nil {
		redefinedSlow[struct{}](o, i)
	}
}

// redefinedSlow is writtenSlow for redefined.
//
//go:noinline
func redefinedSlow[_ any](o *Object, i int32) {
	s := o.shape
	s.pristine = false
	if s.side != nil && s.side.globals != nil {
		globalRedefined(o, i)
	}
}

// remember is s, marked as kept by a cache, for the cache to keep: counted
// against its parent's fanout the first time (keptOut), and put back in the
// tree if a sweep had dropped it (rememberSlow).
func remember(s *shape) *shape {
	if verifyShapes && s != nil && s.loose && s.unique {
		// Of one object, changed in place under whatever keeps it. A loose
		// template, which its objects leave to change, may be kept.
		panic("vm: a layout that changes in place is kept")
	}
	if s != nil && s.marks&(shapeSeen|shapeDropped) != shapeSeen {
		rememberSlow[struct{}](s)
	}
	return s
}

// rememberObj is remember of o's layout, o moved off a layout a sweep
// dropped first (undrop): what every place that keeps an object's own
// layout keeps.
func rememberObj(o *Object) *shape {
	o.undrop()
	return remember(o.shape)
}

// undrop moves o off a layout a sweep dropped, to the one the tree holds
// for its keys (canonicalShape): before anything keeps o's layout, so that
// nothing keeps a dropped one.
func (o *Object) undrop() {
	if s := o.shape; s != nil && s.marks&shapeDropped != 0 {
		undropSlow[struct{}](o)
	}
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
	// for an index (tableMayHaveIndex), and shapeIndexKey that one of them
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
	// (firstTransition).
	shapeLent
)

// seen reports whether a cache has remembered s (shapeSeen).
func (s *shape) seen() bool { return s.marks&shapeSeen != 0 }

// newUniqueShape makes a shape of its own for an object of the given keys,
// keeping its index.
func newUniqueShape(t *shapeTree, proto *Object, keys []propKey, index *propIndex) *shape {
	u := &shape{tree: t, proto: proto, unique: true, n: int32(len(keys)), keys: keys, index: index}
	if t != nil {
		u.num = t.nextNum()
	}
	return u
}

// newLooseShape makes a loose shape of its own for an object of the given
// keys.
func newLooseShape(proto *Object, keys []propKey) *shape {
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
func (o *Object) cacheShape() *shape {
	if s := o.shape; s != nil && !s.loose {
		return s
	}
	return nil
}

// cacheTree is the tree of the object's shape as a cache may remember it: nil
// for none, for a loose one, and for one of a kind that is in no tree, which a
// dictionary grown past the keys a table scans is given (shapeAdded).
func (o *Object) cacheTree() *shapeTree {
	if s := o.cacheShape(); s != nil {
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
		return w.Value()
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
func (o *Object) shapeIndex() *propIndex {
	if s := o.shape; s != nil {
		return s.index
	}
	return nil
}

// shapeAdded brings the object's shape up to the property just appended to its
// table, whose value is the last of vals.
func (o *Object) shapeAdded(k propKey) {
	if o.flags&objElemsWatched != 0 && k.key.IsIndex() {
		elemsBroken[struct{}](o)
	}
	s := o.shape
	n := int(o.valn)
	if s == nil {
		// A first property of an object with no prototype, which has no
		// layout until it has one (rootFor): no tree to join, and a layout
		// no cache will see holds the keys.
		o.shape = newLooseShape(nil, append(make([]propKey, 0, max(n, 2)), k))
		if n > linearScanLimit {
			o.buildIndex()
		}
		return
	}
	if s.loose {
		if !s.unique {
			// A template: the object's own copy, then its key.
			s = newLooseShape(s.proto, append(s.keys[:s.n:s.n], k))
			o.shape = s
		} else {
			s.keys = append(s.keys[:s.n], k)
			s.n = int32(n)
		}
		if s.index != nil && !s.borrowed {
			s.index.add(k.key, int32(n-1))
		} else if s.index != nil || n > linearScanLimit {
			// A table that needs an index of its own: no tree to join, but a
			// layout a cache may remember, as one of a kind.
			s.loose = false
			o.buildIndex()
		}
		return
	}
	if s.unique {
		s.protoChanged()
		if s.seen() && (s.tree == nil || !s.tree.building) {
			// A new identity, so that what was cached of the old one misses.
			ns := newUniqueShape(s.tree, s.proto, s.keys[:s.n], s.index)
			// The prototype's roots and side go with its layout (passSide).
			ns.borrowed, ns.parent = s.borrowed, s.protoRoot()
			ns.side, s.side = s.side, nil
			s = ns
			o.shape = s
		}
		s.keys = append(s.keys[:s.n], k)
		s.n = int32(n)
		if s.index != nil && !s.borrowed {
			s.index.add(k.key, int32(n-1))
		} else if s.index != nil || n > linearScanLimit {
			// A borrowed index is the layout's, which has no such key: the
			// object's own is made of its table.
			o.buildIndex()
		}
		return
	}
	if s.tree.keyed == o && int(s.n) >= fastPropertiesSoftLimit && int(s.n) >= fastPropertiesSoftLimit+int(s.root().slack) {
		// A keyed store's past the soft limit: a dictionary, as V8's
		// TooManyFastProperties has it, rather than a chain of layouts
		// for each set of keys a program makes up.
		s.tree.stats.Dictionary++
		o.shape = newUniqueShape(s.tree, s.proto, append(s.keys[:s.n:s.n], k), nil)
		o.buildIndex()
		return
	}
	if c := s.child(shapeEdge(k)); c != nil {
		o.shape = c
		o.noteApart(apartGrown)
		if n > linearScanLimit && c.index == nil {
			// The objects of this shape all have this layout, so the index
			// built from this one is theirs.
			o.buildIndex()
		}
		return
	}
	o.shape = newUniqueShape(s.tree, s.proto, append(s.keys[:s.n:s.n], k), nil)
	if n > linearScanLimit {
		o.buildIndex()
	}
}

// transition is the shape the object's would become with key added with the
// given attributes, where its layout is shared and was last extended so -- the
// common case of objects built alike -- or nil. A transition out of a layout
// is for a key the layout does not have, so the object does not have it.
func (o *Object) transition(key Atom, flags propFlags) *shape {
	if s := o.shape; s != nil && s.next != nil && s.nextEdge() == (shapeEdge{key, flags}) {
		return s.next
	}
	return nil
}

// appendTransition appends the value of a property the object is known not
// to have, giving it the shape transition found for it, which has its key.
func (o *Object) appendTransition(v Value, next *shape) {
	if int(o.valn) == int(o.valc) {
		o.outgrowProps()
		if !next.apart {
			markApart[struct{}](next, apartGrown)
		}
	}
	o.putVal(v)
	o.shape = next
	if next.index == nil && int(o.valn) > linearScanLimit {
		o.buildIndex()
	}
	if verifyShapes {
		checkShape(o)
	}
}

// layoutChanged gives the object a layout of its own before its table changes
// other than by an append -- a property deleted or moved, an attribute changed
// -- so that no cache takes it for what it was, and so that its keys are its
// own to change. The index is kept, which the change then keeps up to date.
func (o *Object) layoutChanged() {
	s := o.shape
	if s == nil {
		return
	}
	if o.flags&objGlobalBindings != 0 && s.tree != nil && !s.tree.building {
		s.tree.globalEpoch++
	}
	s.protoChanged()
	if s.loose {
		if !s.unique {
			o.shape = newLooseShape(s.proto, slices.Clone(s.keys[:s.n]))
			o.shape.index = s.index
			o.shape.borrowed = s.index != nil
		}
		return
	}
	if s.unique && !s.seen() {
		// No cache has remembered the layout, so none can take it for what
		// it was: it changes in place.
		if s.index == nil && int(o.valn) > linearScanLimit {
			o.buildIndex()
		}
		return
	}
	index := s.index
	keys := s.keys[:s.n]
	if !s.unique {
		// A shared layout's keys are not the object's to change.
		keys = slices.Clone(keys)
	}
	ns := newUniqueShape(s.tree, s.proto, keys, index)
	// A shared index is the layout's, which this object is leaving: it
	// borrows it rather than copying it, its table's positions being the
	// layout's until it adds a key (see borrowed).
	ns.borrowed = s.borrowed || !s.unique && index != nil
	if s.unique {
		// A prototype's cell and users go with its layout, and so do the
		// roots of the objects it is the prototype of.
		passSide[struct{}](ns, s)
	}
	o.shape = ns
	if index == nil && int(o.valn) > linearScanLimit {
		o.buildIndex()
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
	p1, p2 *Object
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
	// Its shape proves the inherited Symbol.hasInstance is immutable; the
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
}

// siteSlot is propCache.instanceProto's: a position in a table plus one, 0
// for none, or siteOwnNames.
type siteSlot uint16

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
	if n.shape != nil && n.p1 == nil && n.cell == nil && !n.getter && n.next == nil {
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
	*c = n
	c.poly = poly
}

// fillCache makes c n (refill), a site's fill, what c learns by it counted
// with the JIT's feedback on (jitFillCache).
func (r *Runtime) fillCache(c *propCache, n propCache, jit bool) {
	if jitBuilt && r.jitOn() {
		r.jitFillCache(c, n, jit)
		return
	}
	c.refill(n, jit)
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
// read of o, or nil: a site whose objects are of a few shapes in turn --
// a list's two node classes -- reads each from its entry, rather than
// filling again at each, which had counted as a fill each time, the site
// giving up its cache (maxCacheFills) after sixteen.
func (c *propCache) polyEntry(o *Object) (*propCache, *Object) {
	if p := c.poly; p != nil {
		for i := range p.n {
			e := &p.entries[i]
			if h := e.holder(o); h != nil {
				return e, h
			}
		}
	}
	return nil, nil
}

// cachedProp is a property read of o that its cache answers. It reports false
// for anything else, which is left to getValueProp, having filled the cache
// for the next read where it can.
func (r *Runtime) cachedProp(c *propCache, o *Object, key Atom) (Value, bool) {
	if h := c.holder(o); h != nil {
		if verifyShapes {
			r.verifyPropCache(o, h, c, key)
		}
		return h.vals()[c.idx], true
	}
	if c.shape == dictShape {
		if v, ok := r.dictRead(c, o, key); ok {
			return v, true
		}
	}
	if c.fills >= maxCacheFills {
		return r.sharedProp(o, key, true)
	}
	if e, h := c.polyEntry(o); e != nil && !e.getter {
		if verifyShapes {
			r.verifyPropCache(o, h, e, key)
		}
		return h.vals()[e.idx], true
	}
	r.fillPropCache(c, o, key, false)
	return Undefined, false
}

// cachedGet is cachedProp for OpGetProp, whose cache may also remember an
// accessor: a hit on one calls the getter, with o as this, as a call from the
// interpreter's loop is made. A class's getter is read as often as a field.
// It reports false for anything the cache does not answer, which is left to
// getValueProp, and an error only with true.
func (r *Runtime) cachedGet(c *propCache, o *Object, key Atom) (Value, bool, error) {
	if h := c.holder(o); h != nil {
		v := h.vals()[c.idx]
		if !c.getter {
			if verifyShapes {
				r.verifyPropCache(o, h, c, key)
			}
			return v, true, nil
		}
		if verifyShapes {
			checkShape(o)
			checkShape(h)
			if k := h.shape.keys[c.idx]; k.key != key || k.flags&propAccessor == 0 {
				panic("property cache's accessor is not where it was for " + r.atoms.name(key))
			}
		}
		a := v.accessorPair()
		if a == nil || a.getter == nil {
			return Undefined, true, nil
		}
		v, err := r.callDirect(Obj(a.getter), Obj(o), nil)
		return v, true, err
	}
	if c.shape == dictShape {
		if v, ok := r.dictRead(c, o, key); ok {
			return v, true, nil
		}
	}
	if c.fills >= maxCacheFills {
		// A site that has given up: the runtime's cache answers, which
		// has what its own entries had too.
		v, ok := r.sharedProp(o, key, true)
		return v, ok, nil
	}
	if e, h := c.polyEntry(o); e != nil {
		v := h.vals()[e.idx]
		if !e.getter {
			if verifyShapes {
				r.verifyPropCache(o, h, e, key)
			}
			return v, true, nil
		}
		a := v.accessorPair()
		if a == nil || a.getter == nil {
			return Undefined, true, nil
		}
		v, err := r.callDirect(Obj(a.getter), Obj(o), nil)
		return v, true, err
	}
	r.fillPropCache(c, o, key, true)
	return Undefined, false, nil
}

// own is the value of the property the cache says o has itself: o is of the
// shape it remembers, and the property is its own and holds data. The shape
// settles the layout and the attributes, so the value is where the cache
// says. It is small enough to be inlined where a read is made, and asks
// less than scanning even a small table.
func (c *propCache) own(o *Object) (Value, bool) {
	if o.shape == c.ownShape {
		return o.vals()[c.idx], true
	}
	return Undefined, false
}

// noteOwn remembers a plain own property a read found at index i of o's
// table, for own to answer the next object of its shape -- unless the site
// has met too many shapes to keep trying.
func (r *Runtime) noteOwn(c *propCache, o *Object, i int32) {
	o.undrop()
	if s := o.shape; c.fills < maxCacheFills && s != nil && (s.unique || s.loose) && dictSite(c, o) {
		// A site meeting dictionary objects remembers them all (dictShape),
		// rather than each one's layout until it gives up.
		if c.shape != dictShape {
			r.fillCache(c, propCache{shape: dictShape, idx: -1, fills: c.fills + 1}, false)
		}
		return
	}
	if c.fills < maxCacheFills && o.cacheShape() != nil {
		// Native code searches a small object's own table itself.
		r.fillCache(c, propCache{shape: rememberObj(o), idx: i, fills: c.fills + 1}, false)
		return
	}
	if s := o.cacheShape(); c.fills >= maxCacheFills && s != nil && o.class == ClassObject {
		// A site that has given up remembers it in its own table (megaOwn).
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

// ownScan is a plain own property of an ordinary object's small table, which
// the cache then remembers for objects of o's shape -- unless one of the
// site's other entries (poly) already does, which answers.
func (r *Runtime) ownScan(c *propCache, o *Object, key Atom) (Value, bool) {
	if p := c.poly; p != nil {
		if c.fills < maxCacheFills {
			if e, h := c.polyEntry(o); h == o && !e.getter {
				return o.vals()[e.idx], true
			}
		} else if m := p.mega; m != nil && m.own != nil {
			if s := o.shape; s != nil && o.class == ClassObject {
				ways := (*[megaWays]megaEntry)(m.own[megaSet(s):])
				for i := range ways {
					if ways[i].shape == s {
						return o.vals()[ways[i].idx], true
					}
				}
			}
		}
	}
	v, i, ok := plainOwnAt(o, key)
	if ok {
		r.noteOwn(c, o, i)
	}
	return v, ok
}

// holder is the object the cache says has the property for o, or nil if o is
// not what the cache remembers.
func (c *propCache) holder(o *Object) *Object {
	if o.shape != c.shape {
		return nil
	}
	// o's layout says its prototype, p1, and each holder's the next: a
	// layout a cache remembers is given a new identity for a new prototype
	// (setProto), and a shared one never has another.
	if c.cell != nil {
		// Past two prototypes, or nowhere (absentHolder): the chain from o's
		// prototype up as it was (protoCell).
		if !c.cell.valid {
			return nil
		}
		if verifyShapes {
			verifyChain[struct{}](o.proto(), c.cell)
		}
		return c.p2
	}
	p := c.p1
	if p == nil {
		return o
	}
	if p.shape != c.s1 {
		return nil
	}
	q := c.p2
	if q == nil {
		return p
	}
	if q.shape != c.s2 {
		return nil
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
	p1, p2 *Object
	s1, s2 *shape
	cell   *protoCell
	key    Atom
	idx    int32
}

// holder is propCache.holder of the entry's fields, for o of its shape.
func (e *sharedEntry) holder(o *Object) *Object {
	// The caller has found o of the entry's layout, which says its
	// prototype, as propCache.holder's does.
	if e.cell != nil {
		if !e.cell.valid {
			return nil
		}
		if verifyShapes {
			verifyChain[struct{}](o.proto(), e.cell)
		}
		return e.p2
	}
	p := e.p1
	if p == nil {
		return o
	}
	if p.shape != e.s1 {
		return nil
	}
	q := e.p2
	if q == nil {
		return p
	}
	if q.shape != e.s2 {
		return nil
	}
	return q
}

// sharedProp is cachedProp for a read whose own cache has given up, answered
// by the realm's shared cache, and filling it. named says that the read's
// site names key, o.x, rather than computing it, o[k] (fillCacheOf).
func (r *Runtime) sharedProp(o *Object, key Atom, named bool) (Value, bool) {
	s := r.ensureShape(o)
	if s == nil || key.IsIndex() || o.flags&objPolyProto != 0 || r.dictObject(o) {
		// Or a layout that says nothing of its prototype, or a
		// dictionary's of its own, which no entry would meet again.
		return Undefined, false
	}
	if r.shared == nil {
		r.sharedMade()
	}
	// The shape and the key mixed by a multiplication, whose top bits are
	// the index: the shapes of a hierarchy are allocated near each other,
	// and their low bits, with a key's, collided in a cache of pairs.
	mix := (s.number() ^ uint64(key)<<24) * 0x9e3779b97f4a7c15
	i := uintptr(mix>>(64-sharedCacheBits)) &^ 1
	e := &r.shared[i]
	if e.shape == s && e.key == key {
		if h := e.holder(o); h != nil {
			return h.vals()[e.idx], true
		}
	}
	f := &r.shared[i+1]
	if f.shape == s && f.key == key {
		if h := f.holder(o); h != nil {
			return h.vals()[f.idx], true
		}
	}
	// A cache of a site's kind, which remembers a key found past two
	// prototypes or nowhere by the chain's cell (fillChainCache): a read
	// of what objects of many layouts have not -- a props object's ref,
	// which a render reads of every element -- found its way up each
	// time.
	c := propCache{shape: noShape, ownShape: noShape}
	learns := r.jitLearnsNow()
	r.fillCacheOf(&c, o, key, false, named)
	r.jitLearnsBack(learns)
	if c.fills == 0 {
		return Undefined, false
	}
	h := c.holder(o)
	if verifyShapes {
		r.verifyPropCache(o, h, &c, key)
	}
	// The new entry goes first in its pair, the one there moving second
	// and the second's leaving, as V8's stub cache retires its primary
	// entry to its secondary table (stub-cache.cc 98-117): of two keys of
	// one pair each keeps an entry, whatever is filled between their reads.
	// An entry of the shape and the key that answers no more is replaced
	// where it is. One turn for the whole cache, which every fill flipped,
	// had given two keys filled an even number of fills apart the same
	// entry of their pair, each read replacing the other's for good.
	if !(e.shape == s && e.key == key) {
		*f = *e
	}
	*e = sharedEntry{shape: c.shape, p1: c.p1, p2: c.p2, s1: c.s1, s2: c.s2, cell: c.cell, key: key, idx: c.idx}
	return h.vals()[c.idx], true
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
	up         [deepAddDepth]*Object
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
func (r *Runtime) deepStore(o *Object, key Atom, v Value) bool {
	s, t := o.shape, r.deep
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
	if e == nil || o.flags&objExtensible == 0 {
		return false
	}
	p := o.proto()
	for i := range int(e.n) {
		if p != e.up[i] || p.shape != e.shapes[i] {
			return false
		}
		p = p.proto()
	}
	if p != nil {
		return false
	}
	if verifyShapes {
		r.verifyStoreCache(&propCache{shape: s, next: e.next}, o, key)
	}
	o.appendTransition(v, e.next)
	return true
}

// fillDeepStore remembers in the realm's cache of additions the addition
// of key a write just made to o, of shape before then, if it took a shared
// transition along a chain of up to deepAddDepth prototypes none of which
// intercepts it -- what fillStoreCache requires of a site's.
func (r *Runtime) fillDeepStore(o *Object, before *shape, key Atom) {
	const plain = propAccessor | propPrivate | propDeleted | propUninit
	next := o.shape
	if before.unique || next == nil || next == before || next.unique || next.loose || next.parent != before ||
		next.key != key || next.flags&(plain|propWritable) != propWritable || o.flags&objPolyProto != 0 {
		// Or o's prototype is in its table: one no other object has had,
		// which no entry would meet again (polyproto.go).
		return
	}
	var e deepAdd
	for p := o.proto(); p != nil; p = p.proto() {
		if e.n == deepAddDepth {
			return
		}
		if r.ensureProtoShape(p) == nil || !shapeClass(p.class) || p.synthesizes(key) || !passesWrite(p, key) {
			return
		}
		e.up[e.n], e.shapes[e.n] = p, rememberObj(p)
		e.n++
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

// synthesizes reports whether o answers a key itself, before its table: an
// array its length; a function its caller and its prototype, and its name
// and length while they are no properties of its table (funcData's
// propsMaterialized). A function that has made those two is as any object
// is for them, one of them deleted included: its layout says it has them, or
// is its own (deleteOwn), so that what a cache remembers of its layout is
// never met by a function that still answers them itself.
func (o *Object) synthesizes(key Atom) bool {
	switch o.class {
	case ClassArray:
		return key == atomLength
	case ClassFunction:
		switch key {
		case atomLength, atomName:
			fd := o.fn()
			return fd == nil || !fd.propsMaterialized
		case atomPrototype, atomCaller:
			return true
		}
	}
	return false
}

// fillScratch is fillPropCache for a cache of no site's -- one a
// question of the JIT's or a runtime's shared cache fills to learn where
// o has key -- whose learning teaches no function anything
// (jitLearnsBack).
func (r *Runtime) fillScratch(c *propCache, o *Object, key Atom, accessors bool) {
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
func (r *Runtime) fillPropCache(c *propCache, o *Object, key Atom, accessors bool) {
	r.fillCacheOf(c, o, key, accessors, true)
}

// fillCacheOf is fillPropCache for a read whose site names key (named), or
// one that computes it. What a read finds up o's chain, or nowhere, is put
// in the JIT's megamorphic cache too (jitNoteChainRead), but not a computed
// key's: native code probes that cache for the names its sites have alone,
// and a program that looks every word it meets up in a table of the few it
// knows filled the cache with the others, where they pushed out what sites
// do read.
func (r *Runtime) fillCacheOf(c *propCache, o *Object, key Atom, accessors, named bool) {
	o.undrop()
	if c.fills >= maxCacheFills || key.IsIndex() {
		return
	}
	if r.dictObject(o) && dictSite(c, o) {
		r.fillDictCache(c, o, key, c.fills+1)
		return
	}
	if o.class == ClassTypedArray {
		// A typed array's method or property its prototypes answer,
		// which no cache holds: noted for the JIT's code
		// (jitNoteDeepRead), as a read past what a cache holds is, so
		// that code compiled for the site reads it natively from the
		// first, as V8's feedback names a typed array's map at a load.
		// Each such site had been learned at a deoptimization of its
		// own: a function calling eight of a BigInt64Array's methods,
		// one a run.
		if jitBuilt && r.jitOn() {
			r.jitNoteDeepRead(c, o, key)
		}
		return
	}
	if r.ensureShape(o) == nil {
		return
	}
	var up [2]*Object
	h := o
	for depth := 0; ; depth++ {
		if h.cacheShape() == nil || !shapeClass(h.class) || h.synthesizes(key) && (depth != 0 || !ownProto(h, key)) {
			return
		}
		if i := h.findOwn(key); i >= 0 {
			flags := h.shape.keys[i].flags
			getter := flags&propAccessor != 0
			if flags&(propPrivate|propDeleted|propUninit) != 0 || getter && !accessors {
				return
			}
			n := propCache{shape: rememberObj(o), idx: i, fills: c.fills + 1, getter: getter}
			if depth >= 1 {
				n.p1, n.s1 = up[0], rememberObj(up[0])
			}
			if depth == 2 {
				n.p2, n.s2 = up[1], rememberObj(up[1])
			}
			r.fillCache(c, n, jitBuilt && r.jitOn())
			if getter && depth == 0 && jitBuilt && r.jitOn() {
				// The getter the entry names no object to read from,
				// noted for the JIT's code.
				jitNoteOwnAccessor(c, o, i, false)
			}
			return
		}
		if depth == 0 && o.flags&objPolyProto != 0 {
			// o's layout does not say its prototype (polyproto.go): an
			// entry for objects of no layout's, which names the prototype
			// and checks it, as a dictionary's does (dictRead) -- a
			// singleton made on a prototype of its own, read in a loop, is
			// read through it; one made on a fresh prototype each time
			// misses it as it missed every entry on main. Only a site's
			// first such entry is made, and counts as no fill: a site
			// meeting a fresh prototype each time keeps its first rather
			// than making one for each. A cache of no site's (the
			// realm's shared one, the JIT's) keeps none. Each miss after
			// it, a fill refused, counts as one: a site whose misses no
			// entry can hold moves on to giving up (maxCacheFills), as an
			// inline cache's every miss that reaches the runtime moves its
			// state on, where it had stayed with its first entry for good
			// -- and its code, the baseline tier's, kept probing it and
			// missing into the handler.
			if c.shape != nil && c.shape != dictShape {
				r.fillDictCache(c, o, key, c.fills)
			} else if c.shape == dictShape {
				r.countFill(c)
			}
			return
		}
		if depth == 2 || h.proto() == nil {
			// The chain's cell first, which gives each prototype on it a
			// layout of its own, so that the JIT notes the layouts the
			// chain keeps.
			r.fillChainCache(c, o, h, depth, key, named)
			if depth == 2 && h.proto() != nil && jitBuilt && r.jitOn() {
				// Deeper than the cache holds: noted for the JIT's code.
				r.jitNoteDeepRead(c, o, key)
			}
			return
		}
		h = h.proto()
		if named {
			r.settleOwnNames(h, key)
		}
		r.ensureProtoShape(h)
		up[depth] = h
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
func (r *Runtime) settleOwnNames(h *Object, key Atom) {
	if h.class == ClassFunction && (key == atomName || key == atomLength) {
		r.materializeFunctionProp(h, key)
	}
}

// ownProto reports whether key is the prototype a function o has made in
// its table, which its layout then says it has: synthesized for a
// function that still owes it (funcData's protoPending), whose read makes
// it, and an own data property from then on, which a cache remembers as
// any other -- a read of F.prototype for each of Class.create's classes, or
// each component a render meets, had gone the long way every time.
func ownProto(o *Object, key Atom) bool {
	if key != atomPrototype || o.class != ClassFunction {
		return false
	}
	if fd := o.fn(); fd == nil || fd.protoPending {
		return false
	}
	return o.findOwn(key) >= 0
}

// maxChainDepth bounds how far up a read's cache follows a prototype chain
// for a property (fillChainCache).
const maxChainDepth = 32

// fillChainCache remembers a read of key on o found past its second
// prototype, or found nowhere, h being the last object the read's walk
// looked in, depth up: by the validity cell of o's prototype chain, as
// V8's loads of a property up a long chain, or of one nothing has, check
// one cell rather than each holder (protoCell).
func (r *Runtime) fillChainCache(c *propCache, o *Object, h *Object, depth int, key Atom, named bool) {
	o.undrop()
	if c.shape == nil {
		// A cache of no site's, which the JIT fills to learn o's layout,
		// learning a deep read its own way (jitDeepReadOf).
		return
	}
	holder := absentHolder
	idx := int32(0)
	for h.proto() != nil {
		if depth++; depth > maxChainDepth {
			return
		}
		h = h.proto()
		if named {
			r.settleOwnNames(h, key)
		}
		r.ensureProtoShape(h)
		if h.cacheShape() == nil || !shapeClass(h.class) || h.synthesizes(key) {
			return
		}
		if i := h.findOwn(key); i >= 0 {
			if h.shape.keys[i].flags&(propAccessor|propPrivate|propDeleted|propUninit) != 0 {
				return
			}
			holder, idx = h, i
			break
		}
	}
	// A site whose objects of other shapes have the property keeps their
	// entry among its others (refill's notePoly) as it takes this one, as
	// V8's polymorphic cache keeps both maps: a read of a key an object of
	// one shape has and of another has not -- a props object's key, an
	// element's $$typeof met on an array -- had gone the long way at every
	// object of the second.
	cell := r.chainCell(o.proto())
	if cell == nil {
		return
	}
	n := propCache{shape: rememberObj(o), idx: idx, fills: c.fills + 1, p1: o.proto(), p2: holder, cell: cell}
	r.fillCache(c, n, false)
	if named && jitBuilt && r.jitOn() {
		r.jitNoteChainRead(o, key)
	}
}

// setPropCached is setValueProp for an object, with the site's cache: a write
// the cache answers is done here, and anything else is done as usual and then
// remembered where it can be.
func (r *Runtime) setPropCached(c *propCache, o *Object, key Atom, v Value, strict bool) error {
	o.undrop()
	if s := o.shape; s == c.shape {
		if done, err := r.storeCached(c, o, key, v); done {
			return err
		}
	}
	if p := c.poly; p != nil && o.shape != nil {
		// The site's entries for its other shapes (poly).
		for i := range p.n {
			if e := &p.entries[i]; e.shape == o.shape {
				if done, err := r.storeCached(e, o, key, v); done {
					return err
				}
			}
		}
	}
	if c.shape == dictShape && r.dictObject(o) {
		// An entry for dictionary objects: a plain writable property the
		// object has, written in its table (dictShape).
		if i := o.findOwn(key); i >= 0 && o.shape.keys[i].flags&(propAccessor|propPrivate|propDeleted|propUninit|propWritable) == propWritable {
			o.written(i, v)
			o.vals()[i] = v
			return nil
		}
	}
	gaveUp := c.fills >= maxCacheFills
	if gaveUp && o.class == ClassObject && o.shape != nil {
		// A write of a plain writable property the object has, at a site
		// that has given up: made in its table, found by its layout --
		// ast.type = null over Typescript's AST nodes of every class, which
		// had been setProp's whole walk.
		if i := o.findOwn(key); i >= 0 && o.shape.keys[i].flags&(propAccessor|propPrivate|propDeleted|propUninit|propWritable) == propWritable {
			o.written(i, v)
			o.vals()[i] = v
			return nil
		}
		if o.flags&objPolyProto != 0 {
			// A prototype kept in the object is not part of its shape.
			// fillDeepStore keeps no transition for such a receiver.
			_, err := r.setProp(o, key, v, Obj(o), strict)
			return err
		}
	}
	if gaveUp && !key.IsIndex() && r.deepStore(o, key, v) {
		return nil
	}
	before := o.shape
	if !gaveUp && (before == nil || before.loose) {
		before = storeShape[struct{}](r, o, key)
	}
	if _, err := r.setProp(o, key, v, Obj(o), strict); err != nil {
		return err
	}
	if before != nil && !key.IsIndex() && shapeClass(o.class) && !o.synthesizes(key) {
		if gaveUp {
			r.fillDeepStore(o, before, key)
			return nil
		}
		if r.dictObject(o) && dictSite(c, o) {
			if i := o.findOwn(key); i >= 0 && o.shape.keys[i].flags&(propAccessor|propPrivate|propDeleted|propUninit|propWritable) == propWritable {
				r.fillCache(c, propCache{shape: dictShape, idx: -1, fills: c.fills + 1}, false)
			}
			return nil
		}
		if o.shape == before && r.fillSetterCache(c, o, key, before) {
			return nil
		}
		if fillStoreAt(r, c, o, before, key) {
			// A write no cache holds -- an addition past a chain no cell
			// can be kept for -- counts as a fill too, so that the site
			// gives up asking: it had walked the chain again at every write,
			// after the write's own walk.
			r.countFill(c)
		}
	}
	return nil
}

// storeCached is the write of v to o's key that entry c of a write site
// answers, o being of c's shape: a plain writable property o has, a setter
// its prototypes have, or an addition along c's transition. It reports
// whether it made the write.
func (r *Runtime) storeCached(c *propCache, o *Object, key Atom, v Value) (bool, error) {
	if c.next == nil {
		if verifyShapes {
			checkShape(o)
		}
		o.vals()[c.idx] = v
		return true, nil
	}
	if c.next == setterNext {
		return r.cachedSetter(c, o, key, v)
	}
	// adds's test, an entry of a chain longer than an entry holds
	// (fillChainStore) answered by the chain's cell.
	if o.flags&objExtensible != 0 && (c.p1 == nil || c.p1.shape == c.s1 || c.cell != nil && c.cell.valid) &&
		(c.p2 == nil || c.p2.shape == c.s2) {
		if verifyShapes {
			r.verifyStoreCache(c, o, key)
		}
		o.appendTransition(v, c.next)
		return true, nil
	}
	return false, nil
}

// adds reports whether the property a write cache says is added may be
// added to o, which has the shape the cache remembers: o is extensible, and
// its prototype chain is the one found to have no setter or read-only
// property of the name to intercept the write. The layouts say the chain:
// o's its prototype, p1, p1's p2, and p2's none (propCache.holder).
func (c *propCache) adds(o *Object) bool {
	return o.flags&objExtensible != 0 && (c.p1 == nil || c.p1.shape == c.s1) && (c.p2 == nil || c.p2.shape == c.s2)
}

// verifyStoreCache checks a write the cache answers for o, of key, in a build
// with the quickjs_verify tag: o's layout is its shape's, and nothing up its
// prototype chain intercepts an addition of the name.
func (r *Runtime) verifyStoreCache(c *propCache, o *Object, key Atom) {
	checkShape(o)
	if c.next == nil {
		if k := o.shape.keys[c.idx]; k.key != key || k.flags&(propAccessor|propPrivate|propDeleted|propUninit|propWritable) != propWritable {
			panic("write cache's property is not a plain writable " + r.atoms.name(key))
		}
		return
	}
	for p := o.proto(); p != nil; p = p.proto() {
		checkShape(p)
		if !passesWrite(p, key) {
			panic("write cache adds " + r.atoms.name(key) + " past a prototype that intercepts it")
		}
	}
}

// cachedData is a read of o's key that its cache answers with a plain data
// property, for a read that may not call a getter: an accessor's entry,
// which cachedGet keeps, is no answer. A cache that has given up leaves the
// read to the realm's shared cache, as cachedGet's does. It reports false
// for anything else, and fills nothing of the site's, but may forget its
// entry for dictionary objects (dictRead), a learning its caller tells
// (regFilled) where o may keep its prototype in its table.
func (r *Runtime) cachedData(c *propCache, o *Object, key Atom) (Value, bool) {
	if h := c.holder(o); h != nil {
		if c.getter {
			return Undefined, false
		}
		if verifyShapes {
			r.verifyPropCache(o, h, c, key)
		}
		return h.vals()[c.idx], true
	}
	if c.shape == dictShape {
		if v, ok := r.dictRead(c, o, key); ok {
			return v, true
		}
	}
	if e, h := c.polyEntry(o); e != nil && !e.getter {
		if verifyShapes {
			r.verifyPropCache(o, h, e, key)
		}
		return h.vals()[e.idx], true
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
func (r *Runtime) ensureShape(o *Object) *shape {
	s := o.shape
	if !shapeClass(o.class) || r.shapes.building {
		return o.cacheShape()
	}
	switch {
	case s == nil:
		o.shape = r.shapes.root(o.class)
	case s.loose && s.generic && o.valn == 0:
		// The template of a prototype in no tree, whose objects join the
		// runtime's once a cache meets one (rootIn).
		o.shape = rootIn(r.shapes, o.class, s.proto)
	}
	return o.cacheShape()
}

// storeShape is the shape of o, which has none or a loose one, as a write of
// key to o is about to be made that a site's cache may remember: ensureShape's
// for an object of an empty table, and, for a property o has already, one of
// its own that a cache may remember (ensureProtoShape), which an object of a
// class other than an ordinary one's -- those a cache remembers as
// dictionaries (dictSite) -- is given once, so that a loop writing it is
// answered by the cache and by the JIT's code. An addition leaves the loose
// shape, which it and a deletion then change in place, and is remembered by
// no cache (fillStoreCache). A site that meets a new object of a loose shape
// at each write gives up, and gives no more of them a shape.
//
//go:noinline
func storeShape[_ any](r *Runtime, o *Object, key Atom) *shape {
	s := o.shape
	if s == nil || s.generic {
		return r.ensureShape(o)
	}
	if o.class != ClassObject && shapeClass(o.class) && !key.IsIndex() && o.findOwn(key) >= 0 {
		if s := r.ensureProtoShape(o); s != nil {
			return s
		}
	}
	return s
}

// ensureProtoShape is ensureShape for an object a cache meets as a prototype.
// One that has a loose shape got its first property while its own prototype
// had none -- as %MapIteratorPrototype% did, made in the realm before
// %IteratorPrototype% was filled in -- and is given a layout a cache may
// remember, of its own, which changes with its table, so that the methods on
// it can be remembered. A receiver is not, but by a write of a
// property it has already (storeShape): an object with a loose shape, such
// as one with a null prototype used as a dictionary, would then pay for a new
// layout at every key added to it.
func (r *Runtime) ensureProtoShape(o *Object) *shape {
	if o.flags&objPolyProto != 0 {
		depoly[struct{}](o)
	}
	if s := o.shape; s != nil && s.loose && shapeClass(o.class) && !r.shapes.building {
		return keptShape[struct{}](r, o)
	}
	return r.ensureShape(o)
}

// keptShape gives o, of a loose shape, one of its own of the same keys that
// a cache may remember, and returns it.
//
//go:noinline
func keptShape[_ any](r *Runtime, o *Object) *shape {
	s := o.shape
	keys := s.keys[:s.n]
	if !s.unique {
		keys = slices.Clone(keys)
	}
	ns := newUniqueShape(r.shapes, s.proto, keys, s.index)
	ns.borrowed = s.borrowed || !s.unique && s.index != nil
	if s.unique {
		// As passSide; s, loose, is in no cache, and is garbage.
		ns.parent, ns.side = s.protoRoot(), s.side
	}
	o.shape = ns
	return ns
}

// passesWrite reports whether a prototype lets an assignment of key to an
// object inheriting from it add the property to the object: it has no such
// property, or a plain writable one, which the new one shadows -- not a setter,
// and not a read-only one.
func passesWrite(p *Object, key Atom) bool {
	i := p.findOwn(key)
	return i < 0 || p.shape.keys[i].flags&(propAccessor|propPrivate|propDeleted|propUninit|propWritable) == propWritable
}

// fillStoreCache remembers a write of key to o, whose shape was before: a
// write to a plain writable property o had, or the addition of one along a
// shared transition with a prototype chain the cache can check.
func (r *Runtime) fillStoreCache(c *propCache, o *Object, before *shape, key Atom) {
	const plain = propAccessor | propPrivate | propDeleted | propUninit
	if o.shape == before {
		if i := o.findOwn(key); i >= 0 && !before.loose && before.keys[i].flags&(plain|propWritable) == propWritable {
			// A loose layout changes in place, as the property is deleted too:
			// an entry of one would go on answering for it.
			if jitBuilt && !globalVaries(o, key) {
				// Written once: a constant binding, whose next write Go
				// makes (globalCells).
				return
			}
			r.fillCache(c, propCache{shape: remember(before), idx: i, fills: c.fills + 1}, jitBuilt && r.jitOn())
		}
		return
	}
	next := o.shape
	if before.unique || next == nil || next.unique || next.loose || next.parent != before || next.key != key ||
		next.flags&(plain|propWritable) != propWritable || o.flags&objPolyProto != 0 {
		// Or o's layout does not say its prototype (polyproto.go).
		return
	}
	var up [2]*Object
	p := o.proto()
	for depth := 0; p != nil; depth++ {
		if depth == 2 {
			if jitBuilt && r.jitOn() {
				// Deeper than the cache holds: noted for the JIT's code.
				r.jitNoteDeepAdd(c, before, remember(next), o.proto())
			}
			return
		}
		if r.ensureProtoShape(p) == nil || !shapeClass(p.class) || p.synthesizes(key) || !passesWrite(p, key) {
			return
		}
		up[depth] = p
		p = p.proto()
	}
	n := propCache{shape: remember(before), next: remember(next), fills: c.fills + 1, p1: up[0], p2: up[1]}
	if up[0] != nil {
		n.s1 = rememberObj(up[0])
	}
	if up[1] != nil {
		n.s2 = rememberObj(up[1])
	}
	r.fillCache(c, n, jitBuilt && r.jitOn())
}

// verifyPropCache checks a cache's answer against the read it stands for, and
// the layout of the object read against its shape. It runs in a build with
// the quickjs_verify tag, which is what the conformance suite is run with to
// catch a table changed without its shape.
func (r *Runtime) verifyPropCache(o, h *Object, c *propCache, key Atom) {
	checkShape(o)
	if h != absentHolder {
		checkShape(h)
	}
	if o.synthesizes(key) && key != atomPrototype {
		panic("property cache answers what the object answers itself: " + r.atoms.name(key))
	}
	want, err := r.getValueProp(Obj(o), key)
	got := h.vals()[c.idx]
	if err != nil || !want.sameBits(got) {
		panic("property cache disagrees with lookup for " + r.atoms.name(key))
	}
}

// checkShape panics if an object's table does not have the layout its shape
// says.
func checkShape(o *Object) {
	s := o.shape
	if s == nil {
		if o.valn != 0 {
			panic("properties without a shape")
		}
		return
	}
	if int(s.n) != int(o.valn) || len(s.keys) < int(o.valn) {
		panic("shape size disagrees with table")
	}
	if o.flags&objPolyProto != 0 && (s.proto != nil || s.n == 0 || s.keys[0].key != atomProtoSlot) {
		panic("an object that keeps its prototype in its table has a layout that says another")
	}
	if s.side != nil && s.side.globals != nil {
		checkGlobalCells(o)
	}
	if x := s.index; x != nil {
		// An index may be shared along a chain of layouts, or borrowed from
		// one: it names each live key at its position, and may name keys
		// past the table, or ones deleted where a tombstone is.
		keys := s.keys[:s.n]
		for i, k := range keys {
			if j, ok := x.slots.get(k.key); k.flags&propDeleted == 0 && (!ok || j != int32(i)) {
				panic("index disagrees with table")
			}
		}
		x.slots.all(func(key Atom, j int32) {
			if j < s.n && keys[j].key != key && keys[j].flags&propDeleted == 0 {
				panic("index names another key in the table")
			}
		})
	}
	if s.unique || s.loose {
		return
	}
	if err := checkApart(o); err != nil {
		panic(err)
	}
	if fd := o.fn(); fd != nil && fd.propsMaterialized && (o.findOwn(atomLength) < 0 || o.findOwn(atomName) < 0) {
		// A function that answers them itself may have the layout too, and
		// a cache's entry for one is taken for the other's (synthesizes).
		panic("a function without its name or length in a layout it shares")
	}
	for i := int(o.valn) - 1; i >= 0; i-- {
		if s == nil || s.keys[i] != (propKey{s.key, s.flags}) {
			panic("shape disagrees with table")
		}
		if s.parent == nil && int(s.n) == i+1 {
			// A literal's layout of many keys, grown from no root
			// (literalLayout): the keys before its last are its own.
			return
		}
		s = s.parent
	}
	if s == nil || s.parent != nil {
		panic("shape deeper than table")
	}
}
