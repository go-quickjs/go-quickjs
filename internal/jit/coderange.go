package jit

import (
	"encoding/binary"
	"math"
	"runtime"
	"slices"
	"sync"
	"sync/atomic"
	"unsafe"
)

// An arena's code lives in its code range: address space the arena
// reserves at its first placing, sized by its runtime's JIT budget, in
// which its chunks are committed and given back. A frame record's
// continuation is a code address, and Go finds the code it lies in from
// it (the VM's jitRegWalk): with the code in a range of the arena's own,
// that is a range check and a load of the chunk's liveness word
// (CodeWord), where chunks the system placed anywhere had needed a search
// of every chunk, or a table of them by address.
//
// A range is the budget's twice over (rangeFor): the budget counts the
// code's own bytes, and the chunks it lies in hold more -- the end of a
// chunk no function fitted into, a function longer than a chunk rounded
// up to whole chunks, the room code released leaves in a chunk until
// the rest of it goes, and the spare chunks. A range that fills all the
// same -- a program whose live code is scattered over its chunks -- has
// the arena reserve another past it (grow), so that no placing fails for
// want of the range: the budget, not the range, is what the flush keeps
// code to.
//
// Spare chunks: a chunk given back is kept committed, writable and
// filled with traps, up to spareChunks of them, and the next chunk
// taken is one of them, so that placing code writes no page the first
// time; a goroutine fills them ahead of the first placing (Prefill) and
// after each taken (refill). A flush of the JIT's that finds none taken
// since its last decommits them (DropIdleSpares). A closing runtime
// gives back an empty arena's ranges (ReleaseEmpty). Otherwise they go
// when the arena does (runtime.AddCleanup), once no code keeps it alive.

// spareChunks is how many spare chunks an arena keeps.
const spareChunks = 2

// DefaultBudget is the budget an arena's first range is sized for where
// its owner gives none (NewArena): the VM's default JIT budget.
const DefaultBudget = 64 << 20

// The states of a range's chunk.
const (
	chunkFree    = iota // reserved, decommitted
	chunkSpare          // committed, writable, filled with traps
	chunkFilling        // being made a spare by the arena's goroutine
	chunkUsed           // an arena's chunk: placed code may lie in it
)

// codeRange is a reservation of an arena's: its chunks' states, and
// their liveness words, which the walk reads without the arena's lock.
type codeRange struct {
	mem   []byte
	base  uintptr
	state []uint8
	// live is 1 for each chunk in use (chunkUsed): set before code is
	// placed in it, cleared before it is decommitted or made a spare.
	live []atomic.Uint32
	// ran marks the pages that may have been executable (fetchsync.go),
	// under the arena's lock.
	ran ranPages
}

// arenaMem is an arena's ranges and spares, and the lock of all the
// arena's state: what its cleanup gives back, and all that the goroutine
// filling its spares holds, apart from the arena, so that neither keeps
// the arena alive.
type arenaMem struct {
	mu sync.Mutex
	// ranges are the arena's reservations, in the order reserved; the
	// slice is replaced, never written, as a range is added, so that
	// CodeWord reads it without the lock.
	ranges atomic.Pointer[[]*codeRange]
	// spares are the spare chunks, by range and chunk.
	spares []chunkRef
	// filling says the arena's goroutine fills spares.
	filling bool
	// drain asks the goroutine filling a spare to give the empty
	// arena's ranges back when it stops. Taking a chunk cancels it.
	drain bool
	// released says the arena is gone (releaseRanges): its ranges given
	// back, or, while its goroutine fills a spare, to be given back by
	// the goroutine as it ends; done once they are.
	released bool
	done     atomic.Bool
	// fillGate, a test's, holds the goroutine before it commits a chunk.
	fillGate chan struct{}
	// fault, a test's, fails the arena's calls of the system at will. It
	// is set before the arena places anything, and read without the lock.
	fault sysFault
	// unready and wrong are a test's: code is placed as while the system
	// cannot synchronize threads yet (placeFrom), and seal makes a mistake
	// (wrongFresh).
	unready bool
	wrong   uint8
	// taken counts the spares taken, and looked is what it was at the
	// last DropIdleSpares.
	taken, looked uint64
	// committed is the bytes of the arena's committed chunks.
	committed int64
}

// chunkRef is a chunk of a range.
type chunkRef struct {
	r *codeRange
	i int
}

