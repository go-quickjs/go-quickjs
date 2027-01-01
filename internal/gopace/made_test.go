package gopace

import (
	"fmt"
	"math"
	"runtime"
	"sync"
	"testing"
	"time"
)

// dueAfter is what both kinds of heap are to have allocated since Go's last cycle for the
// next to be due, where a little has died (look), and some more.
func dueAfter() uint64 {
	pace.mu.Lock()
	defer pace.mu.Unlock()
	g := read()
	return max(mulPercent64(addSat64(g.live, pace.inUse), g.percent), mulPercent64(goMinHeap, g.percent)) + mb
}

// TestMadeBeforeACycle: what heaps have allocated before a cycle of Go's is over is not
// allocated since, whoever is the first to look after it, and asks for no other; and what
// they allocate since does, once as much as lives is.
func TestMadeBeforeACycle(t *testing.T) {
	// Serial: Go's collections
	if percentOf() == math.MaxUint64 {
		t.Skip("Go's collector is off")
	}
	for _, c := range []struct {
		name string
		see  func(h, other *Heap) // the first look after the cycle
	}{
		{"its own collection tells what died", func(h, _ *Heap) { h.Dropped(1 << 10) }},
		{"another's does", func(_, other *Heap) { other.Dropped(1 << 10) }},
		{"none of a heap", func(_, _ *Heap) { Dropped(1 << 10) }},
		{"its own finds what is alive", func(h, _ *Heap) { h.Found(0, 0, 0) }},
		{"another looks", func(_, other *Heap) { other.Look(0, 0, true) }},
		{"another takes memory", func(_, other *Heap) { other.Holds(2*step, 2*step) }},
		{"it looks itself", func(h, _ *Heap) { h.Look(h.made.Load(), 0, true) }},
		{"none does before it looks itself", func(_, _ *Heap) {}},
	} {
		for _, n := range []int{1, 8} {
			t.Run(fmt.Sprintf("%s, %d heaps", c.name, n), func(t *testing.T) {
				// Serial: Go's collections
				heaps := make([]*Heap, n)
				for i := range heaps {
					heaps[i] = NewHeap()
					defer heaps[i].Close()
				}
				other := NewHeap()
				defer other.Close()
				runtime.GC()
				Dropped(0)
				quiet(t)
				enough := dueAfter()
				made := make([]uint64, n)
				each := func(more uint64) {
					for i, h := range heaps {
						made[i] += more / uint64(n)
						h.Made(made[i])
					}
				}

				each(enough)
				runtime.GC()
				c.see(heaps[0], other)
				quiet(t)
				begun := Begun()
				other.Dropped(1 << 10)
				for i, h := range heaps {
					h.Look(made[i], 0, true)
				}
				quiet(t)
				if n := Begun() - begun; n != 0 {
					t.Errorf("%d cycles were asked for with nothing allocated since the last", n)
				}

				each(enough / 2)
				other.Look(0, 0, true)
				quiet(t)
				if n := Begun() - begun; n != 0 {
					t.Errorf("%d cycles were asked for with half of what lives allocated since the last", n)
				}
				each(enough/2 + mb)
				other.Look(0, 0, true) // one that has allocated nothing has the others counted
				quiet(t)
				for i, h := range heaps {
					h.Look(made[i], 0, true)
				}
				quiet(t)
				if n := Begun() - begun; n != 1 {
					t.Errorf("%d cycles were asked for with as much as lives allocated since the last, want 1", n)
				}
			})
		}
	}
}

// TestMadeAmidACycle has what is allocated between a cycle's end and the first look after
// it count as allocated since, as the end is noted when it is told of.
func TestMadeAmidACycle(t *testing.T) {
	// Serial: Go's collections
	if percentOf() == math.MaxUint64 {
		t.Skip("Go's collector is off")
	}
	h := NewHeap()
	defer h.Close()
	h.Made(100 * mb)
	runtime.GC()
	cycles, _, _ := Now()
	for end := time.Now().Add(20 * time.Second); ; time.Sleep(time.Millisecond) {
		pace.mu.Lock()
		noted := pace.over >= cycles || pace.cycles >= cycles
		pace.mu.Unlock()
		if noted {
			break
		}
		if time.Now().After(end) {
			t.Fatal("the end of a cycle is not noted")
		}
	}
	h.Made(130 * mb)
	Dropped(0)
	quiet(t)
	pace.mu.Lock()
	since := pace.made - pace.atCycle
	pace.mu.Unlock()
	if since != 30*mb {
		t.Errorf("%d bytes count as allocated since the cycle, want the %d after its end", since, 30*mb)
	}
}

