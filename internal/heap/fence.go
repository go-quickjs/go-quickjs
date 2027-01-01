package heap

import (
	"fmt"
	"os"
	"runtime"
	"runtime/debug"
	"strings"
	"sync/atomic"
)

// What a heap with Checks' Fences frees -- a block, a large object's memory --
// cannot be read or written, and is kept out of use for a while: a reference that
// is used after its object died stops the process there. Without it such a use goes
// on in silence: a free block holds the dead objects still, or what came to lie in
// their place, and memory given back to the system reads as zeros on 64 bits. The
// fault says when the memory was freed and by whom (fenceNote).
//
// Blocks are fenced one by one, whatever else their chunk holds, and no chunk goes
// back to the system meanwhile.
const (
	// fenceBytes is the most that waits in one heap. The oldest is in use again
	// first.
	fenceBytes = 64 << 20
	// fencesMost is how many parts wait in all heaps of the process: memory of other
	// access rights is a mapping of its own on Linux, of which a process has 65,530,
	// and each part may split one in three. Past it memory is free at once, which
	// Ran's FencesRefused counts. Past three quarters of it each heap that collects
	// gives up half of what waits in it (keepsFenced), so that a process of many heaps
	// goes on fencing what they free last.
	fencesMost = 16 << 10
	// fenceNotes is how many parts a heap knows the history of, those in use
	// again included.
	fenceNotes = 8 << 10
)

// canFence is whether a block is of pages of its own, which the system is asked for.
var canFence = !goMemory && osPageSize <= BlockSize

var fencesAll atomic.Int64

// fencesDefault has every heap made with Fences, for the package's own tests.
var fencesDefault bool

// fences are a cage's, nil where its heap has none.
type fences struct {
	h     *Heap
	parts []fencedPart // the oldest first
	bytes uint64
	// blocks is how many of parts are blocks.
	blocks uint64
	// off is while a major collection looks for memory in a cage that has come to its
	// end: nothing waits, and nothing is fenced.
	off   bool
	notes []fenceNote // a ring, the next at next
	next  int
	log   *fenceLog
}

// fencedPart is memory that waits: blk's, or, where blk is nil, a large object's.
type fencedPart struct {
	blk  *blockMeta
	span cageSpan // a large object's place on 64 bits
	base uintptr  // and its mapping's on 32
	size uint64
	note int
}

// fenceNote is the history of a fenced part.
type fenceNote struct {
	base, end      uintptr
	large, again   bool   // it is a large object's; it is in use again
	minors, majors uint64 // the collections made before the one that freed it
	by             [12]uintptr
}

// startFences has c's heap h fence what it frees from now on.
func (c *cage) startFences(h *Heap) {
	if canFence && c.fences == nil {
		c.fences = &fences{h: h, log: fencesLog.Load()}
	}
}

// fence makes mem unreadable and notes who freed it. It reports false where too many
// parts wait or the system refuses.
func (f *fences) fence(mem []byte, p fencedPart) bool {
	if f.off {
		return false
	}
	if fencesAll.Load() >= fencesMost || osFence(mem) != nil {
		Ran.FencesRefused.Add(1)
		return false
	}
	f.count(1)
	n := fenceNote{base: sliceBase(mem), large: p.blk == nil, minors: f.h.stats.MinorGCs, majors: f.h.stats.MajorGCs}
	n.end = n.base + uintptr(len(mem))
	runtime.Callers(3, n.by[:])
	if p.note = f.next; len(f.notes) < fenceNotes {
		f.notes = append(f.notes, n)
	} else {
		f.notes[f.next] = n
	}
	f.next = (f.next + 1) % fenceNotes
	p.size = uint64(len(mem))
	if f.parts, f.bytes = append(f.parts, p), f.bytes+p.size; p.blk != nil {
		f.blocks++
	}
	Ran.Fences.Add(1)
	f.log.write(&n)
	return true
}

