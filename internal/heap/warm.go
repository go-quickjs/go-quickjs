package heap

import (
	"math"
	"runtime"
	"slices"
	"sync"
	"sync/atomic"
	"time"
	"weak"
)

// The memory of dead large objects that a collection leaves committed for the
// next ones (Heap.warmLOS) goes back to the system where the heap stops taking
// any: a heap whose runtime is not called has no collection either that would
// find it idle, and a host may keep hundreds of them. So whichever goroutine
// runs the cleanups after a cycle of Go's collector looks at the heaps that hold
// such memory, and gives back what has not been touched for warmIdle. Go makes a
// cycle every two minutes in a process that does nothing.
//
// This is the only thing done to a heap by another goroutine than its
// runtime's. It touches the list of the warm spans, under its lock, and their
// memory, in which no object lies. What else there is to account for it leaves
// to the heap, in gone, which the heap takes up as it next looks for room or
// collects (settleWarm).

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
	gone  []cageSpan  // given back by giveBackIdle, and still counted as committed
	left  atomic.Bool // there are any in gone
	uses  uint32      // counts what the heap does with spans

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
		runtime.AddCleanup(new([4]uint64), func(struct{}) { lookAtWarm(time.Now()) }, struct{}{})
	}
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
	warmCages.list = append(warmCages.list, kept...)
	askWarmLook()
}

// warmOver is called, without its lock, as a cage has come to have more warm
// spans. Where all heaps' have come to warmMost, those that have not been
// touched since the last look go back. What is left is in use, and the next look
// comes with an eighth of warmMost more.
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
	warmOver()
	return true
}

// trimWarm gives the warm spans back to the system, but for those whose pages it
// does not take, until most bytes are left.
func (c *cage) trimWarm(most uint64) { c.trimWarmBy(most, math.MaxUint64) }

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
