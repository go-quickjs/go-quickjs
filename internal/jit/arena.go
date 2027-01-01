package jit

import (
	"errors"
	"fmt"
	"os"
	"runtime"
	"slices"
	"unsafe"
)

// An Arena holds a runtime's native code in chunks of its code range
// (coderange.go), address space it reserves once and commits a chunk at a
// time, rather than one mapping per function: a process with many
// runtimes, each with its cache of compiled functions, would otherwise run
// out of mappings (Linux's vm.max_map_count) and, on Windows, of address
// space, which VirtualAlloc hands out 64 KiB at a time; and Go finds the
// code an address lies in by its range (CodeWord).
//
// Functions are packed into chunks of chunkBytes. A function longer than a
// chunk has a mapping of its own, as long as it needs, a whole number of
// chunks, which no other code shares: shared, it had stayed mapped after
// the function was released for the few kilobytes of others' placed after
// it, megabytes no budget counts. Code of any length is placed so: its
// branches reach across all of it (amd64's rel32 2 GB either way; arm64's
// assembler keeps its own in reach, internal/jit/asm/arm64's pools). A
// chunk's pages are
// executable and never writable at once: placing a function makes the pages
// it touches writable, copies it and seals them again. That is sound only
// while no code in those pages runs, and a runtime's native code never does
// while Go runs it: native code returns to Go before Go does anything, and
// an arena belongs to one runtime, which is not used concurrently. A chunk
// is given back to the range when the last function in it is released;
// before that, each of its pages below its last placing that releases
// leave with no code is given back to the system at its owner's next look
// (DiscardFreed), so that the memory a chunk holds follows the code it
// holds.
//
// Code is released by its owner, or by its finalizer on another goroutine,
// so the arena locks (its mem's mu).
type Arena struct {
	chunks []*chunk
	// open is the chunk code is packed into, the last mapped that is not a
	// function's own, or nil.
	open *chunk
	// mapped, placed and batches count the chunks mapped, the functions
	// placed and the batches placed apart, which choose LayoutSeed's
	// offsets.
	mapped, placed, batches uint64
	// reuse says code is placed in the space released code left in a
	// chunk, as well as past what the chunk handed out (NewReusingArena).
	reuse bool
	// seed and line are LayoutSeed and LineOffset when the arena was
	// made, which a test sets on its own arena.
	seed uint64
	line int
	// budget is the JIT budget its owner holds its code to, which its
	// code range is sized by (rangeFor).
	budget int
	// mem is its code ranges and spare chunks (coderange.go).
	mem *arenaMem
}

type chunk struct {
	mem  []byte
	used int // bytes handed out, from the start
	live int // bytes still owned
	// left is the bytes left unused at the ends of pages, for the code after
	// them to begin on pages that never ran (placeFrom), below used.
	left int
	// reserved counts the reservations in the chunk not yet placed or
	// cancelled (ReserveApart), code being made in it: it is not unmapped
	// while one is.
	reserved int
	// own says the chunk is one function's, longer than chunkBytes.
	own bool
	// free is the space released code left below used, in a reusing
	// arena: by offset, none adjacent to another.
	free []span
	// pages counts the bytes of owned code in each of the chunk's pages,
	// and discarded marks the pages given back to the system once
	// releases left them none (discardFreed): made at the chunk's first
	// code, in a chunk that is not a function's own, of an arena that does
	// not reuse released space. freed says a release left code's pages
	// since the last look (DiscardFreed).
	pages     []int32
	discarded []bool
	freed     bool
	// traps are the ranges released since the last placing, which the
	// next fills with traps, under the quickjs_verify build tag alone
	// (releaseTraps).
	traps []span
}

// span is a run of a chunk's bytes, from off.
type span struct{ off, n int }

const (
	// chunkBytes is a chunk's size (memory_*.go): Windows' allocation
	// granularity, and a whole number of pages everywhere; darwin's a
	// megabyte of MAP_JIT memory, which a batch of baseline code rarely
	// maps anew. A larger function gets a mapping of its own, rounded up
	// to a multiple of it.
	// codeAlign aligns each function to a cache line, and to the 64 bytes
	// arm64's instruction cache maintenance works in.
	codeAlign = 64
)

// NewArena returns an empty arena, its code range sized for DefaultBudget;
// it reserves nothing until code is placed.
func NewArena() *Arena { return NewArenaFor(0) }

