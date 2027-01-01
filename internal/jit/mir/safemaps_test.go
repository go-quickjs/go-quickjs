package mir

import (
	"math/rand"
	"slices"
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
			last := int32(-1)
			for u := sc.rec[id].xhead; u != 0; u = sc.xuses[u-1].next {
				if use := &sc.xuses[u-1]; use.bid == int32(b) {
					last = max(last, use.at)
				}
			}
			asked++
			if got := c.lastUse(id, b); got != last {
				t.Fatalf("value %d is read last in block %d at %d, want %d", id, b, got, last)
			}
		}
	}
	// lastUse is asked of each value first, and sorts it once.
	if most := (wantedWalk+1)*asked + len(sc.xuses); c.steps > most {
		t.Errorf("%d steps for %d questions, want %d at most", c.steps, asked, most)
	}
}

// TestMapWalk: at each tick with a call, the live references of a walk are those
// that began by then and have not ended, however many share a location, and one
// that no call is asked for in is noted nowhere.
func TestMapWalk(t *testing.T) {
	t.Parallel()
	const ticks, locs, n = 3000, 200, 2000
	rng := rand.New(rand.NewSource(1))
	var w mapWalk
	w.marks, w.asked, w.end = make(valueSet, ticks/64+1), make([]int32, ticks/3), ticks
	var asked []int32
	for tick := range int32(ticks) {
		if rng.Intn(10) == 0 {
			// One call or some, of places that may have others at another tick.
			for range 1 + rng.Intn(2) {
				w.ask(mapAsk{}, int(tick/3), int(tick%3))
			}
			asked = append(asked, tick)
		}
	}
	w.start(make([]int32, len(w.marks)))
	for tick := range int32(ticks) {
		want := int32(ticks)
		if i, _ := slices.BinarySearch(asked, tick); i < len(asked) {
			want = asked[i]
		}
		if got := w.from(tick); got != want {
			t.Fatalf("the first tick with a call from %d on is %d, want %d", tick, got, want)
		}
	}
	type life struct{ at, by, on, off int32 }
	var lives []life
	noted := 0
	for range n {
		on := int32(rng.Intn(ticks))
		l := life{int32(rng.Intn(locs)), refTagged, on, min(ticks-1, on+int32(rng.Intn(1+rng.Intn(200))))}
		if rng.Intn(4) == 0 {
			l.by = refRaw
		}
		lives = append(lives, l)
		w.lives(l.at, l.by, l.on, l.off)
		if slices.ContainsFunc(asked, func(tick int32) bool { return l.on <= tick && tick < l.off }) {
			noted++
			if asked[len(asked)-1] >= l.off {
				noted++
			}
		}
	}
	if len(w.changes) != noted || noted == 0 || noted == 2*n {
		t.Errorf("%d changes noted for %d references, want %d", len(w.changes), n, noted)
	}
	words := (locs + 63) / 64
	w.refs, w.live, w.raw = cleared(w.refs, locs), cleared(w.live, words), cleared(w.raw, words)
	for _, tick := range asked {
		for x := w.asks[w.at(tick)-1].changes; x != 0; x = w.changes[x-1].next {
			w.change(&w.changes[x-1])
		}
		live, raw := make([]uint64, words), make([]uint64, words)
		for _, l := range lives {
			if l.on <= tick && tick < l.off {
				live[l.at/64] |= 1 << (l.at % 64)
				if l.by == refRaw {
					raw[l.at/64] |= 1 << (l.at % 64)
				}
			}
		}
		if !slices.Equal(w.live, live) || !slices.Equal(w.raw, raw) {
			t.Fatalf("at tick %d: live %x, without a tag %x; want %x, %x", tick, w.live, w.raw, live, raw)
		}
	}
}
