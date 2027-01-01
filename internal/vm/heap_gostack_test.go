package vm

import (
	"iter"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/heap"
)

// TestStackScanOneGoroutine: a string that a built-in has in a variable alone
// is there after the built-in called script that collects, itself, on another
// goroutine or in a sequence that is pulled. Where no stack is scanned, no
// collection is made meanwhile.
func TestStackScanOneGoroutine(t *testing.T) {
	t.Parallel()
	src := compileForTest(t, `var k = []; for (var i = 0; i < 20000; i++) k[i & 63] = { i, s: 's' + i }; k.length`)
	for _, c := range []struct {
		name     string
		collects bool
		run      func(enter func())
	}{
		{"itself", true, func(enter func()) { enter() }},
		{"goroutine", false, func(enter func()) {
			done := make(chan struct{})
			go func() { defer close(done); enter() }()
			<-done
		}},
		{"iter.Pull", false, func(enter func()) {
			next, stop := iter.Pull(func(yield func(int) bool) { enter(); yield(1) })
			defer stop()
			next()
		}},
	} {
		for _, noScan := range []bool{false, true} {
			name := c.name
			if noScan {
				name += ", no scan"
			}
			t.Run(name, func(t *testing.T) {
				t.Parallel()
				r := newTestRuntime(t, Config{test: &testConfig{noStackScan: noScan, heapChecks: &heap.Checks{Stress: heap.StressMinor, Poison: true}}})
				made := uint64(0)
				held := func(_ *Runtime, _ Value, _ []Value) (Value, error) {
					s := r.newString("held by " + c.name)
					before := r.heap.MemoryStats().MinorGCs
					c.run(func() {
						g := r.EnterEntry(true, nil)
						defer g.Exit()
						if _, err := r.Run(src); err != nil {
							t.Error(err)
						}
						g.Complete()
					})
					made = r.heap.MemoryStats().MinorGCs - before
					return Str(s), nil
				}
				r.objSetOwnRaw(r.global, r.atoms.intern("held"), Obj(r.newNativeFunc("held", 0, held)), propDefault)
				g := r.EnterEntry(true, nil)
				defer g.Exit()
				v, err := r.Run(compileForTest(t, `held() + '.'`))
				if err != nil {
					t.Fatal(err)
				}
				if got := r.strGo(v.String()); got != "held by "+c.name+"." {
					t.Errorf("got %q", got)
				}
				if want := c.collects && r.heap.ScansStack(); (made != 0) != want {
					t.Errorf("%d collections while the built-in ran, want some: %v", made, want)
				}
				g.Complete()
			})
		}
	}
}