// clock is a process of heaps, with a clock and Go's figures of its own.
type clock struct {
	p      pacer
	heaps  []*Heap
	cycles uint64
	all    uint64 // what the heaps have allocated, ever
	over   uint64 // what that was at the last cycle
	asked  int
}

// see has h's look bring the sum up to date, as settle does.
func (c *clock) see(h *Heap) { c.p.count(c.heaps) }

// look is what settle does of h's look, and runs the cycle that is due. early says that one
// is though less than lives has been allocated since the last.
func (c *clock) look(h *Heap) (early bool) {
	const live = 3 * mb
	c.see(h)
	if _, due := c.p.look(figuresOf(c.cycles, live, live, 100)); due {
		early = c.all-c.over < goMinHeap
		c.asked++
		c.p.dropped, c.p.late = 0, 0
		c.cycle(true)
	}
	return early
}

func (c *clock) cycle(noted bool) {
	c.cycles++
	c.over = c.all
	if noted {
		c.p.count(c.heaps)
		c.p.noteOver(c.cycles, 3*mb)
	}
}

// TestCyclesAskedOfManyHeaps counts the cycles asked for by heaps that allocate by turns,
// tell of a little that has died, and look each once it has allocated 4 MB, in a process
// where cycles of Go's own come between. None is asked for before as much as lives has been
// allocated since the last, and where the end of each is noted none later than at the first
// look after that, however many heaps there are.
func TestCyclesAskedOfManyHeaps(t *testing.T) {
	t.Parallel()
	const piece = 32 << 10
	for _, n := range []int{1, 2, 16, 1000} {
		for _, noted := range []bool{true, false} {
			all := max(1<<30, uint64(n)*(look+mb))                          // each looks
			for _, own := range []uint64{0, 5*mb + 3*piece, 3*mb + piece} { // Go's own cycles, by what is allocated between
				t.Run(fmt.Sprintf("%d heaps, Go's own each %d KB, noted %v", n, own>>10, noted), func(t *testing.T) {
					t.Parallel()
					c := clock{}
					for range n {
						c.heaps = append(c.heaps, &Heap{})
					}
					looked := make([]uint64, n)
					due, late, ownAt := 0, uint64(0), own
					isDue := false
					for i := 0; c.all < all && !t.Failed(); i++ {
						h := c.heaps[i%n]
						c.all += piece
						h.Made(h.made.Load() + piece)
						if !isDue && c.all-c.over >= goMinHeap {
							due, isDue = due+1, true
						}
						if own != 0 && c.all >= ownAt {
							ownAt += own
							c.cycle(noted)
							isDue = false
							if i%3 == 0 { // some collection after it is the first to see it
								c.p.told += piece
								if c.look(h) {
									t.Errorf("a cycle was asked for as soon as one was over")
								}
							}
						}
						if m := h.made.Load(); m-looked[i%n] >= look {
							looked[i%n] = m
							c.p.told += piece
							was, asked := c.all-c.over, c.asked
							if c.look(h) {
								t.Errorf("a cycle was asked for with %d KB allocated since the last", was>>10)
							}
							if c.asked != asked {
								isDue = false
							} else if isDue {
								late = max(late, was)
								if noted {
									t.Errorf("none was asked for with %d KB allocated since the last", was>>10)
								}
							}
						}
					}
					if t.Failed() {
						return
					}
					if own == 0 && c.asked == 0 {
						t.Errorf("no cycle was asked for, %d due", due)
					}
					if own != 0 && own < goMinHeap && c.asked != 0 {
						t.Errorf("%d cycles were asked for beside Go's own, which come before they are due", c.asked)
					}
					t.Logf("%d asked for, %d due; passed over with %d KB at the most", c.asked, due, late>>10)
				})
			}
		}
	}
}

