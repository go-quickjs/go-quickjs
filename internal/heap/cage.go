package heap

import (
	"errors"
	"math"
	"reflect"
	"runtime"
	"slices"
	"sort"
	"sync"
	"sync/atomic"
	"time"
	"unsafe"

	"github.com/go-quickjs/go-quickjs/internal/addrwait"
	"github.com/go-quickjs/go-quickjs/internal/gopace"
	"github.com/go-quickjs/go-quickjs/internal/spanclock"
	weak "github.com/go-quickjs/go-quickjs/internal/weakref"
)

const (
	// is64Bit is 1 where an address has 64 bits, and a heap lies in one cage,
	// and 0 where it has 32, and a heap is of chunks mapped one by one:
	// WebAssembly's have 32, though its words have 64.
	is64Bit  = wide * (1 - narrow)
	wide     = math.MaxInt >> 62 & 1 // 1 where a word has 64 bits
	refShift = 3 * is64Bit           // 3 on 64-bit (8-byte align -> 32 GiB), 0 on 32-bit

	BlockSize = 32 << 10 // 32 KiB Immix block
	BlockMask = BlockSize - 1
	// ChunkSize is what a heap takes at a time: 2 MiB, 64 blocks. Where an address
	// has 32 bits it is 512 KiB, about what the globals need: all runtimes of a
	// process share 2 to 4 GiB of addresses, and on WebAssembly what is taken is
	// used though nothing touches it.
	ChunkSize = 2 << 20 >> (2 * (1 - is64Bit))

	MaxCageBytes    = uint64(32) << 30 // 32 GiB max addressed by uint32 Ref << 3
	MinCageBytes    = uint64(64) << 20 // 64 MiB minimum fallback cage on 64-bit
	LimitMinCage    = uint64(256) << 20
	DefaultMaxLive  = 512               // >512 live runtimes scale reservation by 16 TiB / N
	Shared47BitPool = uint64(16) << 40  // 16 TiB budget across many runtimes
	ImmortalOffset  = uint64(64) << 10  // 64 KiB..128 KiB reserved for read-only immortal pages
	HeapStartOffset = uint64(128) << 10 // heap chunks start at 128 KiB (aligned to 64 KiB everywhere)
)

// ErrMemoryLimit reports that the runtime exceeded its memory limit or exhausted its cage.
var ErrMemoryLimit = errors.New("out of memory: the runtime's memory limit was exceeded")

var (
	osPageSize   = uint64(osPage())
	liveRuntimes atomic.Int64
)

// ReserveHooks allows tests to inject reservation sizes, simulated live runtime
// counts, or failures without mutating package-global state.
type ReserveHooks struct {
	Reserve   func(size uint64) ([]byte, error)
	MapChunk  func(size uint64) ([]byte, error)
	Commit    func(mem []byte) error // asked before the system is, to refuse
	Decommit  func(mem []byte) error
	Discard   func(mem []byte) error
	KeepsWarm func() bool // in place of Heap.keepsWarm's answer
	// Clock is in place of spanclock.Now: what a collection is found to take, and
	// how long its steps are, are then not the machine's, whatever else it does.
	Clock func() time.Duration
	// NearLimit is in place of what Go's memory and its limit say: whether the
	// process is near it (Heap's nearLimit), whatever else there is in it.
	NearLimit       func() bool
	ProtectReadOnly func(mem []byte) error
	// Release is of a mapping the test made: it is called as the heap gives it back, and
	// again at each cycle of Go's as long as it refuses.
	Release          func(base uintptr, size uint64) error
	LiveRuntimeCount func() int64
	// OnRelease is told of each mapping the heap gives back.
	OnRelease func(base uintptr, size uint64)
	// Released is told of each as the system has it back, which may be later (addrwait).
	Released func(base uintptr, size uint64)
	// AddressSpace is how many more bytes the process may map.
	AddressSpace func() uint64
	// RoomForGo is in place of the look for a piece of size bytes that MakeForGo has, for
	// one of any size, and on 64 bits too.
	RoomForGo func(size uint64) error
	// MaxCageBytes overrides the target 64-bit cage size (or 32-bit soft cap)
	// for fast deterministic exhaustion tests without changing package globals.
	MaxCageBytes uint64
	// MaxRecords, where not 0, is in place of the last number a table of records
	// gives (lastRecord).
	MaxRecords uint32
}

// maps reports whether the memory is a test's.
func (h *ReserveHooks) maps() bool { return h != nil && (h.MapChunk != nil || h.Reserve != nil) }

func (h *ReserveHooks) reserve(size uint64) ([]byte, error) {
	if h != nil && h.Reserve != nil {
		return h.Reserve(size)
	}
	return osReserve(size)
}

func (h *ReserveHooks) mapChunk(size uint64) ([]byte, error) {
	if h != nil && h.MapChunk != nil {
		return h.MapChunk(size)
	}
	return osMapChunk(size)
}

func (h *ReserveHooks) commit(mem []byte) error {
	if h != nil && h.Commit != nil {
		if err := h.Commit(mem); err != nil {
			return err
		}
	}
	return osCommit(mem)
}

func (h *ReserveHooks) decommit(mem []byte) error {
	if h != nil && h.Decommit != nil {
		return h.Decommit(mem)
	}
	return osDecommit(mem)
}

func (h *ReserveHooks) discard(mem []byte) error {
	if h != nil && h.Discard != nil {
		return h.Discard(mem)
	}
	return osDiscard(mem)
}

func (h *ReserveHooks) protectReadOnly(mem []byte) error {
	if h != nil && h.ProtectReadOnly != nil {
		return h.ProtectReadOnly(mem)
	}
	return osProtectReadOnly(mem)
}

// system is how the mappings made with h go back.
func (h *ReserveHooks) system() *addrwait.System {
	if h == nil {
		return osSystem
	}
	return &addrwait.System{
		Empty: func(base uintptr, size uint64) error {
			if h.Decommit != nil {
				return h.Decommit(memAt(base, size))
			}
			return osFence(memAt(base, size))
		},
		Release: func(base uintptr, size uint64) error {
			release := osRelease
			if h.Release != nil {
				release = h.Release
			}
			err := release(base, size)
			if err == nil && h.Released != nil {
				h.Released(base, size)
			}
			return err
		},
		Dropped: dropped,
	}
}

var osSystem = &addrwait.System{
	Empty:   func(base uintptr, size uint64) error { return osFence(memAt(base, size)) },
	Release: osRelease,
	Dropped: dropped,
}

// dropped is addrwait's System.Dropped: whether Go's next cycle may find runtimes that a host
// has dropped, and what gives their memory back.
func dropped() (may bool, end func()) {
	made, begun := heapsMade.Load(), spanclock.Now()
	return liveRuntimes.Load() > 1 && sought.due(made, begun), func() {
		sought.is(made, begun, spanclock.Now())
		gopace.EndDropped()
		releases.Lock() // waits for those that a cleanup is at
		defer releases.Unlock()
	}
}

// refusedCycle is what is known of the last cycle of Go's that was run for a mapping that
// the system had refused.
type refusedCycle struct {
	sync.Mutex
	made        uint64        // the heaps that had been made as it began
	ended, took time.Duration // when it ended, and how long it ran
}

