//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/jit"
)

// jitPinsCheck checks the pins Go holds for the runs it entered
// (goPinned): the runs nest by their contexts, an inner run's after its
// outer's, and each pinned run's pins begin where its mark (pinnedAt)
// says, within the list and after those of every pinned run it is inside
// -- so that a run's unpin, which cuts the list at its mark, lets go of
// its own pins and its inner runs' alone. A path that pinned an outer
// run's levels after an inner run's had both marks out of order, which
// Web Tooling's tools met only as a panic much later, once the outer
// run's unpin had cut the inner run's pins away.
func jitPinsCheck(r *Runtime) error {
	s := r.jit
	prev, prevIdx := 0, -1
	for i := range s.goRuns {
		run := &s.goRuns[i]
		if !run.pinned {
			continue
		}
		if run.pinnedAt > len(s.goPinned) {
			return fmt.Errorf("the run in context %d pinned from %d, past the %d pins held", i, run.pinnedAt, len(s.goPinned))
		}
		if run.pinnedAt < prev {
			return fmt.Errorf("the run in context %d pinned from %d, before the run in context %d it is inside, from %d", i, run.pinnedAt, prevIdx, prev)
		}
		prev, prevIdx = run.pinnedAt, i
	}
	return nil
}

// The package's tests' runtimes check the pins' order at each pin and
// unpin (jitTestConfig's pinsCheck).
func init() {
	testDefaults = append(testDefaults, func(c *testConfig) {
		c.jit.pinsCheck = func(r *Runtime) {
			if err := jitPinsCheck(r); err != nil {
				panic("vm: the pins of the runs Go entered are out of order: " + err.Error())
			}
		}
	})
}

// jitPinsCheck finds marks out of order and past the list, and takes
// marks in order.
func TestJITPinsCheck(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{JIT: true})
	defer r.Close()
	s := r.jitState()
	saved, savedPins := s.goRuns, s.goPinned
	defer func() { s.goRuns, s.goPinned = saved, savedPins }()
	s.goPinned = make([]*jit.SSACode, 3)
	for _, c := range []struct {
		marks []int
		ok    bool
	}{
		{[]int{-1, 0, -1, 2}, true},
		{[]int{0, 0, 3}, true},
		{[]int{2, 1}, false},
		{[]int{-1, 4}, false},
	} {
		s.goRuns = make([]jitGoRun, len(c.marks))
		for i, m := range c.marks {
			if m >= 0 {
				s.goRuns[i] = jitGoRun{pinned: true, pinnedAt: m}
			}
		}
		if err := jitPinsCheck(r); (err == nil) != c.ok {
			t.Errorf("marks %v: %v, want ok %v", c.marks, err, c.ok)
		}
	}
}
