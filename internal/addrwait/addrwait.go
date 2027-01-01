// Package addrwait gives memory back to the system whose addresses Go's collector may still
// have a pointer to: it has the addresses wait until that can no longer be.
//
// Go's own heap may be given an address as soon as the system has it back, and from then on
// a pointer there is one into Go's heap to its collector: it marks what lies there, which
// may be free, and the process ends ("found pointer to free object", "marked free object in
// span", or a fault as it reads the type of a span that has none). Where Go does not mark, a
// range that nothing has a pointer to goes back whole and at once. Where it does, clearing
// the last pointer is not enough: a store that overwrites a pointer notes the old one, which
// is looked up when the processor's buffer of them is full, or as the mark ends, and what
// the marker has read before is with it still. The pages of the range go back at once then,
// and the addresses once that mark has ended. There are two rules, by what whoever gives a
// range can say of it:
//
//   - Give: nothing in the program has a pointer into it, nor has had one but the frames of
//     who gives it, which have let go of theirs. The structures that say where such memory
//     is have the address as a number. So a mark that begins later finds the pointer nowhere,
//     in nothing that is dead either.
//   - GiveLate: pointers into it have been in structures, all cleared where they can be named;
//     but one may be in an object that is dead and not yet swept, a frame's, say. The marker
//     follows no pointer to a dead object; it may be led to one by a word of a frame that it
//     stopped where the compiler says nothing of its words. So the addresses go back once a
//     mark that began afterwards has ended: what it found dead is swept before another
//     begins. It rests on this: that the next mark is not led so to the same dead object
//     again, or finds it, which it then keeps, cleared.
//
// What waits is looked at as each cycle of Go's is counted, as more memory is given, and as
// a mapping is made. That may be made of a range that waits (Make), for pointers there are
// into memory that is no more Go's than it was. The package has the ranges as numbers, no
// pointer among them, and nothing of what they were used for.
//
// Addresses that wait are addresses Go's heap does not get, which ends the process where it
// is refused. So who wants a mapping that nothing which waits is fit for, while more does
// than may (most), waits for the end of the mark that runs. Where the system refuses the
// mapping while anything waits, a cycle of Go's is run for it, one for a refusal: there may
// be none for long, Go having little to collect; and so where nothing waits, but a cycle may
// find what nobody has given (System.Dropped). And where addresses have 32 bits one is
// asked for as more wait than may, which Go's heap may want though no mapping is made.
//
// What the system refuses to take back waits too, and is given again at each such look.
package addrwait

import (
	"math"
	"math/bits"
	"runtime"
	"runtime/metrics"
	"slices"
	"sync"
	"sync/atomic"
	"time"
	_ "unsafe" // linkname

	"github.com/go-quickjs/go-quickjs/internal/gopace"
)

// System is how the ranges of one kind of mapping go back. Neither function, nor what it
// holds, may have a pointer into a range that is given.
type System struct {
	// Empty gives the pages of a range back and keeps its addresses, where nothing may be
	// read or written then until who takes the range has said otherwise to the system. It
	// reads as zeros from there on.
	Empty func(base uintptr, size uint64) error
	// Release gives a range back, as it was given. It asks for no mapping (Make), which might
	// wait for it.
	Release func(base uintptr, size uint64) error
	// Dropped is asked, where it is set, before a cycle of Go's is run for a mapping that the
	// system has refused (Make): may says whether that may find mappings of this kind that
	// nobody has given yet, and end has those given that it found, once it has ended.
	Dropped func() (may bool, end func())

	in *waits // a test's own
}

