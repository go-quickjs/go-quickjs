//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"runtime"
	"testing"
	"time"
)

// A template waiting in the baseline queue for a batch that never fills
// is held weakly: a program run and done, its function queued, lets its
// closures and their register code go (V8-like: V8's batch compiler's
// queue is a WeakFixedArray). The queue had held them, and with them the
// program's realm, until a later batch.
func TestBaselineQueueLetsGo(t *testing.T) {
	// Serial: holds the collector off (holdCollector).
	if !blArch() || nativeBaselineTable == 0 {
		t.Skip("no baseline code in this build")
	}
	baselineTierForTest(t)
	setTestSwitch(t, func(c *testConfig) { c.jit.blBatch = 0 })
	holdCollector(t)
	r := newTestRuntime(t, Config{JIT: true}.withNative(true))
	defer r.Close()
	if _, err := r.Run(compileForTest(t, `(function () {
		function f(a, b) { return a + b }
		var s = 0
		for (var i = 0; i < 300; i++) s = f(s, i)
		return s
	})()`)); err != nil {
		t.Fatal(err)
	}
	s := r.jit
	if s == nil || len(s.blQueue) == 0 {
		t.Fatal("the program's template not queued")
	}
	r.heap.CollectMajor()
	for range 200 {
		runtime.GC()
		alive := 0
		for _, q := range s.blQueue {
			if q.cc.Value() != nil || q.c.Value() != nil {
				alive++
			}
		}
		if alive == 0 {
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Errorf("the queue keeps a finished program's templates alive")
}
