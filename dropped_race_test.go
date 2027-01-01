package quickjs

import (
	"runtime"
	"sync"
	"testing"
)

// TestValuesDroppedOnOtherGoroutines: the values of one runtime are held, and most of
// them let go of, by goroutines other than its own, while it gives more, looks for those
// that are gone and is closed. What a goroutine keeps is its value until then and after.
func TestValuesDroppedOnOtherGoroutines(t *testing.T) {
	// Serial: forces collections (runtime.GC).
	const holders, given = 3, 6000
	for range 6 {
		rt := New()
		to := [holders]chan Value{}
		var kept [holders][]Value
		var all sync.WaitGroup
		for h := range holders {
			to[h] = make(chan Value, 64)
			all.Go(func() {
				n := 0
				for v := range to[h] {
					// Neighbours go to different holders: each lets go of values
					// that lie beside those another one keeps.
					if n++; n%(31+h) == 0 {
						kept[h] = append(kept[h], v)
					}
				}
			})
		}
		for i := range given {
			to[i%holders] <- rt.NewObject()
			if i%1000 == 999 {
				runtime.GC()
			}
		}
		if err := rt.Close(); err != nil { // while the last are being let go of
			t.Fatal(err)
		}
		for h := range holders {
			close(to[h])
		}
		all.Wait()
		runtime.GC()
		for h := range holders {
			if want := given / holders / (31 + h); len(kept[h]) != want {
				t.Fatalf("holder %d kept %d values, want %d", h, len(kept[h]), want)
			}
			for i, v := range kept[h] {
				if !v.IsObject() {
					t.Fatalf("value %d of holder %d is no object after its runtime was closed", i, h)
				}
			}
		}
	}
}
