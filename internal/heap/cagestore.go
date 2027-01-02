package heap

import (
	"sync"

	"github.com/go-quickjs/go-quickjs/internal/gopace"
)

// The cages of small heaps that have been closed are kept for the heaps
// made next. A host that makes a runtime for each request would else pay for
// reserving and releasing the addresses, for the immortal objects' pages,
// and for a fault at each page the last runtime had just touched.
//
// What is kept is bounded: maxKeptCages, none with more than
// maxKeptBlocks blocks in memory, 512 KB. One no heap has taken for two
// cycles of Go's collector is released, as sync.Pool drops what it holds;
// a process that has gone idle makes a cycle every two minutes.
//
// A cage is as good as new to the heap that takes it: its blocks are zero,
// and the pages of its large objects and of its value stack the system's
// again, so that nothing of one runtime is seen in another. A heap whose
// checks are on releases its cage, so that a reference used after its heap
// has closed faults there; and so does one that was cut short
// (Heap.cutShort).
var keptCages struct {
	sync.Mutex
	cages []keptCage
	aging bool // ageKeptCages is to be called after Go's next cycle
}

type keptCage struct {
	*cage
	aged bool // it was here at the end of the last cycle
}

const (
	maxKeptCages  = 8
	maxKeptBlocks = 16
)

// keep offers c, a closed heap's, to the heaps made next, and reports false
// where it is not to be kept and is to be closed.
//
// The blocks are cleared here, and all from losFloor to the cage's end goes
// back to the system: the large objects, alive and dead, and the value
// stacks. What lies between the two is the system's already and reads as
// zero, for losFloor rises only over a span that osDecommit has given back
// (insertFreeLOSSpan). It must not over one that osDiscard has, which may
// leave the old words.
func (c *cage) keep() bool {
	if is64Bit == 0 || c.hooks != nil || c.fences != nil || len(c.chunks) != 1 || !c.chunks[0].committed {
		return false
	}
	ch := c.chunks[0]
	used := uint64(len(ch.blocks)) * BlockSize
	if used > maxKeptBlocks*BlockSize {
		return false
	}
	keptCages.Lock()
	full := len(keptCages.cages) >= maxKeptCages
	keptCages.Unlock()
	if full {
		return false
	}
	c.closeWarm() // nobody else gives back what is another heap's
	if osDecommit(c.mem[c.losFloor:]) != nil {
		return false
	}
	clear(ch.mem()[:used])
	k := &cage{
		owner:        c.owner,
		mem:          c.mem,
		basePtr:      c.basePtr,
		baseAddr:     c.baseAddr,
		reservedSize: c.reservedSize,
		low:          c.low,
		chunkReady:   true,
	}
	k.start()
	keptCages.Lock()
	defer keptCages.Unlock()
	if len(keptCages.cages) >= maxKeptCages {
		return false
	}
	k.owner.set.count(false)
	k.owner.set.restsNoMore()
	keptCages.cages = append(keptCages.cages, keptCage{cage: k})
	if !keptCages.aging {
		keptCages.aging = true
		ageAtNextCycle()
	}
	return true
}

// takeKeptCage is a kept cage of the given size, or nil: the one closed
// last, whose memory is the likeliest to be in the processor's caches.
func takeKeptCage(size uint64) *cage {
	keptCages.Lock()
	defer keptCages.Unlock()
	for i := len(keptCages.cages) - 1; i >= 0; i-- {
		if c := keptCages.cages[i].cage; c.size() == size {
			dropKeptCage(i)
			c.owner.set.count(true)
			return c
		}
	}
	return nil
}

// dropKeptCage takes entry i out of the store, which is locked.
func dropKeptCage(i int) {
	s := keptCages.cages
	copy(s[i:], s[i+1:])
	s[len(s)-1] = keptCage{}
	keptCages.cages = s[:len(s)-1]
}

// ageAtNextCycle has ageKeptCages called once Go's collector has run.
func ageAtNextCycle() {
	gopace.Passed()
}

// ageKeptCages releases the cages no heap has taken for a whole cycle.
func ageKeptCages() {
	keptCages.Lock()
	var old []*cage
	for i := len(keptCages.cages) - 1; i >= 0; i-- {
		if k := &keptCages.cages[i]; k.aged {
			old = append(old, k.cage)
			dropKeptCage(i)
		} else {
			k.aged = true
		}
	}
	if keptCages.aging = len(keptCages.cages) != 0; keptCages.aging {
		ageAtNextCycle()
	}
	keptCages.Unlock()
	for _, c := range old {
		c.close()
	}
}
