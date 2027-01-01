package quickjs_test

import (
	"errors"
	"testing"

	quickjs "github.com/go-quickjs/go-quickjs"
	"github.com/go-quickjs/go-quickjs/internal/apitest"
)

// A function that EnqueueJob was given may wait for another goroutine's call into the
// runtime. What that call drops goes as it runs, as under a function that a script
// called, and the memory limit counts what can be reached alone.
func TestJobThatWaitsLetsCallsCollect(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name, src string
		over      bool // the limit
	}{
		{"objects", "for (let i = 0; i < 400_000; i++) ({ i, o: [i] })", false},
		{"buffers", "for (let i = 0; i < 400; i++) new Uint8Array(100_000)", false},
		{"kept objects", "globalThis.kept = []; for (let i = 0; i < 400_000; i++) kept.push({ i, o: [i] })", true},
	} {
		for _, way := range []struct {
			name string
			jobs func(rt *quickjs.Runtime, waits func())
		}{
			{"a job", func(rt *quickjs.Runtime, waits func()) { rt.EnqueueJob(waits) }},
			{"a job that calls script", func(rt *quickjs.Runtime, waits func()) {
				rt.Set("waits", waits)
				f, err := rt.Eval("() => waits()")
				if err != nil {
					t.Error(err)
				}
				rt.EnqueueJob(func() { f.Call() })
			}},
		} {
			t.Run(way.name+"/"+c.name, func(t *testing.T) {
				t.Parallel()
				rt := quickjs.New(quickjs.WithMemoryLimit(16 << 20))
				defer rt.Close()
				var err error
				var left uint64
				way.jobs(rt, func() {
					done := make(chan bool)
					go func() {
						defer close(done)
						_, err = rt.Eval(c.src)
						s := apitest.Heap(rt).MemoryStats()
						left = s.CommittedHeapBytes + s.GoExternalBytes
					}()
					<-done
				})
				jobs := rt.RunJobs()
				if errors.Is(err, quickjs.ErrMemoryLimit) != c.over || errors.Is(jobs, quickjs.ErrMemoryLimit) != c.over {
					t.Errorf("the call ends with %v and the jobs with %v, want the memory limit's error: %t", err, jobs, c.over)
				}
				if !c.over && left > 16<<20 {
					t.Errorf("%d MB at the call's end, of some it dropped", left>>20)
				}
			})
		}
	}
}