// NewArenaFor is NewArena for an owner that holds its code to budget
// bytes (0 for DefaultBudget), which its code range is sized by.
func NewArenaFor(budget int) *Arena {
	return withRanges(&Arena{seed: LayoutSeed, line: LineOffset, budget: budget})
}

// NewReusingArena returns an empty arena that places code in the space
// that code released before it left in a chunk, the first such space
// large enough, or past the code of any chunk with room, before it maps a
// new chunk: for an owner that drops some of its code while the rest runs
// on, whose chunks would otherwise stay mapped, and grow in number, while
// any code in them lives. Placing there makes pages that hold other code
// writable, as placing past a chunk's code can, under the same rule: none
// of the owner's code runs then. It places each code at the start of its
// cache line and next to the code before it, whatever FirstOffset,
// LayoutSeed and LineOffset say, which are benchmarks' knobs for the other
// arenas.
//
// Its owner holds it to no budget of the arena's (a WebAssembly module's
// code, one arena a module): its ranges are sized by what it places,
// each as large as all before it (rangeFor), rather than reserved for a
// budget ahead.
func NewReusingArena() *Arena { return withRanges(&Arena{reuse: true, budget: -1}) }

// FirstOffset is where in its first chunk an arena places its first code,
// codeAlign-rounded: 0 but for a benchmark, which varies it (v8bench's
// V8BENCH_JITPAD) because where native code is decides how fast it runs.
// A program whose hot code is larger than a few kilobytes spreads it over
// the op cache's sets (64 of 8 ways on AMD's Zen 2, by address bits 6 to
// 11) as it happens to lie: AWFY's Towers, its 60 KB of code all native,
// had 81% of its ops from the op cache and an IPC of 3.5 at some offsets,
// 43% and 2.8 at others (AMDuProfPcm), the same instructions retired at
// the same rate of mispredictions, and ran 20% faster. A comparison of two
// builds that placed each at one offset compared those offsets as much as
// the builds.
var FirstOffset int

// LayoutSeed, when not 0, has an arena vary where it places code past its
// first offset, as a benchmark does (v8bench's V8BENCH_JITSEED): each
// chunk after the first begins at an offset under 4 KiB, and a gap of 0 to
// 3 cache lines comes before each function placed after a chunk's first,
// each as the seed and the chunk's or the function's number choose.
// FirstOffset moves only what goes in the first chunk: code compiled
// later -- a benchmark's late in a suite, past a few megabytes of others'
// -- lands where the code before it ends, at the same place for every
// FirstOffset, and its op-cache sets were the same in every placement of
// a comparison. An offset under 4 KiB moves a chunk's code across all of
// the op cache's sets (address bits 6 to 11), and the gaps move functions
// against each other. 0 packs code as it comes.
var LayoutSeed uint64

// LineOffset, when not 0, has an arena place each function's code that
// many bytes into its cache line rather than at the line's start, the
// bytes before it unused and a line more taken: a benchmark's knob
// (v8bench's V8BENCH_JITLINE), as FirstOffset and LayoutSeed are. Those
// move code by whole lines, and a loop's header starts a line within its
// function (mir's loop alignment), so without it every placement has the
// same code at the same offsets within its lines -- the same 32-byte
// fetch windows, the same branches and fused pairs across line ends --
// and a change that moves code within its lines is judged at one of the
// 64 offsets. Taken mod codeAlign, and on arm64 rounded down to its
// instructions' 4 bytes. The code is the same at every offset, its jumps
// and its constants relative to it, and so is its slice (Text).
var LineOffset int

// lineShift is the arena's LineOffset as place applies it.
func (a *Arena) lineShift() int {
	s := a.line % codeAlign
	if s < 0 {
		s += codeAlign
	}
	if runtime.GOARCH == "arm64" {
		s &^= 3
	}
	return s
}

// layoutDraw is the arena's LayoutSeed's choice for the k-th thing of a
// kind (salt): splitmix64 of the seed, the salt and k.
func (a *Arena) layoutDraw(salt, k uint64) uint64 {
	x := a.seed ^ salt*0x9e3779b97f4a7c15 ^ k*0xbf58476d1ce4e5b9
	x ^= x >> 30
	x *= 0xbf58476d1ce4e5b9
	x ^= x >> 27
	x *= 0x94d049bb133111eb
	return x ^ x>>31
}

