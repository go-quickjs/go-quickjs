package vm

import (
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"

	"github.com/go-quickjs/go-quickjs/internal/heap"
	"github.com/go-quickjs/go-quickjs/internal/jsnum"
)

// Atom is an interned property key.
//
// Interning turns every property access into an integer comparison instead of a
// string comparison, and lets a property map be keyed by a machine word.
//
// Array indices are encoded directly rather than interned. A script that writes
// a[i] for a million values of i would otherwise grow the intern table without
// bound, so any key that is a canonical array index is represented as the index
// itself with the high bit set. This costs one bit of index range, which is
// exactly the range the specification allows for array indices anyway
// (0 .. 2^32-2).
type Atom uint32

const (
	// atomIndexTag marks an Atom that carries an array index in its low bits.
	atomIndexTag = 0x80000000
	// maxArrayIndex is the largest legal array index. 2^32-1 is reserved as the
	// length, so it is never an index.
	maxArrayIndex = 0xFFFFFFFE
)

// Well-known atoms, interned first so that their values are compile-time
// predictable and the hottest names never need a lookup.
const (
	atomEmpty Atom = iota
	atomLength
	atomName
	atomPrototype
	atomConstructor
	atomValue
	atomWritable
	atomEnumerable
	atomConfigurable
	atomGet
	atomSet
	atomToString
	atomValueOf
	atomUndefined
	atomNull
	atomTrue
	atomFalse
	atomObject
	atomFunction
	atomNumber
	atomString
	atomBoolean
	atomSymbol
	atomBigint
	atomArguments
	atomCaller
	atomCallee
	atomMessage
	atomStack
	atomProto // "__proto__"
	atomNext
	atomDone
	atomReturn
	atomThrow
	atomRaw
	atomIndex
	atomInput
	atomGroups
	atomLastIndex
	atomSource
	atomFlags
	atomGlobal
	atomToJSON
	atomThen
	atomDefault
	atomExec
	// atomWeakMapRefs is the private key under which an object keeps its
	// values in the WeakMaps it is a key of (newWeakMapRefs). It has a name
	// for printing, but no table maps the name to it: nothing a script or
	// a host spells is ever this atom.
	atomWeakMapRefs
	// atomCloneBrand is, as atomWeakMapRefs, a private key no name maps to:
	// the one under which an object keeps the brand SetCloneBrand gave it.
	atomCloneBrand
	// atomProtoSlot is, as atomWeakMapRefs, a private key no name maps to:
	// the one an object whose prototype is not its layout's keeps it under,
	// as its table's first property (objPolyProto).
	atomProtoSlot
	// atomElemsSlot is, as atomWeakMapRefs, a private key no name maps to:
	// the one an ordinary object keeps the record of its index keys under
	// (ordelems.go, objElemRecord).
	atomElemsSlot
	// atomHostSlot is, as atomWeakMapRefs, a private key no name maps to:
	// the one an object keeps the data HostSetSlot attached under.
	atomHostSlot
	// atomHostModuleCompiler is, as atomWeakMapRefs, a private key no name
	// maps to: the one the global object keeps the host's module compiler
	// under (HostSetModuleCompiler).
	atomHostModuleCompiler
	atomStaticAtomCount
)

// staticAtomNames must stay in the same order as the constants above.
var staticAtomNames = [...]string{
	"", "length", "name", "prototype", "constructor", "value", "writable",
	"enumerable", "configurable", "get", "set", "toString", "valueOf",
	"undefined", "null", "true", "false", "object", "function", "number",
	"string", "boolean", "symbol", "bigint", "arguments", "caller", "callee",
	"message", "stack", "__proto__", "next", "done", "return", "throw", "raw",
	"index", "input", "groups", "lastIndex", "source", "flags", "global",
	"toJSON", "then", "default", "exec", "[[WeakMapRefs]]", "[[CloneBrand]]",
	"[[Prototype]]", "[[Elements]]", "[[HostSlot]]", "[[HostModuleCompiler]]",
}

