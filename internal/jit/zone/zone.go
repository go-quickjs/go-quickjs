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
	// cur is the chunk being bumped, and used how much of it is handed
	// out.
	cur  int
	used uintptr
	// total is the size of every chunk.
	total uintptr
}

// chunk is one mapping.
type chunk struct{ mem []byte }

// minChunk is a zone's smallest mapping, and the size of the process's
// spare chunks (spares).
const minChunk = 1 << 20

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
	if slot := &pointerFree[uintptr(unsafe.Pointer(key))>>5&63]; slot.Load() != key {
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

// Bytes is the memory z keeps mapped.
func (z *Zone) Bytes() int { return int(z.total) }

// pointerFree are the types Alloc found free of pointers, by their
// pointer type's descriptor (a key of the type's own) and a hash of its
// address: a compile's dozen Allocs of a few types found in one load each.
var pointerFree [64]atomic.Pointer[byte]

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
// go of its chunk, or from a mapping a goroutine of the pool's own made
// and wrote (Prefill), off the compile's path. At most maxSpares are
// kept, maxSpares * minChunk bytes; a chunk let go of past that is
// unmapped, and a flush that finds none taken since its last unmaps them
// all (DropIdleSpares).
var spares struct {
	mu      sync.Mutex
	free    [][]byte
	filling bool
	// taken counts the spares taken, and looked is what it was at the
	// last DropIdleSpares.
	taken, looked uint64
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
	spares.free = append(spares.free, mem)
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
	go func() {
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
				return
			}
			spares.free = append(spares.free, mem)
			full := len(spares.free) >= maxSpares
			if full {
				spares.filling = false
			}
			spares.mu.Unlock()
			if full {
				return
			}
		}
	}()
}

// DropIdleSpares unmaps the spare chunks where none was taken since the
// last call: the JIT's flush calls it, so that a process that compiled
// once and went quiet keeps none of them.
func DropIdleSpares() {
	spares.mu.Lock()
	var drop [][]byte
	if spares.taken == spares.looked {
		drop = spares.free
		spares.free = nil
	}
	spares.looked = spares.taken
	spares.mu.Unlock()
	for _, mem := range drop {
		unmapMem(mem)
	}
}

// Spares is how many spare chunks the process keeps now.
func Spares() int {
	spares.mu.Lock()
	defer spares.mu.Unlock()
	return len(spares.free)
}
