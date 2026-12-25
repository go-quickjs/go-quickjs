//go:build quickjs_wasm

package wasmjs

import (
	"sync/atomic"
	"testing"
	"time"
)

// TestCloseAllWaitsForEveryStack pins that closeAll cancels every stack left
// and returns only once each one's goroutine has come to its last act,
// however long it takes to leave wasm.
func TestCloseAllWaitsForEveryStack(t *testing.T) {
	t.Parallel()
	const stacks = 20
	var j jspiState
	var left atomic.Int32
	for i := range stacks {
		l := &stackLife{canceled: make(chan struct{}), ended: make(chan struct{})}
		j.started(nil, l)
		go func() {
			defer j.ended(l)
			<-l.canceled
			time.Sleep(time.Duration(i%4+1) * 5 * time.Millisecond)
			left.Add(1)
		}()
	}
	j.closeAll()
	if n := left.Load(); n != stacks {
		t.Fatalf("closeAll returned with %d of %d stacks ended", n, stacks)
	}
	// A second closing finds none to wait for.
	j.closeAll()
}