// hiddenAtom reports whether a is one of the static atoms no name maps to,
// the keys of the VM's own private properties: the last ones, from
// atomWeakMapRefs on. Such a key is one number in every runtime's table,
// which a symbol held in a package variable is not: its atom is a runtime's.
func hiddenAtom(a Atom) bool {
	return a >= atomWeakMapRefs && a < atomStaticAtomCount
}

// atomEntry is one interned key: either a string or a symbol.
type atomEntry struct {
	name string
	sym  Symbol
	dead bool
}

// atomTable interns property keys for one runtime.
//
// Every runtime interns the same names as it builds its realm -- some
// thousand of them -- so the first to finish publishes them as a base the
// later ones share: theirs are the atoms from the base's end up.
type atomTable struct {
	rt *Runtime
	// base is the shared names, read and never written, or nil.
	base *atomBase
	// publishEnd is the first dynamic atom index when base is nil (the very
	// first runtime), so bootstrap atoms are never swept.
	publishEnd Atom
	// entries are the table's own atoms, from the base's end up.
	entries []atomEntry
	byName  nameIndex
	// bySymbol maps a symbol to its atom. Symbols are compared by identity.
	// A symbol is a runtime's own, so no base holds one.
	bySymbol map[Symbol]Atom
	// symbolsNew are those bySymbol was given since the last collection.
	symbolsNew newRoots
	// free holds recycled indices into entries freed by major GC weak sweeping
	// (TestHeapWeakAtomReuse).
	free []uint32
	// marks tracks atoms visited during the current major GC (parallel to entries).
	marks   []uint32
	markGen uint32
	// heldMarks and heldGen are the marks and markGen that holdMarks puts by.
	heldMarks []uint32
	heldGen   uint32
	// allocGen increments on every allocSlot (new or recycled from free), so
	// negative keyAtoms entries are invalidated even when a recycled slot is
	// assigned without growing len(entries).
	allocGen uint32
	// keepDead is whether the atoms swept stay dead, their numbers given to
	// no other, and one that is looked up or visited panics: a stressed
	// heap's (heap.Checks' Stress), whose sweeps find the atoms that
	// something kept without a root.
	keepDead bool
	// hostNames are atoms of names the host has asked for lately, until the next sweep:
	// a host's program asks for the same few again and again. Each lies by what its name
	// begins and ends with, and has the table's own copy of the name, so that it keeps
	// nothing of the host's.
	hostNames [16]hostName
}

type hostName struct {
	_    [0]func() // nothing compares two
	name string
	atom Atom
}

// atomBase is the names a built realm interns, with the static atoms first
// at their own numbers, shared by the runtimes made after it.
type atomBase struct {
	entries []atomEntry
	byName  nameIndex
}

// sharedAtoms is the published base, nil until a realm has been built.
var sharedAtoms atomic.Pointer[atomBase]

func newAtomTable() *atomTable {
	if b := sharedAtoms.Load(); b != nil {
		return &atomTable{
			base:     b,
			byName:   makeNameIndex(64),
			bySymbol: make(map[Symbol]Atom),
		}
	}
	t := &atomTable{
		entries:  make([]atomEntry, 0, len(staticAtomNames)+64),
		byName:   makeNameIndex(len(staticAtomNames) + 64),
		bySymbol: make(map[Symbol]Atom),
	}
	for i, name := range staticAtomNames {
		t.entries = append(t.entries, atomEntry{name: name})
		if !hiddenAtom(Atom(i)) {
			t.byName.add(strKeyHash(name), i)
		}
	}
	return t
}

