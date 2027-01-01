package heap

import (
	"testing"
	"time"
)

// paceRun has a mark of alive bytes, thought to be thought, go on at its pace
// beside a program that allocates each bytes between two minor collections, of
// minor each, and half of that where the mark is behind. Marking goes at a megabyte in 0.7 ms. It gives the steps, the
// longest, with its minor collection, and what was allocated until the end.
func paceRun(t *testing.T, alive, thought, inUse, each uint64, minor time.Duration) (steps int, longest time.Duration, alloc uint64) {
	t.Helper()
	const perMB = 700 * time.Microsecond
	p := newStepPace(thought, thought, inUse)
	marked, spent := uint64(0), time.Duration(0)
	for marked < alive {
		if steps++; steps > 5000 {
			t.Fatalf("the mark does not end: %d of %d MB", marked>>20, alive>>20)
		}
		if p.behind(alloc) {
			alloc += each / 2
		} else {
			alloc += each
		}
		d := p.step(alloc, marked, spent, minor)
		longest = max(longest, d+minor)
		marked += uint64(d) * (1 << 20) / uint64(perMB)
		spent += d
	}
	return
}

func TestStepPace(t *testing.T) {
	t.Parallel()
	const mb, ms = 1 << 20, time.Millisecond
	for _, tc := range []struct {
		name                        string
		alive, thought, inUse, each uint64
		minor                       time.Duration
		steps                       [2]int
		longest                     time.Duration
		alloc                       uint64 // at the most
	}{
		{"small", 10 * mb, 10 * mb, 20 * mb, 2 * mb, ms, [2]int{4, 8}, 3 * ms, 16 * mb},
		{"large", 200 * mb, 200 * mb, 400 * mb, mb, ms / 2, [2]int{25, 29}, 6 * ms, 27 * mb},
		{"large, and it allocates faster than is kept up with", 200 * mb, 200 * mb, 400 * mb, 2 * mb, ms / 2, [2]int{25, 29}, 6 * ms, 41 * mb},
		{"fast", 200 * mb, 200 * mb, 400 * mb, 16 * mb, ms, [2]int{27, 31}, 6 * ms, 260 * mb},
		{"slow", 200 * mb, 200 * mb, 400 * mb, 128 << 10, ms / 2, [2]int{100, 150}, 3 * ms, 50 * mb},
		{"idle", 50 * mb, 50 * mb, 100 * mb, 0, ms / 4, [2]int{33, 37}, 3 * ms, 0},
		// What was alive at the last major collection is a tenth of it.
		{"thought too low", 200 * mb, 20 * mb, 400 * mb, 2 * mb, ms / 2, [2]int{50, 90}, 3 * ms, 180 * mb},
		{"thought too high", 20 * mb, 200 * mb, 400 * mb, 2 * mb, ms / 2, [2]int{2, 5}, 6 * ms, 10 * mb},
		// Then a step may be as long as the minor collection once the allowance is
		// overrun, and is 1 ms before that.
		{"a minor collection as long as a step may be", 100 * mb, 100 * mb, 200 * mb, 2 * mb, 10 * ms, [2]int{12, 15}, 20 * ms, 30 * mb},
		{"a small heap on a slow machine", 14 * mb, 14 * mb, 28 * mb, 2 * mb, 5 * ms / 2, [2]int{8, 11}, 5 * ms, 22 * mb},
	} {
		steps, longest, alloc := paceRun(t, tc.alive, tc.thought, tc.inUse, tc.each, tc.minor)
		if steps < tc.steps[0] || steps > tc.steps[1] || longest > tc.longest+50*time.Microsecond || alloc > tc.alloc {
			t.Errorf("%s: %d steps, the longest %v, %d MB allocated; want %d to %d, %v, %d MB at the most",
				tc.name, steps, longest, alloc>>20, tc.steps[0], tc.steps[1], tc.longest, tc.alloc>>20)
		}
		// The bound that behind gives, where the work was thought right.
		if p := newStepPace(tc.thought, tc.thought, tc.inUse); tc.thought == tc.alive && tc.minor < p.cap {
			work := time.Duration(tc.alive>>20) * 700 * time.Microsecond
			if most := p.allow + tc.each + uint64(work/(p.cap-tc.minor)+1)*tc.each/2; alloc > most {
				t.Errorf("%s: %d MB allocated, more than the bound of %d", tc.name, alloc>>20, most>>20)
			}
		}
	}
}

// A step is not short where much is left, though more is marked than was thought
// to be alive, until all that is in use is.
func TestStepPaceEstimateTooLow(t *testing.T) {
	t.Parallel()
	const mb = 1 << 20
	p := newStepPace(40*mb, 40*mb, 400*mb)
	alloc := uint64(0)
	for marked := uint64(4 * mb); marked < 390*mb; marked += 4 * mb {
		alloc += 2 * mb
		if d := p.step(alloc, marked, time.Duration(marked/mb)*700*time.Microsecond, 0); marked > 40*mb && d < p.cap/2 {
			t.Fatalf("with %d MB marked, thought to be 40 of 400, a step of %v of %v", marked/mb, d, p.cap)
		}
	}
}

// After Go's cycles a mark comes to its end also where minor collections take
// longer than a step may, and no step takes longer than the larger of the two:
// here a stroke would take 75 ms, as under the race detector.
func TestStepPaceAfterCycles(t *testing.T) {
	t.Parallel()
	const mb, ms = 1 << 20, time.Millisecond
	for _, tc := range []struct {
		alive        uint64
		perMB, minor time.Duration
		most         int
	}{
		{7 * mb, ms * 3 / 10, ms / 2, 2},
		{7 * mb, 11 * ms, 10 * ms, 9},
		{200 * mb, ms * 17 / 10, ms / 2, 62},
		{200 * mb, 40 * ms, 30 * ms, 270},
	} {
		p := newStepPace(tc.alive, tc.alive, 2*tc.alive)
		marked, spent, steps := uint64(0), time.Duration(0), 0
		for marked < tc.alive {
			if steps++; steps > tc.most {
				t.Errorf("%v a megabyte, minor collections of %v: %d of %d MB are marked after %d cycles", tc.perMB, tc.minor, marked/mb, tc.alive/mb, steps-1)
				break
			}
			d := max(p.step(0, marked, spent, tc.minor), p.afterCycle(tc.minor))
			if d > max(p.cap, tc.minor) {
				t.Errorf("%v a megabyte, minor collections of %v: a step of %v", tc.perMB, tc.minor, d)
			}
			marked += uint64(float64(d) / float64(tc.perMB) * mb)
			spent += d
		}
	}
}