// count counts n more parts that wait, in the process and in the heap's mappings: with
// those go the parts of a heap that is dropped without a Close (releaseAll).
func (f *fences) count(n int64) {
	fencesAll.Add(n)
	f.h.cage.owner.set.fenced.Add(n)
}

// keepsFenced is how much may wait in the heap after a collection.
func (f *fences) keepsFenced() uint64 {
	if f != nil && fencesAll.Load() > fencesMost/4*3 {
		return min(f.bytes/2, fenceBytes)
	}
	return fenceBytes
}

// fenceBlock fences blk, which has come to be free, and reports whether it has.
func (h *Heap) fenceBlock(blk *blockMeta) bool {
	f := h.cage.fences
	if f == nil {
		return false
	}
	at := blk.baseAddr - blk.chunk.base
	blk.fenced = f.fence(blk.chunk.mem[at:at+BlockSize], fencedPart{blk: blk})
	return blk.fenced
}

// fenceSpan fences a large object's memory, as freeLOSSpan has it.
func (c *cage) fenceSpan(ref Ref, mem, raw []byte) bool {
	p := fencedPart{span: cageSpan{off: uint64(ref) << refShift, size: uint64(len(mem))}}
	if is64Bit == 0 {
		mem, p.base = raw, sliceBase(raw)
	}
	if c.fences == nil || !c.fences.fence(mem, p) {
		return false
	}
	if is64Bit == 0 {
		// The mapping stays the owner's, whom a Close has give it back.
		c.dir.remove(p.base)
	}
	c.committedBytes -= p.span.size
	return true
}

// unfence has the oldest parts be free memory again until no more than most bytes
// wait, and reports whether there were any.
func (c *cage) unfence(most uint64) bool {
	f := c.fences
	if f == nil || f.bytes <= most {
		return false
	}
	n := 0
	for ; f.bytes > most; n++ {
		p := &f.parts[n]
		f.bytes -= p.size
		f.notes[p.note].again = true
		switch {
		case p.blk != nil:
			at := p.blk.baseAddr - p.blk.chunk.base
			if err := c.hooks.commit(p.blk.chunk.mem[at : at+BlockSize]); err != nil {
				panic(fmt.Sprintf("heap: a fenced block is not given again: %v", err))
			}
			p.blk.fenced = false
			f.blocks--
			f.h.freeBlocks = append(f.h.freeBlocks, p.blk)
		case is64Bit == 1:
			c.insertFreeLOSSpan(p.span.off, p.span.size)
		default:
			if e, ok := c.owner.set.remove(p.base); ok {
				_ = c.hooks.release(e.raw)
			}
		}
	}
	f.count(-int64(n))
	f.parts = append(f.parts[:0], f.parts[n:]...)
	return true
}

// large is how much of what waits is large objects' memory, which is the cage's: what
// asks for it has it be free (unfence). The rest is blocks.
func (f *fences) large() (n uint64) {
	if f != nil {
		n = f.bytes - f.blocks*BlockSize
	}
	return n
}

// holds reports whether chunks stay the heap's for the blocks in them that wait.
func (f *fences) holds() bool { return f != nil && !f.off }

// waiting is how many blocks wait.
func (f *fences) waiting() (n uint64) {
	if f != nil {
		n = f.blocks
	}
	return n
}

// unseen has a scan of the goroutine's stack take the blocks that wait for ones that
// have no memory (scanBlock): a dead word may name one, and the scan looks at the marks of
// its lines, of which a free block has none.
func (f *fences) unseen(blocks []uint8, c *cage) {
	if f == nil {
		return
	}
	for i := range f.parts {
		if blk := f.parts[i].blk; blk != nil {
			blocks[c.blockOf(placeOf(c.refOf(blk.baseAddr)))] = 0
		}
	}
}