// due reports whether another may find what that one did not. It may once a heap has been
// made since, and the one that New is making is one. For a heap that grows it may at any
// time, but one is not run again before nine times as long as the last ran has gone by: a
// script that is refused memory again and again, in a process that keeps all its runtimes,
// has them cost a tenth of the time at the most.
func (f *refusedCycle) due(made uint64, now time.Duration) bool {
	f.Lock()
	defer f.Unlock()
	return made != f.made || now-f.ended >= 9*f.took
}

func (f *refusedCycle) is(made uint64, begun, ended time.Duration) {
	f.Lock()
	defer f.Unlock()
	f.made, f.ended, f.took = made, ended, ended-begun
}

var (
	heapsMade atomic.Uint64 // the heaps ever made
	sought    refusedCycle
	// releases is read-locked while a cleanup or a Close gives mappings back.
	releases sync.RWMutex
)

// memAt is the size bytes at base, which are no memory of Go's. The address is one the
// system gave, so the value read through &base is a pointer no Go memory is at.
func memAt(base uintptr, size uint64) []byte {
	return unsafe.Slice((*byte)(*(*unsafe.Pointer)(unsafe.Pointer(&base))), size)
}

func (h *ReserveHooks) addressSpace() uint64 {
	if h != nil && h.AddressSpace != nil {
		return h.AddressSpace()
	}
	return osAddressSpace()
}

func (h *ReserveHooks) liveCount() int64 {
	if h != nil && h.LiveRuntimeCount != nil {
		return h.LiveRuntimeCount()
	}
	return liveRuntimes.Load()
}

// mappingEntry describes one OS mapping owned by a runtime: as numbers, for which Go's
// collector never looks for an object of its own once the addresses may be its heap's.
type mappingEntry struct {
	base uintptr
	size uint64
	back uint64 // how much of it has gone back to the system, as release takes it in parts
	late bool   // structures have pointers into it, up to the heap's end (addrwait's GiveLate)
}

// mappingSet is the standalone descriptor attached to mappingOwner's cleanup.
// It holds no reference to *Heap or *Runtime so cleanup can run if a
// runtime is abandoned without Close().
type mappingSet struct {
	// releasing is held for a call of release, before mu.
	releasing sync.Mutex

	mu       sync.Mutex
	released bool // or about to be: release was called
	counted  bool
	hooks    *ReserveHooks
	sys      *addrwait.System // hooks'
	entries  []mappingEntry
	pace     *gopace.Heap // the entry of the heap that has the mappings
	warm     atomic.Int64 // what of warmAll is in them
	rests    atomic.Bool  // the heap is one of resting
	fenced   atomic.Int64 // what of fencesAll is in them
}

// newPace returns the pace's entry of the heap that ends as the mappings of o are released.
// It tells the pace how it is known that its runtime was dropped, which has them released
// before o's cleanup may run.
func (o *mappingOwner) newPace() *gopace.Heap {
	s, at := o.set, weak.Make(o)
	p := gopace.NewHeapOf(func(p *gopace.Heap) (func() bool, func() bool) {
		return func() bool { return at.Value() == nil }, func() bool {
			if p.Held() <= releasePart {
				return s.release(math.MaxInt) // in no parts, of all the addresses reserved
			}
			return s.release(releasePart)
		}
	})
	s.mu.Lock()
	s.pace = p
	s.mu.Unlock()
	return p
}

// gaveBack tells the pace of n bytes that went back to the system without the
// heap's doing.
func (s *mappingSet) gaveBack(n uint64) {
	s.mu.Lock()
	p := s.pace
	s.mu.Unlock()
	if p != nil {
		p.HoldsLess(n)
	}
}

func (s *mappingSet) add(e mappingEntry) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.released {
		return
	}
	s.entries = append(s.entries, e)
}

func (s *mappingSet) remove(base uintptr) (mappingEntry, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i, e := range s.entries {
		if e.base == base {
			last := len(s.entries) - 1
			s.entries[i] = s.entries[last]
			s.entries[last] = mappingEntry{}
			s.entries = s.entries[:last]
			return e, true
		}
	}
	return mappingEntry{}, false
}

// giveBack gives e back, which s has no more. Every pointer into it has been cleared, and
// its addresses are Go's heap's to have when addrwait says so. Where the memory is Go's own
// its collector frees it with the last pointer.
func (s *mappingSet) giveBack(e mappingEntry) {
	if h := s.hooks; h != nil {
		if h.OnRelease != nil {
			h.OnRelease(e.base, e.size)
		}
		if h.Release != nil && h.Release(e.base, e.size) == nil {
			return
		}
	}
	switch {
	case goMemory:
	case e.late:
		s.sys.GiveLate(e.base, e.size)
	default:
		s.sys.Give(e.base, e.size)
	}
}

// newMapping has get map size bytes, or takes addresses that wait: taken says so, and that
// nothing of them is committed. It is s's once it is added.
func (c *cage) newMapping(size uint64, get func(size uint64) ([]byte, error)) (mem []byte, e mappingEntry, taken bool, err error) {
	if gopace.ChecksLocks() {
		c.unlocked()
	}
	if goMemory {
		mem, err = get(size)
		return mem, mappingEntry{base: sliceBase(mem), size: size}, false, err
	}
	e.base, e.size, taken, err = c.owner.set.sys.Make(size, func() (uintptr, error) {
		if is64Bit == 0 && !c.hooks.maps() {
			roomLook.Lock()
			defer roomLook.Unlock()
		}
		mem, err := get(size)
		if err == nil && is64Bit == 0 {
			if err = c.leavesRoom(); err != nil {
				_ = osRelease(sliceBase(mem), size)
				return 0, err
			}
		}
		return sliceBase(mem), err
	}, c.mayRunCycle)
	if err == nil {
		mem = memAt(e.base, size)
	}
	c.refusal = err
	return mem, e, taken, err
}

// commit asks the system for the memory behind mem.
func (c *cage) commit(mem []byte) error {
	c.refusal = c.hooks.commit(mem)
	return c.refusal
}

// Refusal is why the system refused the heap the memory or the addresses it last asked
// for, nil where it gave them, or was not asked, the heap being full: an allocation that
// finds none says no more than ErrMemoryLimit.
func (h *Heap) Refusal() error { return h.cage.refusal }

// Most is how many bytes the heap may take at most: its cage's, or where addresses have 32
// bits what of them it may map.
func (h *Heap) Most() uint64 {
	if is64Bit == 0 {
		return h.cage.maxBytes32
	}
	return h.cage.size()
}

// roomForGo is how much of the addresses a mapping is to leave in one piece where they have
// 32 bits, or a sixteenth of what the heap may have where that is less. Without any, Go can
// neither grow its heap nor begin a thread, as for a cycle of its collector, and ends the
// process. So it is the engine that is refused, while the cycle that may find room can
// still be run (addrwait's Make).
const roomForGo = 64 << 20

