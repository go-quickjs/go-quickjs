package ssa

// What a call writes, and what it does to layouts.
//
// A value native code read from a cell may have its object kept by that cell
// alone (keep.go), and native code takes an object it has checked to be of
// the layout it checked. A call of Go may break both: it may write the
// cell, move it, or let go of the last thing that kept it, and it may
// change the layout. Each operation of Go says here which (goCalls), as
// Go's side of it (the VM's jitHostCallOf) does; one nothing is said of
// counts as one that writes anything and changes any layout, and
// TestGoCallsSayWhatTheyWrite fails for it. A new operation is said to
// write nothing only once Go's side has been read for what it makes when
// asked: a table that grows, a function's properties, a prototype's layout.

// Writes is what a call writes to, moves or lets go of, of what a value may
// have been read from before it: what native code read there and uses after
// the call is kept for it (keepAcrossStores). What a call makes, its own
// result's cell, and a number written over a number, which loses no
// reference, are not among them. WritesUnsaid, the zero, counts as WritesAny.
type Writes uint8

const (
	WritesUnsaid Writes = iota
	// WritesAny may write or move any cell.
	WritesAny
	// WritesElements writes or moves an array's elements.
	WritesElements
	// WritesLocals gives captured locals of the code's own cells fresh
	// ones (CallSite's ClosesCell): the closures that captured the old
	// ones keep them, and where none is left they are the collector's.
	WritesLocals
	// WritesNothing writes no cell a value was read from.
	WritesNothing
)

// Layouts is what a call does to the layouts of objects there before it
// (changesShapes). LayoutsUnsaid, the zero, counts as LayoutsAny. An
// operation that keeps them keeps what is known of properties and
// bindings with them (facts.go), so that one that writes such a cell says
// LayoutsAny -- but one that closes captured locals (WritesLocals), whose
// kill is the bindings' own.
type Layouts uint8

const (
	LayoutsUnsaid Layouts = iota
	// LayoutsAny may change any object's.
	LayoutsAny
	// LayoutsOwn may give an object a layout of its own, of the same keys,
	// at the same places, with the same flags: that of one whose prototype
	// its table keeps, now the layout's, or of one made a prototype's. What
	// was found by the layout it had is where it was, and a write that adds
	// a property, which alone names the layout to come, compares the
	// object's whatever was checked before (checksShape, mir's addAlong).
	// A write of a property there compares nothing after it, so Go protects
	// no prototype's methods in such a call (the VM's layoutsHeld).
	LayoutsOwn
	// LayoutsKept changes none.
	LayoutsKept
)

// goEffect is what an operation of Go writes and does to layouts.
type goEffect struct {
	writes  Writes
	layouts Layouts
}

