package heap

import (
	"errors"
	"runtime"
	"testing"
	"time"
)

// TestHeapBuildsEverywhere verifies that internal/heap compiles and allocates
// readable/writable block-aligned storage on every CI target without requiring
// the quickjs_jit build tag.
func TestHeapBuildsEverywhere(t *testing.T) {
	t.Parallel()
	c, err := newCage(nil)
	if err != nil {
		t.Fatalf("newCage: %v", err)
	}
	defer c.close()

	ch, err := c.acquireChunk()
	if err != nil {
		t.Fatalf("acquireChunk: %v", err)
	}
	if ch.base&BlockMask != 0 {
		t.Fatalf("chunk base %#x not aligned to BlockSize (%#x)", ch.base, BlockSize)
	}
	ref := c.refOf(ch.base)
	p := (*uint64)(c.ptrAt(ref))
	*p = 0x1122334455667788
	if got := *(*uint64)(c.ptrAt(ref)); got != 0x1122334455667788 {
		t.Fatalf("read back %#x, want 0x1122334455667788", got)
	}
	runtime.KeepAlive(c.owner)
}

// TestHeapDefaultReservation verifies the 64-bit cage reservation policy:
// an unlimited runtime reserves 32 GiB, a 600th concurrent runtime reserves
// 16 TiB / 600 (< 32 GiB), and one whose first reservation is refused takes
// half of the first size the system gives, so that the program has the rest.
func TestHeapDefaultReservation(t *testing.T) {
	t.Parallel()
	if is64Bit == 0 || osAddressSpace() < 2*MaxCageBytes {
		t.Skip("wants the address space of a 64-bit system")
	}

	// 1. Unlimited runtime reserves 32 GiB.
	var gotSizes []uint64
	hooks := &ReserveHooks{
		LiveRuntimeCount: func() int64 { return 1 },
		Reserve: func(size uint64) ([]byte, error) {
			gotSizes = append(gotSizes, size)
			return osReserve(size)
		},
	}
	c1, err := newCage(hooks)
	if err != nil {
		t.Fatalf("unlimited newCage: %v", err)
	}
	wantMax := MaxCageBytes
	if raceMaxCageBytes > 0 && raceMaxCageBytes < wantMax {
		wantMax = raceMaxCageBytes
	}
	if c1.size() != wantMax {
		t.Fatalf("unlimited reservedSize = %d, want %d", c1.size(), wantMax)
	}
	c1.close()

	// 2. 600th live runtime reserves 16 TiB / 600 (< 32 GiB), capped by wantMax.
	hooks600 := &ReserveHooks{
		LiveRuntimeCount: func() int64 { return 600 },
	}
	c600, err := newCage(hooks600)
	if err != nil {
		t.Fatalf("600th newCage: %v", err)
	}
	want600 := alignDown64(Shared47BitPool/600, ChunkSize)
	if want600 > wantMax {
		want600 = wantMax
	}
	if c600.size() != want600 || c600.size() > wantMax {
		t.Fatalf("600th reservedSize = %d, want %d (<= %d)", c600.size(), want600, wantMax)
	}
	c600.close()

	// 3. Refused the first size and given the half, it takes the quarter.
	var attempts []uint64
	hooksHalf := &ReserveHooks{
		LiveRuntimeCount: func() int64 { return 1 },
		Reserve: func(size uint64) ([]byte, error) {
			attempts = append(attempts, size)
			if size == attempts[0] { // which it may ask for again, as what other heaps gave back has gone
				return nil, errors.New("simulated ENOMEM")
			}
			return osReserve(size)
		},
	}
	cHalf, err := newCage(hooksHalf)
	if err != nil {
		t.Fatalf("halved newCage: %v", err)
	}
	if cHalf.size() != wantMax/4 {
		t.Fatalf("reservedSize after a refusal = %d, want %d (attempts=%v)", cHalf.size(), wantMax/4, attempts)
	}
	cHalf.close()

	// 4. A limit on the address space leaves the program half of it.
	hooksSmall := &ReserveHooks{AddressSpace: func() uint64 { return 1 << 30 }}
	cSmall, err := newCage(hooksSmall)
	if err != nil {
		t.Fatalf("newCage in 1 GiB: %v", err)
	}
	if n := cSmall.reservedSize; n > 512<<20 || cSmall.size() < min(wantMax, 408<<20) {
		t.Fatalf("a cage for %d bytes takes %d in 1 GiB", cSmall.size(), n)
	}
	cSmall.close()
}

