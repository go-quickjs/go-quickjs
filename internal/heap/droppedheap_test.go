package heap

import (
	"runtime"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-quickjs/go-quickjs/internal/gopace"
)

// TestDroppedHeapIsReleasedByALook: the mappings of a heap dropped without a Close go back
// to the system as another one's runtime looks at Go's figures after a cycle, though the
// cleanup has yet to come, and it counts as alive no more.
func TestDroppedHeapIsReleasedByALook(t *testing.T) {
	// Serial: forces collections (runtime.GC).
	var reserved, released atomic.Int64
	hooks := &ReserveHooks{OnRelease: func(uintptr, uint64) { released.Add(1) }}
	var set *mappingSet
	func() {
		h, err := New(Config{Hooks: hooks})
		if err != nil {
			t.Fatal(err)
		}
		for range 4 {
			if _, err := h.AllocRawArray(4 << 20); err != nil {
				t.Fatal(err)
			}
		}
		// The cleanup does not come at all.
		h.cage.owner.cleanup.Stop()
		set = h.cage.owner.set
		set.mu.Lock()
		reserved.Store(int64(len(set.entries)))
		set.mu.Unlock()
		runtime.KeepAlive(h)
	}()
	if n := reserved.Load(); n < 1 {
		t.Fatalf("the heap has %d mappings", n)
	}
	for end := time.Now().Add(5 * time.Second); released.Load() < reserved.Load(); time.Sleep(time.Millisecond) {
		if time.Now().After(end) {
			t.Fatalf("%d of %d mappings released", released.Load(), reserved.Load())
		}
		runtime.GC()
		gopace.Dropped(0) // looks
	}
	set.mu.Lock()
	defer set.mu.Unlock()
	if set.counted || !set.released {
		t.Error("the heap still counts as alive")
	}
	if n := released.Load(); n != reserved.Load() {
		t.Errorf("%d mappings released of %d", n, reserved.Load())
	}
}

// TestReleasedInParts: a mapping of which more goes back to the system than in one part
// takes as many calls as it has parts, the last of which releases it, once. Who comes for
// all of it meanwhile waits for the part, and releases the rest at once: whoever takes the
// parts, a script's goroutine, has nothing left to do. And who comes for all after some of
// the parts, as a cleanup where nobody looks any more, releases what is left.
func TestReleasedInParts(t *testing.T) {
	t.Parallel()
	const part = 1 << 20
	for _, all := range []string{"never", "meanwhile", "after two parts"} {
		var set *mappingSet
		given, released := 0, 0
		done := make(chan struct{})
		hooks := &ReserveHooks{
			Decommit: func(mem []byte) error {
				if given += len(mem); all == "meanwhile" {
					go func() { set.releaseAll(); close(done) }()
					for i := 0; i < 100; i++ {
						runtime.Gosched()
					}
				}
				if released != 0 {
					t.Error("released while a part of it is given back")
				}
				return nil
			},
			Release: func(_ uintptr, size uint64) error {
				if released++; size != 3*part+1 {
					t.Errorf("%d bytes released", size)
				}
				return nil
			},
		}
		set = &mappingSet{hooks: hooks}
		mem := make([]byte, 3*part+1)
		set.add(mappingEntry{base: sliceBase(mem), size: 3*part + 1})
		want := 3
		set.release(part)
		switch all {
		case "meanwhile":
			want = 1
			<-done
		case "after two parts":
			want = 2
			set.release(part)
			if set.releaseAll(); released != 1 {
				t.Errorf("%d mappings released by who came for all", released)
			}
		}
		for set.release(part) {
		}
		if given != want*part || released != 1 {
			t.Errorf("all waited for %s: %d bytes given back and %d mappings released, want %d and 1", all, given, released, want*part)
		}
		runtime.KeepAlive(mem)
	}
}
