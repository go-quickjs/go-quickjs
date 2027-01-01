package heap

import "time"

// stepPace says how long the steps of an open mark take. As the mark is opened
// it is given an allowance, how much may be allocated until it is at its end,
// and each step makes the part of the work left that has been allocated of the
// allowance left: a program that allocates fast has long steps, one at rest
// short ones, and how long the mark is open is bounded in the program's own
// work.
//
// What counts is every byte allocated, what dies in the next minor collection
// too, and not only what lives and makes the heap grow. The cost of an open mark
// is what dies behind it, which it keeps: that goes by how much the program does
// meanwhile, of which what it allocates is the measure, and may be much where the
// heap does not grow at all.
type stepPace struct {
	work  uint64 // the bytes there are to mark, as is thought
	most  uint64 // what there can be: all that is in use
	allow uint64 // what may be allocated
	alloc uint64 // what has been, up to the last step
	cap   time.Duration
	over  time.Duration // cap once more than the allowance has been allocated
}

const (
	// A step takes, with the minor collection before it, stepCapSmall at most
	// where no more than stepCapFrom was in use after the last major collection,
	// what lies on Go's heap too, and up to stepCapLarge where stepCapTo was.
	stepCapSmall, stepCapLarge = 3 * time.Millisecond, 8 * time.Millisecond
	stepCapFrom, stepCapTo     = 20 << 20, 100 << 20
	// stepCapOver is the most a step takes in a heap of stepCapTo or more once the
	// allowance is overrun.
	stepCapOver = 12 * time.Millisecond
	// stepLeast is how long a step is at the least.
	stepLeast = time.Millisecond
	// stepAllow is the least allowance: eight of the minor collections made
	// while a mark is open.
	stepAllow = 16 << 20
)

// newStepPace is the pace of a mark opened with inUse bytes in use, of which
// alive are thought to be objects that are alive; the last major collection left
// last in use, payloads and records among them.
func newStepPace(alive, last, inUse uint64) stepPace {
	alive = max(min(alive, inUse), 1)
	last = max(alive, last)
	size := min(max(last, stepCapFrom), stepCapTo) - stepCapFrom
	p := stepPace{
		work: alive, most: inUse, allow: max(last/8, stepAllow),
		cap: stepCapSmall + (stepCapLarge-stepCapSmall)*time.Duration(size>>20)/((stepCapTo-stepCapFrom)>>20),
	}
	if p.over = p.cap; last >= stepCapTo {
		p.over = stepCapOver
	}
	return p
}

// step is how long the next step is to take. In all alloc bytes have been
// allocated since the mark was opened; it has marked marked bytes, in spent; and
// the minor collection just made took minor.
func (p *stepPace) step(alloc, marked uint64, spent, minor time.Duration) time.Duration {
	most := p.cap - minor
	if alloc > p.allow {
		// Where the minor collection takes the most of the cap, on a slow machine,
		// the mark would else stay behind for good.
		most = max(p.over-minor, minor)
	}
	most = max(most, stepLeast)
	if p.work < marked+marked/4 {
		// More is alive than was thought, how much more nobody knows: a quarter
		// of what there was, as long as there may be so much.
		p.work = max(min(marked+marked/4, p.most+alloc), marked)
	}
	fresh := alloc - min(alloc, p.alloc)
	left := p.allow - min(p.allow, p.alloc)
	p.alloc = alloc
	want := most
	switch {
	case marked == 0 || spent <= 0:
		// How fast it goes is not known yet.
		want = min(most, 2*stepLeast)
	case fresh < left:
		whole := float64(spent) * float64(p.work-marked) / float64(marked)
		want = min(most, time.Duration(whole*float64(fresh)/float64(left)))
	}
	return max(want, stepLeast)
}

// afterCycle is how long the next step is to take at the least after a cycle of
// Go's that found much more alive: what is allocated is on Go's heap, which step
// does not see. It is as long as may be, or as the minor collection just made
// took, if that is longer than what it leaves of the cap: on a slow machine, or in
// a heap whose minor collections are long, each step would else be the shortest,
// and the mark have no end while Go's heap grows.
func (p *stepPace) afterCycle(minor time.Duration) time.Duration {
	return max(p.cap-minor, minor)
}