// goCalls says of each operation of Go what it writes and does to layouts,
// where the call's site does not say it (CallSite's writes): of a leaf the
// VM says what it writes (CallSite's LeafWrites), and a sort's arrays
// (sortsElements) are told by their flags.
var goCalls = [...]goEffect{
	// Anything: a script may run.
	GoCall: {WritesAny, LayoutsAny},
	GoHost: {WritesAny, LayoutsAny},
	GoLeaf: {WritesAny, LayoutsAny},

	// An object's properties: a deletion clears the property's cell and may
	// move others; a store by a key writes the property or the element the
	// key names, and may add one.
	GoDelete:       {WritesAny, LayoutsAny},
	GoDeleteStrict: {WritesAny, LayoutsAny},
	GoKeyedWrite:   {WritesAny, LayoutsAny},

	// An object given room and the property a write adds: its values move
	// to a table of their own, or a larger one, and its layout is the next.
	GoAddProp: {WritesAny, LayoutsAny},

	// An element, or the elements moved to make room for it. A store past
	// a run of holes too long, into a sparse array or of a prototype the
	// no-elements protector watches Go refuses.
	GoElemWrite: {WritesElements, LayoutsKept},
	GoElemStore: {WritesElements, LayoutsKept},

	// A scope's end: fresh cells for the captured locals it closes. Code
	// whose captured locals are in the frame's slots reads them there,
	// where closing leaves them. Of what is known past it, the captured
	// bindings' cells alone go (facts.go's cellKills).
	GoClose: {WritesLocals, LayoutsKept},

	// The frame given to another function, its captures closed: the code
	// goes on in the callee's, reading nothing of its own again.
	GoTailTo: {WritesAny, LayoutsAny},

	// The stack past the level's frame cleared, and the contexts of levels
	// that have ended, and the run's frame written from the registers:
	// what native code holds past a poll lies below, or is pinned where the
	// poll writes (mir's rehomeFollow). No script runs. The function's code
	// for the loop may be asked for there, whose snapshot gives a
	// constructor's prototype a layout of its own.
	GoPoll: {WritesNothing, LayoutsOwn},

	// A key searched for up an object's chain, and an element or a property
	// found by a key: each asks functions for the properties they make when
	// asked without making them. The search gives an object whose prototype
	// its table keeps a layout of its own, the read its prototypes ones.
	GoHas:   {WritesNothing, LayoutsOwn},
	GoIndex: {WritesNothing, LayoutsOwn},

	// Something new, made of its operands or the frame: a pool filled, a
	// string or a BigInt, a function capturing the frame's locals where they
	// are, an array, a result object, the cells of code just entered. An
	// append writes the string it builds, in no cell of its own.
	GoRefill:     {WritesNothing, LayoutsKept},
	GoAdd:        {WritesNothing, LayoutsKept},
	GoAppend:     {WritesNothing, LayoutsKept},
	GoConcat:     {WritesNothing, LayoutsKept},
	GoArith:      {WritesNothing, LayoutsKept},
	GoBigString:  {WritesNothing, LayoutsKept},
	GoClosure:    {WritesNothing, LayoutsKept},
	GoCells:      {WritesNothing, LayoutsKept},
	GoNewArray:   {WritesNothing, LayoutsKept},
	GoIterResult: {WritesNothing, LayoutsKept},

	// A number, a boolean, or a value read as it is.
	GoPow:          {WritesNothing, LayoutsKept},
	GoMath:         {WritesNothing, LayoutsKept},
	GoAtan2:        {WritesNothing, LayoutsKept},
	GoHypot:        {WritesNothing, LayoutsKept},
	GoMod:          {WritesNothing, LayoutsKept},
	GoRandom:       {WritesNothing, LayoutsKept},
	GoNumber:       {WritesNothing, LayoutsKept},
	GoCompare:      {WritesNothing, LayoutsKept},
	GoEqual:        {WritesNothing, LayoutsKept},
	GoCharCode:     {WritesNothing, LayoutsKept},
	GoStringAbsent: {WritesNothing, LayoutsKept},
	GoElemCell:     {WritesNothing, LayoutsKept},
	GoTypedRead:    {WritesNothing, LayoutsKept},
	GoIndexOf:      {WritesNothing, LayoutsKept},
	GoArgument:     {WritesNothing, LayoutsKept},
	GoAwait:        {WritesNothing, LayoutsKept},

	// The engine's own records, which no script's value was read from: a
	// typed array's copy of its view, the table of key
	// strings, a suspended generator's state, nothing captured open on its
	// registers.
	GoTypedView: {WritesNothing, LayoutsKept},
	GoKeyFill:   {WritesNothing, LayoutsKept},
	GoIterClose: {WritesNothing, LayoutsKept},
	// A BigInt made of a 64-bit integer.
	GoBigBox: {WritesNothing, LayoutsKept},
}

// KeepsAll reports whether Go, making op, leaves the cells values were read
// from, the objects' layouts and the collector as they were: it writes none
// of them and runs neither script nor a poll.
func (op GoOp) KeepsAll() bool {
	return int(op) < len(goCalls) && goCalls[op] == goEffect{WritesNothing, LayoutsKept}
}

