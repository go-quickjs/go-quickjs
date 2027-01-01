package mir

import (
	"math/rand"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/jit/abi"
)

// TestKeepMap: calls at which the same lives have one map, any others maps of
// their own, which the maps made later leave alone, whatever slots they name.
func TestKeepMap(t *testing.T) {
	t.Parallel()
	c := &core{cs: &callScratch{}}
	rng := rand.New(rand.NewSource(1))
	type made struct {
		regs      uint32
		live, raw [300]bool
		m         *abi.SafepointMap
	}
	var all []made
	for range 400 {
		w := made{regs: uint32(rng.Intn(4))}
		m := c.newMap()
		m.RegMask = w.regs
		for range rng.Intn(4) {
			i := rng.Intn(len(w.live))
			w.live[i] = true
			if rng.Intn(2) == 0 {
				m.SetSpillLive(i)
				continue
			}
			w.raw[i] = true
			m.SetRawSpill(i)
			if rng.Intn(4) == 0 {
				w.raw[i] = false
				m.ClearRawSpill(i)
			}
		}
		w.m = c.keepMap(m)
		all = append(all, w)
	}
	for i := range all {
		a := &all[i]
		for k := range a.live {
			if a.m.RegMask != a.regs || a.m.SpillLive(k) != a.live[k] || a.m.SpillRaw(k) != a.raw[k] {
				t.Fatalf("map %d, slot %d: live %v and raw %v, want %v and %v", i, k, a.m.SpillLive(k), a.m.SpillRaw(k), a.live[k], a.raw[k])
			}
		}
		for j := range all[:i] {
			b := &all[j]
			if same := a.regs == b.regs && a.live == b.live && a.raw == b.raw; same != (a.m == b.m) {
				t.Fatalf("maps %d and %d are one: %v, want %v", i, j, a.m == b.m, same)
			}
		}
	}
	if c.keepMap(nil) != nil {
		t.Error("no map is kept as one")
	}
	e1 := c.keepMap(c.newMap())
	e2 := c.keepMap(c.newMap())
	if e1 != &abi.EmptySafepoint || e2 != &abi.EmptySafepoint {
		t.Fatalf("empty maps returned %p and %p, want shared %p", e1, e2, &abi.EmptySafepoint)
	}
}

// TestUsedPast compares usedPast with a walk of every use, and holds its steps,
// for a value read in each of many blocks, to a few a question.
func TestUsedPast(t *testing.T) {
	t.Parallel()
	const blocks, values = 2000, 12
	c := &core{bstart: make([]int, blocks), cs: &callScratch{}}
	sc := &c.sc
	sc.rec = make([]useRec, values)
	rng := rand.New(rand.NewSource(1))
	for b := range blocks {
		for id := range values {
			if rng.Intn(values) < id {
				continue
			}
			// An edge's phi reads a value in a block met before.
			for _, bid := range []int{b, max(0, b-rng.Intn(3))}[:1+rng.Intn(2)] {
				sc.xuses = append(sc.xuses, xuse{bid: int32(bid), next: sc.rec[id].xhead, at: int32(10*bid + rng.Intn(10))})
				sc.rec[id].xhead = int32(len(sc.xuses))
			}
		}
	}
	walk := func(id, b int, at int32) bool {
		for u := sc.rec[id].xhead; u != 0; u = sc.xuses[u-1].next {
			if use := &sc.xuses[u-1]; use.bid == int32(b) && use.at >= at {
				return true
			}
		}
		return false
	}
	asked := 0
	for b := range blocks {
		for id := range values {
			at := int32(10*b + rng.Intn(11))
			asked++
			if got, want := c.usedPast(id, b, at), walk(id, b, at); got != want {
				t.Fatalf("value %d is read in block %d at %d or later: %v, want %v", id, b, at, got, want)
			}
		}
	}
	if most := (wantedWalk+1)*asked + len(sc.xuses); c.steps > most {
		t.Errorf("%d steps for %d questions, want %d at most", c.steps, asked, most)
	}
}

// TestEachRefIv compares eachRefIv with a look at every interval, for places
// that go up and at times back, as those of a function's code, its deferred
// blocks and its cold code do, and holds its steps to a few a place.
func TestEachRefIv(t *testing.T) {
	t.Parallel()
	const places, n = 5000, 4000
	c := &core{cs: &callScratch{}}
	rng := rand.New(rand.NewSource(1))
	for i := range n {
		start := i * places / n
		c.refIvs = append(c.refIvs, refIv{id: int32(i), start: int32(start), end: int32(start + rng.Intn(1+rng.Intn(60)))})
	}
	c.sweepMaps()
	asked, back := 0, 0
	for p := 0; p < places; p += rng.Intn(3) {
		if rng.Intn(100) == 0 {
			p, back = rng.Intn(p+1), back+1
			if back > 40 {
				break
			}
		}
		maxStart, minEnd := int32(p-rng.Intn(2)), int32(p+rng.Intn(2))
		got := map[int32]bool{}
		c.eachRefIv(int32(p), maxStart, minEnd, func(ri *refIv) {
			if got[ri.id] {
				t.Fatalf("interval %d is met twice at %d", ri.id, p)
			}
			got[ri.id] = true
		})
		asked++
		for i := range c.refIvs {
			if ri := &c.refIvs[i]; got[ri.id] != (ri.start <= maxStart && ri.end >= minEnd) {
				t.Fatalf("at %d, of what begins at %d and ends at %d or later, interval %d of %d to %d is met: %v", p, maxStart, minEnd, i, ri.start, ri.end, got[ri.id])
			}
		}
	}
	if !c.refTree || c.sweeps == asked {
		t.Errorf("the tree was made: %v, and the sweep begun again: %v; want both", c.refTree, c.sweeps != asked)
	}
	if most := (sweepBack+1)*asked + n; c.steps > most {
		t.Errorf("%d steps for %d places, want %d at most", c.steps, asked, most)
	}
}
