package quickjs_test

import (
	"runtime"
	"sync"
	"sync/atomic"
	"testing"

	quickjs "github.com/go-quickjs/go-quickjs"
	"github.com/go-quickjs/go-quickjs/internal/apitest"
)

// TestDroppedGoAtTheLimitThoughGoMarks: a host that drops each value it was given
// meets the memory limit again and again, and the script is never stopped for it,
// though Go's next mark has begun by the time the cycle run at the limit is over.
// It was: the look for what the host dropped was left out where Go marked, and the
// cleanups had not run yet.
func TestDroppedGoAtTheLimitThoughGoMarks(t *testing.T) {
	// Serial: forces collections.
	drop := func(t *testing.T, rt *quickjs.Runtime) {
		if _, err := rt.Eval(`globalThis.kept = new Uint8Array(50 * 1024 * 1024)`); err != nil {
			t.Fatal(err)
		}
		for i := range 200 {
			if _, err := rt.Eval(`new Uint8Array(1024 * 1024)`); err != nil {
				t.Fatalf("value %d: %v (%d host roots)", i, err, apitest.Heap(rt).HostRootsLiveCount())
			}
		}
	}
	t.Run("always", func(t *testing.T) {
		// Serial: forces collections.
		rt := quickjs.New(quickjs.WithMemoryLimit(64 << 20))
		defer rt.Close()
		apitest.Heap(rt).GoMarks = func() bool { return true }
		drop(t, rt)
	})
	t.Run("in turn", func(t *testing.T) {
		// Serial: forces collections.
		rt := quickjs.New(quickjs.WithMemoryLimit(64 << 20))
		defer rt.Close()
		type node struct{ a, b *node }
		var tree func(depth int) *node
		tree = func(depth int) *node {
			if depth == 0 {
				return new(node)
			}
			return &node{tree(depth - 1), tree(depth - 1)}
		}
		marked := tree(18) // for Go to mark most of the time
		// Two, so that one's next cycle waits for the end of the other's.
		var stop atomic.Bool
		var done sync.WaitGroup
		for range 2 {
			done.Go(func() {
				for !stop.Load() {
					runtime.GC()
				}
			})
		}
		defer func() { stop.Store(true); done.Wait(); runtime.KeepAlive(marked) }()
		drop(t, rt)
	})
}
