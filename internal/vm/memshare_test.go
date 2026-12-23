package vm

import (
	"sync"
	"testing"
)

// Runtimes with a memory limit measure their heaps at once, and what is the
// process's among what they reach -- the holder a cache of an absent
// property has -- is marked by none of them: under the race detector, each
// wrote its walk's number on it as the others read it.
func TestMemoryWalksShareNoMark(t *testing.T) {
	t.Parallel()
	prog := compileForTest(t, `
		var o = { a: 1, s: "a constant of the program's" }, absent = 0, keep = [];
		function f(x, i) { if (x.nothing === undefined) absent++; return [x.s + i, "lit" + "two", x.a, "", "c", 12n ** 30n] }
		function tag(s) { return s }
		for (let i = 0; i < 500; i++) keep.push(f(o, i), tag`+"`a${i}b`"+`, /re/g, o.toString(), JSON.parse('{"q":[1,"two"]}'));
		absent`)
	for _, cfg := range []Config{{}, {JIT: true}} {
		var done, ready sync.WaitGroup
		ready.Add(4)
		for range 4 {
			r := newTestRuntime(t, cfg)
			r.setMemoryLimit(1 << 30)
			done.Go(func() {
				v, err := r.Run(prog)
				ready.Done()
				if err != nil || v.Number() != 500 {
					t.Errorf("JIT %v: %v, %v", cfg.JIT, v, err)
					return
				}
				ready.Wait()
				for range 40 {
					r.meter.walk(r)
				}
			})
		}
		done.Wait()
	}
	if absentHolder.mark != processMark {
		t.Errorf("absentHolder marked %d by a walk", absentHolder.mark)
	}
}
