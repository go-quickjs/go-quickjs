//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || (darwin && arm64) || (linux && arm64))

package jit

import (
	"encoding/binary"
	"runtime"
	"testing"
	"time"
)

// waitChunkFill waits for the pool's goroutine to end.
func waitChunkFill(t *testing.T) {
	t.Helper()
	for deadline := time.Now().Add(10 * time.Second); ; {
		chunkPool.mu.Lock()
		filling := chunkPool.filling
		chunkPool.mu.Unlock()
		if !filling {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("the pool's goroutine still runs after 10s")
		}
		time.Sleep(time.Millisecond)
	}
}

// settleChunks runs the cleanups of the code earlier tests abandoned,
// which release their chunks whenever a collection finds them, until a
// collection releases none: a count taken after it moves only with what
// the caller places and releases. Each round collects and waits for a
// cleanup registered before the collection to run.
func settleChunks(t *testing.T) {
	t.Helper()
	last := int64(-1)
	for range 20 {
		waitChunkFill(t)
		ran := make(chan struct{})
		runtime.AddCleanup(new([16]byte), func(ch chan struct{}) { close(ch) }, ran)
		runtime.GC()
		select {
		case <-ran:
		case <-time.After(10 * time.Second):
			t.Fatal("a cleanup has not run 10s after a collection")
		}
		waitChunkFill(t)
		now := chunksMapped.Load()
		if now == last {
			return
		}
		last = now
	}
	t.Fatal("the mapped chunks still change after 20 collections")
}

// The process keeps at most spareChunks spare chunks, spareChunks times
// chunkBytes bytes, of every chunk its arenas let go of, and maps none it
// does not keep: placing twice as many chunks' code and releasing it all
// leaves the process's mappings at the pool's cap; a flush that finds none
// taken since its last gives them all back.
func TestChunkPoolCap(t *testing.T) {
	// Serial: empties and counts the process's pool of spare chunks
	// (SpareChunks, chunksMapped).
	if !Supported() {
		t.Skip("no native code")
	}
	// The count is the process's: an earlier test's abandoned code
	// released while this one runs moved it under the count taken here.
	// Code abandoned here stands for theirs.
	if _, err := PlaceRaw(NewArena(), make([]byte, chunkBytes/2+64)); err != nil {
		t.Fatal(err)
	}
	settleChunks(t)
	DropIdleSpares()
	DropIdleSpares()
	base := chunksMapped.Load()
	if SpareChunks() != 0 {
		t.Fatalf("%d spares after two idle flushes", SpareChunks())
	}
	a := NewArena()
	var codes []*RawCode
	for range 2 * spareChunks {
		// Over half a chunk each: a chunk of its own.
		r, err := PlaceRaw(a, make([]byte, chunkBytes/2+64))
		if err != nil {
			t.Fatal(err)
		}
		codes = append(codes, r)
	}
	waitChunkFill(t)
	if n := a.Chunks(); n != 2*spareChunks {
		t.Fatalf("%d chunks for %d codes", n, 2*spareChunks)
	}
	for _, r := range codes {
		if err := r.Close(); err != nil {
			t.Fatal(err)
		}
	}
	waitChunkFill(t)
	if n := SpareChunks(); n > spareChunks {
		t.Fatalf("%d spares, past %d", n, spareChunks)
	}
	if got := chunksMapped.Load() - base; got > spareChunks*chunkBytes {
		t.Fatalf("%d bytes mapped with the arena empty, past the pool's %d", got, spareChunks*chunkBytes)
	}
	if prefaults && SpareChunks() == 0 {
		t.Fatal("no chunk kept")
	}
	// The first flush sees the takes since its last; the second none.
	DropIdleSpares()
	DropIdleSpares()
	if n := SpareChunks(); n != 0 {
		t.Fatalf("%d spares after an idle flush", n)
	}
	if got := chunksMapped.Load() - base; got != 0 {
		t.Fatalf("%d bytes still mapped after an idle flush", got)
	}
}

// A spare chunk holds no code it held before, nor zero bytes: the code
// placed in it is followed by traps to the chunk's end.
func TestChunkPoolTraps(t *testing.T) {
	// Serial: takes a released chunk back from the process's pool of spare
	// chunks.
	if !Supported() || !prefaults {
		t.Skip("no spare chunks")
	}
	a := NewArena()
	// A chunk's worth of code that is not a trap, released into the pool.
	old, err := PlaceRaw(a, make([]byte, chunkBytes-256))
	if err != nil {
		t.Fatal(err)
	}
	if err := old.Close(); err != nil {
		t.Fatal(err)
	}
	waitChunkFill(t)
	b := NewArena()
	r, err := PlaceRaw(b, []byte{0x90, 0x90, 0x90, 0x90})
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	mem := b.chunks[0].mem
	start := int(r.Base()-uintptr(unsafePointerOf(mem))) + r.Size()
	for i := (start + 3) &^ 3; i+4 <= len(mem); i += 4 {
		w := binary.LittleEndian.Uint32(mem[i:])
		if runtime.GOARCH == "arm64" && w != 0xD4200000 || runtime.GOARCH == "amd64" && w != 0xCCCCCCCC {
			t.Fatalf("byte %d of the chunk past its code: %#08x, not traps", i, w)
		}
	}
}