// TestSmallCageLowRoom: a small cage has all the room it was asked for, and
// objects lie in none of the first quarter as much, whose places and
// references are the small numbers that the goroutine's stack is full of; and
// so does the next heap that takes a kept one.
func TestSmallCageLowRoom(t *testing.T) {
	t.Parallel()
	if is64Bit == 0 {
		t.Skip("a 32-bit system's references are addresses")
	}
	for _, size := range []uint64{4 << 20, 66 << 20, 128 << 20, 1 << 30, 4 << 30, largeCage - ChunkSize} {
		c, err := newCage(&ReserveHooks{MaxCageBytes: size})
		if err != nil {
			t.Fatal(err)
		}
		low := min(size/4, 512<<20)
		if c.size() != size || c.first < low || !c.noObjects(uintptr(low)-1) || c.losFloor-c.chunkNext < min(size, objectsEnd(size))-HeapStartOffset {
			t.Errorf("a cage of %d bytes has %d, objects from %d on, want %d at the least, and room for %d", size, c.size(), c.first, low, c.losFloor-c.chunkNext)
		}
		if c.reservedSize-c.first < size-HeapStartOffset {
			t.Errorf("a cage of %d bytes has %d for objects", size, c.reservedSize-c.first)
		}
		first := c.first
		c.start()
		if c.first != first {
			t.Errorf("a cage of %d bytes that is started again has objects from %d on, not %d", size, c.first, first)
		}
		c.close()
	}
}

// TestRefusalIsOfTheLastAsked: what the system said as it refused the heap memory is not
// said of what a full heap refuses after it, for which the system is not asked.
func TestRefusalIsOfTheLastAsked(t *testing.T) {
	t.Parallel()
	refused := errors.New("refused")
	h, err := New(Config{Hooks: &ReserveHooks{MaxCageBytes: 8 << 20, RoomForGo: func(size uint64) error {
		if size >= goArena {
			return refused
		}
		return nil
	}}})
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()
	if made := MakeForGo[byte](h, 10, goArena-1, true); len(made) != 10 || cap(made) < goArena-1 || h.Refusal() != nil {
		t.Errorf("a piece that comes out of the room left for Go: made %d of %d, refused %v", len(made), cap(made), h.Refusal())
	}
	if made := MakeForGo[uint64](h, 0, goArena/8, true); made != nil || h.Refusal() != refused {
		t.Errorf("a piece that is refused: %d bytes are allocated, the refusal is %v, want %v", 8*cap(made), h.Refusal(), refused)
	}
	if h.cage.hasRoom(16<<20) || h.Refusal() != nil {
		t.Errorf("16 MB of 8 are refused for %v, want nothing of the system's", h.Refusal())
	}
}

