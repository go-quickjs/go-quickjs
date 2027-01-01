//go:build amd64 || arm64

package baseline

import (
	"fmt"
	"unsafe"

	"github.com/go-quickjs/go-quickjs/internal/jit/crash"
	"github.com/go-quickjs/go-quickjs/internal/jit/zone"
)

// The routines: the code every compile's templates share -- the
// barrier's store, the write-back and the misses' way into their
// handlers, the property lookups past an entry's own shape, the typed
// arrays' reads and stores, appends, string equality, ToInt32's wide
// case, the lattice's learning -- laid once for the process, as V8's
// builtins are, and reached from each compile's code by their addresses
// (Layout's Routines). Each keeps a fixed register contract, the one its
// laying function states, whatever the compile that reaches it: the
// barrier keeps every register of the cache, the write-back writes every
// register its descriptor names, the misses' way finds the instruction
// from the context's code base. A compile whose layout has none (Routines
// all 0) lays its own, as BuildRoutines lays the shared ones.

// A routine's number: its place in Layout's Routines.
const (
	rObjBarrier = iota
	rPropBarrier
	rElemBarrier
	rSet
	rSetAdd
	rTyped
	rTypedStore
	rAppend
	rFill
	rWide32
	rMega
	rMegaW
	rPrim
	rStrEq
	rProto
	rDict
	rDictW
	rDictMiss
	rDictWMiss
	rWB
	// The misses' ways into their handlers, without and with a
	// write-back, by the feedback table and by the plain handlers
	// (Template's Plain).
	rSpill
	rSpillWB
	rSpillPlain
	rSpillPlainWB
	rLoadDone
	rLoadFail
	rLoadFailPlain
	// rLearn is the first of the lattice's learnings of a number, one for
	// each of the cache's registers.
	rLearn
	// TypedElemRead and TypedElemWrite are the optimizing tier's two, a typed
	// array's element read and written whatever its type (layElemRoutines),
	// which its sites reach by abi.Encoding's TypedRead and TypedWrite, and no
	// baseline code does: each two entries, the second a site's with no type to
	// learn.
	TypedElemRead  = rLearn + len(cacheRegs)
	TypedElemWrite = TypedElemRead + 2
	// NumRoutines is how many routines there are.
	NumRoutines = TypedElemWrite + 2
)

// Routines is the routines' code, as BuildRoutines lays it: Off is each
// routine's offset in Code.
type Routines struct {
	Code []byte
	Off  [NumRoutines]uint32
}

// BuildRoutines lays every routine of l's layout, which a process places
// once and gives every compile by their addresses (Layout's Routines). l's
// Routines are not read.
func BuildRoutines(l *Layout) (r *Routines, err error) { return buildRoutines(l, nil) }

// Sum is a sum of all that l's routines may be laid from: everything in it but
// addresses, which are each build's own and which a routine takes from the
// context (TestSumIsOfWhatRoutinesRead). A binary whose routines were laid from a
// layout of another sum has them read fields where they no longer are.
func (l *Layout) Sum() uint64 {
	c := *l
	c.Plain, c.PlainTable, c.MegaEntry, c.Routines = [256]uint64{}, 0, [len(MegaOps)]uint64{}, [NumRoutines]uint64{}
	c.BLBigFn, c.BLCompareFn, c.BLPropFn, c.BLTable = 0, 0, 0, 0
	c.Owned, c.OwnedCont, c.IterType = [5]uint64{}, 0, 0
	sum := uint64(14695981039346656037)
	for _, w := range (*[unsafe.Sizeof(c) / 8]uint64)(unsafe.Pointer(&c)) {
		sum = (sum ^ w) * 1099511628211
		sum ^= sum >> 32
	}
	return sum
}

// RoutinesRoom is the largest piece BuildRoutines makes of l's routines --
// a routine, a stub, a descriptor -- which must be within PieceRoom: a
// test's (Room).
func RoutinesRoom(l *Layout) (Room, error) {
	var room Room
	_, err := buildRoutines(l, &room)
	return room, err
}

