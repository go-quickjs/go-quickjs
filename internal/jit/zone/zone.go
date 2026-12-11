// Package zone is memory for a compiler's working buffers outside the
// collected heap: a Zone hands out slices from mappings of its own, by
// bumping a pointer, until Reset takes them all back at once, as V8's
// compilers allocate in their Zones. A compile that takes its buffers from
// a zone allocates nothing the collector sees -- it starts no cycle and
// pays no assist however large its function -- and its buffers are not
// zeroed or scanned.
//
// What a zone holds is invisible to the collector, so its slices hold no
// Go pointer: Alloc refuses an element type with one. Where the platform
// has no mapping here (other than unix and windows on 64-bit hosts), a
// zone's memory is the Go heap's.
package zone

import (
	"fmt"
	"reflect"
	"slices"
	"sync"
	"sync/atomic"
	"unsafe"
)

// A Zone is a run of mappings that its slices are bumped from, one after
// another. Its zero value is empty and ready. A zone is not safe for
// concurrent use.
type Zone struct {
	// chunks are the zone's mappings, each twice as large as all before
	// it, kept from one Reset to the next so that their pages, once
	// written, are not faulted in again.
	chunks []chunk
	// room is chunks' memory, so that the zone's mappings are noted
	// without an allocation of the Go heap: each at least twice the size
	// of all before it, as many as any zone maps.
	room [48]chunk
	// cur is the chunk being bumped, and used how much of it is handed
	// out.
	cur  int
	used uintptr
	// total is the size of every chunk.
	total uintptr
	// grows counts the slices Grow grew.
	grows uint64
}

// chunk is one mapping.
type chunk struct{ mem []byte }

// minChunk is a zone's smallest mapping, and the size of the process's
// spare chunks (spares).
const minChunk = 1 << 20

// Grow is s with room for at least n more elements: s itself where it has
// it, or else s's elements copied to a slice from z at least twice as
// long, as V8's ZoneVector and assembler buffer grow within their zone --
// a buffer cut from z that outgrows its room stays z's memory, never
// becoming the Go heap's. The old slice is z's until z's next Reset. With
// a nil z, s grows in the Go heap.
func Grow[T any](z *Zone, s []T, n int) []T {
	if cap(s)-len(s) >= n {
		return s
	}
	return grow(z, s, n)
}

// grow is Grow's growing, out of line, which its callers' hot paths --
// an assembler's every instruction -- do not take.
//
//go:noinline
func grow[T any](z *Zone, s []T, n int) []T {
	if z == nil {
		return slices.Grow(s, n)
	}
	t := Alloc[T](z, max(2*cap(s), len(s)+n, 16))[:len(s)]
	copy(t, s)
	z.grows++
	return t
}

// Grows is how many slices Grow grew in z, a count kept from z's making:
// a hint that what a compile reserves at first is too small, not an error.
func (z *Zone) Grows() uint64 {
	if z == nil {
		return 0
	}
	return z.grows
}

// Alloc is a slice of n elements of T from z, with length 0 and capacity
// n, its memory not zeroed: z's until z's next Reset or Release. T holds no
// Go pointer (Alloc panics otherwise).
func Alloc[T any](z *Zone, n int) []T {
	var t T
	size := unsafe.Sizeof(t)
	if size == 0 || n == 0 {
		return make([]T, 0, n)
	}
	// The type of a nil *T, its interface's type word: a key of T's,
	// found in one load where T was checked before.
	var e any = (*T)(nil)
	key := (*[2]*byte)(unsafe.Pointer(&e))[0]
	h := uintptr(unsafe.Pointer(key))
	if slot := &pointerFree[(h>>5^h>>13)&255]; slot.Load() != key {
		checkPointerFree(reflect.TypeFor[T]())
		slot.Store(key)
	}
	align := unsafe.Alignof(t)
	p := z.bump(uintptr(n)*size, align)
	return unsafe.Slice((*T)(p), n)[:0]
}