// layoutChunkSpan and layoutGapLines bound LayoutSeed's offsets: a chunk's
// first code within 4 KiB of its start, a function within 3 cache lines of
// the one before it.
const (
	layoutChunkSpan = 4 << 10
	layoutGapLines  = 4
)

// Mapped reports how many bytes of code the arena has mapped, and how many
// of them functions own: the rest is space their release left in chunks
// that others still hold.
func (a *Arena) Mapped() (mapped, live int) {
	if a == nil {
		return 0, 0
	}
	a.mem.mu.Lock()
	defer a.mem.mu.Unlock()
	for _, c := range a.chunks {
		mapped += len(c.mem)
		live += c.live
	}
	return mapped, live
}

// Chunks reports how many mappings the arena holds.
func (a *Arena) Chunks() int {
	if a == nil {
		return 0
	}
	a.mem.mu.Lock()
	defer a.mem.mu.Unlock()
	return len(a.chunks)
}

func alignUp(n, to int) int { return (n + to - 1) / to * to }

// place copies instructions into the arena and seals them executable. The
// slice it returns is the code's whole allocation, codeAlign-rounded, which
// release takes back; with a LineOffset, as long, from that offset into
// an allocation a line longer. The code may not be fetched yet
// (synchronize).
func (a *Arena) place(instructions []byte) (flushed[[]byte], error) {
	var none flushed[[]byte]
	if len(instructions) == 0 {
		return none, fmt.Errorf("invalid native kernel size: %d", len(instructions))
	}
	if err := executablePolicy(); err != nil {
		return none, err
	}
	a.mem.mu.Lock()
	defer a.mem.mu.Unlock()
	if a.reuse {
		return a.placeReusing(instructions)
	}
	if releaseTraps {
		a.fillReleased()
	}
	shift := 0
	if a.line != 0 {
		shift = a.lineShift()
	}
	// The code's slice is its instructions codeAlign-rounded at every
	// offset, so that what a profiler reads of it (Text) is the same.
	size := alignUp(len(instructions), codeAlign)
	n := alignUp(shift+size, codeAlign)
	gap := 0
	if a.seed != 0 {
		a.placed++
		gap = int(a.layoutDraw(1, a.placed)%layoutGapLines) * codeAlign
	}
	var c *chunk
	start := 0
	if o := a.open; o != nil {
		start = a.placeFrom(o, o.used) + gap
	}
	if o := a.open; o != nil && start+n <= len(o.mem) {
		c = o
	} else {
		mem, err := a.takeChunks(alignUp(n, chunkBytes))
		if err != nil {
			return none, fmt.Errorf("allocate code: %w", err)
		}
		c = &chunk{mem: mem, own: len(mem) > chunkBytes}
		if pad := alignUp(FirstOffset, codeAlign); len(a.chunks) == 0 && pad > 0 && pad+n <= len(mem) {
			c.used = pad
		} else if a.seed != 0 && len(a.chunks) > 0 {
			a.mapped++
			if pad := int(a.layoutDraw(2, a.mapped)%layoutChunkSpan) / codeAlign * codeAlign; pad+n <= len(mem) {
				c.used = pad
			}
		}
		a.chunks = append(a.chunks, c)
		if !c.own {
			a.open = c
		}
		start = c.used
	}
	page := os.Getpagesize()
	pages := c.mem[start/page*page : min(alignUp(start+n, page), len(c.mem))]
	code := c.mem[start+shift : start+shift+size : start+shift+size]
	at, err := a.write(pages, code, instructions)
	if err != nil {
		if c.live == 0 && c.reserved == 0 {
			// A chunk mapped for this code, or emptied before it, holds
			// nothing: give it back.
			err = errors.Join(err, a.unmap(c))
		}
		return none, err
	}
	c.left += start - c.used
	c.used = start + n
	c.live += len(code)
	a.ownPages(c, start+shift, len(code), 1)
	return flushed[[]byte]{code, at}, nil
}