// buildRoutines is BuildRoutines, its pieces measured into room where it
// is not nil.
func buildRoutines(l *Layout, room *Room) (r *Routines, err error) {
	defer func() {
		if p := recover(); p != nil {
			r, err = nil, crash.Of(p)
		}
	}()
	c := new(Compiler)
	c.blob = true
	c.l, c.t = l, &Template{Room: room}
	c.reset(0)
	if room != nil {
		c.at.Bytes = c.a.Len()
		c.at.Labels, c.at.Fixups = c.a.Counts()
	}
	a := &c.a
	// Every register of the cache, which the barrier keeps and the
	// write-back writes, whatever the code that reaches them holds.
	c.maxX, c.wbRegs = cacheRegs[len(cacheRegs)-1], len(cacheRegs)
	var labels [NumRoutines]Label
	labels[rObjBarrier] = c.objBarrierRoutine()
	labels[rPropBarrier] = c.propBarrierRoutine()
	labels[rElemBarrier] = c.elemBarrierRoutine()
	labels[rSet] = c.setRoutine()
	labels[rSetAdd] = c.setAdd
	labels[rTyped] = c.typedRoutine()
	labels[rTypedStore] = c.typedStoreRoutine()
	labels[rAppend] = c.appendRoutine()
	labels[rFill] = c.fillR
	labels[rWide32] = c.wide32Routine()
	labels[rMega] = c.megaRoutine()
	labels[rMegaW] = c.megaWriteRoutine()
	labels[rPrim] = c.primRoutine()
	labels[rStrEq] = c.strEqRoutine()
	labels[rProto] = c.protoRoutine()
	labels[rDict] = c.dictRoutine()
	labels[rDictW] = c.dictWriteRoutine()
	labels[rDictMiss] = c.dictMissRoutine()
	labels[rDictWMiss] = c.dictWriteMissRoutine()
	labels[rWB] = c.wbRoutine()
	// The misses' ways by the plain handlers, then by the table.
	c.t.Plain = true
	labels[rSpillPlain] = c.spillRoutine(false)
	labels[rSpillPlainWB] = c.spillRoutine(true)
	labels[rLoadFailPlain] = c.loadFailRoutine()
	c.t.Plain = false
	c.spill, c.loadFail = [2]Label{-1, -1}, -1
	labels[rSpill] = c.spillRoutine(false)
	labels[rSpillWB] = c.spillRoutine(true)
	labels[rLoadFail] = c.loadFailRoutine()
	labels[rLoadDone] = c.loadDoneRoutine()
	for i, x := range cacheRegs {
		labels[rLearn+i] = c.learnRoutine(x)
	}
	c.ensure()
	c.layCold()
	c.layDescs()
	for i := range c.stubs {
		c.ensure()
		c.layStub(&c.stubs[i])
	}
	c.ensure()
	c.layWB()
	c.ensure()
	c.layBarrier()
	// Last, so that no routine before them is anywhere else for them.
	c.ensure()
	read, write := c.layElemRoutines()
	copy(labels[TypedElemRead:], read[:])
	copy(labels[TypedElemWrite:], write[:])
	if room != nil {
		c.measure()
	}
	c.archFinish()
	code, err := c.archCode()
	if err != nil {
		return nil, err
	}
	r = &Routines{Code: append([]byte(nil), code...)}
	for i, lb := range labels {
		r.Off[i] = uint32(a.Offset(lb))
	}
	return r, nil
}

// shared reports whether the compile reaches the process's routines
// rather than laying its own.
func (c *Compiler) shared() bool { return !c.blob && c.l.Routines[0] != 0 }

// routine is the label a compile's code jumps to for routine id: a jump
// to the routine's address, laid with the compile's cold code once it is
// asked for (layRoutineJumps). Shared compiles reserve labels 0..NumRoutines-1
// for routine jumps so routineOf is an O(1) range check with no table.
func (c *Compiler) routine(id int) Label {
	if l := c.rlab[id]; l >= 0 {
		return l
	}
	if c.l.Routines[id] == 0 {
		panic(fmt.Sprintf("baseline: routine %d not laid", id))
	}
	l := Label(id)
	c.rlab[id] = l
	if _, ok := c.ctxRoutine(id); !ok {
		c.rword[id] = c.a.NewLabel()
	}
	c.rused = append(zone.Grow(&c.z, c.rused, 1), uint8(id))
	return l
}

// ctxRoutine is the offset of routine id's word in the context, which a
// compile's code jumps to it through, and whether the context has one: not
// in the routines' own laying (blob), whose jumps to each other are theirs.
func (c *Compiler) ctxRoutine(id int) (int32, bool) {
	if c.l.CtxRoutines == 0 || c.blob {
		return 0, false
	}
	return c.l.CtxRoutines + 8*int32(id), true
}

// routineOf is the routine whose jump l is, or -1.
func (c *Compiler) routineOf(l Label) int {
	if uint(l) < uint(c.pcBase) && c.rlab[l] >= 0 {
		return int(l)
	}
	return -1
}

// sharedRoutine sets *l to routine id's jump where the compile reaches the
// process's routines (shared), and reports whether it did.
func (c *Compiler) sharedRoutine(l *Label, id int) bool {
	if !c.shared() {
		return false
	}
	*l = c.routine(id)
	return true
}