// roomLook is held from a mapping until it is known what it leaves: one heap would take the
// piece that another looks at for missing, and be refused; or the one that Go is about to be
// asked for. Who has it makes six calls of the system at the most, or allocates that piece,
// and waits for no other lock and no other heap.
var roomLook sync.Mutex

// goArena is what Go's allocator takes of the addresses at a time where they have 32 bits,
// and what it asks for beside a larger piece, to have it begin at a multiple of that
// (runtime.sysReserveAligned).
const goArena = 4 << 20

// MakeForGo is a slice of n elements with room for room, all zero: nil where
// addresses have 32 bits and the system has no room for it. Go would end the process there.
// So a piece that is too large to come out of what every mapping leaves Go (roomForGo) is
// asked for first, and with it as much as a mapping is to leave. Where there is none the
// caller does without, or ends the script, with an error that says what the system said
// (Refusal). mayWait is that a cycle of Go's may be run, which may find room.
func MakeForGo[T any](h *Heap, n, room int, mayWait bool) []T {
	if uint64(room)*uint64(unsafe.Sizeof(*new(T))) < h.asksFrom {
		return make([]T, n, room)
	}
	return askForGo[T](h, n, room, mayWait)
}

// asksFrom is how large a piece of Go's is asked for before it is made, in a heap with hooks.
func asksFrom(hooks *ReserveHooks) uint64 {
	switch {
	case hooks != nil && hooks.RoomForGo != nil:
		return 0
	case is64Bit == 0 && !hooks.maps():
		return goArena
	}
	return math.MaxUint64
}

// AsksFrom is the size from which on MakeForGo asks.
func (h *Heap) AsksFrom() uint64 { return h.asksFrom }

func askForGo[T any](h *Heap, n, room int, mayWait bool) (made []T) {
	h.askForGo(uint64(room)*uint64(unsafe.Sizeof(*new(T))), mayWait, func() { made = make([]T, n, room) })
	return made
}

// askForGo has make run if there is room for size bytes of Go's.
func (h *Heap) askForGo(size uint64, mayWait bool, make func()) {
	c := h.cage
	look := func() error {
		if c.hooks != nil && c.hooks.RoomForGo != nil {
			return c.hooks.RoomForGo(size)
		}
		if size > math.MaxUint32-2*goArena {
			return ErrMemoryLimit
		}
		size := alignUp64(size, goArena) + goArena
		mem, err := osReserve(size)
		if err == nil {
			err = c.leavesRoom()
			_ = osRelease(sliceBase(mem), size)
		}
		return err
	}
	if gopace.ChecksLocks() {
		c.unlocked()
	}
	// No range that waits has so many bytes: none is taken for it.
	_, _, _, err := c.owner.set.sys.Make(math.MaxUint64, func() (uintptr, error) {
		roomLook.Lock() // no other heap takes the piece before Go has
		defer roomLook.Unlock()
		err := look()
		if err == nil {
			make()
		}
		return 0, err
	}, func() bool { return mayWait && c.mayRunCycle() })
	if c.refusal = err; err == ErrMemoryLimit {
		c.refusal = nil // the system was not asked
	}
}

// leavesRoom returns the system's error where there is no such piece.
func (c *cage) leavesRoom() error {
	if c.hooks.maps() {
		return nil // a test's memory
	}
	room := min(roomForGo, alignDown64(c.maxBytes32/16, osReserveAlign))
	if room == 0 {
		return nil
	}
	mem, err := osReserve(room)
	if err != nil {
		return err
	}
	return osRelease(sliceBase(mem), room)
}

// mayRunCycle reports whether a whole cycle of Go's may be run where memory for c is asked
// for: not within a collection of its heap. The mapping is refused then.
func (c *cage) mayRunCycle() bool { return c.collects == nil || !*c.collects }

// unlocked panics, in a test, where memory is asked for under a lock: a cycle of Go's may
// have to be run for it.
func (c *cage) unlocked() {
	set := c.owner.set
	gopace.Unlocked("the mappings' list", &set.mu)
	gopace.Unlocked("the mappings' giving back", &set.releasing)
	gopace.Unlocked("the cage's warm spans", &c.warm.mu)
	gopace.Unlocked("the list of cages with warm spans", &warmCages)
	gopace.Unlocked("the list of kept cages", &keptCages)
	if c.alsoUnlocked != nil {
		c.alsoUnlocked()
	}
}

// AlsoUnlocked has look called, in a test (gopace.CheckLocks), as well where the heap maps
// memory: it panics where a lock is locked that its runtime may have locked.
func (h *Heap) AlsoUnlocked(look func()) { h.cage.alsoUnlocked = look }

// count says whether the runtime s is of counts as alive.
func (s *mappingSet) count(alive bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.released || s.counted == alive {
		return
	}
	if s.counted = alive; alive {
		liveRuntimes.Add(1)
	} else {
		liveRuntimes.Add(-1)
	}
}

// releaseAll releases every mapping in s that has not been (idempotent).
func (s *mappingSet) releaseAll() {
	releases.RLock()
	defer releases.RUnlock()
	for s.release(math.MaxInt) {
	}
}

// releasePart is what a script stands still for, on one CPU, as a runtime goes that was
// dropped (gopace's NewHeapOf): the system takes under a millisecond for so many pages.
const releasePart = 16 << 20

// release releases a mapping in s, or gives most bytes of it back to the system where it
// has more, and reports whether there is more to release. The first call has s count for
// nothing any more. Two goroutines may come to the same set: who has come for all of it
// waits until the other has done its part, and who takes parts leaves it to one that is
// at all of it.
func (s *mappingSet) release(most int) (more bool) {
	if most == math.MaxInt {
		s.releasing.Lock()
	} else if !s.releasing.TryLock() {
		return false
	}
	defer s.releasing.Unlock()
	s.mu.Lock()
	first, counted := !s.released, s.counted
	s.released, s.counted = true, false
	var e mappingEntry
	part := false
	if len(s.entries) != 0 {
		e = s.entries[0]
		if part = e.size-e.back > uint64(most); part {
			s.entries[0].back += uint64(most)
		} else {
			s.entries = s.entries[1:]
		}
	}
	more = len(s.entries) != 0
	hooks := s.hooks
	pace := s.pace
	s.mu.Unlock()

	if first {
		if pace != nil {
			pace.Close()
		}
		warmAll.Add(-s.warm.Swap(0))
		fencesAll.Add(-s.fenced.Swap(0))
		s.restsNoMore()
		if counted {
			liveRuntimes.Add(-1)
		}
	}
	if part {
		_ = hooks.decommit(memAt(e.base+uintptr(e.back), uint64(most))) // the whole goes in the end
	} else if e.size != 0 {
		s.giveBack(e)
	}
	return more
}

// mappingOwner is the Go-heap object kept live via runtime.KeepAlive across
// accesses into mapped storage.
type mappingOwner struct {
	set     *mappingSet
	cleanup runtime.Cleanup
}