// publish makes the names a table without a base has interned the base of
// tables made after it, if none has been published. The names keep their
// order, the static atoms first; the symbols, a runtime's own, are left out.
func (t *atomTable) publish() {
	if t.base != nil {
		return
	}
	if t.publishEnd == 0 {
		t.publishEnd = Atom(len(t.entries))
	}
	if sharedAtoms.Load() != nil {
		return
	}
	b := &atomBase{byName: makeNameIndex(len(t.entries))}
	for _, e := range t.entries {
		if e.sym == 0 {
			if a := len(b.entries); !hiddenAtom(Atom(a)) {
				b.byName.add(strKeyHash(e.name), a)
			}
			b.entries = append(b.entries, e)
		}
	}
	sharedAtoms.CompareAndSwap(nil, b)
}

// baseLen returns the number of shared base entries before t.entries[0].
func (t *atomTable) baseLen() Atom {
	if t.base != nil {
		return Atom(len(t.base.entries))
	}
	return 0
}

// dynamicBase returns the first atom number eligible for major-GC weak sweeping.
func (t *atomTable) dynamicBase() Atom {
	if t.base != nil {
		return Atom(len(t.base.entries))
	}
	if t.publishEnd != 0 {
		return t.publishEnd
	}
	return atomStaticAtomCount
}

// allocSlot allocates or reuses an entry in t.entries and returns its Atom ID.
func (t *atomTable) allocSlot(e atomEntry) Atom {
	t.allocGen++
	base := t.baseLen()
	if n := len(t.free); n > 0 {
		idx := t.free[n-1]
		t.free = t.free[:n-1]
		t.entries[idx] = e
		if int(idx) < len(t.marks) {
			t.marks[idx] = t.markGen
		}
		return base + Atom(idx)
	}
	idx := len(t.entries)
	t.entries = append(t.entries, e)
	if len(t.marks) == idx {
		t.marks = append(t.marks, t.markGen) // for a mark in steps that is open: alive
	}
	return base + Atom(idx)
}

// beginMark starts a new major-GC atom marking generation.
func (t *atomTable) beginMark() {
	if t == nil {
		return
	}
	t.markGen++
	if t.markGen == 0 {
		clear(t.marks)
		t.markGen = 1
	}
	if len(t.marks) < len(t.entries) {
		ns := make([]uint32, len(t.entries))
		copy(ns, t.marks)
		t.marks = ns
	}
}

// visitAtom records atom id as strongly reachable during the current GC and
// visits its underlying Symbol object when the atom denotes a symbol key.
func (t *atomTable) visitAtom(v *heap.Visitor, id uint32) {
	if t == nil {
		return
	}
	a := Atom(id)
	if a.IsIndex() {
		return
	}
	base := t.baseLen()
	if a < base {
		return
	}
	idx := int(a - base)
	if idx < len(t.entries) {
		if idx < len(t.marks) {
			t.marks[idx] = t.markGen
		}
		if t.entries[idx].dead {
			t.deadAtom("visited", Atom(idx))
		}
		// Every minor collection visits the symbols of all atoms
		// (traceRoots), whoever has them as keys.
		if sym := t.entries[idx].sym; sym != 0 && !v.Remembering() {
			v.VisitRef(heap.Ref(sym))
		}
	}
}

// holdMarks puts the marks by for a second mark, or, where done, compares that
// with the first, of a mark in steps, and puts the first's back.
func (t *atomTable) holdMarks(done bool) {
	if !done {
		t.heldMarks, t.heldGen = slices.Clone(t.marks), t.markGen
		return
	}
	marks, gen := t.heldMarks, t.heldGen
	for i, m := range t.marks {
		if e := &t.entries[i]; m == t.markGen && !e.dead && e.sym == 0 && (i >= len(marks) || marks[i] != gen) {
			panic(fmt.Sprintf("vm: a mark in steps has not reached the atom %d of the table's own, %q", i, e.name))
		}
	}
	t.marks, t.markGen, t.heldMarks = marks, gen, nil
}

