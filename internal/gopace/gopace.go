// Package gopace tells Go's collector, and what counts its cycles, of the
// memory of the engine heaps (package heap).
//
// A program's memory lies on two kinds of heap, and Go's collector is paced
// by what is allocated on its own alone. Four things went by its cycles that
// a script no longer drives, once its objects lie elsewhere:
//
//   - What lets go of something not used for some cycles, as the compiler
//     does of its functions' syntax trees: the cycles were a measure of the
//     work the process has done since. OnCycle's functions are told of a
//     cycle of the memory as a whole: each time both kinds have allocated
//     what was live on both (more or less, by GOGC), which is when a
//     collector of one heap would have run. Nothing is collected for it.
//   - When Go's own next cycle is due: at a goal set by what its last one
//     found live. Where much of that has died since, and is known to have
//     (Dropped), the goal is too high by as much: a program's syntax trees
//     had stayed until Go's heap had doubled over them, which a script that
//     allocates on the engine heap may never bring about. So the goal is
//     reckoned anew without what has died, and a cycle asked for if Go's
//     heap is past it, or once both kinds have allocated since Go's last
//     cycle what lives on both (count).
//   - When a runtime is found that its host has dropped without closing it.
//     It takes a few hundred KB of Go's heap, whatever its own heap holds, so
//     that hundreds of dropped ones had waited for Go's next cycle, gigabytes
//     with them. What the engine heaps have come to hold since Go's last
//     cycle counts as allocated since, and what they held then as live, as if
//     it lay on Go's heap; a cycle is asked for once both kinds together have
//     grown by GOGC percent.
//   - When a value is found that a host has dropped, whatever hangs on it: to
//     Go it is a handle of a few words. A host that evaluated and dropped arrays
//     of 8 MB had 400 of them in memory, where Go's collector had run for each
//     second one when it had the arrays. What an engine heap's own collection
//     finds alive that was not at Go's last cycle counts as grown too, once its
//     host has been given a value since (Found).
//
// A cycle asked for costs what Go's own would: it marks what lives, once GOGC
// percent of that has been allocated or has died. For runtimes dropped a heap
// counts only where a cycle could free it: one that grows in a host's
// call is held while the call lasts (Entered), one that nobody uses counts
// for what it has grown since the last cycle, and so once, however many
// cycles find it alive, and the garbage in an engine heap is its own
// collector's. So a host with one runtime has no more cycles than Go itself
// makes and what its scripts let go of asks for, and one each time what its
// scripts keep has doubled, while it is given values. One runs at a time in the
// process, on a goroutine of its own. With GOGC=off none is asked for, but for
// a limit.
//
// A limit the host sets for Go's memory (GOMEMLIMIT) was one for its scripts'
// objects too, and is again: near it, with what the engine heaps hold and the
// JIT's machine code (Beside) counted beside Go's own memory, a cycle is asked
// for each time a sixteenth of the limit has been allocated on Go's heap or may
// be freed with a heap, and the engine heaps collect sooner and keep nothing in
// reserve (Look). Like Go's own, it is a goal: what is alive may exceed it. A
// process that lives near its limit would collect all the time, so that no
// cycle is asked for the limit's sake until as long has passed as the last one
// took: Go too gives its collector half the time at most. Or until as much has
// come to be as was alive after that one: it has paid for itself then, as at
// GOGC=100, and is no cycle of a process that lives near its limit. By the
// clock alone, a cycle that waited for the CPUs for most of a second, others
// having them, was followed by as long without one: dropped runtimes took 370
// MB of a limit of 200.
package gopace

import (
	"math"
	"math/bits"
	"runtime"
	"runtime/debug"
	"runtime/metrics"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/go-quickjs/go-quickjs/internal/spanclock"
)

const (
	// look is how much an engine heap allocates between two looks at Go's
	// figures, a few microseconds each.
	look = 4 << 20
	// goMinHeap is the smallest goal Go gives its heap at GOGC=100.
	goMinHeap = 4 << 20
	// step is how much more the engine heaps take, together, between two
	// looks at whether a cycle of Go's is due for it.
	step = 1 << 20
)

// pace is the process's.
var pace struct {
	mu sync.Mutex
	pacer
	readings [8]metrics.Sample
	reads    atomic.Uint64 // how often Go's figures have been read with the lock held
	onCycle  []func()
	onTurn   []func()
	heaps    []*Heap              // those that are not gone
	ending   []func() (more bool) // what is left to give back of dropped ones (NewHeapOf)
}

// moved is what the engine heaps have taken since the last look for it.
var moved atomic.Uint64

// pacer is what the pace goes by.
type pacer struct {
	cycles  uint64 // Go's cycles when last looked at
	made    uint64 // what the engine heaps have allocated, ever, those that are gone too (count)
	atCycle uint64 // what that was at Go's last cycle
	atWhole uint64 // and at the last cycle of the whole
	goCycle uint64 // what had been allocated on Go's heap at Go's last cycle
	goWhole uint64 // and at the last cycle of the whole
	over    uint64 // the cycle whose end has been noted (noteOver), by Go's count
	overAt  uint64 // what made was then
	goOver  uint64 // and what had been allocated on Go's heap
	bases   uint64 // counts what overAt and atCycle have been set to
	inUse   uint64 // what the engine heaps have in use
	dropped uint64 // what has died of what Go's last cycle found live (Dropped)
	held    uint64 // what the engine heaps there are had taken at Go's last cycle
	grown   uint64 // what those that may have been dropped have taken since
	all     uint64 // what all of them hold now
	left    uint64 // the least that Go's memory and theirs have been since Go's last cycle
	near    bool   // they are near the limit
	told    uint64 // more of what has died, told since the last look
	late    uint64 // what of dropped was told while a cycle asked for had not marked
	marking bool   // one that was asked for has not
	waits   bool   // one was due as another was under way (ended)
	back    bool   // what has died was a runtime's that is to be left unused (GivenBack)
	ask     bool   // a cycle is over since the heaps were last asked who was dropped (dead)
	stands  bool   // whether the process is still is looked at soon, for what has died (standsStill)
	turns   uint64 // Turns
	turned  uint64 // what they and Go had allocated at the last
}