// placeApart copies each of list into the arena, as place does, on pages
// that hold no code placed before them: a batch's first code starts in the
// first page past everything placed in the chunk code is packed into, or in a
// new chunk, as far into it as apartPad says, and the batch's later codes
// follow it; code longer than a chunk has one of its own, as place gives it.
// Where code is written in a thread's window (writeWindows), which leaves
// every page executable that was for the other threads, the batch starts
// where place would have it. Code of the arena may run on other threads
// meanwhile, since writing the batch takes none of it from them. Code placed
// later never shares those pages while they are written, the arena being
// locked; place may later share the batch's last page, under its own rule.
//
// The pages may have been executable before: a chunk may have held code
// since released, and where the batch starts right after other code, its
// first page does. Then the codes may not be fetched yet, nor any of them
// where one may not (synchronize). The slices it returns are as place's; on
// an error none is placed. A reusing arena keeps the space between its
// chunk's code and the batch's first page for later code, and ignores
// FirstOffset and LineOffset, as its place does.
func (a *Arena) placeApart(list [][]byte) (flushed[[][]byte], error) {
	var none flushed[[][]byte]
	for _, instructions := range list {
		if len(instructions) == 0 {
			return none, fmt.Errorf("invalid native kernel size: %d", len(instructions))
		}
	}
	if err := executablePolicy(); err != nil {
		return none, err
	}
	a.mem.mu.Lock()
	defer a.mem.mu.Unlock()
	shift := 0
	if a.line != 0 && !a.reuse {
		shift = a.lineShift()
	}
	a.batches++
	page := os.Getpagesize()
	// A segment is the run of the batch's codes in one chunk, written
	// through its pages at once: from used, what the chunk had handed out
	// before it, which a failed batch gives back, with what was left unused.
	type segment struct {
		c        *chunk
		from, to int
		first    int
		used     int
		left     int
		pages    []byte
		sealed   bool
	}
	var segs []segment
	defer func() { clear(segs) }() // of addresses, which what is dead has too
	// apart is where a batch may begin past c's code: the next page, which
	// no thread runs code in -- or, where code is written in a thread's
	// window (writeWindows), which makes no page unexecutable for the other
	// threads, right after it, unless it goes without a wait on the next
	// (placeFrom).
	apart := func(c *chunk) int {
		if writeWindows {
			return a.placeFrom(c, c.used)
		}
		return alignUp(c.used, page)
	}
	out := make([][]byte, len(list))
	// undo gives the batch's space back. Each chunk hands out from where it
	// did before the batch, its segments taken last to first, so that a
	// chunk two segments share ends where it was before its first; and a
	// chunk that then holds nothing is unmapped. An arena that writes the
	// pages past its code as mapped, unopened (neither reusing nor
	// writeWindows), has the pages a seal was tried on made writable again
	// first: where that fails, the chunk keeps handing out past them.
	undo := func() error {
		for i, code := range out {
			if code != nil {
				c := a.chunkOf(code)
				c.live -= len(code)
				a.ownPages(c, a.offsetIn(c, code), len(code), -1)
				out[i] = nil
			}
		}
		var sealed []*chunk
		for k := len(segs) - 1; k >= 0; k-- {
			s := segs[k]
			if slices.Contains(sealed, s.c) {
				continue
			}
			if s.sealed && !a.reuse && !writeWindows && a.mem.protect(s.pages, false) != nil {
				sealed = append(sealed, s.c)
				continue
			}
			s.c.used, s.c.left = s.used, s.left
		}
		var errs []error
		for k, s := range segs {
			if c := s.c; c.live == 0 && c.reserved == 0 && !slices.ContainsFunc(segs[:k], func(p segment) bool { return p.c == c }) {
				errs = append(errs, a.unmap(c))
			}
		}
		return errors.Join(errs...)
	}
	for i, instructions := range list {
		size := alignUp(len(instructions), codeAlign)
		n := alignUp(shift+size, codeAlign)
		var c *chunk
		start := 0
		if k := len(segs); k > 0 && !segs[k-1].c.own && segs[k-1].c.used+n <= len(segs[k-1].c.mem) {
			c = segs[k-1].c
			start = c.used
		} else if o := a.open; o != nil && apart(o)+a.apartPad(n, len(o.mem)-apart(o))+n <= len(o.mem) {
			c = o
			start = apart(c)
			start += a.apartPad(n, len(c.mem)-start)
			segs = append(segs, segment{c: c, from: start, first: i, used: c.used, left: c.left})
			if !a.reuse {
				c.left += start - c.used
			}
		} else {
			mem, err := a.takeChunks(alignUp(n, chunkBytes))
			if err != nil {
				return none, errors.Join(fmt.Errorf("allocate code: %w", err), undo())
			}
			c = &chunk{mem: mem, own: len(mem) > chunkBytes}
			if pad := alignUp(FirstOffset, codeAlign); len(a.chunks) == 0 && pad > 0 && pad+n <= len(mem) && !a.reuse {
				c.used = pad
			} else if len(a.chunks) > 0 {
				c.used = a.apartPad(n, len(mem))
			}
			a.chunks = append(a.chunks, c)
			if !c.own {
				a.open = c
			}
			start = c.used
			segs = append(segs, segment{c: c, from: start, first: i, used: c.used})
		}
		out[i] = c.mem[start+shift : start+shift+size : start+shift+size]
		c.used = start + n
		c.live += size
		a.ownPages(c, start+shift, size, 1)
		segs[len(segs)-1].to = c.used
	}
	var at uint64
	for k, s := range segs {
		last := len(list)
		if k+1 < len(segs) {
			last = segs[k+1].first
		}
		pages := s.c.mem[s.from/page*page : min(alignUp(s.to, page), len(s.c.mem))]
		segs[k].pages = pages
		if a.reuse || writeWindows {
			// Pages a reusing arena hands out again may have been sealed.
			// Any other arena's are as mapped, writable: a segment begins
			// at a page past everything placed in its chunk. Where code is
			// written by a thread's window (writeWindows), the window is
			// opened.
			if err := a.mem.protect(pages, false); err != nil {
				return none, errors.Join(fmt.Errorf("open code: %w", err), undo())
			}
		}
		for i := s.first; i < last; i++ {
			copy(out[i], list[i])
		}
		segs[k].sealed = true
		// The segment's codes lie one after another, and are flushed at
		// once.
		sealed, err := a.mem.seal(pages, s.c.mem[s.from:s.to])
		if err != nil {
			return none, errors.Join(fmt.Errorf("seal code: %w", err), undo())
		}
		at = max(at, sealed)
	}
	if a.reuse {
		for _, s := range segs {
			if s.from > s.used {
				// The rest of the page before, for code placed later.
				s.c.release(s.used, s.from-s.used)
			}
		}
	}
	return flushed[[][]byte]{out, at}, nil
}