// visitAll visits every atom there is, for the end of a mark in steps, which
// lets none die.
func (t *atomTable) visitAll(v *heap.Visitor) {
	if n := len(t.entries) - len(t.marks); n > 0 {
		t.marks = append(t.marks, make([]uint32, n)...)
	}
	base := t.baseLen()
	for i := range t.entries {
		if !t.entries[i].dead {
			t.visitAtom(v, uint32(base+Atom(i)))
		}
	}
}

// keeps reports whether the atom id is never freed: an index, a static atom --
// atomEmpty, which a deleted property has for its key, among them -- or one of
// the names the runtimes share.
func (t *atomTable) keeps(id uint32) bool { return Atom(id).IsIndex() || Atom(id) < t.dynamicBase() }

// isLiveAtom reports whether atom a is alive after major-GC marking.
func (t *atomTable) isLiveAtom(a Atom, isLive func(heap.Ref) bool) bool {
	if t.keeps(uint32(a)) {
		return true
	}
	base := t.baseLen()
	idx := int(a - base)
	if idx < 0 || idx >= len(t.entries) {
		return false
	}
	e := &t.entries[idx]
	if e.dead {
		return false
	}
	if e.sym != 0 {
		return isLive(heap.Ref(e.sym))
	}
	return idx < len(t.marks) && t.marks[idx] == t.markGen
}

// sweepDead reclaims all unmarked dynamic atoms after major-GC marking and
// weak-cache sweeping, returning their indices to the free list for reuse.
func (t *atomTable) sweepDead(isLive func(heap.Ref) bool) int {
	if t == nil || t.markGen == 0 {
		return 0
	}
	base := t.baseLen()
	dynStart := int(t.dynamicBase() - base)
	if dynStart < 0 {
		dynStart = 0
	}
	clear(t.hostNames[:])
	swept, names := 0, false
	for idx := 0; idx < len(t.entries); idx++ {
		e := &t.entries[idx]
		if e.dead {
			continue
		}
		if e.sym != 0 {
			if isLive(heap.Ref(e.sym)) {
				continue
			}
			delete(t.bySymbol, e.sym)
			*e = atomEntry{dead: true}
			if idx >= dynStart && !t.keepDead {
				t.free = append(t.free, uint32(idx))
			}
			swept++
			continue
		}
		if idx < dynStart {
			continue
		}
		if idx < len(t.marks) && t.marks[idx] == t.markGen {
			continue
		}
		names = true
		*e = atomEntry{dead: true}
		if !t.keepDead {
			t.free = append(t.free, uint32(idx))
		}
		swept++
	}
	if names {
		// By the marks, as above: the entries are six times as large to go
		// through in the names' order.
		marks, gen := t.marks, t.markGen
		t.byName.drop(func(at int) bool { return at >= dynStart && (at >= len(marks) || marks[at] != gen) })
	}
	return swept
}

// at is entry of an atom that may be dead.
func (t *atomTable) at(a Atom) *atomEntry {
	if b := t.base; b != nil {
		if int(a) < len(b.entries) {
			return &b.entries[a]
		}
		a -= Atom(len(b.entries))
	}
	return &t.entries[a]
}

// entry is the atom's entry, in the base or the table's own: until another
// atom is made.
func (t *atomTable) entry(a Atom) *atomEntry {
	e := t.at(a)
	if e.dead {
		t.deadAtom("looked up", a-t.baseLen())
	}
	return e
}

// deadAtom panics where a stressed heap's collector has freed the atom at
// the index a of the table's own, which was what the message says.
//
//go:noinline
func (t *atomTable) deadAtom(was string, a Atom) {
	if t.keepDead {
		panic(fmt.Sprintf("vm: the dead atom %d of the table's own was %s", a, was))
	}
}

// version returns a monotonic counter incremented on every atom allocation
// (new or recycled from free), used to validate negative keyAtoms entries.
func (t *atomTable) version() Atom {
	return Atom(t.allocGen)
}

// next is the atom the table's next entry will be.
func (t *atomTable) next() Atom {
	if b := t.base; b != nil {
		return Atom(len(b.entries) + len(t.entries))
	}
	return Atom(len(t.entries))
}