func newMappingOwner(hooks *ReserveHooks, countLive bool) *mappingOwner {
	if runtime.GOARCH == "wasm" {
		// To the cleanups of heaps dropped: nothing stops a goroutine there,
		// so that one that makes runtimes and drops them, without waiting for
		// anything, would have none of their memory back.
		runtime.Gosched()
	}
	if countLive {
		liveRuntimes.Add(1)
		heapsMade.Add(1)
	}
	set := &mappingSet{
		hooks:   hooks,
		sys:     hooks.system(),
		counted: countLive,
	}
	owner := &mappingOwner{set: set}
	owner.cleanup = runtime.AddCleanup(owner, func(ms *mappingSet) {
		ms.releaseAll()
	}, set)
	return owner
}

func (o *mappingOwner) close() {
	if o == nil {
		return
	}
	o.cleanup.Stop()
	o.set.releaseAll()
	runtime.KeepAlive(o)
}

// mappingDirEntry is a sorted address-range entry for 32-bit debug validation
// and unmapping.
type mappingDirEntry struct {
	base uintptr
	size uint64
}

// mappingDir stores noncontiguous OS mappings sorted by base address.
type mappingDir struct {
	entries []mappingDirEntry
}

func (d *mappingDir) insert(mem []byte) {
	if len(mem) == 0 {
		return
	}
	base := sliceBase(mem)
	i := sort.Search(len(d.entries), func(i int) bool {
		return d.entries[i].base >= base
	})
	d.entries = append(d.entries, mappingDirEntry{})
	copy(d.entries[i+1:], d.entries[i:])
	d.entries[i] = mappingDirEntry{base: base, size: uint64(len(mem))}
}

func (d *mappingDir) remove(base uintptr) {
	i := sort.Search(len(d.entries), func(i int) bool {
		return d.entries[i].base >= base
	})
	if i < len(d.entries) && d.entries[i].base == base {
		copy(d.entries[i:], d.entries[i+1:])
		d.entries[len(d.entries)-1] = mappingDirEntry{}
		d.entries = d.entries[:len(d.entries)-1]
	}
}

// has reports whether [addr, addr+extent) lies in one of the mappings, in overflow-safe
// uint64 arithmetic. It rejects Ref(0), addresses below base before subtraction,
// wraparound sums, and out-of-range offsets. The end of a mapping is in it where extent
// is 0.
func (d *mappingDir) has(addr uintptr, extent uint64) bool {
	if addr == 0 {
		return false
	}
	// Find the last entry with base <= addr.
	i := sort.Search(len(d.entries), func(i int) bool {
		return d.entries[i].base > addr
	})
	if i == 0 {
		return false
	}
	e := d.entries[i-1]
	off := uint64(addr) - uint64(e.base)
	return off <= e.size && extent <= e.size-off
}

// cageSpan is a free virtual range inside the 64-bit cage's LOS region.
type cageSpan struct {
	off  uint64
	size uint64
}

// cageChunk tracks one chunk of ChunkSize.
type cageChunk struct {
	off       uint64 // offset in 64-bit cage (0 on 32-bit)
	slot      int    // which of the cage's slots it has, on 32-bit
	base      uintptr
	hold      memHold
	mapping   uintptr // the base of its mapping on 32-bit
	committed bool
	usedBlks  int          // number of blocks currently allocated/live in this chunk
	blocks    []*blockMeta // its blocks that have been used, the lowest first, of 64
}

// mem is the chunk's memory. Neither a chunk nor a block nor a large object has a pointer
// or a slice into its own: on 32-bit it goes back while the heap lives (addrwait).
func (ch *cageChunk) mem() []byte { return memAt(ch.base, ChunkSize) }

// cage manages virtual address space and OS chunks/spans for one Heap.
type cage struct {
	owner    *mappingOwner
	hooks    *ReserveHooks
	collects *bool // its heap's busy, once it has one
	// forChunk is asked, where addresses have 32 bits, before a chunk is mapped
	// (Heap.roomForChunk).
	forChunk func() error

	alsoUnlocked func() // Heap.AlsoUnlocked
	refusal      error  // Heap.Refusal

	// 64-bit cage state.
	mem          []byte // aligned [0 : reservedSize]
	basePtr      unsafe.Pointer
	baseAddr     uintptr
	reservedSize uint64
	first        uint64       // the first chunk's offset (firstChunk)
	low          uint64       // what a small cage has below it, beyond its size (lowRoom)
	firstRef     Ref          // and as a reference
	chunkNext    uint64       // next uncommitted chunk offset (grows up from first)
	losFloor     uint64       // lowest LOS offset (grows down from objectsEnd)
	stackFloor   uint64       // where the value stacks begin, reserved before any large object
	chunkReady   bool         // the first chunk is committed already, and zero (cage.keep)
	freeLOSSpans []cageSpan   // coalesced decommitted LOS spans in [losFloor, objectsEnd)
	freeLOSBytes uint64       // what they hold
	reserve      uint64       // what stays free of the cage until it is spent (Heap.spaceSpent)
	spent        bool         // the reserve is being used
	fences       *fences      // what waits unreadable until it is free (Checks' Fences)
	warm         warmSpans    // committed spans of dead large objects (64-bit)
	chunks       []*cageChunk // all created chunks (64-bit and 32-bit)
	decommChunks []*cageChunk // decommitted chunks (64-bit only) available to recommit

	// 32-bit single-base state and mapping directory.
	firstChunkPtr  unsafe.Pointer
	firstChunkAddr uintptr
	dir            mappingDir
	slots          chunkSlots

	// Accounting.
	committedBytes uint64
	givenBlocks    int    // the free blocks of committed chunks whose pages have gone back (Heap.GiveFree)
	stackBytes     uint64 // the part that is the value stacks', most of it touched by nothing
	stackSpace     uint64 // the addresses the value stacks have on 32-bit
	maxBytes32     uint64 // the most a 32-bit runtime maps
}

func targetCageSize(hooks *ReserveHooks) uint64 {
	return targetCageSizeFor(hooks, hooks.liveCount())
}

func targetCageSizeFor(hooks *ReserveHooks, n int64) uint64 {
	if is64Bit == 0 {
		return 0
	}
	if hooks != nil && hooks.MaxCageBytes > 0 {
		return alignUp64(hooks.MaxCageBytes, ChunkSize)
	}
	maxCage := MaxCageBytes
	if raceMaxCageBytes > 0 && raceMaxCageBytes < maxCage {
		maxCage = raceMaxCageBytes
	}
	if n > DefaultMaxLive {
		per := Shared47BitPool / uint64(n)
		per = alignDown64(per, ChunkSize)
		if per > maxCage {
			per = maxCage
		}
		if per < MinCageBytes {
			per = MinCageBytes
		}
		return per
	}
	return maxCage
}

// maxCage32 is the most a runtime maps on a 32-bit platform, half of the
// address space a process is sure of there, 2 GiB, or WebAssembly's 4: Go's
// heap has the rest, whose allocator ends the process where it finds none.
const maxCage32 = 1 << 30 << wide

