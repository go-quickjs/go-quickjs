package heap

import (
	"math"
	"runtime"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/go-quickjs/go-quickjs/internal/gopace"
	weak "github.com/go-quickjs/go-quickjs/internal/weakref"
)

// The memory of dead large objects that a collection leaves committed for the
// next ones (Heap.warmLOS) goes back to the system where the heap stops taking
// any: a heap whose runtime is not called has no collection either that would
// find it idle, and a host may keep hundreds of them. So whichever goroutine
// runs the cleanups after a cycle of Go's collector looks at the heaps that hold
// such memory, and gives back what has not been touched for warmIdle. Go makes a
// cycle every two minutes in a process that does nothing.
//
// What a major collection at a stroke has more of than is to stay warm goes back by a
// goroutine of the cage's own (trimAside), since the script need not wait for the
// system to take it.
//
// These two are the only things done to a heap by another goroutine than its
// runtime's while the runtime may be in use; an idle runtime's collection
// (package vm's idle.go) has the heap alone. They touch the list of the warm
// spans, under its lock, and memory in which no object lies. What else there is
// to account for they leave to the heap, in gone, which the heap takes up as it
// next looks for room or collects (settleWarm).

// warmIdle is how long a heap neither takes warm memory nor adds to it before
// that goes back.
const warmIdle = 10 * time.Second

// warmLooks is how many spans are looked at for the smallest that does.
const warmLooks = 16

// warmMost is how much of such memory the heaps of a process have together before
// those that have not touched theirs since the last look give it back, which are
// looked at then, without a wait for Go's cycle (warmOver): a host that
// makes one runtime after another, each of which has let go of a large array,
// would keep what all of them let go of at once.
const warmMost = 128 << 20

// warmAll is what the warm spans of all heaps hold, and warmNext what they do as
// they are next looked at.
var warmAll, warmNext atomic.Int64

// warmSpans is the committed memory of a cage's dead large objects.
type warmSpans struct {
	mu    sync.Mutex
	spans []cageSpan  // sorted and coalesced
	bytes uint64      // what they hold
	gone  []cageSpan  // given back by another goroutine, and still counted as committed
	left  atomic.Bool // there are any in gone
	uses  uint32      // counts what the heap does with spans

	going  []cageSpan // no longer warm, for giveAside to give back
	aside  bool       // it runs
	giving bool       // and is in a call of the system, with under and without mu
	under  sync.Mutex // locked before mu is let go of

	listed bool      // it is in warmCages
	seen   uint32    // uses at the last look
	overs  uint32    // uses at warmOver's last
	since  time.Time // of the first look that found them so
}

// warmCages are the cages with warm spans that giveBackIdle looks at.
var warmCages struct {
	sync.Mutex
	list  []weak.Pointer[cage]
	asked bool // a look is to come after Go's next cycle
}

// watchWarm has the warm spans of c, whose lock is held, looked at after Go's
// cycles.
func (c *cage) watchWarm() {
	c.warm.uses++
	if c.warm.listed || c.hooks != nil {
		return
	}
	c.warm.listed, c.warm.since = true, time.Time{}
	warmCages.Lock()
	defer warmCages.Unlock()
	warmCages.list = append(warmCages.list, weak.Make(c))
	askWarmLook()
}

// askWarmLook has lookAtWarm called once Go's collector has run. warmCages is
// locked.
func askWarmLook() {
	if !warmCages.asked {
		warmCages.asked = true
		gopace.Passed()
	}
}

func init() {
	gopace.EachCycle(func() (more bool) {
		warmCages.Lock()
		asked := warmCages.asked
		warmCages.Unlock()
		if asked {
			lookAtWarm(time.Now())
		}
		return false // which asks itself
	})
	gopace.EachCycle(func() (more bool) {
		keptCages.Lock()
		aging := keptCages.aging
		keptCages.Unlock()
		if aging {
			ageKeptCages()
		}
		return false
	})
}