// bump is size bytes of z at align: past what the current chunk handed
// out, else at the start of the next chunk large enough, else of a chunk
// mapped for it.
func (z *Zone) bump(size, align uintptr) unsafe.Pointer {
	for z.cur < len(z.chunks) {
		c := &z.chunks[z.cur]
		at := (z.used + align - 1) &^ (align - 1)
		if at+size <= uintptr(len(c.mem)) {
			z.used = at + size
			return unsafe.Pointer(&c.mem[at])
		}
		z.cur++
		z.used = 0
	}
	n := max(size+align, 2*z.total, minChunk)
	var mem []byte
	if n == minChunk {
		mem = takeSpare()
	}
	if mem == nil {
		mem = mapMem(int(n))
	}
	if z.chunks == nil {
		z.chunks = z.room[:0]
	}
	z.chunks = append(z.chunks, chunk{mem})
	z.total += uintptr(len(mem))
	z.cur = len(z.chunks) - 1
	z.used = size
	return unsafe.Pointer(&mem[0])
}

// Reset takes back every slice z handed out, which no one uses after:
// their memory is handed out again.
func (z *Zone) Reset() { z.cur, z.used = 0, 0 }

// Release gives z's memory back to the system; z is empty after, and
// ready again.
func (z *Zone) Release() {
	for _, c := range z.chunks {
		if !giveSpare(c.mem) {
			unmapMem(c.mem)
		}
	}
	clear(z.chunks)
	z.chunks, z.cur, z.used, z.total = z.chunks[:0], 0, 0, 0
}

// Trim is Reset, z's memory handed out again from its start, with the
// chunks past the first keep bytes of them given back (Release's): the
// front chunks kept mapped, so that the next compiles of the sizes they
// hold map nothing anew, and a large compile's chunks past them let go
// of. keep 0 gives back every chunk. Every slice handed out before Trim
// is invalid after it, in a kept chunk as in one given back.
func (z *Zone) Trim(keep uintptr) {
	if z.total <= keep {
		z.Reset()
		return
	}
	var kept uintptr
	n := 0
	for n < len(z.chunks) && kept+uintptr(len(z.chunks[n].mem)) <= keep {
		kept += uintptr(len(z.chunks[n].mem))
		n++
	}
	for i := n; i < len(z.chunks); i++ {
		if !giveSpare(z.chunks[i].mem) {
			unmapMem(z.chunks[i].mem)
		}
		z.chunks[i] = chunk{}
	}
	z.chunks = z.chunks[:n]
	z.cur, z.used, z.total = 0, 0, kept
}

// Bytes is the memory z keeps mapped.
func (z *Zone) Bytes() int { return int(z.total) }

// pointerFree are the types Alloc found free of pointers, by their
// pointer type's descriptor (a key of the type's own) and a hash of its
// address: a compile's dozen Allocs of a few types found in one load each.
// It is the process's, shared by every goroutine's zones, and read and
// written by atomic loads and stores alone. A slot is given a key only
// after checkPointerFree has passed its type, so a key found is a checked
// type's; two types whose keys hash to one slot take it in turn, which
// costs only a check made again.
var pointerFree [256]atomic.Pointer[byte]

// checkPointerFree panics where t holds a Go pointer, which the collector
// would not see in a zone.
func checkPointerFree(t reflect.Type) {
	if hasPointers(t) {
		panic(fmt.Sprintf("zone: %v holds a pointer", t))
	}
}

// hasPointers reports whether a value of t holds a Go pointer.
func hasPointers(t reflect.Type) bool {
	switch t.Kind() {
	case reflect.Bool, reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
		reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Uintptr,
		reflect.Float32, reflect.Float64, reflect.Complex64, reflect.Complex128:
		return false
	case reflect.Array:
		return t.Len() > 0 && hasPointers(t.Elem())
	case reflect.Struct:
		for i := range t.NumField() {
			if hasPointers(t.Field(i).Type) {
				return true
			}
		}
		return false
	}
	return true
}