// waits are the ranges that wait. The process has one list, whatever they are of.
type waits struct {
	mu    sync.Mutex
	list  []waiting
	bytes uint64
	most  uint64
	gone  atomic.Uint64 // how many have

	// releases is read-locked by who has taken ranges off the list until the system has them:
	// lookAll waits for that. It is locked before mu. While that waits no other look begins,
	// one on the goroutine of Go's cleanups neither; but it waits for calls of the system
	// under way alone, and has let go of the lock before the caller asks the system again or
	// has a cycle run: nothing is done under it but to see whether the list is empty.
	releases sync.RWMutex

	marks   func() bool   // whether Go marks
	ended   func() uint64 // how many of its cycles have
	collect func() bool   // runs a whole one (gopace.Run)
	ask     func() bool   // has one run on a goroutine of its own, but where one so asked for is under way
	asked   bool          // the cycle that runs, or ran last, was asked for here
	scarce  bool          // addresses have 32 bits: no more than most are to wait
	given   uint64        // the bytes that had to wait, since the last who had any was seen (Await)
}

// waiting is a range that has been given.
type waiting struct {
	sys  *System
	base uintptr
	size uint64
	due  uint64 // how many of Go's cycles have ended when it may go
	late bool   // and it goes no sooner though Go does not mark (GiveLate)
	full bool   // the system has not taken its pages: it is not to be taken again
}

// most is how many bytes may wait: 128 MB of the 2 GB that a process with addresses of 32
// bits can count on, and 128 GB with 64, a quarter of what one has on the smallest of them
// (39 bits).
const most = 1 << (27 + 10*(bits.UintSize/64))

var process = waits{most: most, scarce: bits.UintSize == 32, collect: gopace.Run, ask: func() bool { return gopace.Collect(runtime.GC, nil) }, marks: func() bool { return writeBarrier.enabled }, ended: func() uint64 {
	s := []metrics.Sample{{Name: "/gc/cycles/total:gc-cycles"}}
	metrics.Read(s)
	return s[0].Value.Uint64()
}}

func init() {
	gopace.EachCycle(func() (more bool) {
		more = process.look()
		return process.askIfOver(true) || more
	})
	gopace.EachOver(process.asksAnew)
}

// asksAnew is for the end of a cycle that was asked for. While that runs no other may be,
// and from its mark on it is of no use to what is given: a runtime that it finds dropped
// gives all it had while it sweeps still.
func (l *waits) asksAnew() {
	if l.look() {
		l.askIfOver(true)
	}
}

// writeBarrier is the flag that compiled Go tests before it stores a pointer, set while
// the collector marks. It is changed only with the world stopped: a goroutine that has
// cleared a pointer, and then finds it unset, has cleared it before any later mark begins.
//
//go:linkname writeBarrier runtime.writeBarrier
var writeBarrier struct {
	enabled bool
	pad     [3]byte
	alignme uint64
}

func (s *System) waits() *waits {
	if s.in != nil {
		return s.in
	}
	return &process
}

// Within lowers what may wait to n bytes: in a process that may have fewer addresses. It is
// for the whole process and for good, whichever heap met the limit: nothing raises it again.
// So where addresses were short but once, mappings may wait for a mark that they need not
// have waited for, never the other way about.
func Within(n uint64) {
	process.mu.Lock()
	process.most = min(process.most, n)
	process.mu.Unlock()
}

// Give gives the size bytes at base back, into which there is no pointer any more, in the
// variables of whoever calls either: Go reads a stack at any time after.
func (s *System) Give(base uintptr, size uint64) {
	l := s.waits()
	l.look()
	if !l.marks() && s.Release(base, size) == nil {
		return
	}
	// A cycle is counted in the same stop of the world in which its mark ends, so that the
	// one that has been seen to mark is the next to be counted, or was as the count is read
	// and the range waits for one more.
	l.wait(waiting{sys: s, base: base, size: size, due: l.ended() + 1})
}

// GiveLate gives the size bytes at base back, into which something that is dead may have a
// pointer.
func (s *System) GiveLate(base uintptr, size uint64) {
	l := s.waits()
	l.look()
	due := uint64(1) // the next that begins
	if l.marks() {
		due = 2 // after the one that runs
	}
	l.wait(waiting{sys: s, base: base, size: size, due: l.ended() + due, late: true})
}