// figures are Go's.
type figures struct {
	cycles  uint64 // its collector's cycles
	live    uint64 // the bytes its last one found live
	objects uint64 // the bytes of objects now, dead ones not swept yet among them
	percent uint64 // GOGC; math.MaxUint64 is off
	memory  uint64 // what Go has of the system's memory, and Beside
	limit   uint64 // GOMEMLIMIT; math.MaxInt64 is none
	tired   bool   // the last cycle asked for marks, or has marked a shorter while ago than that took
	made    uint64 // the bytes allocated, ever
}

// Heap is what an engine heap tells the pace of itself. Its methods, but
// Close, Held and HoldsLess, are for the goroutine that uses the heap.
type Heap struct {
	_ [0]func() // nothing compares two: no equality function

	allocated, inUse uint64 // as it last looked
	entered          bool   // a host's call is in the heap's runtime
	told             bool   // busy is set
	near             bool   // what Look reported last
	asked            bool   // it had a cycle begin, which Asked has not told of

	dropped atomic.Uint64 // MayBeDropped's last

	// What the looks of others read.
	made  atomic.Uint64 // what it has allocated, ever (Made)
	holds atomic.Uint64 // the memory it has (Holds)
	takes atomic.Uint64 // what it has taken of what the process runs out of
	busy  atomic.Bool   // it has grown in a host's call that is not over

	// With pace's lock held.
	at    int    // where it is in pace.heaps
	seen  uint64 // what of made is in the pace's sum
	since uint64 // what of it came in since Go's last cycle,
	base  uint64 // the base-th that pacer counts
	then  uint64 // what it had taken at Go's last cycle
	// What its last major collection found alive, the least one has since Go's last
	// cycle, and how many values its host had been given then, and by that cycle (Found).
	alive, least    uint64
	given, givenYet uint64
	kept            uint64 // what Found was just told is kept, else math.MaxUint64
	// What alive and given were as the last cycle asked for began.
	aliveThen, givenThen uint64
	gone                 bool
	values               valuesShare

	dead func() bool // Go's collector has found the runtime dropped (NewHeapOf)
	end  func() bool // gives a part of its memory back, and reports whether there is more
}

// NewHeap is the entry of a heap just made. The pace keeps it until Close,
// which the heap's end calls, or a cleanup once Go has found the heap dead: it
// refers to nothing of the heap's.
func NewHeap() *Heap { return NewHeapOf(nil) }

// NewHeapOf is NewHeap for the heap of a runtime that may be dropped. ends, which is nil for
// none, is given the entry and says how it is known that the runtime was dropped: dead
// reports whether Go's collector has found it so, and each call of end then gives back a part
// of what it has, and reports whether there is more. Neither keeps the runtime alive, and end
// may be called though a cleanup does the same, at once too.
//
// Go calls a cleanup once what it is of has been swept, and the goroutine that calls
// them has a CPU. A cycle asked for (runtime.GC) sweeps a span at a time and lets others
// run after each, so that where all CPUs are taken -- the only one, by the script -- it
// has ten milliseconds of others between two, and dropped runtimes waited by the
// hundred for the end of it. So whoever looks first after a cycle asks for each heap, on
// its own goroutine, and waits for nobody: a weak pointer has what it names swept.
//
// It is said as the entry is made, so that a runtime's making takes the pace's lock once:
// goroutines that make many wait for one another there.
func NewHeapOf(ends func(h *Heap) (dead func() bool, end func() (more bool))) *Heap {
	h := &Heap{kept: math.MaxUint64}
	if ends != nil {
		h.dead, h.end = ends(h)
	}
	pace.mu.Lock()
	h.at = len(pace.heaps)
	pace.heaps = append(pace.heaps, h)
	pace.mu.Unlock()
	Passed()
	return h
}

// endMost is how long who looks gives memory of dropped runtimes back for, but for the
// part that it is at then.
const endMost = time.Millisecond

// endDropped gives back what dropped runtimes have. A script may stand still for it that
// has nothing to do with them, and the system takes its time by the page: a hundred of
// them, or one of a gigabyte, are many milliseconds. So it is on a goroutine of its own
// where another CPU may have that, and else goes on at the next look.
func endDropped() {
	if runtime.GOMAXPROCS(0) != 1 {
		go endFor(math.MaxInt64)
		return
	}
	endFor(endMost)
}

// ends is read-locked while memory of dropped runtimes is given back.
var ends sync.RWMutex

// EndDropped gives back at once, on the caller's goroutine, all that the runtimes have
// which the last of Go's cycles found dropped, where that cycle is over, and waits for
// who is at that already. It is for one that was refused memory.
func EndDropped() {
	pace.mu.Lock()
	for i := len(pace.heaps) - 1; i >= 0; i-- {
		if o := pace.heaps[i]; o.dead != nil && o.dead() {
			o.leave()
			pace.ending = append(pace.ending, o.end)
		}
	}
	pace.mu.Unlock()
	endFor(math.MaxInt64)
	ends.Lock()
	ends.Unlock() //nolint:staticcheck // waited for
}

func endFor(most time.Duration) {
	ends.RLock()
	defer ends.RUnlock()
	for start := spanclock.Now(); ; {
		pace.mu.Lock()
		last := len(pace.ending) - 1
		if last < 0 {
			pace.mu.Unlock()
			return
		}
		end := pace.ending[last]
		pace.ending[last] = nil
		pace.ending = pace.ending[:last]
		pace.mu.Unlock()
		more := true
		for more && spanclock.Now()-start < most {
			more = end()
		}
		if more {
			pace.mu.Lock()
			pace.ending = append(pace.ending, end)
			pace.mu.Unlock()
			return
		}
	}
}

// Marks reports whether Go's collector marks now, where that can be known. It is set
// before anything else here is called, or not at all.
var Marks func() bool

// Beside is, where it is set, what the process has of the system's memory that neither Go
// counts nor a heap tells of, and that goes back as its runtimes do: the machine code of
// the JIT's arenas, 0.8 MB for a runtime that has compiled one function. It counts for
// Go's limit alone, and where there is none is not asked. It is set as Marks is, and is
// called on any goroutine, with a lock held too: it waits for nothing.
var Beside func() uint64

// Holds tells what h has now of the system's memory, for its objects, which counts
// beside Go's own for its limit; and what it has taken of what the process runs out of
// first, used or not, which counts for when a cycle is due: the same, or all that the
// system has set aside for it, or its addresses. What the objects keep on Go's heap
// its collector counts itself, and what they keep elsewhere -- a WebAssembly memory's
// pages -- is in none of them.
func (h *Heap) Holds(n, taken uint64) {
	h.holds.Store(n)
	n, old := taken, h.takes.Load()
	if n == old {
		return
	}
	h.takes.Store(n)
	if h.entered && !h.told {
		h.told = true
		h.busy.Store(true)
	}
	if n > old && moved.Add(n-old) >= step {
		h.lookFor()
	}
}