// chunksMapped is the bytes of every arena's committed chunks, spares
// included (MappedBytes).
var chunksMapped atomic.Int64

// codesPlaced counts the pieces of code placed, in all arenas.
var codesPlaced atomic.Int64

// sparesHeld counts every arena's spare chunks.
var sparesHeld atomic.Int64

// rangesOf is the arena's ranges.
func (m *arenaMem) rangesOf() []*codeRange {
	if p := m.ranges.Load(); p != nil {
		return *p
	}
	return nil
}

// maxRange bounds a range's reservation where its budget is past half of
// it, as a JIT memory limit set high to mean no limit is: it bounds the
// address space reserved at once and the range's tables, a word and a
// byte a chunk, 80 KB at 4 GiB of 256 KB chunks, which a budget of a
// petabyte had made gigabytes. It refuses nothing -- code past it goes in
// ranges added as one fills (grow) -- and tunes no speed: the walk reads
// a range's words the same whatever its size. (A build where an int is
// 32 bits, which places no code, has it at a gigabyte.)
const maxRange = min(4<<30, math.MaxInt/2+1)

// rangeFor is the bytes of an arena's next range for its budget: twice
// the budget, up to maxRange, in whole chunks, and at least need. An
// arena with no budget of its own (budget < 0) is sized by what it
// places: its next range as large as all it has (reserved), at least four
// chunks, the ranges doubling as it grows.
func rangeFor(budget, need, reserved int) int {
	need = alignUp(need, chunkBytes)
	if budget < 0 {
		return max(need, reserved, 4*chunkBytes)
	}
	if budget == 0 {
		budget = DefaultBudget
	}
	return max(alignUp(min(budget, maxRange/2)*2, chunkBytes), need)
}

// grow reserves a range of at least need bytes past the arena's: its
// budget's (rangeFor), or less where the system has no room for that,
// halved down to need. a.mem.mu is held.
func (a *Arena) grow(need int) (*codeRange, error) {
	reserved := 0
	for _, r := range a.mem.rangesOf() {
		reserved += len(r.mem)
	}
	size := rangeFor(a.budget, need, reserved)
	var mem []byte
	var ran bool
	var err error
	for {
		if mem, ran, err = a.mem.reserve(size); err == nil {
			break
		}
		if size/2 < need {
			return nil, err
		}
		size = alignUp(size/2, chunkBytes)
	}
	n := len(mem) / chunkBytes
	r := &codeRange{mem: mem, base: uintptr(unsafe.Pointer(unsafe.SliceData(mem))), state: make([]uint8, n), live: make([]atomic.Uint32, n)}
	r.ran.all = ran
	if ran {
		// All its code waits for the threads.
		fetchSyncReady()
	}
	m := a.mem
	rs := append(append([]*codeRange(nil), m.rangesOf()...), r)
	m.ranges.Store(&rs)
	return r, nil
}

// withRanges gives a its ranges' state, which goes with a: its ranges
// are given back once a is gone (releaseRanges).
func withRanges(a *Arena) *Arena {
	a.mem = &arenaMem{}
	runtime.AddCleanup(a, releaseRanges, a.mem)
	return a
}

// releaseRanges gives an arena's ranges back once the arena is gone, and
// with it every code placed in it: at once, or, where the arena's
// goroutine fills a spare in them meanwhile, by the goroutine as it ends
// (refill), which holds only m, never the arena.
func releaseRanges(m *arenaMem) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.released = true
	if !m.filling {
		m.giveBack()
	}
}

// ReleaseEmpty gives back the ranges of an arena whose owner is closing,
// if no code or reservation is in them, leaving a spare's goroutine to
// finish its write first. A background job placing code later takes a
// chunk under the same lock and can grow the arena anew.
func (a *Arena) ReleaseEmpty() {
	if a == nil {
		return
	}
	m := a.mem
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(a.chunks) != 0 {
		return
	}
	if m.filling {
		m.drain = true
	} else {
		m.giveBack()
	}
}

// giveBack returns the ranges once neither code nor a spare being
// filled needs them. m.mu is held.
func (m *arenaMem) giveBack() {
	chunksMapped.Add(-m.committed)
	sparesHeld.Add(-int64(len(m.spares)))
	m.committed, m.spares = 0, nil
	for _, r := range m.rangesOf() {
		if syncsFetch && (r.ran.all || r.ran.bits != nil) {
			rangesRan.Store(true)
		}
		// The range's record may outlast its memory, whose addresses are
		// another's then.
		mem := r.mem
		r.mem = nil
		_ = releaseCode(mem)
	}
	m.ranges.Store(nil)
	m.drain = false
	if m.released {
		m.done.Store(true)
	}
}