func newCage(hooks *ReserveHooks) (*cage, error) {
	var want uint64
	if is64Bit == 1 && hooks == nil {
		// Check the kept-cage store before allocating a mappingOwner and
		// registering its cleanup, which a cache hit immediately discards.
		want = targetCageSizeFor(nil, liveRuntimes.Load()+1)
		if space := addSat(osAddressSpace(), osSystem.Waiting()); want > space/2 {
			want = max(alignDown64(space/5*2, ChunkSize), MinCageBytes) // and its lowRoom
		}
		if kept := takeKeptCage(want); kept != nil {
			return kept, nil
		}
	}
	owner := newMappingOwner(hooks, hooks == nil || hooks.LiveRuntimeCount == nil)
	c := &cage{
		owner: owner,
		hooks: hooks,
	}
	if is64Bit == 0 {
		if hooks != nil && hooks.MaxCageBytes > 0 {
			c.maxBytes32 = hooks.MaxCageBytes
		} else {
			c.maxBytes32 = maxCage32
			if space := owner.set.space(); space/2 < maxCage32 {
				c.maxBytes32 = max(space/2, LimitMinCage)
				addrwait.Within(space / 8)
			}
		}
		c.reserve = min(alignDown64(c.maxBytes32/8, ChunkSize), maxReserve)
		// Map a 1-page anchor kept until close() so firstChunkPtr stays valid
		// even when every chunk and LOS span is released back to the OS.
		anchorSz := osPageSize
		if anchorSz < 4096 {
			anchorSz = 4096
		}
		anchor, e, err := c.mapChunk(anchorSz)
		if err != nil {
			owner.close()
			return nil, err
		}
		anchorBase := sliceBase(anchor)
		c.firstChunkPtr = unsafe.Pointer(unsafe.SliceData(anchor))
		c.firstChunkAddr = anchorBase
		e.late = true
		owner.set.add(e)
		if err := initImmortal32(); err != nil {
			c.forget()
			owner.close()
			return nil, err
		}
		c.dir.insert(immortalState.mem32)
		return c, nil
	}

	// The rest of the program lives in the same address space, Go's heap and
	// other runtimes among it: where that is small -- a limit is set on it, or
	// a try fails -- the cage takes half of what there is, or less.
	if want == 0 {
		want = targetCageSize(hooks)
		if space := owner.set.space(); want > space/2 {
			want = max(alignDown64(space/5*2, ChunkSize), MinCageBytes) // and its lowRoom
		}
	}
	target := targetCageSize(hooks)
	minCage := MinCageBytes
	if hooks != nil && hooks.MaxCageBytes > 0 && want < minCage {
		minCage = want
	}
	var (
		raw     []byte
		resSize uint64
		lastErr error
	)
	set := owner.set
	for sz := want; sz >= minCage; {
		r, e, taken, err := c.newMapping(cageReserve(sz), hooks.reserve)
		if half := alignDown64(sz/2, ChunkSize); err == nil && lastErr != nil && !taken && half >= minCage {
			// Nothing has a pointer there, and the half is to have the addresses.
			if r = nil; set.sys.Release(e.base, e.size) != nil {
				set.giveBack(e)
			}
			sz = half
			r, e, _, err = c.newMapping(cageReserve(sz), hooks.reserve)
		}
		if err == nil {
			e.late = true
			if set.add(e); sz < target {
				addrwait.Within(e.size) // that wait: the process has fewer addresses than most
			}
			raw = r
			c.low = lowRoom(sz)
			resSize = sz + c.low
			break
		}
		lastErr = err
		if sz == minCage {
			break
		}
		next := alignDown64(sz/2, ChunkSize)
		if next < minCage {
			next = minCage
		}
		sz = next
	}
	if raw == nil {
		owner.close()
		if lastErr == nil {
			lastErr = ErrMemoryLimit
		}
		return nil, lastErr
	}

	rawBase := sliceBase(raw)
	alignedBase := cageBase(rawBase, resSize)
	pad := uint64(alignedBase - rawBase)
	view := raw[pad : pad+resSize]

	c.mem = view
	c.baseAddr = alignedBase
	c.basePtr = unsafe.Pointer(unsafe.SliceData(view))
	c.reservedSize = resSize
	c.start()

	if err := c.installImmortal64(); err != nil {
		c.forget()
		owner.close()
		return nil, err
	}
	return c, nil
}

// halfWord is what the lower half of a word counts.
const halfWord = 1 << 32

// stackAlign is what the two lowest bytes of an address count: a region of the
// value stack begins at a multiple of it (reserveStackRegion).
const stackAlign = 1 << 16

// cageReserve is the address space that a cage for size bytes takes.
func cageReserve(size uint64) uint64 {
	size += lowRoom(size)
	return size + cageRoom(size)
}

// cageRoom is what is reserved beyond a cage of size bytes, to place it in.
func cageRoom(size uint64) uint64 {
	if size < 2*halfWord {
		return osReserveAlign
	}
	return osReserveAlign + halfWord
}

// cageBase is where a cage of size bytes begins in a reservation of cageRoom
// more: half way between two multiples of 4 GiB, where there is room for it.
//
// A variable of 32 bits lies in a word whose upper half nothing may have
// written, with that of an address that was there before, and a scan of the
// stack has to read the word as an address. The addresses a frame had are
// mostly of the value stack, at the cage's end, or of the first chunks, and
// the numbers mostly small, of either sign: from here both lead out of the
// heap. In a cage that began and ended anywhere such a word, in one of the
// interpreter's frames, kept a dropped string of 20 MB in 17 of 300 processes.
func cageBase(raw uintptr, size uint64) uintptr {
	if size < 2*halfWord {
		return uintptr(alignUp64(uint64(raw), osReserveAlign))
	}
	return uintptr(alignUp64(uint64(raw)+halfWord/2, halfWord) - halfWord/2)
}

// tagRefs is the first of the references that are the high halves of values:
// of every value that is no number, whose tag has the 12 bits of a negative
// NaN, and of a negative int32's 32 bits down to -1<<20.
const tagRefs = 0xFFF0_0000

// RefsEnd is the least reference that is no object's in a 64-bit cage of any
// size: what lies there is what objectsEnd gives up.
const RefsEnd Ref = tagRefs

// objectsEnd is where a 64-bit cage of the given size ends for objects: below
// tagRefs. A scan of the stack reads each half of a word as a reference to
// any byte of an object, and the words of the engine's frames are full of
// values, of small negative numbers and of register code's instructions, whose
// last operand, a jump back among them, is their highest 16 bits. The large
// objects lie from the cage's end down, and one of 400 MB there was kept by an
// instruction in the frame of the interpreter's loop for as long as the script
// ran, with what it refers to. What is given up is 8 MB of addresses.
func objectsEnd(size uint64) uint64 {
	return min(size, uint64(tagRefs)<<refShift)
}

// start lays out a 64-bit cage none of whose addresses are taken: a new one,
// and a kept one for the next heap.
func (c *cage) start() {
	c.first = firstChunk(c.reservedSize)
	if c.low != 0 {
		c.first = c.low + HeapStartOffset
	}
	c.firstRef = Ref(c.first >> refShift)
	c.chunkNext = c.first
	c.losFloor = objectsEnd(c.reservedSize)
	c.stackFloor = c.losFloor
	c.reserve = min(alignDown64(c.size()/8, ChunkSize), maxReserve)
}

// size is the bytes the cage was made for.
func (c *cage) size() uint64 { return c.reservedSize - c.low }