// goWithin are the operations of Go, a bit each, that the backend makes
// inside another SSA operation -- a store's or a read's slow part, a
// call's result object, a back edge's poll -- and none is a call of its own
// (OpCall's CallSite), which checkGoCalls holds. The passes know what the
// operation they are in kills by what that is: an element's store
// (OpElemStore) kills elements and lengths, whoever makes it. What goCalls
// says of one is for who reads it; asked of a call, nothing is said.
const goWithin = 1<<GoRefill | 1<<GoPow | 1<<GoMath | 1<<GoAtan2 | 1<<GoHypot | 1<<GoMod | 1<<GoPoll |
	1<<GoElemWrite | 1<<GoElemStore | 1<<GoElemCell | 1<<GoStringAbsent | 1<<GoTypedRead |
	1<<GoTypedView | 1<<GoRandom | 1<<GoNumber | 1<<GoEqual | 1<<GoCharCode | 1<<GoKeyFill | 1<<GoIterResult |
	1<<GoIterClose | 1<<GoTailTo | 1<<GoAddProp

// goEffectOf is what a call of Go of op, an OpCall's, writes and does to
// layouts: nothing said, of one that is never such a call (goWithin).
func goEffectOf(op GoOp) goEffect {
	if int(op) >= len(goCalls) || uint64(goWithin)>>op&1 != 0 {
		return goEffect{}
	}
	return goCalls[op]
}

// writes is what a call of c writes: an object taken from a pool, nothing;
// an element popped or pushed, that array's elements, which a push without
// room moves (mir's pushGrow); a call of a function, anything; a call of
// Go, what its operation says.
func (c *CallSite) writes() Writes {
	w := WritesUnsaid
	switch {
	case c.Alloc || c.Receiver:
		return WritesNothing
	case c.Pop || c.Push:
		return WritesElements
	case c.Go == 0:
		return WritesAny
	case c.Reuse != 0:
		// An exec that makes its last array again writes that array's
		// elements and its input.
		return WritesAny
	case c.Go == GoLeaf:
		w = c.LeafWrites
	case sortsElements(c):
		return WritesElements
	default:
		w = goEffectOf(c.Go).writes
	}
	if w == WritesUnsaid {
		return WritesAny
	}
	return w
}

// callWrites is what a call writes: what every function it may call does,
// where they do the same, and anything otherwise.
func callWrites(v *Value) Writes {
	calls := v.Calls()
	if len(calls) == 0 {
		return WritesAny
	}
	w := calls[0].writes()
	for _, c := range calls[1:] {
		if c.writes() != w {
			return WritesAny
		}
	}
	return w
}

// allocOnly reports whether a call writes no cell but its own result's:
// it makes a pool's object (CallSite.Alloc), or what a call of Go answers.
func allocOnly(v *Value) bool { return callWrites(v) == WritesNothing }

// movesElements reports whether a call writes an array's elements or moves
// them to other memory -- a pop, a push, a sort, a leaf that says so --
// which leaves the cells they were in to the collector; and it writes its
// own result's cell.
func movesElements(v *Value) bool { return callWrites(v) == WritesElements }

// closesCells reports whether a call is a scope's end's (GoClose), which
// closes captured locals' cells (WritesLocals).
func closesCells(v *Value) bool { return callWrites(v) == WritesLocals }

// sortsElements reports whether c is one of a sort's calls of Go, which
// copies an array's elements -- moving them where the array shares a
// literal's (the VM's ownElems) -- or writes them back in order
// (GoNewArray's NewArraySort).
func sortsElements(c *CallSite) bool { return c.Go == GoNewArray && c.Argc&NewArraySort != 0 }

// ClosesCell reports whether a scope's end's call (GoClose) closes cell k
// of the code's captured locals (OpUpvalueCell's Aux 1, abi.Context's
// Cells): from the call's Argc on, Closes of them, where it names a count.
// Where the call does not have the cells' locals (Captures), any may be.
func (c *CallSite) ClosesCell(k int) bool {
	if k >= len(c.Captures) {
		return true
	}
	at := int(c.Captures[k] >> 1)
	return at >= c.Argc && (c.Closes == 0 || at < c.Argc+c.Closes)
}