// takeChunks is n bytes of chunks, a whole number of them, committed and
// writable, in one of the arena's ranges: a spare where n is a chunk's
// and the arena has one, else the first run of free chunks long enough,
// in a range reserved for it where none has one; but not chunks that ran
// code while others are free and code had better not wait for the threads
// (avoids). a.mem.mu is held.
func (a *Arena) takeChunks(n int) ([]byte, error) {
	a.mem.drain = false
	k := n / chunkBytes
	var r *codeRange
	at, spare := -1, -1
	if m := a.mem; k == 1 && len(m.spares) > 0 {
		spare = len(m.spares) - 1
		if s := m.spares[spare]; m.avoids(s.r, s.r.chunk(s.i, 1)) {
			// One that never ran, or a free chunk that never did.
			if spare = slices.IndexFunc(m.spares, func(s chunkRef) bool { return s.r.neverRan(s.r.chunk(s.i, 1)) }); spare < 0 {
				if r, at = m.freshRun(k); r == nil {
					spare = len(m.spares) - 1
				}
			}
		}
	}
	if m := a.mem; spare >= 0 {
		c := m.spares[spare]
		m.spares = slices.Delete(m.spares, spare, spare+1)
		sparesHeld.Add(-1)
		m.taken++
		c.r.state[c.i] = chunkUsed
		c.r.live[c.i].Store(1)
		a.mem.refill()
		return c.r.chunk(c.i, 1), nil
	}
	if r == nil {
		for _, x := range a.mem.rangesOf() {
			if at = x.freeRun(k); at >= 0 {
				r = x
				break
			}
		}
		if r != nil && a.mem.avoids(r, r.chunk(at, k)) {
			if fr, i := a.mem.freshRun(k); fr != nil {
				r, at = fr, i
			}
		}
	}
	if r == nil {
		var err error
		if r, err = a.grow(n); err != nil {
			return nil, err
		}
		at = 0
	}
	mem := r.chunk(at, k)
	if err := a.mem.commit(mem); err != nil {
		return nil, err
	}
	a.mem.committed += int64(len(mem))
	chunksMapped.Add(int64(len(mem)))
	for i := at; i < at+k; i++ {
		r.state[i] = chunkUsed
		r.live[i].Store(1)
	}
	if k == 1 {
		a.mem.refill()
	}
	return mem, nil
}

// chunk is k chunks of r from its i'th.
func (r *codeRange) chunk(i, k int) []byte {
	return r.mem[i*chunkBytes : (i+k)*chunkBytes : (i+k)*chunkBytes]
}

// freeRun is the first of k free chunks one after another in r, or -1.
func (r *codeRange) freeRun(k int) int {
	run := 0
	for i, s := range r.state {
		if s != chunkFree {
			run = 0
			continue
		}
		if run++; run == k {
			return i - k + 1
		}
	}
	return -1
}

// chunkAt is the range and first chunk of mem, one of the arena's.
func (a *Arena) chunkAt(mem []byte) (*codeRange, int) {
	at := uintptr(unsafe.Pointer(unsafe.SliceData(mem)))
	for _, r := range a.mem.rangesOf() {
		if off := at - r.base; off < uintptr(len(r.mem)) {
			return r, int(off / chunkBytes)
		}
	}
	panic("jit: a chunk not in its arena's ranges")
}

// giveChunks gives back mem, chunks takeChunks gave: kept as a spare,
// writable and filled with traps, where it is one chunk and the arena
// has room for one, else decommitted. Either way the walk no longer
// reads it (CodeWord). a.mem.mu is held.
func (a *Arena) giveChunks(mem []byte) error {
	r, at := a.chunkAt(mem)
	k := len(mem) / chunkBytes
	for i := at; i < at+k; i++ {
		r.live[i].Store(0)
	}
	m := a.mem
	if k == 1 && prefaults && len(m.spares) < spareChunks && !m.outrun(r, mem) {
		if err := m.readySpare(mem); err == nil {
			r.state[at] = chunkSpare
			m.spares = append(m.spares, chunkRef{r, at})
			sparesHeld.Add(1)
			return nil
		}
	}
	if err := m.decommit(mem); err != nil {
		for i := at; i < at+k; i++ {
			r.live[i].Store(1)
		}
		return err
	}
	m.committed -= int64(len(mem))
	chunksMapped.Add(-int64(len(mem)))
	for i := at; i < at+k; i++ {
		r.state[i] = chunkFree
	}
	return nil
}