func (c *cage) close() {
	if c == nil {
		return
	}
	c.closeWarm()
	c.endFences()
	c.forget()
	c.owner.close()
}

// forget clears the addresses in the cage that a host has with a closed runtime: that
// memory is another heap's next, or Go's.
func (c *cage) forget() {
	c.mem, c.basePtr, c.firstChunkPtr = nil, nil, nil
	c.baseAddr, c.firstChunkAddr = 0, 0
	c.chunks, c.decommChunks = nil, nil
	c.dir.entries = nil
}

// space is how many bytes the process may map, those that wait with it.
func (s *mappingSet) space() uint64 { return addSat(s.hooks.addressSpace(), s.sys.Waiting()) }

func addSat(a, b uint64) uint64 {
	if a+b < a {
		return math.MaxUint64
	}
	return a + b
}

// mapChunk maps size bytes that may be read and written, all zero.
func (c *cage) mapChunk(size uint64) ([]byte, mappingEntry, error) {
	set := c.owner.set
	mem, e, taken, err := c.newMapping(size, c.hooks.mapChunk)
	if taken {
		if err = c.commit(mem); err != nil {
			mem = nil
			set.giveBack(e)
		}
	}
	return mem, e, err
}

// ptrAt returns an unsafe.Pointer to offset/address ref inside the cage or
// 32-bit chunks. On 32-bit, uses single-base unsafe.Add from the first chunk
// (docs/engine-heap-design.md "How Go code reaches the heap").
//
//go:nosplit
func (c *cage) ptrAt(ref Ref) unsafe.Pointer {
	if is64Bit == 1 {
		return unsafe.Add(c.basePtr, uintptr(ref)<<refShift)
	}
	// 32-bit: ref is the raw address. A signed delta from firstChunkAddr
	// reaches chunks both above and below the first chunk with one addition,
	// and passes checkptr=2 because the result lies outside Go's heap, stacks
	// and data (on WebAssembly it is in Go's heap, in another object of it).
	return unsafe.Add(c.firstChunkPtr, int(uintptr(ref)-c.firstChunkAddr))
}

// addrOf converts a Ref to its raw uintptr address.
func (c *cage) addrOf(ref Ref) uintptr {
	if is64Bit == 1 {
		return c.baseAddr + (uintptr(ref) << refShift)
	}
	return uintptr(ref)
}

// refOf converts a raw uintptr address inside the cage/chunks back to a Ref.
func (c *cage) refOf(addr uintptr) Ref {
	if is64Bit == 1 {
		return Ref((addr - c.baseAddr) >> refShift)
	}
	return Ref(addr)
}

// maxReserve bounds the reserve of a cage, an eighth of a small one.
const maxReserve = 64 << 20

// free is how many bytes of the cage nothing takes, of whichever kind.
func (c *cage) free() uint64 {
	if is64Bit == 0 {
		return c.maxBytes32 - min(c.committedBytes, c.maxBytes32)
	}
	return c.losFloor - c.chunkNext + uint64(len(c.decommChunks))*ChunkSize + c.freeLOSBytes + c.fences.large()
}

// hasRoom says n more bytes leave the reserve, if it is not being spent.
func (c *cage) hasRoom(n uint64) bool {
	c.settleWarm()
	if c.leaves(n) || c.finishAside() && c.leaves(n) {
		return true
	}
	c.refusal = nil // the heap is full: what the system said before is not why
	return false
}

func (c *cage) leaves(n uint64) bool {
	free := c.free()
	return n <= free && (c.spent || free-n >= c.reserve)
}

// acquireChunk obtains a committed chunk of ChunkSize.
func (c *cage) acquireChunk() (*cageChunk, error) {
	if is64Bit == 1 {
		if !c.hasRoom(ChunkSize) {
			return nil, ErrMemoryLimit
		}
		if n := len(c.decommChunks); n > 0 {
			ch := c.decommChunks[n-1]
			c.decommChunks[n-1] = nil
			c.decommChunks = c.decommChunks[:n-1]
			if err := c.commit(ch.mem()); err != nil {
				c.decommChunks = append(c.decommChunks, ch)
				return nil, err
			}
			ch.committed = true
			c.committedBytes += ChunkSize
			return ch, nil
		}
		if c.chunkNext+ChunkSize > c.losFloor {
			return nil, ErrMemoryLimit
		}
		off := c.chunkNext
		mem := c.mem[off : off+ChunkSize]
		if c.chunkReady {
			c.chunkReady = false
		} else if err := c.commit(mem); err != nil {
			return nil, err
		}
		c.chunkNext += ChunkSize
		ch := &cageChunk{
			off:       off,
			base:      sliceBase(mem),
			hold:      holdMem(mem),
			committed: true,
		}
		c.chunks = append(c.chunks, ch)
		c.committedBytes += ChunkSize
		return ch, nil
	}

	// 32-bit: map a new chunk aligned to BlockSize (32 KiB) by mapping
	// ChunkSize + BlockSize and slicing the aligned window.
	if !c.hasRoom(ChunkSize) {
		return nil, ErrMemoryLimit
	}
	if c.forChunk != nil {
		if err := c.forChunk(); err != nil {
			return nil, err
		}
	}
	raw, e, err := c.mapChunk(ChunkSize + BlockSize)
	if err != nil {
		return nil, err
	}
	rawBase := sliceBase(raw)
	alignedBase := uintptr(alignUp64(uint64(rawBase), BlockSize))
	pad := uint64(alignedBase - rawBase)
	view := raw[pad : pad+ChunkSize]
	if c.firstChunkPtr == nil {
		c.firstChunkPtr = unsafe.Pointer(unsafe.SliceData(view))
		c.firstChunkAddr = alignedBase
	}
	c.owner.set.add(e)
	c.dir.insert(view)
	ch := &cageChunk{
		base:      alignedBase,
		hold:      holdMem(view),
		mapping:   rawBase,
		committed: true,
	}
	c.chunks = append(c.chunks, ch)
	c.slots.take(ch)
	c.committedBytes += ChunkSize
	return ch, nil
}

// decommitChunk releases an empty chunk's physical pages back to the OS.
// It reports false where the chunk stays committed, the system having kept
// its pages: its blocks are the caller's still, and hold what they held.
func (c *cage) decommitChunk(ch *cageChunk) bool {
	if !ch.committed || ch.usedBlks != 0 || c.fences.holds() {
		return false
	}
	if is64Bit == 1 {
		if c.hooks.decommit(ch.mem()) != nil {
			return false
		}
		ch.committed = false
		c.committedBytes -= ChunkSize
		c.noneGiven(ch)
		c.decommChunks = append(c.decommChunks, ch)
		return true
	}
	// 32-bit: unmap idle chunk completely (firstChunkPtr is anchored separately).
	c.dir.remove(ch.base)
	c.slots.leave(ch)
	ch.committed = false
	c.noneGiven(ch)
	c.committedBytes -= ChunkSize
	// Remove ch from c.chunks so unmapped descriptors do not accumulate.
	for i, existing := range c.chunks {
		if existing == ch {
			last := len(c.chunks) - 1
			c.chunks[i] = c.chunks[last]
			c.chunks[last] = nil
			c.chunks = c.chunks[:last]
			break
		}
	}
	ch.hold = memHold{} // the lists of blocks may have its own still, and past their ends too
	if e, ok := c.owner.set.remove(ch.mapping); ok {
		c.owner.set.giveBack(e)
	}
	return true
}