// TestHeapCageExhaustion verifies that exhausting a small capped cage or
// encountering a refused chunk/commit returns ErrMemoryLimit cleanly, leaves
// previously allocated live objects intact, and releases all OS mappings on Close.
func TestHeapCageExhaustion(t *testing.T) {
	t.Parallel()

	t.Run("FullCage", func(t *testing.T) {
		t.Parallel()
		var released int
		hooks := &ReserveHooks{
			MaxCageBytes: 4 << 20, // 4 MiB cage (2 chunks max)
			OnRelease: func(base uintptr, size uint64) {
				released++
			},
		}
		h, err := New(Config{
			MinorTrigger: 16 << 20,
			Hooks:        hooks,
		})
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		var roots []Ref
		h.TraceRoots = func(v *Visitor) {
			for _, r := range roots {
				v.VisitRef(r)
			}
		}

		// Keep allocating 4 KiB objects until the 4 MiB cage is exhausted.
		var gotErr error
		for i := 0; i < 2048; i++ {
			r, err := h.AllocRawArray(4000)
			if err != nil {
				gotErr = err
				break
			}
			b := h.RawArrayBytes(r)
			b[0] = byte(i)
			b[3999] = byte(i >> 8)
			roots = append(roots, r)
		}
		if !errors.Is(gotErr, ErrMemoryLimit) {
			t.Fatalf("exhaustion err = %v, want ErrMemoryLimit (roots=%d)", gotErr, len(roots))
		}
		if len(roots) == 0 {
			t.Fatal("allocated zero objects before exhaustion")
		}
		// Verify every live object allocated before exhaustion is still intact.
		for i, r := range roots {
			b := h.RawArrayBytes(r)
			if b[0] != byte(i) || b[3999] != byte(i>>8) {
				t.Fatalf("root %d corrupted after exhaustion: got [%x, %x], want [%x, %x]",
					i, b[0], b[3999], byte(i), byte(i>>8))
			}
		}
		h.Close()
		if released == 0 {
			t.Fatal("Close did not release any OS mapping")
		}
	})

	t.Run("RefusedChunk", func(t *testing.T) {
		t.Parallel()
		var chunkCalls int
		hooks := &ReserveHooks{
			MaxCageBytes: 8 << 20,
			Commit: func(mem []byte) error {
				chunkCalls++
				if chunkCalls >= 2 {
					return errors.New("simulated commit failure")
				}
				return nil
			},
			MapChunk: func(size uint64) ([]byte, error) {
				chunkCalls++
				// Allow 1-page 32-bit anchor + first chunk, refuse second chunk.
				if chunkCalls >= 3 {
					return nil, errors.New("simulated mapChunk failure")
				}
				return osMapChunk(size)
			},
		}
		h, err := New(Config{
			MinorTrigger: 16 << 20,
			Hooks:        hooks,
		})
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		defer h.Close()

		var roots []Ref
		h.TraceRoots = func(v *Visitor) {
			for _, r := range roots {
				v.VisitRef(r)
			}
		}

		// Allocate past one chunk so the second chunk is refused.
		var gotErr error
		for i := 0; i < 1024; i++ {
			r, err := h.AllocRawArray(4000)
			if err != nil {
				gotErr = err
				break
			}
			h.RawArrayBytes(r)[0] = byte(i ^ 0x5A)
			roots = append(roots, r)
		}
		if !errors.Is(gotErr, ErrMemoryLimit) {
			t.Fatalf("refused chunk err = %v, want ErrMemoryLimit", gotErr)
		}
		for i, r := range roots {
			if got := h.RawArrayBytes(r)[0]; got != byte(i^0x5A) {
				t.Fatalf("root %d corrupted after refused chunk: got %#x, want %#x", i, got, byte(i^0x5A))
			}
		}
	})
}

// TestHeap32BitSingleBase verifies that on 32-bit targets (386) under
// checkptr=2, single-base unsafe.Add reaches 300 chunks mapped both above and
// below the first anchor mapping with Go GC cycles interleaved.
func TestHeap32BitSingleBase(t *testing.T) {
	// Serial: forces Go collections via runtime.GC between chunk accesses.
	if is64Bit == 1 {
		t.Skip("32-bit single-base test (run with GOARCH=386)")
	}
	c, err := newCage(nil)
	if err != nil {
		t.Fatalf("newCage: %v", err)
	}
	defer c.close()

	const numChunks = 300
	refs := make([]Ref, 0, numChunks)
	for i := 0; i < numChunks; i++ {
		ch, err := c.acquireChunk()
		if err != nil {
			if i >= 64 {
				// Respect smaller 32-bit VA ceilings if constrained by kernel/rlimit.
				break
			}
			t.Fatalf("acquireChunk %d: %v", i, err)
		}
		ref := c.refOf(ch.base)
		*(*uint64)(c.ptrAt(ref)) = uint64(0xA5000000) | uint64(i)
		refs = append(refs, ref)
		if i%25 == 24 {
			runtime.GC()
		}
	}
	for i, ref := range refs {
		want := uint64(0xA5000000) | uint64(i)
		if got := *(*uint64)(c.ptrAt(ref)); got != want {
			t.Fatalf("chunk %d (ref %#x): got %#x, want %#x", i, ref, got, want)
		}
	}
	runtime.KeepAlive(c.owner)
}

