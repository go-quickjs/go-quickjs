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
//     heap is past it.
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
// objects too, and is again: near it, with what the engine heaps hold counted
// beside Go's own memory, a cycle is asked for each time a sixteenth of the
// limit has been allocated on Go's heap or may be freed with a heap, and the
// engine heaps collect sooner and keep nothing in reserve (Look). Like Go's
// own, it is a goal: what is alive may exceed it. A process that lives near its
// limit would collect all the time, so that no cycle is asked for the limit's
// sake until as long has passed as the last one took: Go too gives its
// collector half the time at most. Or until as much has come to be as was alive
// after that one: it has paid for itself then, as at GOGC=100, and is no cycle of
// a process that lives near its limit. By the clock alone, a cycle that waited
// for the CPUs for most of a second, others having them, was followed by as long
// without one: dropped runtimes took 370 MB of a limit of 200.
package gopace

import (
	"math"
	"math/bits"
	"runtime"
	"runtime/debug"
	"runtime/metrics"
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
	// step is how much more the engine heaps come to hold, together, between
	// two looks at whether a cycle of Go's is due for it.
	step = 1 << 20
)

// pace is the process's.
var pace struct {
	mu sync.Mutex
	pacer
	readings [7]metrics.Sample
	onCycle  []func()
	heaps    []*Heap              // those that are not gone
	ending   []func() (more bool) // what is left to give back of dropped ones (EndsWith)
}

// moved is what the engine heaps have come to hold since the last look for it.
var moved atomic.Uint64

// pacer is what the pace goes by.
type pacer struct {
	cycles  uint64 // Go's cycles when last looked at
	alloc   uint64 // what the engine heaps have allocated since the last cycle of the whole
	objects uint64 // Go's objects' bytes then
	inUse   uint64 // what the engine heaps have in use
	dropped uint64 // what has died of what Go's last cycle found live (Dropped)
	held    uint64 // what the engine heaps there are held at Go's last cycle
	grown   uint64 // what those that may have been dropped have come to hold since
	all     uint64 // what all of them hold now
	near    bool   // Go's memory and theirs are near the limit
	told    uint64 // more of what has died, told since the last look
	late    uint64 // what of dropped was told while a cycle asked for had not marked
	marking bool   // one that was asked for has not
	waits   bool   // one was due as another was under way (ended)
	back    bool   // what has died was a runtime's that is to be left unused (GivenBack)
	ask     bool   // a cycle is over since the heaps were last asked who was dropped (dead)
}

// figures are Go's.
type figures struct {
	cycles  uint64 // its collector's cycles
	live    uint64 // the bytes its last one found live
	objects uint64 // the bytes of objects now, dead ones not swept yet among them
	percent uint64 // GOGC; math.MaxUint64 is off
	memory  uint64 // what Go has of the system's memory
	limit   uint64 // GOMEMLIMIT; math.MaxInt64 is none
	tired   bool   // the last cycle asked for ended a shorter while ago than it took
}

// Heap is what an engine heap tells the pace of itself. Its methods, but
// Close, Held and HoldsLess, are for the goroutine that uses the heap.
type Heap struct {
	_ [0]func() // nothing compares two: no equality function

	allocated, inUse uint64
	entered          bool // a host's call is in the heap's runtime
	told             bool // busy is set
	near             bool // what Look reported last

	dropped atomic.Uint64 // MayBeDropped's last

	// What the looks of others read.
	holds atomic.Uint64 // the memory it has (Holds)
	busy  atomic.Bool   // it has grown in a host's call that is not over

	// With pace's lock held.
	at   int    // where it is in pace.heaps
	then uint64 // what it held at Go's last cycle
	// What its last major collection found alive, the least one has since Go's last
	// cycle, and how many values its host had been given then, and by that cycle (Found).
	alive, least    uint64
	given, givenYet uint64
	kept            uint64 // what Found was just told is kept, else math.MaxUint64
	// What alive and given were as the last cycle asked for began.
	aliveThen, givenThen uint64
	gone                 bool

	dead func() bool // Go's collector has found the runtime dropped (EndsWith)
	end  func() bool // gives a part of its memory back, and reports whether there is more
}