// lookAtWarm gives back the warm spans no heap has touched for warmIdle.
func lookAtWarm(now time.Time) {
	warmCages.Lock()
	list := warmCages.list
	warmCages.list, warmCages.asked = nil, false
	warmCages.Unlock()
	warmNext.Store(warmMost)
	kept := list[:0]
	for _, p := range list {
		if c := p.Value(); c != nil && c.giveBackIdle(now) {
			kept = append(kept, p)
		}
	}
	if len(kept) == 0 {
		return
	}
	warmCages.Lock()
	defer warmCages.Unlock()
	// The list it was, unless others have come meanwhile: a cycle's end makes nothing (gopace).
	warmCages.list = append(kept, warmCages.list...)
	askWarmLook()
}

// warmOver is called, without its lock, as a cage has come to have more warm
// spans. Where all heaps' have come to warmMost, those that have not been
// touched since the last look go back. What is left is in use, and the next look
// comes with an eighth of warmMost more.
//
// Not while Go's collector marks: who reads a weak pointer as its marking is about to
// end waits for that end, and a turn had stood still for 30 ms and more.
func warmOver() {
	if warmAll.Load() < max(warmNext.Load(), warmMost) {
		return
	}
	warmCages.Lock()
	list := slices.Clone(warmCages.list)
	warmCages.Unlock()
	for _, p := range list {
		if c := p.Value(); c != nil {
			c.giveBackUntouched()
		}
	}
	warmNext.Store(warmAll.Load() + warmMost/8)
}

// giveBackUntouched gives c's warm spans back if they have not been touched since
// the last call.
func (c *cage) giveBackUntouched() {
	w := &c.warm
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.bytes != 0 && w.overs == w.uses {
		c.giveBackWarm()
	}
	w.overs = w.uses
}

// giveBackIdle gives c's warm spans back to the system if they have not been
// touched for warmIdle, and reports whether it is to be asked again.
func (c *cage) giveBackIdle(now time.Time) bool {
	w := &c.warm
	w.mu.Lock()
	defer w.mu.Unlock()
	switch {
	case w.bytes == 0:
		w.listed = false
		return false
	case w.since.IsZero() || w.seen != w.uses:
		w.seen, w.since = w.uses, now
		return true
	case now.Sub(w.since) < warmIdle:
		return true
	}
	w.listed = false
	c.giveBackWarm()
	return false
}

// giveBackWarm gives c's warm spans, whose lock is held, back to the system.
// What it does not take stays, and is not asked for again until the heap has
// touched the spans.
func (c *cage) giveBackWarm() {
	w := &c.warm
	kept, gave := w.spans[:0], uint64(0)
	for _, sp := range w.spans {
		if c.hooks.decommit(c.mem[sp.off:sp.off+sp.size]) != nil {
			kept = append(kept, sp)
			continue
		}
		w.gone = append(w.gone, sp)
		gave += sp.size
	}
	w.spans = kept
	c.addWarm(-int64(gave))
	if gave != 0 {
		w.left.Store(true)
		c.owner.set.gaveBack(gave)
	}
	runtime.KeepAlive(c.owner)
}

// addWarm has the warm spans, whose lock is held, hold n bytes more. The
// mappings know of them too, for a heap that is let go of without a Close.
func (c *cage) addWarm(n int64) {
	c.warm.bytes += uint64(n)
	if c.hooks == nil {
		c.owner.set.warm.Add(n)
		warmAll.Add(n)
	}
}

// settleWarm has the cage count what giveBackIdle took of it as free.
func (c *cage) settleWarm() {
	if c.warm.left.Load() {
		c.takeGone()
	}
}

// takeGone is settleWarm where there is any.
func (c *cage) takeGone() {
	c.warm.mu.Lock()
	gone := c.warm.gone
	c.warm.gone = nil
	c.warm.left.Store(false)
	c.warm.mu.Unlock()
	for _, sp := range gone {
		c.committedBytes -= sp.size
		c.insertFreeLOSSpan(sp.off, sp.size)
	}
}

// closeWarm has no other goroutine touch the cage's memory from here on.
func (c *cage) closeWarm() {
	c.warm.mu.Lock()
	c.warm.going = nil
	c.warm.awaitGiven()
	c.warm.spans, c.warm.gone = nil, nil
	c.addWarm(-int64(c.warm.bytes))
	c.warm.mu.Unlock()
}