// ahead is what lookFor reads Go's figures with. One goroutine has it at a time.
var ahead struct {
	taken    atomic.Bool
	readings [8]metrics.Sample
}

// lookFor is the look for what the heaps have taken. This is where a script allocates: it
// waits for no other goroutine's look, and has its own once more is held.
//
// Go's figures are read before the lock is taken, as most of a look is that, and whoever
// makes or closes a runtime meanwhile would wait for it. Nothing is waited for between the
// two, and the figures are used only where nobody has read any with the lock held since:
// what the pace has noted is never newer than what it is compared with, and a cycle that
// ends in between is one that ends right after the figures were read, as it may with the
// lock held too.
func (h *Heap) lookFor() {
	if !ahead.taken.CompareAndSwap(false, true) {
		return
	}
	defer ahead.taken.Store(false)
	h.lookAt(readAhead())
}

// readAhead reads Go's figures, for who has ahead, and tells how often they had been read with
// the lock held.
func readAhead() (g figures, reads uint64) {
	reads = pace.reads.Load()
	return readWith(samplesIn(&ahead.readings)), reads
}

// lookAt is lookFor with what readAhead gave.
func (h *Heap) lookAt(g figures, reads uint64) {
	if !pace.mu.TryLock() {
		return
	}
	moved.Store(0)
	if pace.reads.Load() != reads {
		g = read()
	}
	h.settleAt(g)
}

// LeftAlone is how many heaps have taken something that nobody is known to work in, which
// the host may so have dropped. Tests ask.
func LeftAlone() (n int) {
	pace.mu.Lock()
	defer pace.mu.Unlock()
	for _, h := range pace.heaps {
		if h.takes.Load() != 0 && !h.busy.Load() {
			n++
		}
	}
	return n
}

// Made tells what h has allocated since it was made. It is called where h counts that, as a
// piece of its memory is used up and for what has memory of its own, and costs a store.
// Nothing is looked at for it: who looks next, of whichever heap, has it in the sum.
func (h *Heap) Made(allocated uint64) { h.made.Store(allocated) }

// AllMade is what h told of last (Made). Any goroutine may ask.
func (h *Heap) AllMade() uint64 { return h.made.Load() }

// count brings the sum of what the heaps have allocated up to date, with pace's lock held.
// The sum only grows, and what has been allocated since a cycle is its difference to what it
// was then: so nothing made before a cycle counts as made since, whichever heap has made it
// and whoever is the first to see that the cycle is over.
func (p *pacer) count(heaps []*Heap) {
	for _, o := range heaps {
		p.add(o)
	}
}

// add brings what o has allocated into the sum.
func (p *pacer) add(o *Heap) {
	made := o.made.Load()
	if o.base != p.bases {
		o.base, o.since = p.bases, 0
	}
	p.made += made - o.seen
	o.since += made - o.seen
	o.seen = made
}

// gone has what o, which ends, has allocated since Go's last cycle not count towards the
// next: its memory has gone with it. What it has dropped on Go's heap waits for what those
// that are left allocate, and for a cycle of Go's own.
func (p *pacer) gone(o *Heap) {
	p.add(o)
	if p.over > p.cycles { // a cycle whose end nobody has looked after
		p.overAt += o.since
	} else {
		p.atCycle += o.since
	}
	o.since = 0
}

// noteOver notes the sum, and onGo, what has been allocated on Go's heap, as a cycle of Go's
// is over, the cycles-th by Go's count, for who first looks after: with many heaps that each
// allocate little, or none that looks for a while, that may be long after.
func (p *pacer) noteOver(cycles, onGo uint64) {
	if cycles != p.cycles && cycles != p.over {
		p.over, p.overAt, p.goOver = cycles, p.made, onGo
		p.bases++
	}
}

// Held is what h told of last (Holds). Any goroutine may ask.
func (h *Heap) Held() uint64 { return h.holds.Load() }

// Found tells what a major collection of h has found alive, and how many values its
// host has been given, all told: what has come to be alive since Go's last cycle may
// be alive by those alone, which the host may have dropped, and is garbage only once
// Go has found that. So it counts as grown, whether the host's call is over or not.
// kept is what of it is known not to be so, by the last cycle that has told.
// What h holds would say less: it has the garbage in it that h frees by itself.
func (h *Heap) Found(alive, kept, given uint64) {
	pace.mu.Lock()
	h.alive, h.kept, h.given = alive, kept, given
	h.settle()
}

// HoldsLess tells that n bytes of what h has went back to the system while its
// runtime was not in use. Any goroutine may call it. Where more than that had been taken
// for them a cycle may be due too early, until Holds says what is.
func (h *Heap) HoldsLess(n uint64) {
	less(&h.holds, n)
	less(&h.takes, n)
}

func less(v *atomic.Uint64, n uint64) {
	for {
		old := v.Load()
		if v.CompareAndSwap(old, old-min(n, old)) {
			return
		}
	}
}

// Entered tells that a host's call into h's runtime begins, and Left that it
// is over.
func (h *Heap) Entered() { h.entered = true }

// Left is Entered's end.
func (h *Heap) Left() {
	h.entered = false
	if h.told {
		h.told = false
		h.busy.Store(false)
	}
}

// Look is called after each collection of h: allocated is what it has
// allocated since it was made, inUse what it has in use. It reports whether
// the process's memory was near its limit when a heap last looked. It looks
// once h has allocated enough since it last did, or where it asks to, for what
// Soon says. What it has allocated counts from now on, looked or not (Made).
func (h *Heap) Look(allocated, inUse uint64, ask bool) bool {
	h.Made(allocated)
	if allocated-h.allocated < look && !ask {
		return h.near
	}
	h.allocated = allocated
	pace.mu.Lock()
	pace.inUse += inUse - h.inUse
	h.inUse = inUse
	h.near = h.settle()
	return h.near
}

// StillNear reports whether the process is near its memory limit yet, where it was when h
// last looked: that may be long ago, if h has allocated little since. It asks for no cycle
// and counts nothing, so that a collection may begin with it. Look goes on from the answer.
func (h *Heap) StillNear() bool {
	if h.near {
		h.near = near()
	}
	return h.near
}