// outrun says a chunk given back is no spare: it ran code, and where code is
// written in a thread's window, the spares are made of chunks that never did
// while there are any, in which code waits for no thread (fetchsync.go).
// m.mu is held.
func (m *arenaMem) outrun(r *codeRange, mem []byte) bool {
	if !writeWindows || r.neverRan(mem) {
		return false
	}
	fresh, _ := m.freshRun(1)
	return fresh != nil
}

// Prefill has the arena's goroutine make its spare chunks ahead of its
// first placing, its range reserved for them: a runtime with the JIT
// asks at its making.
func (a *Arena) Prefill() {
	if !prefaults {
		return
	}
	a.mem.mu.Lock()
	defer a.mem.mu.Unlock()
	if a.Ranges() == 0 {
		if _, err := a.grow(chunkBytes); err != nil {
			return
		}
	}
	a.mem.refill()
}

// refill starts the arena's goroutine where it has room for spares and
// none runs: it commits free chunks of its ranges and writes their pages
// until the arena has spareChunks spares, its ranges no free chunk, or the
// arena is gone or its runtime closed. It holds m alone, never the arena,
// so that the arena may go while it works: it then ends at its next look,
// and gives the ranges back itself, after the chunk it was filling
// (releaseRanges, ReleaseEmpty). m.mu is held.
func (m *arenaMem) refill() {
	if !prefaults || m.filling || m.released || len(m.spares) >= spareChunks {
		return
	}
	m.filling = true
	go m.fill()
}

// fill is refill's goroutine.
func (m *arenaMem) fill() {
	for {
		m.mu.Lock()
		c := chunkRef{i: -1}
		if !m.released && !m.drain && len(m.spares) < spareChunks {
			if writeWindows {
				// Code in a chunk that never ran waits for no thread.
				c.r, c.i = m.freshRun(1)
			}
			if c.r == nil {
				c.i = -1
				for _, r := range m.rangesOf() {
					if i := r.freeRun(1); i >= 0 {
						c = chunkRef{r, i}
						break
					}
				}
			}
			if c.i >= 0 {
				c.r.state[c.i] = chunkFilling
			}
		}
		if c.i < 0 {
			m.finishFill()
			m.mu.Unlock()
			return
		}
		gate := m.fillGate
		m.mu.Unlock()
		if gate != nil {
			<-gate
		}
		m.mu.Lock()
		gone := m.released || m.drain
		m.mu.Unlock()
		mem := c.r.chunk(c.i, 1)
		var err error
		if !gone {
			if err = m.commit(mem); err == nil {
				if err = m.readySpare(mem); err != nil {
					_ = m.decommit(mem)
				}
			}
		}
		m.mu.Lock()
		if gone || err != nil || m.released || m.drain {
			// The arena gone or closed meanwhile, its ranges are given back
			// whole: the chunk committed, or not, goes with them. Where a
			// chunk taken since has cancelled the release, the chunk is free
			// again and the next taken fills the spares.
			if err == nil && !gone {
				m.committed += int64(len(mem))
				chunksMapped.Add(int64(len(mem)))
			}
			c.r.state[c.i] = chunkFree
			m.finishFill()
			m.mu.Unlock()
			return
		}
		m.committed += int64(len(mem))
		chunksMapped.Add(int64(len(mem)))
		c.r.state[c.i] = chunkSpare
		m.spares = append(m.spares, c)
		sparesHeld.Add(1)
		m.mu.Unlock()
	}
}

// finishFill ends the spare's work under m.mu.
func (m *arenaMem) finishFill() {
	m.filling = false
	if m.released || m.drain {
		m.giveBack()
	}
}

// DropIdleSpares decommits the arena's spare chunks where none was taken
// since the last call: the JIT's flush calls it, so that a runtime that
// placed code once and went quiet keeps none of them committed.
func (a *Arena) DropIdleSpares() {
	if a == nil {
		return
	}
	a.mem.mu.Lock()
	defer a.mem.mu.Unlock()
	m := a.mem
	if m.taken == m.looked {
		// A spare the system did not decommit stays one, committed and
		// counted, for the next flush to try again.
		kept := 0
		for _, c := range m.spares {
			mem := c.r.chunk(c.i, 1)
			if err := m.decommit(mem); err != nil {
				m.spares[kept] = c
				kept++
				continue
			}
			c.r.state[c.i] = chunkFree
			m.committed -= int64(len(mem))
			chunksMapped.Add(-int64(len(mem)))
			sparesHeld.Add(-1)
		}
		m.spares = m.spares[:kept]
	}
	m.looked = m.taken
}