// apartStagger is how many cache lines further into its page a batch placed
// apart begins than the batch before it.
//
// A processor's caches of instructions choose a set by an address's place in a
// page of 4 KiB: 64 sets, one for each cache line. Code compiled in the
// background is mostly a batch for each function, and with each at its page's
// beginning, the functions a loop calls have their first lines, which every call
// runs, in the same few sets. 27 is odd, so that 64 batches begin at 64
// different lines, and it is near 64 divided by the golden ratio's square, which
// spreads any few that follow each other over the page: five begin 10 lines or
// more from one another. One line further each time would set each batch beside
// the next, over which it lies in all sets but one.
const apartStagger = 27

// apartPad is the offset past its page boundary that placeApart begins a
// batch at, of n bytes first, with room bytes from that boundary to its
// chunk's end: apartStagger's, and under LayoutSeed a draw's of under 4 KiB
// more, as place varies where a chunk's code begins, so that a benchmark's
// placements move the code compiled in the background as they move the rest:
// drawn once for each batch (batches). It is 0 where the batch would not fit
// else.
func (a *Arena) apartPad(n, room int) int {
	if a.reuse {
		return 0
	}
	lines := uint64(0)
	if !writeWindows { // else a batch follows the code before it
		lines = a.batches * apartStagger
	}
	if a.seed != 0 {
		lines += a.layoutDraw(3, a.batches) % layoutChunkSpan / codeAlign
	}
	pad := int(lines * codeAlign % layoutChunkSpan)
	if pad+n > room {
		return 0
	}
	return pad
}

// chunkOf is the chunk holding code.
func (a *Arena) chunkOf(code []byte) *chunk {
	at := uintptr(unsafe.Pointer(unsafe.SliceData(code)))
	for _, c := range a.chunks {
		base := uintptr(unsafe.Pointer(unsafe.SliceData(c.mem)))
		if at >= base && at < base+uintptr(len(c.mem)) {
			return c
		}
	}
	panic("jit: code is not in its arena")
}