// near is pacer's near by what the process has now.
func near() bool {
	pace.mu.Lock()
	defer pace.mu.Unlock()
	g := read()
	all := g.memory
	for _, o := range pace.heaps {
		if nearLimit(all, g.limit) {
			return true
		}
		all = addSat64(all, o.holds.Load())
	}
	return nearLimit(all, g.limit)
}

// letBegin has the cycle that was just asked for begin. It is on a goroutine of its
// own, which another CPU takes up at once. Where there is no other it would wait
// until this goroutine is stopped, so that this one makes way; else it does not:
// the collector's idle workers have all CPUs by the time it wants to go on, and a
// script had stood still for 3 to 6 ms more.
//
// It makes way by waiting for that goroutine to say that it runs, by began. Go takes up next the
// one made last, and then the one that was woken last, which is this. By a yield it would
// go behind all others that want the CPU, each for its ten milliseconds: a host that
// dropped trees of 1 MB beside two goroutines that never wait lost a third of its time
// here, for cycles that mark for 0.2 ms.
//
// Nothing stops a goroutine on wasm, where what else is to run -- the worker that
// freezes functions and lets go of their trees, a cycle asked for where no heap
// looks (Dropped) -- would wait for the script's end, and a cycle begun mark until
// then.
func letBegin(began <-chan struct{}) {
	if runtime.GOARCH == "wasm" {
		runtime.Gosched()
		for Collecting() {
			runtime.Gosched()
		}
		return
	}
	if runtime.GOMAXPROCS(0) == 1 {
		<-began
	}
}

// mayBeDropped is what all heaps have told of that (MayBeDropped).
var mayBeDropped atomic.Uint64

// MayBeDropped tells how much of what h keeps on Go's heap its host may have dropped, and
// reports how much all heaps' hosts may have, h's among it.
func (h *Heap) MayBeDropped(n uint64) (all uint64) {
	return mayBeDropped.Add(n - h.dropped.Swap(n))
}

// Close tells that h is gone, on any goroutine, once or more.
func (h *Heap) Close() {
	pace.mu.Lock()
	h.leave()
	pace.mu.Unlock()
}

// leave has h count no more, with pace's lock held.
func (h *Heap) leave() {
	if h.gone {
		return
	}
	h.gone = true
	pace.gone(h)
	pace.inUse -= h.inUse
	h.MayBeDropped(0)
	h.values.leave()
	last := len(pace.heaps) - 1
	pace.heaps[h.at] = pace.heaps[last]
	pace.heaps[h.at].at = h.at
	pace.heaps[last] = nil
	pace.heaps = pace.heaps[:last]
}

// goalsAsked counts the reads of Go's figures that Goal made.
var goalsAsked atomic.Uint64

// GoalsAsked is how often Goal has read Go's figures.
func GoalsAsked() uint64 { return goalsAsked.Load() }

// Goal is how much the heaps may grow by with what may be a host's dropped values before a
// cycle of Go's is due for them: GOGC percent of what is known to be alive, own on one's
// own heap and on Go's what its last cycle found, but for what may be dropped of that, and
// what has died since (Dropped), and for dropped bytes of its caller's own there. It is
// math.MaxUint64 with GOGC=off.
func Goal(own, dropped uint64) uint64 {
	goalsAsked.Add(1)
	r := []metrics.Sample{{Name: "/gc/gogc:percent"}, {Name: "/gc/heap/live:bytes"}}
	metrics.Read(r)
	percent, live := r[0].Value.Uint64(), r[1].Value.Uint64()
	if percent == math.MaxUint64 {
		return percent
	}
	pace.mu.Lock()
	dead := addSat64(mayBeDropped.Load()+dropped, addSat64(pace.dropped, pace.told))
	pace.mu.Unlock()
	return max(mulPercent64(addSat64(own, live-min(live, dead)), percent), mulPercent64(goMinHeap, percent))
}

// Await waits until no cycle asked for is under way, for as long as most at the
// longest, and reports whether none is. It lets others run and looks again:
// a goroutine that sleeps, or waits for a channel with a timer, is woken up to
// 20 ms late while the collector's workers have all CPUs. One of them that gets this
// goroutine's CPU for a yield may keep it for some 7 ms, by which the wait is longer.
func Await(most time.Duration) bool {
	for start := spanclock.Now(); Collecting(); runtime.Gosched() {
		if time.Duration(spanclock.Now()-start) >= most {
			return false
		}
	}
	return true
}

// Live is what Go's last cycle found live, in bytes, over the process.
func Live() uint64 {
	pace.mu.Lock()
	defer pace.mu.Unlock()
	r := samples()[1:2]
	metrics.Read(r)
	return r[0].Value.Uint64()
}

// Now is how many cycles Go's collector has ended, what the last one found live, and
// what Go's objects take now, the dead that it has not swept among them, in bytes,
// over the process.
func Now() (cycles, live, objects uint64) {
	pace.mu.Lock()
	defer pace.mu.Unlock()
	r := samples()[:3]
	metrics.Read(r)
	return r[0].Value.Uint64(), r[1].Value.Uint64(), r[2].Value.Uint64()
}

// OnCycle has f called, on a goroutine that holds nothing, at each cycle of
// the memory as a whole that is none of Go's. f does its work elsewhere.
func OnCycle(f func()) {
	pace.mu.Lock()
	pace.onCycle = append(pace.onCycle, f)
	pace.mu.Unlock()
}

// Dropped tells that at least n bytes of Go's heap are dead which were alive
// at its last cycle, or have been allocated since. Told while a cycle runs that
// was asked for, they may have been marked already, and nobody else may come to
// ask for the next: they count for it as well, once that one is over (ended).
// While one of Go's own runs, what makes a cycle due has one asked for that
// follows it, and what does not is forgotten at its end.
func Dropped(n uint64) {
	pace.mu.Lock()
	pace.told += n
	(*Heap)(nil).settle()
}

// Dropped is the package's, told by h's goroutine after a collection of h, which makes
// way for the cycle that this asks for where there is one CPU (letBegin).
func (h *Heap) Dropped(n uint64) {
	pace.mu.Lock()
	pace.told += n
	h.settle()
}

// GivenBack is Dropped where little is expected to be allocated for a while: a
// cycle this asks for gives what it frees back to the system. Go's collector
// keeps that else for what is allocated next, until its cycle after.
func GivenBack(n uint64) {
	pace.mu.Lock()
	pace.told += n
	pace.back = true
	(*Heap)(nil).settle()
}