// TestHeap32BitMappingDir verifies the overflow-safe uint64 bounds checks of
// mappingDir: accepts first/last valid offsets and exact-end empty
// ranges, and rejects null, addresses
// below base, gaps, released chunks, one-byte overruns, and wraparound sums
// (off=16, extent=0xfffffff8).
func TestHeap32BitMappingDir(t *testing.T) {
	t.Parallel()

	var dir mappingDir
	b1 := make([]byte, 4096)
	b2 := make([]byte, 8192)
	dir.insert(b1)
	dir.insert(b2)

	base1 := sliceBase(b1)
	base2 := sliceBase(b2)

	// Null Ref rejected.
	if dir.has(0, 8) {
		t.Fatal("null addr accepted")
	}
	// Address below base rejected before subtraction.
	minBase := base1
	if base2 < minBase {
		minBase = base2
	}
	if minBase > 16 {
		if dir.has(minBase-16, 8) {
			t.Fatal("addr below lowest base accepted")
		}
	}
	// First and last valid offsets accepted.
	if !dir.has(base1, 1) {
		t.Fatal("first byte rejected")
	}
	if !dir.has(base1+4095, 1) {
		t.Fatal("last byte rejected")
	}
	if !dir.has(base2+8191, 1) {
		t.Fatal("second slice last byte rejected")
	}
	// Exact-end empty range accepted without panicking; past-end empty range rejected.
	if !dir.has(base1+4096, 0) {
		t.Fatal("exact-end empty range rejected")
	}
	// Past the higher of the two, for Go may put one right after the other.
	if dir.has(max(base1+4096, base2+8192)+1, 0) {
		t.Fatal("past-end empty range accepted")
	}
	// One-byte overrun rejected.
	if dir.has(base1+4095, 2) {
		t.Fatal("one-byte overrun accepted")
	}
	// 32-bit wraparound sum (off=16, extent=0xfffffff8) rejected.
	if dir.has(base1+16, 0xfffffff8) {
		t.Fatal("32-bit wraparound extent accepted")
	}
	// 64-bit wraparound sum rejected.
	if dir.has(base1+16, ^uint64(0)-7) {
		t.Fatal("64-bit wraparound extent accepted")
	}
	// Removed chunk rejected.
	dir.remove(base1)
	if dir.has(base1, 1) {
		t.Fatal("released chunk accepted")
	}
	runtime.KeepAlive(b1)
	runtime.KeepAlive(b2)
}

// TestCycleSoughtAgain: after a cycle of Go's that was run for a refused mapping the next
// refusal has another once a heap has been made since that began, or nine times as long as it
// ran has gone by.
func TestCycleSoughtAgain(t *testing.T) {
	t.Parallel()
	var f refusedCycle
	due := func(when string, made uint64, now time.Duration, want bool) {
		t.Helper()
		if got := f.due(made, now); got != want {
			t.Errorf("%s: due %v, want %v", when, got, want)
		}
	}
	due("none has run", 1, time.Hour, true)
	f.is(5, 100, 110)
	due("as it ended", 5, 110, false)
	due("just before", 5, 199, false)
	due("nine times as long after", 5, 200, true)
	due("a heap was made as it ran", 6, 110, true)
}