// takeWarm takes size bytes of the warm spans, whose old contents they hold:
// of the smallest that has them, since a large one split for a small object is
// one the next large object does not find. Once there is one that does, no more
// than warmLooks are looked at.
func (c *cage) takeWarm(size uint64) (off uint64, ok bool) {
	w := &c.warm
	w.mu.Lock()
	best := -1
	for i, sp := range w.spans {
		if i >= warmLooks && best >= 0 {
			break
		}
		if sp.size >= size && (best < 0 || sp.size < w.spans[best].size) {
			if best = i; sp.size == size {
				break
			}
		}
	}
	if best < 0 {
		w.mu.Unlock()
		return 0, false
	}
	sp := &w.spans[best]
	off = sp.off
	if sp.size == size {
		w.spans = append(w.spans[:best], w.spans[best+1:]...)
	} else {
		sp.off += size
		sp.size -= size
	}
	c.addWarm(-int64(size))
	w.uses++
	w.mu.Unlock()
	return off, true
}

// keepWarm keeps a dead large object's span committed where no more than most
// bytes of such spans then are, or where the system does not take its pages back;
// it reports false where they went back.
func (c *cage) keepWarm(sp cageSpan, most uint64) bool {
	w := &c.warm
	w.mu.Lock()
	if w.bytes+sp.size > most && c.hooks.decommit(c.mem[sp.off:sp.off+sp.size]) == nil {
		w.mu.Unlock()
		return false
	}
	w.spans = insertSpan(w.spans, sp)
	c.addWarm(int64(sp.size))
	c.watchWarm()
	w.mu.Unlock()
	return true
}

// trimWarm gives the warm spans back to the system, but for those whose pages it
// does not take, until most bytes are left, and what another goroutine has yet to.
func (c *cage) trimWarm(most uint64) {
	c.finishAside()
	c.trimWarmBy(most, math.MaxUint64)
}

// trimWarmBy is trimWarm for by bytes at the most, and returns how many it was. A
// span of more than that is given back in parts, from its end.
func (c *cage) trimWarmBy(most, by uint64) (gave uint64) {
	c.settleWarm()
	w := &c.warm
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.bytes <= most {
		return 0
	}
	w.uses++
	kept := w.spans[:0]
	for _, sp := range w.spans {
		n := sp.size
		if n > by-gave {
			n = (by - gave) &^ (warmPart - 1)
		}
		if w.bytes <= most || n == 0 || c.hooks.decommit(c.mem[sp.off+sp.size-n:sp.off+sp.size]) != nil {
			kept = append(kept, sp)
			continue
		}
		c.committedBytes -= n
		c.addWarm(-int64(n))
		c.insertFreeLOSSpan(sp.off+sp.size-n, n)
		gave += n
		if sp.size -= n; sp.size != 0 {
			kept = append(kept, sp)
		}
	}
	w.spans = kept
	return gave
}

// trimAside is trimWarm on another goroutine, for a script that would wait: the system
// takes a millisecond or more for 8 MB. What is to go is neither warm nor free from here on, and
// counts as committed until it has gone.
func (c *cage) trimAside(most uint64) {
	w := &c.warm
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.bytes <= most {
		return
	}
	w.uses++
	kept := w.spans[:0]
	for _, sp := range w.spans {
		n := uint64(0)
		if w.bytes > most {
			n = min(alignUp64(w.bytes-most, warmPart), sp.size)
			w.going = append(w.going, cageSpan{off: sp.off + sp.size - n, size: n})
			c.addWarm(-int64(n))
		}
		if sp.size -= n; sp.size != 0 {
			kept = append(kept, sp)
		}
	}
	w.spans = kept
	if !w.aside {
		w.aside = true
		go c.giveAside()
	}
}

// finishAside gives back here what trimAside put by and giveAside has not come to, once the
// piece under way has gone, and reports whether there was any: a heap that finds no room
// does not go without that.
func (c *cage) finishAside() bool {
	w := &c.warm
	w.mu.Lock()
	some := w.giving || len(w.going) != 0
	w.awaitGiven()
	for _, sp := range w.going {
		c.giveSpan(sp, c.hooks.decommit(c.mem[sp.off:sp.off+sp.size]))
	}
	w.going = nil
	w.mu.Unlock()
	c.settleWarm()
	return some
}