// The process's spare chunks: mappings of minChunk whose pages are in
// memory already, which a zone takes before it maps one anew, so that a
// compile writes no page the first time. They come from a zone that let
// go of its chunk, or from a mapping the pool's goroutine made and wrote
// (Prefill), off the compile's path. At most maxSpares are kept,
// maxSpares * minChunk bytes; a chunk let go of past that is unmapped, and
// a flush that finds none taken since its last unmaps them all
// (DropIdleSpares). Their list is an array of the pool's own, and its
// goroutine one started once and woken for each fill, so that taking a
// spare, and filling the pool again, allocates nothing of the Go heap: a
// goroutine started for each fill had been one in a compile that took a
// spare.
var spares sparesT

// sparesT is the type of spares.
type sparesT struct {
	mu      sync.Mutex
	free    [][]byte
	room    [maxSpares][]byte
	filling bool
	// taken counts the spares taken, and looked is what it was at the
	// last DropIdleSpares.
	taken, looked uint64
}

// add puts mem on spares' list, of its array, which has room for it.
func (s *sparesT) add(mem []byte) {
	if s.free == nil {
		s.free = s.room[:0]
	}
	s.free = append(s.free, mem)
}

// maxSpares is how many spare chunks the process keeps.
const maxSpares = 2

// takeSpare is a spare chunk, or nil; the pool is filled again behind it.
func takeSpare() []byte {
	spares.mu.Lock()
	var mem []byte
	if k := len(spares.free); k > 0 {
		mem = spares.free[k-1]
		spares.free[k-1] = nil
		spares.free = spares.free[:k-1]
		spares.taken++
	}
	spares.mu.Unlock()
	Prefill()
	return mem
}

// giveSpare keeps mem, a chunk a zone lets go of, as a spare where it is
// minChunk's and the pool has room.
func giveSpare(mem []byte) bool {
	if len(mem) != minChunk || !mapped {
		return false
	}
	spares.mu.Lock()
	defer spares.mu.Unlock()
	if len(spares.free) >= maxSpares {
		return false
	}
	spares.add(mem)
	return true
}

// Prefill has the pool's goroutine make spare chunks, mapped and each of
// their pages written, until the pool is full: a compiler's user calls it
// before its first compile, so that the compile finds its memory in
// memory already.
func Prefill() {
	if !mapped {
		return
	}
	spares.mu.Lock()
	if spares.filling || len(spares.free) >= maxSpares {
		spares.mu.Unlock()
		return
	}
	spares.filling = true
	spares.mu.Unlock()
	fillStart.Do(func() { go fill() })
	select {
	case fillWake <- struct{}{}:
	default:
	}
}

// fillStart starts the pool's goroutine (fill), which fillWake wakes for
// each fill: at most one is asked for at a time (spares' filling).
var (
	fillStart sync.Once
	fillWake  = make(chan struct{}, 1)
)

// fill is the pool's goroutine: at each wake, spare chunks mapped and
// each of their pages written until the pool is full.
func fill() {
	for range fillWake {
		for {
			mem := mapMem(minChunk)
			for i := 0; i < len(mem); i += 4096 {
				mem[i] = 0
			}
			spares.mu.Lock()
			if len(spares.free) >= maxSpares {
				spares.filling = false
				spares.mu.Unlock()
				unmapMem(mem)
				break
			}
			spares.add(mem)
			full := len(spares.free) >= maxSpares
			if full {
				spares.filling = false
			}
			spares.mu.Unlock()
			if full {
				break
			}
		}
	}
}

// DropIdleSpares unmaps the spare chunks where none was taken since the
// last call: the JIT's flush calls it, so that a process that compiled
// once and went quiet keeps none of them.
func DropIdleSpares() {
	spares.mu.Lock()
	var drop [maxSpares][]byte
	if spares.taken == spares.looked {
		copy(drop[:], spares.free)
		clear(spares.room[:])
		spares.free = spares.room[:0]
	}
	spares.looked = spares.taken
	spares.mu.Unlock()
	for _, mem := range drop {
		if mem != nil {
			unmapMem(mem)
		}
	}
}

// Spares is how many spare chunks the process keeps now.
func Spares() int {
	spares.mu.Lock()
	defer spares.mu.Unlock()
	return len(spares.free)
}

// Mapped reports whether a zone's memory is mappings of the system's,
// outside the Go heap; false where the platform has none here, and a
// zone's memory is the Go heap's.
func Mapped() bool { return mapped }
