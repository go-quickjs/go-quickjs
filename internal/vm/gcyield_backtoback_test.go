package vm

import (
	"runtime"
	"testing"
	"time"

	"github.com/go-quickjs/go-quickjs/internal/heap"
)

// A runtime waiting while the collector marks, where the process has one P
// (Config.GCYieldMode, the default GCYieldAuto), runs again while another
// goroutine starts collection after collection at a percent of 1: each wait
// ends with the mark phase it began in. It had waited for a moment with no
// marking at all, which back-to-back cycles never leave it -- the next
// cycle began before the waiting runtime's sleep returned -- and the script
// never ran again (TestJITSSANativeCallsUnderGC at GOMAXPROCS=1, its
// runtime.GC loop beside it). With GCYieldOff it ends in 0.4 s.
func TestGCYieldEndsUnderBackToBackCollections(t *testing.T) {
	// Serial: sets GOMAXPROCS.
	defer runtime.GOMAXPROCS(runtime.GOMAXPROCS(1))
	stop := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			select {
			case <-stop:
				return
			default:
				runtime.GC()
			}
		}
	}()
	defer func() { close(stop); <-done }()
	defer paceCollectorNow(t, 1)()
	// Its own heap has no checks, whose looks would take the time.
	r := newTestRuntime(t, Config{test: &testConfig{heapChecks: &heap.Checks{}}})
	defer r.Close()
	within(t, 30*time.Second, "a loop beside back-to-back collections", func() {
		v, err := r.Run(compileForTest(t, `(function () { let s = 0; for (let i = 0; i < 1e6; i++) { const o = {i, a: [i]}; s = (s + o.a[0]) | 0 } return "" + s })()`))
		if err != nil {
			t.Error(err)
		} else if got := r.strGo(v.String()); got != "1783293664" {
			t.Errorf("= %s", got)
		}
	})
}
