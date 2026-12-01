//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || (darwin && arm64) || (linux && arm64))

package jit

import (
	"runtime"
	"testing"
	"time"
	"unsafe"
)

// Code placed raw and abandoned -- its holder collected without Close, as
// a runtime a host dropped is -- is released by its cleanup, so that its
// arena maps nothing once it has run; code closed first is released once,
// its cleanup stopped. Placed apart, each code of a batch goes on its own.
func TestRawCodeAbandonedIsReleased(t *testing.T) {
	waitMapped := func(a *Arena, want int) int {
		t.Helper()
		mapped := -1
		for i := 0; i < 10 && mapped != want; i++ {
			runtime.GC()
			time.Sleep(time.Millisecond << i)
			mapped, _ = a.Mapped()
		}
		return mapped
	}
	t.Run("placed", func(t *testing.T) {
		a := NewArena()
		func() {
			if _, err := PlaceRaw(a, storeCode(1, 100)); err != nil {
				t.Fatal(err)
			}
			if mapped, _ := a.Mapped(); mapped == 0 {
				t.Fatal("the arena maps nothing after a placement")
			}
		}()
		if mapped := waitMapped(a, 0); mapped != 0 {
			t.Errorf("abandoned code: the arena maps %d bytes after 10 collections, want none", mapped)
		}
	})
	t.Run("apart", func(t *testing.T) {
		a := NewArena()
		var kept *RawCode
		func() {
			raws, err := PlaceRawApart(a, storeCode(1, 100), storeCode(2, 100))
			if err != nil {
				t.Fatal(err)
			}
			kept = raws[1]
		}()
		// The first abandoned, the second kept: the chunk they share stays,
		// with the second's bytes alone live.
		for i := 0; i < 10; i++ {
			runtime.GC()
			time.Sleep(time.Millisecond << i)
			if _, live := a.Mapped(); live == kept.Size() {
				break
			}
		}
		if _, live := a.Mapped(); live != kept.Size() {
			t.Errorf("one of two codes abandoned: %d bytes live, want the other's %d", live, kept.Size())
		}
		var got uint64
		kept.Enter(unsafe.Pointer(&got))
		if got != 2 {
			t.Errorf("the code kept stored %d, want 2", got)
		}
		runtime.KeepAlive(kept)
	})
	t.Run("closed", func(t *testing.T) {
		a := NewArena()
		keep, err := PlaceRaw(a, storeCode(1, 100))
		if err != nil {
			t.Fatal(err)
		}
		func() {
			c, err := PlaceRaw(a, storeCode(2, 100))
			if err != nil {
				t.Fatal(err)
			}
			if err := c.Close(); err != nil {
				t.Fatal(err)
			}
		}()
		// Closed, then collected: released once, so that the code kept is
		// still what the arena holds live.
		for i := 0; i < 5; i++ {
			runtime.GC()
			time.Sleep(time.Millisecond << i)
		}
		if _, live := a.Mapped(); live != keep.Size() {
			t.Errorf("a closed code collected: %d bytes live, want the kept code's %d", live, keep.Size())
		}
		runtime.KeepAlive(keep)
	})
}