// NewHeap is the entry of a heap just made. The pace keeps it until Close,
// which the heap's end calls, or a cleanup once Go has found the heap dead: it
// refers to nothing of the heap's.
func NewHeap() *Heap {
	h := &Heap{kept: math.MaxUint64}
	pace.mu.Lock()
	h.at = len(pace.heaps)
	pace.heaps = append(pace.heaps, h)
	pace.mu.Unlock()
	return h
}

// EndsWith says how it is known that h's runtime was dropped: dead reports whether Go's
// collector has found it so, and each call of end then gives back a part of what it has,
// and reports whether there is more. Neither keeps the runtime alive, and end may be
// called though a cleanup does the same, at once too.
//
// Go calls a cleanup once what it is of has been swept, and the goroutine that calls
// them has a CPU. A cycle asked for (runtime.GC) sweeps a span at a time and lets others
// run after each, so that where all CPUs are taken -- the only one, by the script -- it
// has ten milliseconds of others between two, and dropped runtimes waited by the
// hundred for the end of it. So whoever looks first after a cycle asks for each heap, on
// its own goroutine, and waits for nobody: a weak pointer has what it names swept.
func (h *Heap) EndsWith(dead func() bool, end func() (more bool)) {
	pace.mu.Lock()
	h.dead, h.end = dead, end
	pace.mu.Unlock()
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

func endFor(most time.Duration) {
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

// Holds tells what h has now of the system's memory, for its objects. What they
// keep on Go's heap its collector counts itself, and what they keep elsewhere --
// a WebAssembly memory's pages -- is in neither.
func (h *Heap) Holds(n uint64) {
	old := h.holds.Load()
	if n == old {
		return
	}
	h.holds.Store(n)
	if h.entered && !h.told {
		h.told = true
		h.busy.Store(true)
	}
	// This is where a script allocates: it waits for no other goroutine's look,
	// and has its own once more is held.
	if n > old && moved.Add(n-old) >= step && pace.mu.TryLock() {
		moved.Store(0)
		h.settle()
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
// runtime was not in use. Any goroutine may call it.
func (h *Heap) HoldsLess(n uint64) {
	for {
		old := h.holds.Load()
		if h.holds.CompareAndSwap(old, old-min(n, old)) {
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
// Soon says.
func (h *Heap) Look(allocated, inUse uint64, ask bool) bool {
	n := allocated - h.allocated
	if n < look && !ask {
		return h.near
	}
	h.allocated = allocated
	pace.mu.Lock()
	pace.alloc += n
	pace.inUse += inUse - h.inUse
	h.inUse = inUse
	h.near = h.settle()
	return h.near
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
	pace.inUse -= h.inUse
	h.MayBeDropped(0)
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
// what has died since (Dropped). It is math.MaxUint64 with GOGC=off.
func Goal(own uint64) uint64 {
	goalsAsked.Add(1)
	r := []metrics.Sample{{Name: "/gc/gogc:percent"}, {Name: "/gc/heap/live:bytes"}}
	metrics.Read(r)
	percent, live := r[0].Value.Uint64(), r[1].Value.Uint64()
	if percent == math.MaxUint64 {
		return percent
	}
	pace.mu.Lock()
	dead := addSat64(mayBeDropped.Load(), addSat64(pace.dropped, pace.told))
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
	r := pace.readings[:]
	if r[0].Name == "" {
		r[0].Name = "/gc/cycles/total:gc-cycles"
		r[1].Name = "/gc/heap/live:bytes"
		r[2].Name = "/memory/classes/heap/objects:bytes"
		r[3].Name = "/gc/gogc:percent"
		r[4].Name = "/memory/classes/total:bytes"
		r[5].Name = "/memory/classes/heap/released:bytes"
		r[6].Name = "/gc/gomemlimit:bytes"
	}
	return r
}

// settle looks at Go's figures and the engine heaps', with pace's lock held,
// which it lets go of. h, whose goroutine looks, is alive, or nil. It reports
// whether memory is near the limit.
func (h *Heap) settle() bool {
	r := samples()
	metrics.Read(r)
	total, rel := r[4].Value.Uint64(), r[5].Value.Uint64()
	g := figures{r[0].Value.Uint64(), r[1].Value.Uint64(), r[2].Value.Uint64(), r[3].Value.Uint64(),
		total - min(total, rel), r[6].Value.Uint64(), int64(spanclock.Now()) < rested.Load()}
	pace.held, pace.grown, pace.all = 0, 0, 0
	pace.ask = pace.ask || g.cycles != pace.cycles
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
		n := o.holds.Load()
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
		pace.all += n
		pace.held += held
		pace.grown += grown
	}
	marked := g.cycles != asked.Load() // the last cycle asked for, if one is under way
	pace.marking = !marked && Collecting()
	whole, due := pace.look(g)
	var began <-chan struct{}
	gc := runtime.GC
	if pace.back {
		gc = debug.FreeOSMemory
	}
	if due {
		if began = begin(gc, nil); began == nil && marked {
			began = second(gc)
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
	near := pace.near
	ending := len(pace.ending) != 0
	pace.mu.Unlock()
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
		p.cycles, p.alloc, p.objects, p.dropped, p.late = g.cycles, 0, g.live, p.late, 0
		p.back = p.back && p.dropped+p.told != 0
	}
	p.dropped += p.told
	if p.marking {
		p.late += p.told
	}
	p.told = 0
	since := g.objects - min(g.objects, g.live) // allocated since Go's last cycle
	p.near = addSat64(g.memory, p.all) >= g.limit-g.limit/16
	if more := addSat64(since, p.grown); p.near && more >= g.limit/16 && (!g.tired || more >= addSat64(g.live, p.held)) {
		due = true
	}
	if g.percent == math.MaxUint64 {
		return false, due
	}
	least := mulPercent64(goMinHeap, g.percent)
	if addSat64(p.alloc, g.objects-min(g.objects, p.objects)) >= max(mulPercent64(addSat64(g.live, p.inUse), g.percent), least) {
		p.alloc, p.objects = 0, g.objects
		whole = true
	}
	if p.grown != 0 {
		due = due || addSat64(since, p.grown) >= max(mulPercent64(addSat64(g.live, p.held), g.percent), least)
	}
	if p.dropped != 0 {
		left := g.live - min(g.live, p.dropped)
		due = due || g.objects >= max(addSat64(left, mulPercent64(left, g.percent)), least)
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

// rested is when, after the last cycle asked for, as long has passed as it took.
var rested atomic.Int64

// Collect has gc, which runs a cycle of Go's collector, called on a goroutine
// of its own, and then done, if it is not nil. It reports false where a cycle
// so asked for is under way.
func Collect(gc, done func()) bool { return begin(gc, done) != nil }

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

// second is begin though a cycle asked for is under way, which has marked: this one's
// start sweeps what that one has not swept yet.
func second(gc func()) (began <-chan struct{}) {
	if held.Load() != 0 {
		return nil
	}
	collecting.Add(1)
	return start(gc, nil)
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
		start := spanclock.Now()
		begun.Add(1)
		gc()
		over.Add(1)
		end := spanclock.Now()
		rested.Store(int64(end + (end - start)))
		if done != nil {
			done()
		}
	}()
	return began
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
// ask for it.
func ended() {
	collecting.Add(-1)
	pace.mu.Lock()
	if pace.late == 0 && !pace.waits {
		pace.mu.Unlock()
		return
	}
	(*Heap)(nil).settle()
}

// Collecting reports whether a cycle asked for is under way.
func Collecting() bool { return collecting.Load() != 0 }

// Marking reports whether the last cycle asked for is under way and has not marked: no
// cycle has ended since it was asked for.
func Marking() bool {
	if !Collecting() {
		return false
	}
	r := []metrics.Sample{{Name: "/gc/cycles/total:gc-cycles"}}
	metrics.Read(r)
	return r[0].Value.Uint64() == asked.Load()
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

// allocated is what the process has allocated on Go's heap, all told.
func allocated() uint64 {
	r := []metrics.Sample{{Name: "/gc/heap/allocs:bytes"}}
	metrics.Read(r)
	return r[0].Value.Uint64()
}