// samples is what Go is asked its figures with, with pace's lock held.
func samples() []metrics.Sample {
	pace.reads.Add(1)
	return samplesIn(&pace.readings)
}

// samplesIn is samples with a place of the caller's own.
func samplesIn(readings *[8]metrics.Sample) []metrics.Sample {
	r := readings[:]
	if r[0].Name == "" {
		r[0].Name = "/gc/cycles/total:gc-cycles"
		r[1].Name = "/gc/heap/live:bytes"
		r[2].Name = "/memory/classes/heap/objects:bytes"
		r[3].Name = "/gc/gogc:percent"
		r[4].Name = "/memory/classes/total:bytes"
		r[5].Name = "/memory/classes/heap/released:bytes"
		r[6].Name = "/gc/gomemlimit:bytes"
		r[7].Name = "/gc/heap/allocs:bytes"
	}
	return r
}

// read reads Go's figures, with pace's lock held.
func read() figures { return readWith(samples()) }

// readWith is read with the samples of the caller's.
func readWith(r []metrics.Sample) figures {
	metrics.Read(r)
	total, rel, limit := r[4].Value.Uint64(), r[5].Value.Uint64(), r[6].Value.Uint64()
	tired := int64(spanclock.Now()) < rested.Load()
	if since := markingSince.Load(); since != 0 {
		tired = r[0].Value.Uint64() == asked.Load() || rests(since)
	}
	return figures{r[0].Value.Uint64(), r[1].Value.Uint64(), r[2].Value.Uint64(), r[3].Value.Uint64(),
		withBeside(total-min(total, rel), limit, Beside), limit, tired, r[7].Value.Uint64()}
}

// withBeside is what counts for limit where Go has memory: that, and what beside tells of.
func withBeside(memory, limit uint64, beside func() uint64) uint64 {
	if beside == nil || limit == math.MaxInt64 {
		return memory
	}
	return addSat64(memory, beside())
}

// Turns counts the process's time by what it allocates: one more each time that both
// kinds of heap have allocated, together, GOGC percent of what lives on both. No cycle
// moves it, Go's own or one asked for: what is done at each turn may ask for one.
func Turns() uint64 {
	pace.mu.Lock()
	defer pace.mu.Unlock()
	pace.count(pace.heaps)
	pace.turn(read())
	return pace.turns
}

// OnTurn has f called, on a goroutine that holds nothing, as a heap that looks finds that
// there is one more turn. f does its work elsewhere.
func OnTurn(f func()) {
	pace.mu.Lock()
	pace.onTurn = append(pace.onTurn, f)
	pace.mu.Unlock()
}

// turn looks whether there is one more.
func (p *pacer) turn(g figures) bool {
	made := g.made + p.made
	if g.percent == math.MaxUint64 || made-p.turned < max(mulPercent64(addSat64(g.live, p.inUse), g.percent), mulPercent64(goMinHeap, g.percent)) {
		return false
	}
	p.turns++
	p.turned = made
	return true
}

// settle looks at Go's figures and the engine heaps', with pace's lock held,
// which it lets go of. h, whose goroutine looks, is alive, or nil. It reports
// whether memory is near the limit.
func (h *Heap) settle() bool { return h.settleAt(read()) }

// settleAt is settle at the figures g.
func (h *Heap) settleAt(g figures) bool {
	cycled := g.cycles != pace.cycles // a cycle, since the last look
	pace.held, pace.grown, pace.all = 0, 0, 0
	pace.ask = pace.ask || cycled
	// A weak pointer read while Go marks keeps what it names for another cycle.
	asks := pace.ask && (Marks == nil || !Marks())
	// The cycle that has ended is the one that was asked for. When one of Go's own began
	// is not known: it is taken to have begun just now.
	known := g.cycles == asked.Load()+1
	if asks {
		pace.ask = false
	}
	for i := len(pace.heaps) - 1; i >= 0; i-- {
		o := pace.heaps[i]
		if asks && o.dead != nil && o.dead() {
			o.leave()
			pace.ending = append(pace.ending, o.end)
			continue
		}
		pace.add(o)
		n := o.takes.Load()
		if g.cycles != pace.cycles {
			o.then, o.least, o.givenYet = n, o.alive, o.given
			if known {
				o.least, o.givenYet = o.aliveThen, o.givenThen
			}
		}
		o.least, o.kept = min(o.least, o.kept), math.MaxUint64
		held, grown := min(n, o.then), uint64(0)
		if n > o.then && o != h && !o.busy.Load() {
			grown = n - o.then
		}
		if o.given != o.givenYet && (o.alive-o.least)/3*4 > grown {
			// Asked for at three quarters of the way, as Go begins its own cycles
			// before their goal: more is dropped until it is over.
			held, grown = min(held, o.least), (o.alive-o.least)/3*4
		}
		pace.all += o.holds.Load()
		pace.held += held
		pace.grown += grown
	}
	marked := g.cycles != asked.Load() // the last cycle asked for, if one is under way
	// While a cycle marks, whoever's it is, none is asked for: runtime.GC would wait for its
	// end, and share the one that follows with whoever else asked meanwhile. What comes to
	// be due by then is asked for once it has ended (cycleEnded).
	marks := Marks != nil && Marks()
	pace.marking = !marked && Collecting() || marks
	whole, due := pace.look(g)
	var began <-chan struct{}
	gc := runtime.GC
	if pace.back {
		gc = debug.FreeOSMemory
	}
	if due && !marks {
		if began = begin(gc, nil); began == nil && marked {
			began = second(gc, nil)
		}
	}
	pace.waits = due && began == nil
	if began != nil {
		pace.dropped, pace.late, pace.back = 0, 0, false
	}
	var tell []func()
	if whole {
		tell = pace.onCycle
	}
	if pace.turn(g) {
		tell = append(slices.Clip(tell), pace.onTurn...)
	}
	near := pace.near
	total := addSat64(g.memory, pace.all)
	if cycled || total < pace.left {
		pace.left = total
	}
	if over := pace.past(total, g.limit); over != wasOver.Load() {
		wasOver.Store(over)
	}
	ending := len(pace.ending) != 0
	stands := began == nil && !pace.stands && pace.dropped >= idleLeast && g.percent != math.MaxUint64 && !InBubble()
	pace.stands = pace.stands || stands
	made := g.made + pace.made
	pace.mu.Unlock()
	if stands {
		standsStill(made)
	}
	if h != nil && began != nil {
		h.asked = true
	}
	if h != nil && (began != nil || runtime.GOARCH == "wasm") {
		letBegin(began)
	}
	if ending {
		endDropped()
	}
	for _, f := range tell {
		f()
	}
	return near
}