// wait gives the pages of w back and has its addresses wait.
func (l *waits) wait(w waiting) {
	w.full = w.sys.Empty(w.base, w.size) != nil
	l.put(w)
	l.mu.Lock()
	l.given += w.size
	l.mu.Unlock()
	gopace.Passed() // has the next cycle counted, for look
	l.askIfOver(false)
}

// askIfOver asks for a cycle of Go's where addresses have 32 bits and more of them wait for one
// than may: Go's heap, which would end the process, may be the next to want them, and need
// not run a cycle of its own for long. ended says that one has just ended: where that was
// asked for here, another is for what was given while it ran, if that is an eighth of as much.
func (l *waits) askIfOver(ended bool) (asked bool) {
	most := l.limit()
	if most == math.MaxUint64 {
		return false
	}
	n := l.pending(most / 8)
	l.mu.Lock()
	over := n > most || ended && l.asked && n > most/8
	if over || ended {
		l.asked = over
	}
	l.mu.Unlock()
	if over {
		l.ask()
	}
	return over
}

// pending is how many bytes wait for a mark to end, or 0 where no more than least wait at
// all. What the system has refused to take back waits for none.
func (l *waits) pending(least uint64) (n uint64) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.bytes <= least {
		return 0
	}
	ended := l.ended()
	for _, w := range l.list {
		if w.due > ended {
			n += w.size
		}
	}
	return n
}

// Await waits, for as long as most at the most, until no more of s's ranges wait than may,
// where addresses have 32 bits, and not at all where they have 64. It is for who has given
// some: Go's heap may want them next. last says that nobody else has any to give: then no
// more than an eighth of what may is to wait, if more than may has been given since nobody
// had any before.
func (s *System) Await(most time.Duration, last bool) {
	l := s.waits()
	n := l.limit()
	if n == math.MaxUint64 {
		return
	}
	if last && l.givenSinceLast() > n && l.pending(n/8) > n/8 {
		n = 0
	}
	for end := time.Now().Add(most); l.pending(n) > n && time.Now().Before(end); {
		// The one under way may have marked before the last was given.
		if !gopace.Collecting() && !l.ask() && !gopace.Collecting() {
			return // none may run (gopace.Hold)
		}
		time.Sleep(100 * time.Microsecond)
		l.lookAll() // which waits for what another look is giving back
	}
}

// givenSinceLast is how many bytes had to wait since it was last asked.
func (l *waits) givenSinceLast() (n uint64) {
	l.mu.Lock()
	defer l.mu.Unlock()
	n, l.given = l.given, 0
	return n
}

// limit is how many bytes may wait before a cycle is asked for: any number where addresses
// have 64 bits.
func (l *waits) limit() uint64 {
	l.mu.Lock()
	defer l.mu.Unlock()
	if !l.scarce {
		return math.MaxUint64
	}
	return l.most
}

// put has w wait.
func (l *waits) put(w waiting) {
	l.mu.Lock()
	l.list = append(l.list, w)
	l.bytes += w.size
	l.mu.Unlock()
}

// drop takes out the i-th of the list, which is locked.
func (l *waits) drop(i int) waiting {
	w := l.list[i]
	l.list = slices.Delete(l.list, i, i+1)
	l.bytes -= w.size
	return w
}

// look releases what need wait no longer, and reports whether anything waits still.
func (l *waits) look() (more bool) {
	l.releases.RLock()
	defer l.releases.RUnlock()
	l.mu.Lock()
	if len(l.list) == 0 {
		l.mu.Unlock()
		return false
	}
	var gone []waiting
	marks := l.marks()
	n := l.ended()
	for i := 0; i < len(l.list); {
		if w := &l.list[i]; w.due <= n || !marks && !w.late {
			gone = append(gone, l.drop(i))
		} else {
			i++
		}
	}
	more = len(l.list) != 0
	l.mu.Unlock()
	for _, w := range gone {
		if w.sys.Release(w.base, w.size) != nil {
			l.put(w)
			more = true
		} else {
			l.gone.Add(1)
		}
	}
	return more
}