// CodeWord is the 8 bytes at addr, little-endian, where all of them lie
// in a chunk of a's that code may be placed in -- one in use, whose pages
// are committed -- and false elsewhere: in no range of a's, or in a chunk
// free or spare. What a frame record's continuation is a call of is read
// so, from the call marker before it (abi.CallMarker), with no search and
// no read of memory a stale or broken record points anywhere into.
func (a *Arena) CodeWord(addr uintptr) (uint64, bool) {
	if a == nil {
		return 0, false
	}
	p := a.mem.ranges.Load()
	if p == nil {
		return 0, false
	}
	for _, r := range *p {
		off := addr - r.base
		if off >= uintptr(len(r.mem)) || off+8 > uintptr(len(r.mem)) {
			continue
		}
		// The chunk's liveness word, and the next chunk's where the word
		// crosses into it, which a marker almost never does.
		if c := off / chunkBytes; r.live[c].Load() == 0 || (off+7)/chunkBytes != c && r.live[c+1].Load() == 0 {
			return 0, false
		}
		return binary.LittleEndian.Uint64(r.mem[off : off+8]), true
	}
	return 0, false
}

// RangeBytes reports the bytes the arena's ranges reserve, and the bytes
// of its chunks' tables (the liveness words and states), which a test
// and the design's account of memory read.
func (a *Arena) RangeBytes() (reserved, tables int) {
	if a == nil {
		return 0, 0
	}
	for _, r := range a.mem.rangesOf() {
		reserved += len(r.mem)
		tables += len(r.state) * (1 + int(unsafe.Sizeof(atomic.Uint32{})))
	}
	return reserved, tables
}

// Ranges reports how many ranges the arena has reserved.
func (a *Arena) Ranges() int {
	if a == nil {
		return 0
	}
	return len(a.mem.rangesOf())
}

// SpareChunks is how many spare chunks the process's arenas keep now.
func SpareChunks() int { return int(sparesHeld.Load()) }

// MappedBytes is the bytes of the process's arenas' committed chunks,
// spares included: what counts for a host's memory limit beside Go's own
// memory (beside.go).
func MappedBytes() int64 { return chunksMapped.Load() }

// PlacedCodes is how many pieces of code the process has placed, which a run
// of tests that is to have native code reads.
func PlacedCodes() int64 { return codesPlaced.Load() }

// ChunkBytes is an arena's chunk, which a test reads.
const ChunkBytes = chunkBytes

// MaxSpareBytes is the most an arena's spare chunks hold.
const MaxSpareBytes = spareChunks * chunkBytes

// readySpare makes mem a spare: writable as a chunk an arena places in
// is, filled with traps. Where code is written in a thread's window
// (darwin), the window is opened for the filling and closed again.
func (m *arenaMem) readySpare(mem []byte) error {
	if err := m.protect(mem, false); err != nil {
		return err
	}
	trapFill(mem)
	if writeWindows {
		return m.shut(mem)
	}
	return nil
}

// trapFill fills mem, writable, with the architecture's trap: INT3 on
// amd64, BRK #0 on arm64, in whole words there (a tail short of one is
// left as it is). One trap is written, and the first 4 KB, or all of mem
// where it is shorter, filled by copying what is filled onto what follows
// it, twice as much each time; the rest is filled by copies of that page,
// a whole number of traps each, which the copies read from the cache.
func trapFill(mem []byte) {
	n := len(mem)
	var filled int
	if runtime.GOARCH == "arm64" {
		n &^= 3
		if n == 0 {
			return
		}
		binary.LittleEndian.PutUint32(mem[:4], 0xD4200000)
		filled = 4
	} else {
		if n == 0 {
			return
		}
		mem[0] = 0xCC
		filled = 1
	}
	for filled < n && filled < 4096 {
		filled += copy(mem[filled:n], mem[:filled])
	}
	for i := filled; i < n; i += filled {
		copy(mem[i:n], mem[:filled])
	}
}