// limitStep is how much has to come to be for a cycle to be asked for near limit, and how near
// that is.
func limitStep(limit uint64) uint64 { return limit / 16 }

// nearLimit reports whether the process, which has total of memory, is near limit, Go's.
func nearLimit(total, limit uint64) bool { return total >= limit-limitStep(limit) }

// past reports whether the process, which has total of memory, is over limit, Go's, by what
// the cycle under way may free. Where the last one left it over, what is alive may be, and to
// wait for the next gains nothing: each is asked for one limitStep after the last, and a
// second comes to be before it is over only if it is late. So it is past the limit with two.
func (p *pacer) past(total, limit uint64) bool {
	return total > limit && (p.left <= limit || total-min(total, p.left) >= 2*limitStep(limit))
}

// wasOver is whether the process was over Go's limit when a heap last looked.
var wasOver atomic.Bool

// OverLimit reports whether the process was over Go's limit when a heap last looked, and a
// cycle that was asked for is under way: whoever allocates had better let that go on.
func OverLimit() bool { return wasOver.Load() && Collecting() }

// StillOver is OverLimit by what the process has now.
func StillOver() bool {
	if !Collecting() {
		return false
	}
	pace.mu.Lock()
	defer pace.mu.Unlock()
	g := read()
	all := g.memory
	for _, o := range pace.heaps {
		all = addSat64(all, o.holds.Load())
	}
	return pace.past(all, g.limit)
}

func addSat64(a, b uint64) uint64 {
	s, c := bits.Add64(a, b, 0)
	if c != 0 {
		return math.MaxUint64
	}
	return s
}

func mulPercent64(a, pct uint64) uint64 {
	hi, lo := bits.Mul64(a, pct)
	if hi >= 100 {
		return math.MaxUint64
	}
	q, _ := bits.Div64(hi, lo, 100)
	return q
}

// look reports, at Go's figures g, whether a cycle of the memory as a whole is
// over, none of Go's, and whether Go's collector is due a cycle for what has
// been dropped, or may have been.
func (p *pacer) look(g figures) (whole, due bool) {
	if g.cycles != p.cycles {
		p.atCycle, p.goCycle = p.made, g.made
		if p.over == g.cycles {
			p.atCycle, p.goCycle = p.overAt, p.goOver
		} else {
			p.bases++
		}
		p.cycles, p.atWhole, p.goWhole, p.dropped, p.late = g.cycles, p.atCycle, p.goCycle, p.late, 0
		p.back = p.back && p.dropped+p.told != 0
	}
	p.dropped += p.told
	if p.marking {
		p.late += p.told
	}
	p.told = 0
	// Allocated since Go's last cycle. What there is beyond what that found alive is more:
	// until Go has swept, and on one processor that takes a while, the dead are among it.
	since := min(g.made-p.goCycle, g.objects-min(g.objects, g.live))
	there := addSat64(g.live, since)
	p.near = nearLimit(addSat64(g.memory, p.all), g.limit)
	if more := addSat64(addSat64(since, p.grown), min(p.dropped, g.live)); p.near && more >= limitStep(g.limit) && (!g.tired || more >= addSat64(g.live, p.held)) {
		due = true
	}
	if g.percent == math.MaxUint64 {
		return false, due
	}
	least := mulPercent64(goMinHeap, g.percent)
	if addSat64(p.made-p.atWhole, g.made-p.goWhole) >= max(mulPercent64(addSat64(g.live, p.inUse), g.percent), least) {
		p.atWhole, p.goWhole = p.made, g.made
		whole = true
	}
	if p.grown != 0 {
		due = due || addSat64(since, p.grown) >= max(mulPercent64(addSat64(g.live, p.held), g.percent), least)
	}
	if p.dropped != 0 {
		left := g.live - min(g.live, p.dropped)
		if p.back {
			due = due || there >= max(addSat64(left, mulPercent64(left, g.percent)), least)
		} else {
			// Go's own goal, had its last cycle found what is left. What has died does not
			// count as allocated since: a cycle marks what lives, on both heaps in the end,
			// and as much as that is allocated between two, or a process whose heaps tell of
			// a little by turns has one after another. Nor has it to wait for Go's heap to
			// grow, which a script may not have it do: it is due as well once both heaps
			// have allocated what lives on both. Where neither allocates Idle asks.
			due = due || since >= mulPercent64(addSat64(left, p.inUse), g.percent) && there >= least ||
				addSat64(since, p.made-p.atCycle) >= max(mulPercent64(addSat64(g.live, p.inUse), g.percent), least)
		}
	}
	return whole, due
}

// collecting is how many cycles asked for are under way: one, or two where the
// first has marked, and is still sweeping, as another is due.
var collecting atomic.Int32

// begun is how many cycles asked for have begun.
var begun atomic.Uint64

// Begun is how many cycles that were asked for have begun.
func Begun() uint64 { return begun.Load() }

// over is how many of them have ended.
var over atomic.Uint64

// Ended is how many cycles that were asked for have ended, their sweeps with them.
func Ended() uint64 { return over.Load() }

// asked is how many cycles Go's collector had run as the last was asked for.
var asked atomic.Uint64

// markingSince is when the last cycle asked for began, until it is seen to have marked, and
// 0 from then on. rested is when as long will have passed since as that took. The rest does
// not wait for the sweep, which may be the longer part where the CPUs are taken: what is
// dropped meanwhile only the next cycle finds.
//
// That it has marked is seen by Go's count of cycles. Where one of Go's own began just
// before it, unseen by who asked, or a heap that waits asked though one marked (Collect),
// that one's end is taken for its: the rest is then short, and one cycle more may come.
var markingSince, rested atomic.Int64

// rests is that the cycle asked for that has been under way since has marked, and reports
// whether it is the last, whose rest begins now.
func rests(since int64) bool {
	now := int64(spanclock.Now())
	if !markingSince.CompareAndSwap(since, 0) {
		return now < rested.Load()
	}
	rested.Store(now + now - since)
	return true
}