// noBlock is no block's number.
const noBlock = ^uintptr(0)

// blockOf is the number of the block that place (scanWord) is in, by which a
// scan of the goroutine's stack keeps what it knows of each: noBlock, or on
// 64-bit any number that no block has, if there is none.
func (c *cage) blockOf(place uintptr) uintptr {
	if is64Bit == 1 {
		return (place - uintptr(c.first)) >> 15
	}
	return c.slots.blockOf(place)
}

// numBlocks is one more than the highest number of a block.
func (c *cage) numBlocks() int {
	if is64Bit == 1 {
		return int((c.chunkNext - c.first) >> 15)
	}
	return len(c.slots.bases) * (ChunkSize / BlockSize)
}

// noObjects reports whether no object can ever be at place.
func (c *cage) noObjects(place uintptr) bool {
	if is64Bit == 1 {
		return place < uintptr(c.first) || place >= uintptr(objectsEnd(c.reservedSize))
	}
	return place < 1<<16 || uint64(place) > math.MaxUint32
}

// unused reports whether no object has been at place yet, as far as the cage
// tells without a search.
func (c *cage) unused(place uintptr) bool {
	return is64Bit == 1 && place >= uintptr(c.chunkNext) && place < uintptr(c.losFloor)
}

// reserved reports whether address p is in the cage of a 64-bit system.
func (c *cage) reserved(p uintptr) bool {
	return is64Bit == 1 && p-c.baseAddr < uintptr(c.reservedSize)
}

// chunkSlots numbers the chunks of a 32-bit system, which lie anywhere, so
// that each block has a number that stays its own: a chunk has a slot for as
// long as it is mapped, and the next one that is free then.
type chunkSlots struct {
	bases []uintptr // by slot; 1, which no chunk has, where it is free
	// at has, for each ChunkSize of addresses, one more than the slots of the
	// chunks that lie there: a chunk is on two of them, and so two at most are
	// on each.
	at *[1 << 32 / ChunkSize][2]uint16
}

func (s *chunkSlots) take(ch *cageChunk) {
	if s.at == nil {
		s.at = new([1 << 32 / ChunkSize][2]uint16)
	}
	if ch.slot = slices.Index(s.bases, 1); ch.slot < 0 {
		ch.slot = len(s.bases)
		s.bases = append(s.bases, 0)
	}
	s.bases[ch.slot] = ch.base
	s.set(ch, 0, uint16(ch.slot)+1)
}

func (s *chunkSlots) leave(ch *cageChunk) {
	s.bases[ch.slot] = 1
	s.set(ch, uint16(ch.slot)+1, 0)
}

// trim forgets the free slots past the last that is taken.
func (s *chunkSlots) trim() {
	for n := len(s.bases); n > 0 && s.bases[n-1] == 1; n-- {
		s.bases = s.bases[:n-1]
	}
}

// set writes now for was wherever ch lies.
func (s *chunkSlots) set(ch *cageChunk, was, now uint16) {
	for i := ch.base / ChunkSize; i <= (ch.base+ChunkSize-1)/ChunkSize; i++ {
		s.at[i][slices.Index(s.at[i][:], was)] = now
	}
}

func (s *chunkSlots) blockOf(p uintptr) uintptr {
	if s.at == nil {
		return noBlock
	}
	for _, slot := range s.at[p/ChunkSize%uintptr(len(s.at))] {
		if slot != 0 && p-s.bases[slot-1] < ChunkSize {
			return uintptr(slot-1)*(ChunkSize/BlockSize) + (p-s.bases[slot-1])/BlockSize
		}
	}
	return noBlock
}

// validateRange checks whether [ref, ref+extent) lies within mapped heap storage
// (including the read-only immortal pages and reserved value stacks).
func (c *cage) validateRange(ref Ref, extent uint64) bool {
	if ref == RefNull {
		return false
	}
	if is64Bit == 1 {
		off := uint64(ref) << refShift
		if off >= ImmortalOffset && off < ImmortalOffset+immortalState.commitSize {
			return extent <= (ImmortalOffset+immortalState.commitSize)-off
		}
		if off < HeapStartOffset || off >= c.reservedSize {
			return false
		}
		return extent <= c.reservedSize-off
	}
	return c.dir.has(uintptr(ref), extent)
}

// reserveStackRegion reserves a non-swept virtual region for a ValueStack or
// ArgStack. On 64-bit it carves from the top of the cage so stack slots have
// standard 32-bit Refs (enabling open Cells). On 32-bit it reserves a dedicated
// OS mapping tracked in owner and mappingDir.
//
// On 64-bit a region begins at a multiple of stackAlign, and the page below it
// stays empty. A variable of one or two bytes lies in a word whose others
// nothing may have written, those of an address that was there before, and a scan
// of the stack has to read the word as an address (cageBase). An address of the
// value stack, of which a frame has most, is then still one of the value stack,
// whatever its two lowest bytes have become. And the address of its first slot
// is not the end of a large object, which the scan would keep by it. Both take
// addresses alone. On 32-bit, where any number may be an object's address, a
// region begins at the page the system gives.
func (c *cage) reserveStackRegion(maxBytes uint64) (Ref, []byte, error) {
	page := osPageSize
	if page < 4096 {
		page = 4096
	}
	spanSize := alignUp64(maxBytes, page)
	if spanSize == 0 {
		spanSize = page
	}
	if is64Bit == 1 {
		if most := spanSize + stackAlign + page; most > c.losFloor || c.losFloor-most < c.chunkNext {
			return RefNull, nil, ErrMemoryLimit
		}
		off := alignDown64(c.losFloor-spanSize, stackAlign)
		floor := off - page // where the large objects end
		if c.stackFloor == c.losFloor {
			c.stackFloor = floor
		}
		c.losFloor = floor
		mem := c.mem[off : off+spanSize]
		return Ref(off >> refShift), mem, nil
	}

	mem, e, _, err := c.newMapping(spanSize, c.hooks.reserve)
	if err != nil {
		return RefNull, nil, err
	}
	e.late = true
	c.owner.set.add(e)
	c.dir.insert(mem)
	c.stackSpace += e.size
	return Ref(e.base), mem, nil
}

// commitStackPages commits [oldBytes, newBytes) of a reserved stack region.
func (c *cage) commitStackPages(mem []byte, oldBytes, newBytes uint64) error {
	if newBytes <= oldBytes {
		return nil
	}
	if err := c.commit(mem[oldBytes:newBytes]); err != nil {
		return err
	}
	c.committedBytes += newBytes - oldBytes
	c.stackBytes += newBytes - oldBytes
	return nil
}

// losInset is how far into its memory a large object begins on WebAssembly,
// where a reference is an address. One of 16 MB lay at 0x3000000, and every
// flag that is set in the last byte of a word of Go's stack was taken for a
// reference to it: what a script had let go of stayed as long as it ran.
const losInset = 64