// Make has get map size bytes, or takes what waits. Where so much waits that no more may, or
// the system refuses, it waits for the end of the mark that runs, and where the system
// refuses still, for a whole cycle, once, if one may be run where the caller stands
// (may, gopace.Run). It asks the system three times at the most: once, then if anything has
// gone, then after the cycle. The caller is to have no lock that others wait for. taken says
// that the range is one that waited, with nothing of it to be read or written yet: the
// caller has all of got, and gives it back as a whole.
func (s *System) Make(size uint64, get func() (base uintptr, err error), may func() bool) (base uintptr, got uint64, taken bool, err error) {
	l := s.waits()
	gopace.Unlocked("addrwait's list", &l.mu)
	l.look()
	if base, got = l.take(s, size, false); base != 0 {
		return base, got, true, nil
	}
	l.mu.Lock()
	much := l.bytes > l.most
	l.mu.Unlock()
	if much {
		l.await()
	}
	before := l.gone.Load()
	if base, err = get(); err == nil {
		return base, size, false, nil
	}
	if base, got = l.take(s, size, true); base != 0 {
		return base, got, true, nil
	}
	more := l.await()
	if n := l.gone.Load(); n != before {
		before = n
		if base, err = get(); err == nil {
			return base, size, false, nil
		}
	}
	end := func() {}
	if s.Dropped != nil {
		var dropped bool
		dropped, end = s.Dropped()
		more = more || dropped
	}
	if !more {
		return base, size, false, err
	}
	ran := may() && l.collect()
	if ran {
		end()
	}
	l.lookAll()
	if ran {
		if base, got = l.take(s, size, true); base != 0 {
			return base, got, true, nil
		}
	}
	if ran || l.gone.Load() != before {
		base, err = get()
	}
	return base, size, false, err
}

// await waits for the end of the mark that runs, if one does, and has all go that waited
// for it. It reports whether anything waits still.
func (l *waits) await() (more bool) {
	if l.look() {
		for n := l.ended(); l.marks() && l.ended() == n; {
			time.Sleep(50 * time.Microsecond)
		}
	}
	return l.lookAll()
}

// lookAll is look, and waits until the system has as well what others took off the list
// before: each time a cycle ends the goroutine of Go's cleanups looks, and who was refused
// a mapping would find nothing that waits by then, and the system without the addresses.
// It has an end: whoever looks after it has begun takes nothing off before it is through,
// and those before are each within a few calls of the system.
func (l *waits) lookAll() (more bool) {
	l.look()
	gopace.Unlocked("addrwait's releases", &l.releases)
	l.releases.Lock()
	defer l.releases.Unlock()
	l.mu.Lock()
	defer l.mu.Unlock()
	return len(l.list) != 0
}

// take takes a range of s that has size bytes, or an eighth more at the most, and waits no
// more: the smallest there is; or, where the system has refused a mapping (refused), of
// whatever more. It returns 0 where there is none.
func (l *waits) take(s *System, size uint64, refused bool) (base uintptr, got uint64) {
	l.mu.Lock()
	defer l.mu.Unlock()
	at := -1
	for i, w := range l.list {
		if w.sys == s && !w.full && w.size >= size && (refused || w.size-size <= size/8) && (at < 0 || w.size < l.list[at].size) {
			at = i
		}
	}
	if at < 0 {
		return 0, 0
	}
	w := l.drop(at)
	return w.base, w.size
}

// Waiting is how many bytes of s's ranges wait.
func (s *System) Waiting() (n uint64) {
	l := s.waits()
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, w := range l.list {
		if w.sys == s {
			n += w.size
		}
	}
	return n
}