// find is the atom that a name of the hash h (strKeyHash) already has, in the
// base or the table's own.
func (t *atomTable) find(h uint32, name string) (Atom, bool) {
	base := Atom(0)
	if b := t.base; b != nil {
		if at, ok := b.byName.find(b.entries, h, name); ok {
			return Atom(at), true
		}
		base = Atom(len(b.entries))
	}
	at, ok := t.byName.find(t.entries, h, name)
	return base + Atom(at), ok
}

// add makes the atom of a name that has none, whose hash is h.
func (t *atomTable) add(h uint32, name string) Atom {
	a := t.allocSlot(atomEntry{name: name})
	t.byName.add(h, int(a-t.baseLen()))
	return a
}

// intern returns the atom for a property name.
func (t *atomTable) intern(name string) Atom {
	// A canonical array index is encoded rather than stored, as long as it
	// fits beside the tag.
	if idx, ok := arrayIndexOf(name); ok && idx < atomIndexTag {
		return Atom(atomIndexTag | idx)
	}
	h := strKeyHash(name)
	if a, ok := t.find(h, name); ok {
		return a
	}
	return t.add(h, name)
}

// lookup returns the atom a name already has, without making one: a name
// never interned is the key of no property.
func (t *atomTable) lookup(name string) (Atom, bool) {
	if idx, ok := arrayIndexOf(name); ok && idx < atomIndexTag {
		return Atom(atomIndexTag | idx), true
	}
	return t.find(strKeyHash(name), name)
}

// hostAtom is intern for a name the host gives.
func (t *atomTable) hostAtom(name string) Atom {
	if a, ok := t.hostAtomKnown(name); ok {
		return a
	}
	return t.intern(name)
}

// hostAtomKnown is lookup for a name the host gives.
func (t *atomTable) hostAtomKnown(name string) (Atom, bool) {
	n := len(name)
	if n == 0 {
		return t.lookup(name)
	}
	e := &t.hostNames[(uint(name[0])*5^uint(name[n-1])*3^uint(n))%uint(len(t.hostNames))]
	if e.name == name {
		return e.atom, true
	}
	a, ok := t.lookup(name)
	if ok && !a.IsIndex() {
		*e = hostName{name: t.name(a), atom: a}
	}
	return a, ok
}

// internCopy interns a name that may be a slice of something much larger -- a
// key cut out of a JSON document, say.
//
// The table holds a name for as long as the runtime lives, so one that arrives
// this way is copied rather than left pinning what it was cut from. The copy is
// made only when the name is new: a document's keys repeat, and the second
// occurrence of one finds the first.
//
// An array index is encoded and holds no name, so it is copied for nothing.
func (t *atomTable) internCopy(name string) Atom {
	if idx, ok := arrayIndexOf(name); ok && idx < atomIndexTag {
		return Atom(atomIndexTag | idx)
	}
	h := strKeyHash(name)
	if a, ok := t.find(h, name); ok {
		return a
	}
	return t.add(h, strings.Clone(name))
}

// ofSymbol is the atom of a symbol key, or false where it has none yet. The
// symbol keeps it: the table lets go of a symbol's atom with the symbol alone.
func (t *atomTable) ofSymbol(s Symbol) (Atom, bool) {
	if t.rt != nil && t.rt.heap != nil && !t.rt.heapClosed {
		if a := Atom(t.rt.heap.SymbolHeader(heap.Ref(s)).Atom); a != 0 {
			return a, true
		}
	}
	a, ok := t.bySymbol[s]
	return a, ok
}

// internSymbol returns the atom for a symbol key.
func (t *atomTable) internSymbol(s Symbol) Atom {
	if a, ok := t.ofSymbol(s); ok {
		return a
	}
	a := t.allocSlot(atomEntry{sym: s})
	t.bySymbol[s] = a
	t.symbolsNew.add(heap.Ref(s))
	if t.rt != nil && t.rt.heap != nil && !t.rt.heapClosed && s != 0 {
		t.rt.heap.SymbolHeader(heap.Ref(s)).Atom = uint32(a)
	}
	return a
}