// placeReusing is place for a reusing arena (NewReusingArena): in the
// first space released code left that is large enough, else past the code
// of the first chunk with room for it there that is not a function's own,
// else in a new chunk. a.mem.mu is held.
func (a *Arena) placeReusing(instructions []byte) (flushed[[]byte], error) {
	var none flushed[[]byte]
	n := alignUp(len(instructions), codeAlign)
	var c *chunk
	start := -1
	for _, ch := range a.chunks {
		for i, s := range ch.free {
			if s.n < n {
				continue
			}
			c, start = ch, s.off
			if s.n == n {
				ch.free = append(ch.free[:i], ch.free[i+1:]...)
			} else {
				ch.free[i] = span{s.off + n, s.n - n}
			}
			break
		}
		if c != nil {
			break
		}
	}
	if c == nil {
		for _, ch := range a.chunks {
			if ch.own {
				continue
			}
			if from := a.placeFrom(ch, ch.used); from+n <= len(ch.mem) {
				if from > ch.used {
					// The rest of the page before, for code placed later.
					ch.release(ch.used, from-ch.used)
					ch.used = from
				}
				c = ch
				break
			}
		}
		if c == nil {
			mem, err := a.takeChunks(alignUp(n, chunkBytes))
			if err != nil {
				return none, fmt.Errorf("allocate code: %w", err)
			}
			c = &chunk{mem: mem, own: len(mem) > chunkBytes}
			a.chunks = append(a.chunks, c)
			if !c.own {
				a.open = c
			}
		}
		start = c.used
		c.used += n
	}
	page := os.Getpagesize()
	pages := c.mem[start/page*page : min(alignUp(start+n, page), len(c.mem))]
	code := c.mem[start : start+n : start+n]
	at, err := a.write(pages, code, instructions)
	if err != nil {
		if c.live == 0 {
			err = errors.Join(err, a.unmap(c))
		} else {
			c.release(start, n)
		}
		return none, err
	}
	c.live += n
	return flushed[[]byte]{code, at}, nil
}

// release makes the n bytes from off space to reuse, joined to the space
// next to them.
func (c *chunk) release(off, n int) {
	i := 0
	for i < len(c.free) && c.free[i].off < off {
		i++
	}
	if i > 0 && c.free[i-1].off+c.free[i-1].n == off {
		i--
		c.free[i].n += n
	} else {
		c.free = append(c.free, span{})
		copy(c.free[i+1:], c.free[i:])
		c.free[i] = span{off, n}
	}
	if i+1 < len(c.free) && c.free[i].off+c.free[i].n == c.free[i+1].off {
		c.free[i].n += c.free[i+1].n
		c.free = append(c.free[:i+1], c.free[i+2:]...)
	}
}

// write copies instructions into code, through its pages made writable for
// the copy, then flushes it and seals the pages. It returns the
// synchronization the code waits for (flushed's at).
func (a *Arena) write(pages, code, instructions []byte) (uint64, error) {
	if err := a.mem.protect(pages, false); err != nil {
		return 0, fmt.Errorf("open code: %w", err)
	}
	copy(code, instructions)
	at, err := a.mem.seal(pages, code)
	if err != nil {
		return 0, fmt.Errorf("seal code: %w", err)
	}
	return at, nil
}

// unmap gives c back to the arena's range and drops it.
func (a *Arena) unmap(c *chunk) error {
	// Its pages a release gave back are the process's again before the
	// chunk is made a spare and written (undiscardCode).
	page := os.Getpagesize()
	for p := 0; p < len(c.discarded); p++ {
		if c.discarded[p] {
			q := p + 1
			for q < len(c.discarded) && c.discarded[q] {
				q++
			}
			undiscardCode(c.mem[p*page : q*page])
			clear(c.discarded[p:q])
			p = q
		}
	}
	if err := a.giveChunks(c.mem); err != nil {
		return err
	}
	// Its memory may go back to the system with the range, at the arena's end:
	// nothing keeps the address, a chunk that is none any more neither.
	c.mem = nil
	if i := slices.Index(a.chunks, c); i >= 0 {
		a.chunks = slices.Delete(a.chunks, i, i+1)
	}
	if a.open == c {
		// Code goes on in the last chunk that is not a function's own.
		a.open = nil
		for _, o := range slices.Backward(a.chunks) {
			if !o.own {
				a.open = o
				break
			}
		}
	}
	return nil
}

// release gives code back. Its chunk is unmapped once nothing in it is
// owned; if the OS refuses, the code stays owned, for a retry.
func (a *Arena) release(code []byte) error { return a.releaseAt(codeAt(code)) }

// A codePlace is where code lies: as numbers, for who may outlast its memory.
type codePlace struct {
	at uintptr
	n  int
}

func codeAt(code []byte) codePlace {
	return codePlace{uintptr(unsafe.Pointer(unsafe.SliceData(code))), len(code)}
}