// allocLOSSpan allocates a page-aligned span for a large object (> 8,192 bytes).
// On 64-bit, spans live inside the compressed cage so LOS objects use
// standard 32-bit Refs. On 32-bit, each LOS object is its own OS mapping.
func (c *cage) allocLOSSpan(size uint64, zero bool) (Ref, []byte, error) {
	page := osPageSize
	if page < 4096 {
		page = 4096
	}
	spanSize := alignUp64(size, page)
	if is64Bit == 1 {
		// Warm committed spans first: no call of the system and no page fault.
		if off, ok := c.takeWarm(spanSize); ok {
			mem := c.mem[off : off+spanSize]
			if zero {
				clear(mem)
			}
			return Ref(off >> refShift), mem, nil
		}
		if !c.hasRoom(spanSize) {
			return 0, nil, ErrMemoryLimit
		}
		// Try free list first (first-fit).
		for i, sp := range c.freeLOSSpans {
			if sp.size >= spanSize {
				off := sp.off
				mem := c.mem[off : off+spanSize]
				if err := c.commit(mem); err != nil {
					return 0, nil, err
				}
				if sp.size == spanSize {
					copy(c.freeLOSSpans[i:], c.freeLOSSpans[i+1:])
					c.freeLOSSpans = c.freeLOSSpans[:len(c.freeLOSSpans)-1]
				} else {
					c.freeLOSSpans[i].off += spanSize
					c.freeLOSSpans[i].size -= spanSize
				}
				c.freeLOSBytes -= spanSize
				c.committedBytes += spanSize
				return Ref(off >> refShift), mem, nil
			}
		}
		if spanSize > c.losFloor || c.losFloor-spanSize < c.chunkNext {
			return 0, nil, ErrMemoryLimit
		}
		off := c.losFloor - spanSize
		mem := c.mem[off : off+spanSize]
		if err := c.commit(mem); err != nil {
			return 0, nil, err
		}
		c.losFloor = off
		c.committedBytes += spanSize
		return Ref(off >> refShift), mem, nil
	}

	// 32-bit: map dedicated OS span.
	if goMemory {
		spanSize = alignUp64(size+losInset, page)
	}
	if !c.hasRoom(spanSize) {
		return 0, nil, ErrMemoryLimit
	}
	mem, e, err := c.mapChunk(spanSize)
	if err != nil {
		return 0, nil, err
	}
	if goMemory {
		mem = mem[losInset:]
		e.base += losInset
		e.size -= losInset
	}
	c.owner.set.add(e)
	c.dir.insert(mem)
	c.committedBytes += uint64(len(mem))
	return Ref(e.base), mem, nil
}

// freeLOSSpan returns a large-object span's pages to the OS and recycles its VA.
// Where no more than warm bytes of such spans are then committed (on 64-bit),
// the span stays committed as a warm one, to avoid mprotect/madvise + page-fault
// thrashing on workloads that allocate short-lived large strings or arrays (e.g.
// coffeescript). So does a span whose pages the system does not take back: it
// holds its old contents, which are cleared on reuse unless the caller
// initializes its own payload.
func (c *cage) freeLOSSpan(ref Ref, spanSize, warm uint64) {
	if spanSize == 0 || c.fenceSpan(ref, spanSize) {
		return
	}
	if is64Bit == 1 {
		off := uint64(ref) << refShift
		if c.keepWarm(cageSpan{off: off, size: spanSize}, warm) {
			return
		}
		c.committedBytes -= spanSize
		c.insertFreeLOSSpan(off, spanSize)
		return
	}

	// 32-bit: remove from mappingDir before unmapping.
	base := uintptr(ref)
	c.dir.remove(base)
	c.committedBytes -= spanSize
	if e, ok := c.owner.set.remove(base); ok {
		c.owner.set.giveBack(e)
	}
}

func (c *cage) insertFreeLOSSpan(off, spanSize uint64) {
	c.freeLOSBytes += spanSize
	c.freeLOSSpans = insertSpan(c.freeLOSSpans, cageSpan{off: off, size: spanSize})
	// Raise losFloor if the lowest free span abuts it.
	if len(c.freeLOSSpans) > 0 && c.freeLOSSpans[0].off == c.losFloor {
		c.losFloor += c.freeLOSSpans[0].size
		c.freeLOSBytes -= c.freeLOSSpans[0].size
		copy(c.freeLOSSpans, c.freeLOSSpans[1:])
		c.freeLOSSpans = c.freeLOSSpans[:len(c.freeLOSSpans)-1]
	}
}

// insertSpan puts sp among spans, which are sorted, and makes one of those that
// touch.
func insertSpan(spans []cageSpan, sp cageSpan) []cageSpan {
	i := sort.Search(len(spans), func(i int) bool { return spans[i].off >= sp.off })
	spans = slices.Insert(spans, i, sp)
	if i+1 < len(spans) && spans[i].off+spans[i].size == spans[i+1].off {
		spans[i].size += spans[i+1].size
		spans = slices.Delete(spans, i+1, i+2)
	}
	if i > 0 && spans[i-1].off+spans[i-1].size == spans[i].off {
		spans[i-1].size += spans[i].size
		spans = slices.Delete(spans, i, i+1)
	}
	return spans
}

func sliceBase(b []byte) uintptr {
	if len(b) == 0 {
		return 0
	}
	return uintptr(unsafe.Pointer(unsafe.SliceData(b)))
}

func alignUp64(v, align uint64) uint64 {
	return (v + align - 1) &^ (align - 1)
}

func alignDown64(v, align uint64) uint64 {
	return v &^ (align - 1)
}

// firstChunk is where in a cage of size bytes the first chunk lies. A scan of
// the goroutine's stack takes what may be a reference for one, and a stack is
// full of small numbers and of addresses of the program's own code and data:
// the objects lie where neither is a reference or a byte of the heap, for
// address space alone. A small cage has room for the numbers only (lowRoom).
func firstChunk(size uint64) uint64 {
	const room = imageRoom
	if size < largeCage {
		return HeapStartOffset
	}
	from := uint64(room / 2)
	image := uint64(reflect.ValueOf(firstChunk).Pointer())
	for _, at := range [2]uint64{uint64(uint32(image)) << refShift, image} {
		if from < at+room && at < from+room {
			from = at + room
		}
	}
	return alignUp64(from, ChunkSize) + HeapStartOffset%ChunkSize
}

// imageRoom is the program's image, as references: 128 MB.
const imageRoom = 1 << 30

// largeCage is the size from which a cage has room for the program's image
// below its first chunk.
const largeCage = 8 * imageRoom

// lowRoom is what a cage for size bytes has below its first chunk beyond them,
// for the small numbers of the goroutine's stack to lead to (firstChunk): a
// quarter as much as that, so that the more runtimes a process has the less it
// is. A large cage has the room among its own. In one of 128 MB that had none,
// a count of some 220,000 in a built-in's frame was a place in the first block,
// and kept all that the object there referred to.
func lowRoom(size uint64) uint64 {
	if size >= largeCage {
		return 0
	}
	return alignUp64(min(size/4, imageRoom/2), ChunkSize)
}
