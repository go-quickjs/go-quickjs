package jit

import (
	"encoding/binary"
	"runtime"
	"sync"
	"sync/atomic"
)

// The process's spare chunks: mappings of chunkBytes whose pages are
// already in memory, which an arena takes before it maps one anew, so
// that placing code writes no page the first time. They come from a
// chunk an arena let go of, made writable again, or from a mapping a
// goroutine of the pool's own made and wrote off the compile's path. A
// spare is filled with traps (trapFill), so that no code it held, nor
// the zero bytes of a fresh page, is anything but a trap where the code
// placed in it leaves gaps. At most spareChunks are kept, spareChunks *
// chunkBytes bytes; a chunk let go of past that, or a function's own, is
// unmapped. A flush of the JIT's that finds none taken since its last
// unmaps them all (DropIdleSpares).
var chunkPool chunkSpares

// chunkSpares is a pool of spare chunks: the process's (chunkPool), or
// an arena's own, which a test gives the arena it looks at (Arena's
// spares), so that no other code takes a chunk the arena let go of
// while the test looks at where it went. Only the process's pool is
// filled ahead (fillChunks).
type chunkSpares struct {
	mu      sync.Mutex
	free    [][]byte
	filling bool
	// taken counts the spares taken, and looked is what it was at the
	// last DropIdleSpares.
	taken, looked uint64
}

// spareChunks is how many spare chunks the process keeps: 512 KB of them.
const spareChunks = 2

// mapChunk is a mapping of size bytes for an arena, readable and writable
// (protectCode's sealed pages made so by placing): a spare chunk of p's
// where size is a chunk's and p has one, else a new mapping. It asks p to
// be filled again.
func mapChunk(p *chunkSpares, size int) ([]byte, error) {
	if size == chunkBytes {
		p.mu.Lock()
		if k := len(p.free); k > 0 {
			mem := p.free[k-1]
			p.free[k-1] = nil
			p.free = p.free[:k-1]
			p.taken++
			p.mu.Unlock()
			p.refill()
			return mem, nil
		}
		p.mu.Unlock()
		defer p.refill()
	}
	return mapCounted(size)
}

// refill has the pool's goroutine fill p where p is the process's pool
// (fillChunks); an arena's own is filled only by what the arena gives
// back.
func (p *chunkSpares) refill() {
	if p == &chunkPool {
		fillChunks()
	}
}

// chunksMapped is the bytes of the arenas' mappings and the spares,
// which a test reads.
var chunksMapped atomic.Int64

// mapCounted and unmapCounted are mapCode and unmapCode, counted.
func mapCounted(size int) ([]byte, error) {
	mem, err := mapCode(size)
	if err == nil {
		chunksMapped.Add(int64(len(mem)))
	}
	return mem, err
}

func unmapCounted(mem []byte) error {
	err := unmapCode(mem)
	if err == nil {
		chunksMapped.Add(-int64(len(mem)))
	}
	return err
}

// unmapChunk gives mem back: to p where it is a chunk's and p has room,
// writable again and filled with traps, else to the system.
func unmapChunk(p *chunkSpares, mem []byte) error {
	if len(mem) == chunkBytes && prefaults {
		p.mu.Lock()
		if len(p.free) < spareChunks {
			if err := readySpare(mem); err == nil {
				p.free = append(p.free, mem)
				p.mu.Unlock()
				return nil
			}
		}
		p.mu.Unlock()
	}
	return unmapCounted(mem)
}

// Prefill has the pool's goroutine make its spare chunks ahead of the
// first placing: a runtime with the JIT asks at its making.
func Prefill() { fillChunks() }

// DropIdleSpares unmaps the spare chunks where none was taken since the
// last call: the JIT's flush calls it, so that a process that placed code
// once and went quiet keeps none of them.
func DropIdleSpares() {
	p := &chunkPool
	p.mu.Lock()
	var drop [][]byte
	if p.taken == p.looked {
		drop = p.free
		p.free = nil
	}
	p.looked = p.taken
	p.mu.Unlock()
	for _, mem := range drop {
		unmapCounted(mem)
	}
}

// MappedBytes is the bytes of the process's arenas' mappings and spare
// chunks, which a test reads.
func MappedBytes() int64 { return chunksMapped.Load() }

// ChunkBytes is an arena's chunk, which a test reads.
const ChunkBytes = chunkBytes

// MaxSpareBytes is the most the process's spare chunks hold.
const MaxSpareBytes = spareChunks * chunkBytes

// SpareChunks is how many spare chunks the process keeps now.
func SpareChunks() int {
	p := &chunkPool
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.free)
}

// fillChunks starts the pool's goroutine where the pool has room and none
// runs: it maps chunks and writes their pages until the pool is full.
func fillChunks() {
	if !prefaults {
		return
	}
	p := &chunkPool
	p.mu.Lock()
	if p.filling || len(p.free) >= spareChunks {
		p.mu.Unlock()
		return
	}
	p.filling = true
	p.mu.Unlock()
	go func() {
		for {
			mem, err := mapCounted(chunkBytes)
			if err == nil {
				err = readySpare(mem)
			}
			p.mu.Lock()
			if err != nil || len(p.free) >= spareChunks {
				p.filling = false
				p.mu.Unlock()
				if mem != nil {
					unmapCounted(mem)
				}
				return
			}
			p.free = append(p.free, mem)
			full := len(p.free) >= spareChunks
			if full {
				p.filling = false
			}
			p.mu.Unlock()
			if full {
				return
			}
		}
	}()
}

// readySpare makes mem a spare: writable as a mapping an arena places in
// is, filled with traps. Where code is written in a thread's window
// (darwin), the window is opened for the filling and closed again.
func readySpare(mem []byte) error {
	if err := protectCode(mem, false); err != nil {
		return err
	}
	trapFill(mem)
	if writeWindows {
		return protectCode(mem, true)
	}
	return nil
}

// trapFill fills mem, writable, with the architecture's trap: INT3 on
// amd64, BRK #0 on arm64, in whole words there (a tail short of one is
// left as it is). One trap is written, and the first 4 KB, or all of mem
// where it is shorter, filled by copying what is filled onto what follows
// it, twice as much each time; the rest is filled by copies of that page,
// a whole number of traps each, which the copies read from the cache.
func trapFill(mem []byte) {
	n := len(mem)
	var filled int
	if runtime.GOARCH == "arm64" {
		n &^= 3
		if n == 0 {
			return
		}
		binary.LittleEndian.PutUint32(mem[:4], 0xD4200000)
		filled = 4
	} else {
		if n == 0 {
			return
		}
		mem[0] = 0xCC
		filled = 1
	}
	for filled < n && filled < 4096 {
		filled += copy(mem[filled:n], mem[:filled])
	}
	for i := filled; i < n; i += filled {
		copy(mem[i:n], mem[:filled])
	}
}