// fenced reports whether ref is in memory that waits.
func (c *cage) fenced(ref Ref) bool {
	if c.fences == nil {
		return false
	}
	at := c.addrOf(ref)
	for i := range c.fences.parts {
		if n := &c.fences.notes[c.fences.parts[i].note]; at >= n.base && at < n.end {
			return true
		}
	}
	return false
}

// Fenced reports whether ref is in memory that was freed and cannot be read: a test asks
// before it reads the header of an object that it expects to be dead (IsLive).
func (h *Heap) Fenced(ref Ref) bool { return h.cage.fenced(ref) }

// endFences is a Close.
func (c *cage) endFences() {
	if f := c.fences; f != nil {
		f.count(-int64(len(f.parts)))
		f.parts, f.bytes, f.blocks = nil, 0, 0
	}
}

// String says what the part was and who freed it.
func (n *fenceNote) String() string {
	var s strings.Builder
	what, now := "a block", "still kept out of use"
	if n.large {
		what = "a large object's memory"
	}
	if n.again {
		now = "in use again since"
	}
	fmt.Fprintf(&s, "%#x-%#x, %s, freed after %d minor and %d major collections, %s, by", n.base, n.end, what, n.minors, n.majors, now)
	for frames := runtime.CallersFrames(n.by[:]); ; {
		f, more := frames.Next()
		if f.Function != "" {
			fmt.Fprintf(&s, " %s:%d", f.Function[strings.LastIndexByte(f.Function, '/')+1:], f.Line)
		}
		if !more {
			return s.String()
		}
	}
}

// Freed is what is known of address p, one a fault names, in a heap with Fences: each
// time its memory was freed, the last first; "" where none is known.
func (h *Heap) Freed(p uintptr) string {
	f := h.cage.fences
	if f == nil {
		return ""
	}
	s := ""
	for i := range f.notes {
		if n := &f.notes[(f.next-1-i+len(f.notes)*2)%len(f.notes)]; p >= n.base && p < n.end {
			s += "\n\t" + n.String()
		}
	}
	return s
}

// explainFaults has a fault of what the caller goes on to do be a panic that says when
// the memory was freed. The caller defers what it returns.
func (h *Heap) explainFaults() func() {
	was := debug.SetPanicOnFault(true)
	return func() {
		debug.SetPanicOnFault(was)
		if r := recover(); r != nil {
			if e, ok := r.(interface{ Addr() uintptr }); ok {
				if s := h.Freed(e.Addr()); s != "" {
					panic(fmt.Sprintf("heap: %#x is used after it was freed:%s\n%s", e.Addr(), s, debug.Stack()))
				}
			}
			panic(r)
		}
	}
}

// fenceLog is a file with a line for each part that is fenced.
type fenceLog struct {
	file  *os.File
	lines atomic.Int64 // how many were written
}

// fencesLog is the one that LogFences opened, which the heaps made after have.
var fencesLog atomic.Pointer[fenceLog]

const (
	fenceLine     = 512
	fenceLinesMax = 1 << 17
)

// LogFences has every fence's history written to a file, the newest fenceLinesMax: for
// a fault that ends the process where nothing can say more, as in native code. A line
// has the addresses it is of. The file is name with the process's number after it,
// since a test may start its program again.
func LogFences(name string) error {
	l, err := newFenceLog(name)
	if err == nil {
		fencesLog.Store(l)
	}
	return err
}

func newFenceLog(name string) (*fenceLog, error) {
	f, err := os.Create(fmt.Sprintf("%s.%d", name, os.Getpid()))
	if err != nil {
		return nil, err
	}
	return &fenceLog{file: f}, nil
}

func (l *fenceLog) write(n *fenceNote) {
	if l != nil {
		at := l.lines.Add(1) - 1
		line := []byte(fmt.Sprintf("%-*s", fenceLine-1, fmt.Sprintf("%d %v", at, n)))[:fenceLine-1]
		_, _ = l.file.WriteAt(append(line, '\n'), at%fenceLinesMax*fenceLine)
	}
}