// TestDeadNotSweptYet counts the cycles asked for where Go has its own, which begins shortly
// before its heap is the 4 MB that it lets any come to and is over shortly after, and sweeps
// what died by and by. A look amid that, told of a little that has died, asks for no other:
// the dead are among what there is, and not allocated since. Where Go has none of its own one
// is asked for each time that the heap is 4 MB.
func TestDeadNotSweptYet(t *testing.T) {
	t.Parallel()
	const live, piece, looks = 2 * mb, 64 << 10, 2000
	for _, noted := range []bool{true, false} {
		for _, goes := range []bool{true, false} { // Go has cycles of its own
			var p pacer
			cycles, made, over, unswept := uint64(0), uint64(live), uint64(live), uint64(0)
			own, asked := 0, 0
			end := func() {
				cycles, unswept, over = cycles+1, made-over, made
				if noted {
					p.noteOver(cycles, made)
				}
			}
			for range looks {
				made += piece
				unswept -= min(unswept, piece/2)
				there := live + made - over
				if goes && there >= goMinHeap+4*piece {
					end()
					own++
					there = live
				}
				g := figuresOf(cycles, live, there+unswept, 100)
				g.made = made
				p.told += 1 << 10
				if _, due := p.look(g); due && !(goes && there >= goMinHeap-8*piece) { // none while one marks
					p.dropped, p.late = 0, 0
					end()
					asked++
				}
			}
			want, wantOwn := 0, looks*piece/(goMinHeap+4*piece-live)
			if !goes {
				want, wantOwn = looks*piece/(goMinHeap-live), 0
				if !noted { // from the first look after each
					want = looks * piece / (goMinHeap - live + piece)
				}
			}
			if asked != want || own != wantOwn {
				t.Errorf("noted %v: %d cycles beside %d of Go's own, want %d beside %d", noted, asked, own, want, wantOwn)
			}
		}
	}
}

// TestMadeIsCountedOnce has heaps that allocate, look and are closed on goroutines of their
// own while Go's cycles run: the sum has what each has allocated, those that are gone too,
// once.
func TestMadeIsCountedOnce(t *testing.T) {
	// Serial: the process's sum
	sum := func() uint64 {
		pace.mu.Lock()
		defer pace.mu.Unlock()
		pace.count(pace.heaps)
		return pace.made
	}
	was := sum()
	const heaps, turns = 32, 200
	var all sync.WaitGroup
	for i := range uint64(heaps) {
		all.Go(func() {
			h := NewHeap()
			made := uint64(0)
			for n := range uint64(turns) {
				made += (i + 1) << 12
				h.Made(made)
				switch n % 50 {
				case 10:
					h.Look(made, 0, true)
				case 20:
					h.Dropped(1)
				case 30:
					Turns()
				case 40:
					if i == 0 {
						runtime.GC()
					}
				}
			}
			if i%2 == 0 {
				var twice sync.WaitGroup
				twice.Go(h.Close)
				h.Close()
				twice.Wait()
			} else {
				defer h.Close()
				h.Look(made, 0, false) // less than it looks for
			}
		})
	}
	all.Wait()
	quiet(t)
	want := uint64(heaps*(heaps+1)/2*turns) << 12
	if got := sum() - was; got != want {
		t.Errorf("heaps that have allocated %d bytes, and are gone, count for %d", want, got)
	}
}

// BenchmarkSettle is a look where there are many heaps.
func BenchmarkSettle(b *testing.B) {
	for _, n := range []int{1, 100, 10000} {
		b.Run(fmt.Sprint(n), func(b *testing.B) {
			heaps := make([]*Heap, n)
			for i := range heaps {
				heaps[i] = NewHeap()
				heaps[i].EndsWith(func() bool { return false }, nil)
				defer heaps[i].Close()
			}
			for b.Loop() {
				heaps[0].Look(0, 0, true)
			}
		})
	}
}