// Next is Collect for a heap that may ask for the cycle after the one under way, once that
// has marked. Go's collector sweeps with one goroutine of the caller's (runtime.GC), which
// lets others run after each span: with one CPU each time for a whole turn of theirs, 10 ms,
// so that a cycle was under way for a quarter of a second after its mark. There are two at
// the most, the one that sweeps and the next.
func (h *Heap) Next(gc, done func()) bool {
	if h.Collect(gc, done) {
		return true
	}
	pace.mu.Lock()
	began := Marks == nil || !Marks()
	began = began && second(gc, done) != nil
	pace.mu.Unlock()
	if began {
		h.asked = true
	}
	return began
}

// Collect has gc, which runs a cycle of Go's collector, called on a goroutine
// of its own, and then done, if it is not nil. It reports false where a cycle
// so asked for is under way.
func Collect(gc, done func()) bool { return begin(gc, done) != nil }

// Collect is Collect as h asks for it.
func (h *Heap) Collect(gc, done func()) bool {
	if !Collect(gc, done) {
		return false
	}
	h.asked = true
	return true
}

// Asked reports, once, whether h had a cycle begin that has marked. A host that has Go run
// one as its call returns may come before that begins to mark, and has the same one, which
// is not counted then as the host's (HostCycles): so h takes it for the host's.
func (h *Heap) Asked() bool {
	if !h.asked || Marking() {
		return false
	}
	h.asked = false
	return true
}

// begin is Collect. What it returns is closed once the goroutine that runs gc runs, and
// is nil where it asked for nothing.
func begin(gc, done func()) (began <-chan struct{}) {
	if held.Load() != 0 || !collecting.CompareAndSwap(0, 1) {
		return nil
	}
	return start(gc, done)
}

// held is how many holds there are (Hold).
var held atomic.Int32

// Hold has no cycle begun that is asked for, until the release it returns is called: as
// where one is under way, who asks is told that it began none. Turning Go's collector off
// by its percent keeps it from beginning any itself, and not from running these.
func Hold() (release func()) {
	held.Add(1)
	var once sync.Once
	return func() { once.Do(func() { held.Add(-1) }) }
}

// second is begin though a cycle asked for is under way, if one alone is and it has marked:
// this one's start sweeps what that one has not swept yet.
func second(gc, done func()) (began <-chan struct{}) {
	if held.Load() != 0 || Marking() || collecting.Load() != 1 {
		return nil
	}
	return another(gc, done)
}

// another runs gc for second, whatever is under way.
func another(gc, done func()) <-chan struct{} {
	collecting.Add(1)
	return start(gc, done)
}

// start runs gc for begin.
func start(gc, done func()) <-chan struct{} {
	cycles := []metrics.Sample{{Name: "/gc/cycles/total:gc-cycles"}}
	metrics.Read(cycles)
	asked.Store(cycles[0].Value.Uint64())
	began := make(chan struct{})
	go func() {
		defer ended()
		begins()
		close(began)
		start := int64(spanclock.Now())
		markingSince.Store(start)
		begun.Add(1)
		own.run(gc)
		over.Add(1)
		rests(start) // where nobody has looked since it marked
		if done != nil {
			done()
		}
	}()
	return began
}

// Cycles is how many cycles Go's collector has ended, its own and those asked for. One is
// counted as its mark ends.
func Cycles() uint64 {
	all, _ := ran()
	return all
}

// own tells the cycles that were asked for here from those the host has Go run
// (runtime.GC, debug.FreeOSMemory): both are forced ones to Go, which counts them
// together.
var own ownCycles

type ownCycles struct {
	mu   sync.Mutex
	done uint64 // how many of the forced cycles were asked for here

	// open has the calls under way, in the order they began: after how many forced
	// cycles its own can come.
	open []*uint64
}

// Run runs a whole cycle of Go's on the caller's goroutine, for one that cannot go on
// without what it frees, and reports whether it did. It counts as one that was asked for
// here (HostCycles). It runs none under a Hold, nor on a goroutine that runs Go's cleanups
// or finalizers, which would stand still for as long. The caller is to have no lock that
// others wait for; the tests look (Unlocked).
func Run() bool {
	Unlocked("gopace's pace", &pace.mu)
	Unlocked("gopace's own", &own.mu)
	if held.Load() != 0 || OnCleanup() {
		return false
	}
	own.run(runtime.GC)
	return true
}

// OnCleanup reports whether the caller is on a goroutine of Go's that runs cleanups or
// finalizers, by the function it began with. It walks the whole stack.
func OnCleanup() bool {
	pcs := make([]uintptr, 64)
	n := runtime.Callers(1, pcs)
	for n == len(pcs) {
		pcs = make([]uintptr, 2*n)
		n = runtime.Callers(1, pcs)
	}
	for frames, more := runtime.CallersFrames(pcs[:n]), n > 0; more; {
		var f runtime.Frame
		f, more = frames.Next()
		switch f.Function {
		case "runtime.runCleanups", "runtime.runFinalizers", "runtime.runfinq":
			return true
		}
	}
	return false
}

// ran is how many cycles Go has run, and how many of them it was made to.
func ran() (all, forced uint64) {
	cycleCounts.Lock()
	defer cycleCounts.Unlock()
	r := cycleCounts.of[:]
	r[0].Name, r[1].Name = "/gc/cycles/total:gc-cycles", "/gc/cycles/forced:gc-cycles"
	metrics.Read(r)
	return r[0].Value.Uint64(), r[1].Value.Uint64()
}

// cycleCounts is what ran reads with, so that it makes nothing (endings).
var cycleCounts struct {
	sync.Mutex
	of [2]metrics.Sample
}

// run has gc run a cycle that was asked for here.
//
// Asked for while a cycle marks, runtime.GC waits for that one's end and has another
// follow, which is one for all that have asked meanwhile: the host's call and this one are
// told apart no more, and it is taken for the host's. The pace asks for none then (settle).
// What the host asks for once this one marks is a cycle of its own; what it asks for in the
// moment before has this one, and is not counted. The heap that asked goes by it as by the
// host's (Heap.Asked), since its turn is what the host had last.
func (o *ownCycles) run(gc func()) {
	o.mu.Lock()
	all, forced := ran()
	at := &forced
	o.open = append(o.open, at)
	o.mu.Unlock()
	gc()
	o.mu.Lock()
	defer o.mu.Unlock()
	i := slices.Index(o.open, at)
	o.open = slices.Delete(o.open, i, i+1)
	// Where two have ended and one of them was forced, another began just before gc's
	// could, and what followed may have been for the host too: it is taken for the host's.
	if nowAll, now := ran(); now-forced >= 2 || now != forced && nowAll-all == 1 {
		o.done++
		// Two that were asked for at one moment have one cycle: it is counted once.
		for _, other := range o.open {
			if *other == forced {
				*other++
			}
		}
	}
}