// releaseAt is release of the code at p.
func (a *Arena) releaseAt(p codePlace) error {
	a.mem.mu.Lock()
	defer a.mem.mu.Unlock()
	at, n := p.at, p.n
	for _, c := range a.chunks {
		base := uintptr(unsafe.Pointer(unsafe.SliceData(c.mem)))
		if at < base || at >= base+uintptr(len(c.mem)) {
			continue
		}
		if c.live > n || c.reserved > 0 {
			c.live -= n
			if a.reuse {
				c.release(int(at-base), n)
			} else if releaseTraps {
				a.ownPages(c, int(at-base), n, -1)
				c.traps = append(c.traps, span{int(at - base), n})
			} else {
				a.ownPages(c, int(at-base), n, -1)
				c.freed = c.pages != nil
			}
			return nil
		}
		if err := a.unmap(c); err != nil {
			return err
		}
		c.live = 0
		return nil
	}
	return errors.New("jit: code is not in its arena")
}

// offsetIn is where code lies in c.
func (a *Arena) offsetIn(c *chunk, code []byte) int {
	return int(uintptr(unsafe.Pointer(unsafe.SliceData(code))) - uintptr(unsafe.Pointer(unsafe.SliceData(c.mem))))
}

// ownPages counts the n bytes of code from off in c, page by page, as
// owned (sign 1) or released (sign -1), where c keeps the count (chunk's
// pages). a.mem.mu is held.
func (a *Arena) ownPages(c *chunk, off, n int, sign int32) {
	if a.reuse || c.own || n <= 0 {
		return
	}
	page := os.Getpagesize()
	if c.pages == nil {
		c.pages = make([]int32, len(c.mem)/page)
		c.discarded = make([]bool, len(c.mem)/page)
	}
	for at := off; at < off+n; {
		p := at / page
		end := min((p+1)*page, off+n)
		c.pages[p] += sign * int32(end-at)
		at = end
	}
}

// DiscardFreed gives back to the system the pages of the chunks in use that
// releases since its last call left with no owned code, below everything
// their chunk handed out (used): pages no code is placed in again while
// the chunk is in use, since place and placeApart write only from the page
// used lies in on. Its owner calls it at the look its JIT's flush takes, a
// flush age of the program's running time apart, rather than at each
// release, which would call the system once a release, some 6,500 times a
// run of the Web Tooling Benchmark. So the pages released between two looks
// stay resident until the second, their code released -- while the
// program does not run, until it has run a flush age more -- and a chunk
// given back before it (unmap) is given back whole, its pages never
// discarded one by one. Each run of such pages, however many releases
// emptied it, is given back in one call. A chunk with code
// being made in it (reserved) is left for a later look: a reservation's
// room lies below used until it is placed.
func (a *Arena) DiscardFreed() {
	if a == nil {
		return
	}
	a.mem.mu.Lock()
	defer a.mem.mu.Unlock()
	for _, c := range a.chunks {
		if c.freed && c.reserved == 0 {
			a.discardFreed(c)
			c.freed = false
		}
	}
}

// discardFreed gives back the pages of c that hold no owned code, below
// what c handed out, and not given back already. It leaves them readable
// (discardCode), so that the walk, which reads any address of a chunk in
// use (CodeWord), reads them as it reads released code. A page the system
// does not give back stays as it was, its code released, for no later look
// to try again. a.mem.mu is held.
func (a *Arena) discardFreed(c *chunk) {
	page := os.Getpagesize()
	last := c.used/page - 1
	for p := 0; p <= last; {
		if c.pages[p] != 0 || c.discarded[p] {
			p++
			continue
		}
		q := p + 1
		for q <= last && c.pages[q] == 0 && !c.discarded[q] {
			q++
		}
		if a.mem.discard(c.mem[p*page:q*page]) == nil {
			for i := p; i < q; i++ {
				c.discarded[i] = true
			}
		}
		p = q
	}
}

// Discarded reports the bytes of the arena's chunks in use that a release
// gave back to the system (discardFreed), which a test reads.
func (a *Arena) Discarded() int {
	if a == nil {
		return 0
	}
	a.mem.mu.Lock()
	defer a.mem.mu.Unlock()
	page := os.Getpagesize()
	n := 0
	for _, c := range a.chunks {
		for _, d := range c.discarded {
			if d {
				n += page
			}
		}
	}
	return n
}