// indexAtom returns the atom for an array index.
//
// Only an index below 2**31 fits in an atom's low bits beside the tag. A larger
// one -- an array may have indices up to 2**32-2 -- is an ordinary interned
// name, which still addresses an element: arrayIndex reads back either form.
func (t *atomTable) indexAtom(i uint32) Atom {
	if i >= atomIndexTag {
		return t.intern(strconv.FormatUint(uint64(i), 10))
	}
	return Atom(atomIndexTag | i)
}

// arrayIndex returns the array index an atom names, however it is spelled.
func (t *atomTable) arrayIndex(a Atom) (uint32, bool) {
	if a.IsIndex() {
		return a.Index(), true
	}
	if uint(a) >= uint(t.next()) {
		return 0, false
	}
	e := t.entry(a)
	if e.sym != 0 {
		return 0, false
	}
	return arrayIndexOf(e.name)
}

// namesIndex reports whether a is the name of an array index, however it is
// spelled, and whether it is a symbol (arrayIndex, IsSymbol), of an atom the
// table has.
func (t *atomTable) namesIndex(a Atom) (index, symbol bool) {
	if a.IsIndex() {
		return true, false
	}
	e := t.entry(a)
	if e.sym != 0 {
		return false, true
	}
	_, index = arrayIndexOf(e.name)
	return index, false
}

// name returns the string form of an atom, which is what property enumeration
// and error messages need.
func (t *atomTable) name(a Atom) string {
	if a.IsIndex() {
		return strconv.FormatUint(uint64(a.Index()), 10)
	}
	e := t.entry(a)
	if e.sym != 0 {
		return t.rt.symbolString(e.sym)
	}
	return e.name
}

// symbol returns the symbol an atom denotes, or nil for a string key.
func (t *atomTable) symbol(a Atom) Symbol {
	if a.IsIndex() {
		return 0
	}
	return t.entry(a).sym
}

// IsIndex reports whether the atom encodes an array index.
func (a Atom) IsIndex() bool { return a&atomIndexTag != 0 }

// Index returns the array index an atom encodes.
func (a Atom) Index() uint32 { return uint32(a) &^ atomIndexTag }

// IsSymbol reports whether the atom denotes a symbol, which enumeration must
// skip.
func (t *atomTable) IsSymbol(a Atom) bool {
	return !a.IsIndex() && t.entry(a).sym != 0
}

// arrayIndexOf reports whether name is a canonical array index, meaning the
// decimal spelling of an integer in [0, 2^32-2] with no leading zeros.
//
// The canonical form matters: "01" and "1.0" are ordinary string keys even
// though they parse as numbers, because converting them back to a string does
// not reproduce the original.
func arrayIndexOf(name string) (uint32, bool) {
	n := len(name)
	if n == 0 || n > 10 {
		return 0, false
	}
	// "0" is an index; anything else starting with '0' is not canonical.
	if name[0] == '0' {
		return 0, n == 1
	}
	var v uint64
	for i := 0; i < n; i++ {
		c := name[i]
		if c < '0' || c > '9' {
			return 0, false
		}
		v = v*10 + uint64(c-'0')
		if v > maxArrayIndex {
			return 0, false
		}
	}
	return uint32(v), true
}

// numberToAtom converts a numeric property key, taking the index encoding when
// the number is a canonical index and interning its string form otherwise.
func (r *Runtime) numberToAtom(f float64) Atom {
	// -0 is included deliberately: ToPropertyKey(-0) is "0", so it addresses
	// the same slot as +0, and uint32(-0.0) is 0.
	if i := uint32(f); float64(i) == f && i <= maxArrayIndex {
		return r.atoms.indexAtom(i)
	}
	return r.atoms.intern(jsnum.FormatFloat(f))
}