// HostCycles is how many cycles the host has had Go run. It never goes back.
func HostCycles() uint64 {
	own.mu.Lock()
	defer own.mu.Unlock()
	_, forced := ran()
	ours := own.done
	for i, last := len(own.open)-1, uint64(0); i >= 0; i-- {
		if forced-*own.open[i] > last { // one of them is its, and none of a later call's
			last++
			ours++
		}
	}
	return forced - min(forced, ours)
}

// begins notes what the heaps have told of as a cycle that was asked for begins. It says
// nothing of what they find alive from here on, though that is told before anyone has
// seen that it ended.
func begins() {
	pace.mu.Lock()
	for _, o := range pace.heaps {
		o.aliveThen, o.givenThen = o.alive, o.given
	}
	pace.mu.Unlock()
}

// ended has a cycle that was asked for be over, and looks whether what was told to
// have died before it had marked is due the next (Dropped), and what a heap has found
// alive since it began (Found): that one was due then too, and nobody else may come to
// ask for it. So may those of EachOver.
func ended() {
	collecting.Add(-1)
	pace.mu.Lock()
	noteCycle()
	if pace.late == 0 && !pace.waits {
		pace.mu.Unlock()
	} else {
		(*Heap)(nil).settle()
	}
	for _, f := range passed.over {
		f()
	}
}

// noteCycle is noteOver as a cycle has just ended, with pace's lock held.
func noteCycle() {
	r := samples()
	metrics.Read(r)
	pace.count(pace.heaps)
	pace.noteOver(r[0].Value.Uint64(), r[7].Value.Uint64())
}

// cycleEnded has the cycle asked for that was due as another marked, now that this has
// ended, whoever's it was, and reports whether the next is to be told of: there is a heap.
func cycleEnded() bool {
	pace.mu.Lock()
	noteCycle()
	heaps := len(pace.heaps) != 0
	if (pace.waits || pace.late != 0) && !Collecting() { // else ended is to come
		(*Heap)(nil).settle()
	} else {
		pace.mu.Unlock()
	}
	return heaps
}

// Collecting reports whether a cycle asked for is under way.
func Collecting() bool { return collecting.Load() != 0 }

// Marking reports whether the last cycle asked for is under way and has not marked: no
// cycle has ended since it was asked for.
func Marking() bool {
	if !Collecting() {
		return false
	}
	return Cycles() == asked.Load()
}

// The garbage on Go's heap of a process that does nothing stays there until Go's
// collector is two minutes past its last cycle, and what that frees goes back to the
// system over the minutes after. So where a heap has been collected because its
// runtime was left alone, Go's is too, once the process has been still for idleWait:
// where next to nothing was allocated in it, and idleDue says that it is worth it.
const (
	idleWait  = time.Second
	idleMakes = 1 << 20 // less than this allocated in idleWait is next to nothing
	idleLeast = 4 << 20
	idleScan  = 256 << 20
)

// idleDue reports whether a cycle is worth it that a still process has made, for the
// last cycle's figures. At least 4 MB have been allocated since that, and a quarter of
// what it found alive, so that a second heap collected in the same spell asks for none.
// And no more than 256 MB are to be scanned, which takes a third of a second of CPU: a
// host with gigabytes of its own that has nothing to do is not given seconds of it, and
// Go comes to the garbage in its own time. What the host may have dropped of the heaps
// themselves counts as well.
func idleDue(live, objects, scan, percent, dropped uint64) bool {
	return percent != math.MaxUint64 && scan <= idleScan && objects-min(objects, live)+dropped >= max(idleLeast, live/4)
}

// idled counts the calls of Idle, and idleDropped sums what they were given since a
// process was last found still.
var idled, idleDropped atomic.Uint64

// Idle tells that a heap has been collected since its runtime was left alone, of which
// the host may have dropped so many bytes, which only a cycle of Go's can tell. A process
// that goes on allocating has cycles for that, and so asks for none here.
func Idle(dropped uint64) {
	idleDropped.Add(dropped)
	if InBubble() {
		return
	}
	n, was := idled.Add(1), allocated()
	time.AfterFunc(idleWait, func() {
		if idled.Load() != n || allocated()-was >= idleMakes {
			return
		}
		pace.mu.Lock()
		r := samples()
		metrics.Read(r)
		live, objects, percent := r[1].Value.Uint64(), r[2].Value.Uint64(), r[3].Value.Uint64()
		pace.mu.Unlock()
		scan := []metrics.Sample{{Name: "/gc/scan/total:bytes"}}
		metrics.Read(scan)
		if idleDue(live, objects, scan[0].Value.Uint64(), percent, idleDropped.Swap(0)) {
			Collect(debug.FreeOSMemory, nil)
		}
	})
}

// standsStill looks, once idleWait has gone by, whether the process is still that had
// allocated made on both heaps, where some of Go's is known to have died: what is allocated
// next would have a cycle due for it, and there may be nothing. It looks again for as long as
// the process is not and there is that.
func standsStill(made uint64) {
	time.AfterFunc(idleWait, func() {
		scan := []metrics.Sample{{Name: "/gc/scan/total:bytes"}}
		metrics.Read(scan)
		pace.mu.Lock()
		g := read()
		pace.count(pace.heaps)
		dead, now := pace.dropped+pace.told, g.made+pace.made
		if g.cycles != pace.cycles {
			dead = pace.late + pace.told // the rest has gone
		}
		if dead >= idleLeast && now-made >= idleMakes {
			pace.mu.Unlock()
			standsStill(now)
			return
		}
		pace.stands = false
		pace.mu.Unlock()
		if idleDue(g.live, g.objects, scan[0].Value.Uint64(), g.percent, dead) {
			Collect(debug.FreeOSMemory, nil)
		}
	})
}

// allocated is what the process has allocated on Go's heap, all told.
func allocated() uint64 {
	r := []metrics.Sample{{Name: "/gc/heap/allocs:bytes"}}
	metrics.Read(r)
	return r[0].Value.Uint64()
}