// awaitGiven waits, with the warm spans' lock held, for the end of the call of the system
// that giveAside is in. By a mutex: Go ends the process where a goroutine wakes one of a
// synctest bubble's from a sync.Cond, or by a channel that was made there.
func (w *warmSpans) awaitGiven() {
	for w.giving {
		w.mu.Unlock()
		w.under.Lock()
		w.under.Unlock()
		w.mu.Lock()
	}
}

// giveSpan notes, with the warm spans' lock held, that sp went back to the system, or that
// the system did not take it: it is warm again.
func (c *cage) giveSpan(sp cageSpan, err error) {
	w := &c.warm
	if err != nil {
		w.spans = insertSpan(w.spans, sp)
		c.addWarm(int64(sp.size))
		return
	}
	w.gone = append(w.gone, sp)
	w.left.Store(true)
	c.owner.set.gaveBack(sp.size)
}

// giveAside gives back what trimAside put by, lateBytes at a time, so that who closes the
// heap waits for no more (closeWarm). What the system does not take is warm again.
func (c *cage) giveAside() {
	w := &c.warm
	w.mu.Lock()
	defer w.mu.Unlock()
	for len(w.going) != 0 {
		last := &w.going[len(w.going)-1]
		n := min(last.size, lateBytes)
		sp := cageSpan{off: last.off + last.size - n, size: n}
		if last.size -= n; last.size == 0 {
			w.going = w.going[:len(w.going)-1]
		}
		w.giving = true
		w.under.Lock()
		w.mu.Unlock()
		err := c.hooks.decommit(c.mem[sp.off : sp.off+sp.size])
		w.mu.Lock()
		w.giving = false
		c.giveSpan(sp, err)
		w.under.Unlock()
	}
	w.aside = false
	runtime.KeepAlive(c.owner)
}

// warmPart is what the parts of a span that is not given back at once are multiples
// of: no system's pages are larger.
const warmPart = 64 << 10

// warmBytes is how much the warm spans hold.
func (c *cage) warmBytes() uint64 {
	c.warm.mu.Lock()
	n := c.warm.bytes
	c.warm.mu.Unlock()
	return n
}

// forget clears the addresses that the heap has of its memory but for the cage's own
// (cage.forget). Nothing of a closed runtime's reads or writes there: another heap may have
// that memory by then.
func (h *Heap) forget() {
	if n := h.cursor - h.cursorAtReconcile; h.cursor > h.cursorAtReconcile {
		h.totalAllocated += uint64(n) // MemoryStats goes on answering
		h.smallAllocSinceGC += uint64(n)
	}
	h.cursor, h.limit, h.blockEnd, h.cursorAtReconcile = 0, 0, 0, 0
	h.ovCursor, h.ovBlockEnd = 0, 0
	h.curBlock, h.ovBlock, h.openChunk = nil, nil, nil
	h.freeBlocks, h.recyclableBlocks, h.fullBlocks, h.usedSinceGCBlocks = nil, nil, nil, nil
	h.holes, h.gaps = nil, nil
	h.youngLOS, h.oldLOS = nil, nil
	h.goStack.words = nil
	h.spans = spanSet{}
	for _, s := range h.stacks {
		s.mem, s.basePtr, s.baseAddr = nil, nil, 0
	}
}

// lookAgain is where a collection begins, and GiveFree: a heap that was near the process's
// memory limit as it last looked asks whether that is so yet. One that allocates little
// looks seldom (gopace's Look), and one at rest not at all, so that it would collect at a
// stroke, and keep no free memory, for as long as it lives, though what had the memory gave
// it back. To tell what the heap holds first may have a cycle of Go's asked for, as at any
// allocation; the question itself asks for none (StillNear).
func (h *Heap) lookAgain() {
	if !h.nearLimit {
		return
	}
	h.tellHeld()
	h.nearLimit = h.goPace.StillNear()
	if hooks := h.cage.hooks; hooks != nil && hooks.NearLimit != nil {
		h.nearLimit = hooks.NearLimit()
	}
}
