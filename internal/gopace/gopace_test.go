package gopace

import (
	"fmt"
	"math"
	"os"
	"os/exec"
	"runtime"
	"runtime/debug"
	"runtime/metrics"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"weak"

	"github.com/go-quickjs/go-quickjs/internal/spanclock"
)

const mb = 1 << 20

// figuresOf are Go's figures where the host has set no limit.
func figuresOf(cycles, live, objects, percent uint64) figures {
	return figures{cycles: cycles, live: live, objects: objects, percent: percent, memory: objects, limit: math.MaxInt64, made: objects}
}

// limited is g with memory of the system's, under a limit of 160 MB.
func limited(g figures, memory uint64) figures {
	g.memory, g.limit = memory, 160*mb
	return g
}

// tired is g just after a cycle that was asked for.
func tired(g figures) figures {
	g.tired = true
	return g
}

// TestPastTheLimit pins when the process is over Go's limit by what a cycle may free: where
// the last one brought it within, at once; where that left it over, once twice as much has
// come to be since as the next is asked for at.
func TestPastTheLimit(t *testing.T) {
	t.Parallel()
	const limit = 160 * mb // of which a cycle is asked for at each 10
	for _, c := range []struct {
		left, total uint64
		past        bool
	}{
		{100 * mb, 160 * mb, false}, {100 * mb, 160*mb + 1, true}, {160 * mb, 160*mb + 1, true},
		{161 * mb, 161 * mb, false}, {161 * mb, 181*mb - 1, false}, {161 * mb, 181 * mb, true},
		{400 * mb, 419 * mb, false}, {400 * mb, 420 * mb, true},
		{0, math.MaxUint64, true},
	} {
		if p := (&pacer{left: c.left}); p.past(c.total, limit) != c.past {
			t.Errorf("with %d MB, of which the last cycle left %d: past the limit %t, want %t", c.total/mb, c.left/mb, !c.past, c.past)
		}
	}
	if (&pacer{}).past(1<<50, math.MaxInt64) {
		t.Error("past a limit that is none")
	}
}

// TestPacer pins when a cycle of the memory as a whole is over, and when Go's
// collector is asked for one: for what is known dead, and for what the heaps
// that may have been dropped have come to hold, whatever else they allocate; and
// near the limit the host has set, with GOGC=off too, for a sixteenth of it.
func TestPacer(t *testing.T) {
	t.Parallel()
	const off = math.MaxUint64
	for _, tc := range []struct {
		name       string
		p          pacer
		g          figures
		whole, due bool
	}{
		{name: "nothing allocated", p: pacer{goWhole: 50 * mb}, g: figuresOf(0, 50*mb, 50*mb, 100)},
		{name: "the engine has allocated less than is live on both", p: pacer{made: 139 * mb, goWhole: 50 * mb, inUse: 90 * mb}, g: figuresOf(0, 50*mb, 50*mb, 100)},
		{name: "the engine has allocated what is live on both", p: pacer{made: 140 * mb, goWhole: 50 * mb, inUse: 90 * mb}, g: figuresOf(0, 50*mb, 50*mb, 100), whole: true},
		{name: "both together have", p: pacer{made: 100 * mb, goWhole: 50 * mb, inUse: 90 * mb}, g: figuresOf(0, 50*mb, 90*mb, 100), whole: true},
		{name: "half of it at GOGC=50", p: pacer{made: 70 * mb, goWhole: 50 * mb, inUse: 90 * mb}, g: figuresOf(0, 50*mb, 50*mb, 50), whole: true},
		{name: "Go has run a cycle since", p: pacer{made: 500 * mb, goWhole: 50 * mb, dropped: 40 * mb}, g: figuresOf(1, 50*mb, 50*mb, 100)},
		{name: "however much the engine allocates, nothing being dropped", p: pacer{made: 9000 * mb, goWhole: 50 * mb}, g: figuresOf(0, 50*mb, 99*mb, 100), whole: true},
		{name: "a little of what was live dropped", p: pacer{goWhole: 100 * mb, dropped: 10 * mb}, g: figuresOf(0, 100*mb, 170*mb, 100)},
		{name: "past the goal without it", p: pacer{goWhole: 100 * mb, dropped: 10 * mb}, g: figuresOf(0, 100*mb, 190*mb, 100), whole: false, due: true},
		{name: "half of what was live dropped, nothing allocated since", p: pacer{goWhole: 100 * mb, dropped: 50 * mb}, g: figuresOf(0, 100*mb, 100*mb, 100)},
		{name: "as much allocated as is left", p: pacer{goWhole: 100 * mb, dropped: 50 * mb}, g: figuresOf(0, 100*mb, 150*mb, 100), due: true},
		{name: "not as much as is left on both heaps", p: pacer{goWhole: 100 * mb, dropped: 50 * mb, inUse: 20 * mb}, g: figuresOf(0, 100*mb, 169*mb, 100)},
		{name: "as much as is left on both", p: pacer{goWhole: 100 * mb, dropped: 50 * mb, inUse: 20 * mb}, g: figuresOf(0, 100*mb, 170*mb, 100), due: true},
		{name: "a little dropped, less than lives on both allocated on them", p: pacer{goWhole: 100 * mb, dropped: 5 * mb, inUse: 20 * mb, made: 109 * mb, atWhole: 109 * mb}, g: figuresOf(0, 100*mb, 110*mb, 100)},
		{name: "a little dropped, what lives on both allocated on them", p: pacer{goWhole: 100 * mb, dropped: 5 * mb, inUse: 20 * mb, made: 110 * mb, atWhole: 110 * mb}, g: figuresOf(0, 100*mb, 110*mb, 100), due: true},
		{name: "nothing dropped, the same allocated", p: pacer{goWhole: 100 * mb, inUse: 20 * mb, made: 110 * mb, atWhole: 110 * mb}, g: figuresOf(0, 100*mb, 110*mb, 100)},
		{name: "half dropped by one to be left unused", p: pacer{goWhole: 100 * mb, dropped: 50 * mb, back: true}, g: figuresOf(0, 100*mb, 100*mb, 100), due: true},
		{name: "more dropped than was live, nothing allocated since", p: pacer{goWhole: 100 * mb, dropped: 500 * mb}, g: figuresOf(0, 100*mb, 100*mb, 100), due: true},
		{name: "half of what is live told dead, the first look after a cycle", p: pacer{goWhole: 100 * mb, told: 50 * mb, over: 1, goOver: 100 * mb}, g: figuresOf(1, 100*mb, 150*mb, 100), due: true},
		{name: "the same, what there is beyond it not swept yet", p: pacer{goWhole: 100 * mb, told: 50 * mb, over: 1, goOver: 150 * mb}, g: figuresOf(1, 100*mb, 150*mb, 100)},
		{name: "nor is it known when the cycle was over", p: pacer{goWhole: 100 * mb, told: 50 * mb}, g: figuresOf(1, 100*mb, 150*mb, 100)},
		{name: "a runtime to be left unused told dead, what there is not swept yet", p: pacer{told: 20 * mb, back: true, over: 1, goOver: 150 * mb}, g: figuresOf(1, 100*mb, 150*mb, 100)},
		{name: "half of what is live told dead before the last cycle had marked", p: pacer{goWhole: 100 * mb, dropped: 90 * mb, late: 50 * mb, over: 1, goOver: 100 * mb}, g: figuresOf(1, 100*mb, 150*mb, 100), due: true},
		{name: "a little of it, more before the cycle began", p: pacer{goWhole: 100 * mb, dropped: 90 * mb, late: 10 * mb}, g: figuresOf(1, 100*mb, 100*mb, 100)},
		{name: "a small heap", p: pacer{goWhole: 3 * mb, dropped: 3 * mb}, g: figuresOf(0, 3*mb, 3*mb, 100)},
		{name: "heaps grown by less than is live on both", p: pacer{goWhole: 300 * mb, held: 100 * mb, grown: 389 * mb}, g: figuresOf(0, 300*mb, 310*mb, 100)},
		{name: "by what is live on both, Go's with them", p: pacer{goWhole: 300 * mb, held: 100 * mb, grown: 390 * mb}, g: figuresOf(0, 300*mb, 310*mb, 100), due: true},
		{name: "by half of it at GOGC=50", p: pacer{goWhole: 300 * mb, held: 100 * mb, grown: 190 * mb}, g: figuresOf(0, 300*mb, 310*mb, 50), due: true},
		{name: "heaps grown in a small process", p: pacer{goWhole: mb, grown: 2 * mb}, g: figuresOf(0, mb, mb, 100)},
		{name: "in a small process, past Go's least", p: pacer{goWhole: mb, grown: 4 * mb}, g: figuresOf(0, mb, mb, 100), due: true},
		{name: "GOGC=off, heaps grown", p: pacer{goWhole: 100 * mb, grown: 9000 * mb}, g: figuresOf(0, 100*mb, 100*mb, off)},
		{name: "GOGC=off", p: pacer{made: 9000 * mb, goWhole: 100 * mb, dropped: 100 * mb}, g: figuresOf(0, 100*mb, 100*mb, off)},
		{name: "near the limit, little allocated", p: pacer{goWhole: 20 * mb, grown: 5 * mb, all: 100 * mb}, g: limited(figuresOf(0, 20*mb, 24*mb, off), 50*mb)},
		{name: "near the limit, heaps grown", p: pacer{goWhole: 20 * mb, grown: 6 * mb, all: 100 * mb}, g: limited(figuresOf(0, 20*mb, 24*mb, off), 50*mb), due: true},
		{name: "near the limit, allocated on Go's heap", p: pacer{goWhole: 20 * mb, all: 100 * mb}, g: limited(figuresOf(0, 20*mb, 30*mb, off), 50*mb), due: true},
		{name: "near the limit, the last cycle just over", p: pacer{goWhole: 20 * mb, grown: 90 * mb, held: 81 * mb, all: 100 * mb}, g: tired(limited(figuresOf(0, 20*mb, 30*mb, off), 50*mb))},
		{name: "near the limit, the last cycle just over, as much grown as it found alive", p: pacer{goWhole: 20 * mb, grown: 90 * mb, held: 80 * mb, all: 100 * mb}, g: tired(limited(figuresOf(0, 20*mb, 30*mb, off), 50*mb)), due: true},
		{name: "as much, not a sixteenth of the limit", p: pacer{goWhole: 2 * mb, grown: 9 * mb, all: 160 * mb}, g: tired(limited(figuresOf(0, 2*mb, 2*mb, off), 50*mb))},
		{name: "near the limit, a sixteenth of it dead", p: pacer{goWhole: 20 * mb, dropped: 10 * mb, all: 100 * mb}, g: limited(figuresOf(0, 20*mb, 20*mb, off), 50*mb), due: true},
		{name: "not near the limit", p: pacer{goWhole: 20 * mb, grown: 90 * mb, all: 99 * mb}, g: limited(figuresOf(0, 20*mb, 30*mb, off), 50*mb)},
		{name: "near the limit at GOGC=100", p: pacer{goWhole: 100 * mb, grown: 10 * mb, all: 50 * mb}, g: limited(figuresOf(0, 100*mb, 100*mb, 100), 110*mb), due: true},
	} {
		if whole, due := tc.p.look(tc.g); whole != tc.whole || due != tc.due {
			t.Errorf("%s: a cycle of the whole %v, one of Go's asked for %v, want %v and %v", tc.name, whole, due, tc.whole, tc.due)
		}
	}
}

// TestDroppedIsCollected has a large tree that Go's last cycle found live
// collected once it is told of, though nothing is allocated after; what the
// engine heaps allocate asks for no cycle of Go's, and is told of.
func TestDroppedIsCollected(t *testing.T) {
	// Serial: Go's collections
	figure := func(name string) uint64 {
		s := []metrics.Sample{{Name: name}}
		metrics.Read(s)
		return s[0].Value.Uint64()
	}
	if figure("/gc/gogc:percent") == math.MaxUint64 {
		t.Skip("Go's collector is off")
	}
	wipe()
	var dead weak.Pointer[[64 * mb]byte]
	apart(func() {
		tree := new([64 * mb]byte)
		dead = weak.Make(tree)
		runtime.GC()
		runtime.KeepAlive(tree)
	})
	alive := func() (is bool) {
		apart(func() { is = dead.Value() != nil })
		return is
	}

	var all atomic.Int64 // other tests' heaps, on goroutines of theirs, tell it too
	OnCycle(func() { all.Add(1) })
	h := NewHeap()
	defer h.Close()
	before := figure("/gc/cycles/total:gc-cycles")
	for i := range uint64(100) {
		h.Look((i+1)*8*mb, 10*mb, false)
	}
	if told := all.Load(); told < 5 || told > 12 {
		t.Errorf("800 MB allocated, some 74 live: %d cycles of the whole, want 5 to 12", told)
	}
	if n := figure("/gc/cycles/total:gc-cycles") - before; n != 0 {
		t.Errorf("%d cycles of Go's were asked for with nothing known dead", n)
	}
	if !alive() {
		t.Error("the tree was collected before it was told of")
	}

	Dropped(60 * mb)
	// The tree is not asked for while the cycle runs: a weak pointer read
	// during the marking marks what it points to.
	for Collecting() {
		time.Sleep(time.Millisecond)
	}
	if n := figure("/gc/cycles/total:gc-cycles") - before; n != 1 {
		t.Errorf("%d cycles of Go's for one tree, want 1", n)
	}
	if alive() {
		t.Error("the tree lies where it was, 60 MB of 64 known dead")
	}
}

// apart has f, which holds what Go's collector is to find dead, run on a goroutine
// of its own. The collector scans the frame of a goroutine that it stops amid a
// function, and what its registers held, for whatever may be an address: a test that
// ran on as its cycle began had kept its tree by a word that it no longer used, one
// run in five where the CPUs were crowded.
func apart(f func()) {
	done := make(chan struct{})
	go func() {
		defer close(done)
		f()
	}()
	<-done
}

// wipe clears the stack that the calls after it use, of what goroutines before this
// one left there.
//
//go:noinline
func wipe() {
	var words [1 << 10]uintptr
	for i := range words {
		words[i] = uintptr(i & 1)
	}
	runtime.KeepAlive(&words)
}

// TestDroppedWhileMarkingIsCollected: what dies while a cycle that was asked for runs,
// which has marked it, is found by one that follows, though nobody tells or asks for
// anything more.
func TestDroppedWhileMarkingIsCollected(t *testing.T) {
	// Serial: Go's collections
	for name, tell := range map[string]func(uint64){"dropped": Dropped, "given back": GivenBack} {
		t.Run(name, func(t *testing.T) {
			// Serial: Go's collections
			runtime.GC()
			type payload [64 * mb]byte
			p := new(payload)
			freed, under, told := make(chan struct{}), make(chan struct{}), make(chan struct{})
			runtime.AddCleanup(p, func(freed chan struct{}) { close(freed) }, freed)
			alive := p
			// The payload brings a cycle of Go's own, which is to be over: one that ends
			// after the request below has the pace take what is told then for dead already,
			// and find the payload alive.
			runtime.GC()
			for !Collect(func() {
				close(under)
				<-told
				runtime.GC() // which finds the payload alive
				runtime.KeepAlive(alive)
				alive = nil
			}, nil) {
				runtime.Gosched()
			}
			<-under
			tell(uint64(len(p)))
			pace.mu.Lock()
			late := pace.late
			pace.mu.Unlock()
			if late != uint64(len(p)) {
				t.Errorf("%d bytes told while a cycle asked for had not marked, want %d", late, len(p))
			}
			p = nil
			close(told)
			select {
			case <-freed:
			case <-time.After(20 * time.Second):
				t.Fatal("64 MB that died while a cycle ran are on Go's heap still")
			}
		})
	}
}

// TestGivenBackIsReleased has the system given back at once what a runtime that
// is to be left unused kept on Go's heap.
func TestGivenBackIsReleased(t *testing.T) {
	// Serial: Go's collections
	s := []metrics.Sample{{Name: "/gc/gogc:percent"}, {Name: "/memory/classes/heap/objects:bytes"},
		{Name: "/memory/classes/heap/free:bytes"}, {Name: "/memory/classes/heap/unused:bytes"}}
	metrics.Read(s)
	if s[0].Value.Uint64() == math.MaxUint64 {
		t.Skip("Go's collector is off")
	}
	wipe()
	apart(func() {
		kept := make([][]byte, 1000)
		for i := range kept {
			kept[i] = make([]byte, 64<<10)
			kept[i][0] = 1
		}
		runtime.GC()
		runtime.KeepAlive(kept)
	})
	GivenBack(1000 * 64 << 10)
	for Collecting() {
		time.Sleep(time.Millisecond)
	}
	metrics.Read(s)
	if n := s[1].Value.Uint64() + s[2].Value.Uint64() + s[3].Value.Uint64(); n > 16*mb {
		t.Errorf("Go's heap has %d MB of the system's once 62 of them are given back", n/mb)
	}
}

// TestGrownHeapsAskForACycle has heaps grow, and Go's collector asked for a
// cycle where they may be garbage by now: not while a host's call is in them,
// however much they come to hold, and once for one that is kept.
func TestGrownHeapsAskForACycle(t *testing.T) {
	// Serial: Go's collections
	s := []metrics.Sample{{Name: "/gc/gogc:percent"}, {Name: "/gc/cycles/total:gc-cycles"}, {Name: "/gc/heap/live:bytes"}}
	metrics.Read(s)
	if s[0].Value.Uint64() == math.MaxUint64 {
		t.Skip("Go's collector is off")
	}
	cycles := func() uint64 {
		for Collecting() {
			time.Sleep(time.Millisecond)
		}
		metrics.Read(s)
		return s[1].Value.Uint64()
	}
	// The first look after a cycle takes what a heap has for what it had as that was over, and
	// a heap has none while another has the lock, as who notes the cycle's end has (Holds). So
	// each is waited for here, and what is taken from then on has come since.
	holds := func(h *Heap, n, taken uint64) {
		h.Holds(n, taken)
		if moved.Load() >= step {
			pace.mu.Lock()
			h.settle()
		}
	}
	runtime.GC()
	start := cycles()
	enough := (s[2].Value.Uint64()*s[0].Value.Uint64()/100 + goMinHeap) * 4

	// Four that are worked in, and one whose own growth has it look.
	var heaps []*Heap
	for range 4 {
		h := NewHeap()
		defer h.Close()
		h.Entered()
		heaps = append(heaps, h)
	}
	for n := range uint64(16) {
		for _, h := range heaps {
			holds(h, (n+1)*enough/16, (n+1)*enough/16)
		}
	}
	if n := cycles() - start; n != 0 {
		t.Errorf("heaps that are worked in asked for %d cycles", n)
	}

	// Left, they may have been dropped: the next that grows has them looked
	// at. The cycle finds them alive, and nothing asks for them again.
	for _, h := range heaps {
		h.Left()
	}
	last := NewHeap()
	defer last.Close()
	for n := range uint64(8) {
		holds(last, (n+1)*step, (n+1)*step)
		if n == 0 {
			if n := cycles() - start; n != 1 {
				t.Fatalf("four heaps that nobody works in, of %d MB each, asked for %d cycles, want 1", enough>>20, n)
			}
		}
	}
	if n := cycles() - start; n != 1 {
		t.Errorf("heaps that are kept asked for %d cycles more", n-1)
	}

	// What counts is what a heap has taken, however little of it is memory: it is of
	// what the process runs out of first. It is kept, and nothing asks for more.
	taker := NewHeap()
	defer taker.Close()
	start = cycles()
	holds(taker, step, 32*enough)
	for n := range uint64(8) {
		holds(last, (n+9)*step, (n+9)*step)
	}
	if n := cycles() - start; n != 1 {
		t.Errorf("one that has taken %d MB asked for %d cycles, want 1", 32*enough>>20, n)
	}

	// A closed one is gone.
	h := NewHeap()
	holds(h, 16*enough, 16*enough)
	h.Close()
	h.Close()
	before := cycles()
	holds(last, 16*step, 16*step)
	if n := cycles() - before; n != 0 {
		t.Errorf("a closed heap asked for %d cycles", n)
	}
}

// TestFoundAsksForACycle: what a heap's own collection found alive that was not at
// Go's last cycle asks for one, while a host's call is in it too, but only where the
// host was given a value since, and once for what is kept.
func TestFoundAsksForACycle(t *testing.T) {
	// Serial: Go's collections
	s := []metrics.Sample{{Name: "/gc/gogc:percent"}, {Name: "/gc/cycles/total:gc-cycles"}, {Name: "/gc/heap/live:bytes"}}
	metrics.Read(s)
	if s[0].Value.Uint64() == math.MaxUint64 {
		t.Skip("Go's collector is off")
	}
	cycles := func() uint64 {
		for Collecting() {
			time.Sleep(time.Millisecond)
		}
		metrics.Read(s)
		return s[1].Value.Uint64()
	}
	runtime.GC()
	start := cycles()
	enough := (s[2].Value.Uint64()*s[0].Value.Uint64()/100 + goMinHeap) * 4
	h := NewHeap()
	defer h.Close()
	h.Entered()
	h.Holds(enough, enough)
	h.Found(0, 0, 0)
	for _, c := range []struct {
		what         string
		alive, given uint64
		want         uint64
	}{
		{"grown, with nothing given to the host", enough, 0, 0},
		{"grown, with a value given", enough, 1, 1},
		{"no more alive, with more values given", enough, 50, 1},
		{"a little more alive", enough + step, 60, 1},
		{"grown by as much again", 3 * enough, 70, 2},
	} {
		h.Holds(c.alive, c.alive)
		h.Found(c.alive, c.alive, c.given)
		if n := cycles() - start; n != c.want {
			t.Errorf("%s: %d cycles by now, want %d", c.what, n, c.want)
		}
	}
}

// TestFoundWhileACycleRuns: what a heap finds alive once a cycle that was asked for has
// begun is none that cycle speaks of, so that one more follows -- one, however often it was
// due -- though nobody tells or asks for anything more. Where the heap is the first to see
// that the cycle has ended, by what it finds, that counts for the next as well. With no
// value given to the host since, there is none.
func TestFoundWhileACycleRuns(t *testing.T) {
	// Serial: Go's collections
	s := []metrics.Sample{{Name: "/gc/gogc:percent"}, {Name: "/gc/cycles/total:gc-cycles"}, {Name: "/gc/heap/live:bytes"}}
	metrics.Read(s)
	if s[0].Value.Uint64() == math.MaxUint64 {
		t.Skip("Go's collector is off")
	}
	// One that has ended is under way no more a moment before the one that was due by then
	// is asked for, which is done with the lock (ended).
	busy := func() bool {
		pace.mu.Lock()
		defer pace.mu.Unlock()
		return Collecting() || pace.waits
	}
	cycles := func() uint64 {
		for end := time.Now().Add(20 * time.Second); busy() && time.Now().Before(end); {
			time.Sleep(time.Millisecond)
		}
		metrics.Read(s)
		return s[1].Value.Uint64()
	}
	for _, c := range []struct {
		name  string
		given uint64 // since the cycle began
		after bool   // found once it has ended, and not while it runs
		want  uint64
	}{
		{"while it runs", 9, false, 2},
		{"while it runs, with nothing given", 0, false, 1},
		{"after it", 9, true, 2},
		{"after it, with nothing given", 0, true, 1},
	} {
		t.Run(c.name, func(t *testing.T) {
			// Serial: Go's collections
			runtime.GC()
			quiet(t)
			metrics.Read(s)
			enough := (s[2].Value.Uint64()*s[0].Value.Uint64()/100 + goMinHeap) * 4
			h := NewHeap()
			defer h.Close()
			h.Found(0, 0, 1)
			start := cycles()
			under, found := make(chan struct{}), make(chan struct{})
			if !Collect(func() {
				close(under)
				<-found
				runtime.GC()
			}, nil) {
				t.Fatal("a cycle is under way")
			}
			<-under
			find := func() {
				for range 3 {
					h.Found(enough, enough, 1+c.given)
				}
			}
			if !c.after {
				find()
			}
			close(found)
			if n := cycles() - start; c.after && n != 1 {
				t.Fatalf("%d cycles before anything was found, want 1", n)
			}
			if c.after {
				find()
			}
			if n := cycles() - start; n != c.want {
				t.Errorf("%d cycles, want %d", n, c.want)
			}
		})
	}
}

// TestCyclesRestNearTheLimit: near the limit the host has set, where one is due at each
// look, a cycle that has marked has no other asked for before as long has passed as that
// took, neither as it ends nor at the looks that follow, what a heap found alive while it
// ran being among it. Nor is one asked for beside it while it sweeps, which is not counted
// with what it took.
func TestCyclesRestNearTheLimit(t *testing.T) {
	// Serial: Go's collections, and its memory limit
	for _, c := range []struct {
		name   string
		marked bool
	}{{"found as it marks", false}, {"found as it sweeps", true}} {
		t.Run(c.name, func(t *testing.T) {
			// Serial: as the test
			restNearTheLimit(t, c.marked)
		})
	}
}

// restNearTheLimit is TestCyclesRestNearTheLimit with what is due found before the cycle
// has marked, or once it has.
func restNearTheLimit(t *testing.T, marked bool) {
	const limit = 1 << 40
	defer debug.SetMemoryLimit(debug.SetMemoryLimit(limit))
	runtime.GC()
	for Collecting() {
		time.Sleep(time.Millisecond)
	}
	h := NewHeap()
	defer h.Close()
	kept, grown := uint64(limit/16*14), uint64(limit/16*2)
	h.Holds(limit, limit)
	h.Found(kept, kept, 1)
	for Collecting() { // the first look near the limit may have asked for one
		time.Sleep(time.Millisecond)
	}
	const took = 200 * time.Millisecond
	under, found := make(chan struct{}), make(chan struct{})
	before := int64(spanclock.Now())
	for !Collect(func() {
		if !marked {
			close(under)
		}
		time.Sleep(took) // as if it marked for so long
		runtime.GC()
		if marked {
			close(under)
			<-found
			time.Sleep(took / 4)
		}
	}, nil) {
		runtime.Gosched()
	}
	<-under
	begun := Begun() // with it
	find := func() {
		if !h.Look(0, 0, true) {
			t.Fatal("the process is not near its limit")
		}
		h.Found(kept+grown, kept+grown, 9)
	}
	find()
	seen := int64(spanclock.Now())
	ended := time.Now() // of the mark
	close(found)
	for Collecting() {
		if time.Sleep(time.Millisecond); !marked {
			ended = time.Now()
		}
	}
	if until := rested.Load(); marked && until > seen+seen-before {
		t.Errorf("the rest ends %v after the mark was seen to have ended, want %v at most: the sweep is not of it",
			time.Duration(until-seen), time.Duration(seen-before))
	}
	looks := 0
	for Begun() == begun {
		find()
		looks++
		time.Sleep(time.Millisecond)
		if time.Since(ended) > 20*time.Second {
			t.Fatal("no cycle is asked for once that one is long over")
		}
	}
	if rest := time.Since(ended); rest < took*3/4 {
		t.Errorf("the next cycle began %v after one that took %v, and %d looks", rest, took, looks)
	}
}

// TestAsMuchAgainDoesNotRest: near the limit as much as was alive after the last cycle is
// due one, though the last asked for has marked and is not over yet, nor is its rest.
func TestAsMuchAgainDoesNotRest(t *testing.T) {
	// Serial: Go's collections, and its memory limit
	for range 5 {
		if asMuchAgain(t) {
			return
		}
	}
	t.Fatal("no look was made before the rest was over, in 5 tries")
}

// asMuchAgain is a try of TestAsMuchAgainDoesNotRest. It reports false where the process stood
// still for so long that the rest was over before a look at what is due was done with, which
// says nothing.
func asMuchAgain(t *testing.T) bool {
	const limit = 1 << 40
	defer debug.SetMemoryLimit(debug.SetMemoryLimit(limit))
	runtime.GC()
	for Collecting() { // the try before, or another test
		time.Sleep(time.Millisecond)
	}
	h := NewHeap()
	defer h.Close()
	h.Holds(limit, limit)
	h.Found(limit/16*6, limit/16*6, 1)
	for Collecting() { // the first look near the limit may have asked for one
		time.Sleep(time.Millisecond)
	}
	marked, over := make(chan struct{}), make(chan struct{})
	defer close(over)
	for !Collect(func() {
		time.Sleep(500 * time.Millisecond) // as if it marked for so long
		runtime.GC()
		close(marked)
		<-over
	}, nil) {
		runtime.Gosched()
	}
	<-marked
	begun := Begun() // with it
	g, until := read(), rested.Load()
	for looked := false; Begun() == begun; time.Sleep(time.Millisecond) {
		h.Look(0, 0, true)
		h.Found(limit/16*13, limit/16*13, 9)
		if int64(spanclock.Now()) < until {
			looked = true
		} else if looked {
			t.Fatal("none is asked for before the rest is over")
		} else {
			return false
		}
	}
	if !g.tired {
		t.Error("the last cycle has marked and sweeps, and there is no rest")
	}
	if !Collecting() {
		t.Error("the one before was over")
	}
	return true
}

// TestBesideCountsForTheLimit: what neither Go nor a heap counts brings a cycle near the
// limit, and where the host has set none is not asked for.
func TestBesideCountsForTheLimit(t *testing.T) {
	t.Parallel()
	asked := 0
	beside := func() uint64 { asked++; return 10 * mb }
	g := limited(figuresOf(0, 50*mb, 50*mb, math.MaxUint64), 60*mb)
	p := pacer{all: 85 * mb, grown: 80 * mb, held: 5 * mb}
	if p.look(g); p.near {
		t.Fatal("145 MB are near a limit of 160")
	}
	g.memory = withBeside(g.memory, g.limit, beside)
	if _, due := p.look(g); !p.near || !due {
		t.Errorf("155 MB of 160: near %v, a cycle due %v", p.near, due)
	}
	if got := withBeside(60*mb, math.MaxInt64, beside); got != 60*mb || asked != 1 {
		t.Errorf("without a limit %d MB count, asked %d times", got/mb, asked-1)
	}
	if got := withBeside(60*mb, 160*mb, nil); got != 60*mb {
		t.Errorf("%d MB count where there is nothing beside", got/mb)
	}
}

// withNoCycle does f, again where a cycle of Go's ended meanwhile: what f reads of Go's heap
// before that and after is not of the same. Ten times at most, should f have them asked for.
func withNoCycle(f func()) {
	s := []metrics.Sample{{Name: "/gc/cycles/total:gc-cycles"}}
	ended := uint64(math.MaxUint64)
	for range 10 {
		metrics.Read(s)
		if s[0].Value.Uint64() == ended {
			return
		}
		ended = s[0].Value.Uint64()
		f()
	}
}

// TestGoalOfWhatMayBeDropped: what of Go's heap may have been dropped is told of all engine
// heaps together, and is not taken for alive; one that is closed has none.
func TestGoalOfWhatMayBeDropped(t *testing.T) {
	// Serial: the sums are the process's, and it forces a collection (runtime.GC).
	percent := []metrics.Sample{{Name: "/gc/gogc:percent"}}
	if metrics.Read(percent); percent[0].Value.Uint64() == math.MaxUint64 {
		t.Skip("Go's collector is off")
	}
	of := func(n uint64) uint64 { return mulPercent64(n, percent[0].Value.Uint64()) }
	alive := make([]byte, 64*mb)
	quiet(t)
	for range 2 { // the second forgets what was told while the first marked
		runtime.GC()
		Dropped(0)
	}
	if n := Goal(0, 0); n < of(64*mb) {
		t.Errorf("the goal is %d with 64 MB alive on Go's heap, want %d at least", n, of(64*mb))
	}
	var n, all uint64
	withNoCycle(func() { n, all = Goal(0, 32*mb), Goal(0, 0) })
	if n > all-of(31*mb) {
		t.Errorf("the goal is %d where its caller may have dropped 32 MB there, and %d where nothing", n, all)
	}
	a, b := NewHeap(), NewHeap()
	was := a.MayBeDropped(0)
	a.MayBeDropped(30 << 20)
	if n := b.MayBeDropped(5<<20) - was; n != 35<<20 {
		t.Errorf("%d MB may have been dropped of both, want 35", n>>20)
	}
	if n := a.MayBeDropped(1<<50) - was; n != 1<<50+5<<20 {
		t.Errorf("%d may have been dropped once a has more, want %d", n, uint64(1<<50+5<<20))
	}
	if n := Goal(0, 0); n != of(goMinHeap) {
		t.Errorf("the goal is %d where all on Go's heap may have been dropped, want %d", n, of(goMinHeap))
	}
	if n := Goal(100<<20, 0); n != of(100<<20) {
		t.Errorf("the goal is %d with 100 MB known to be alive, want %d", n, of(100<<20))
	}
	a.Close()
	a.Close()
	if n := b.MayBeDropped(0); n != was {
		t.Errorf("%d may have been dropped of heaps that have nothing, want %d", n, was)
	}
	b.Close()
	withNoCycle(func() {
		Dropped(0) // forgets what was told before the last cycle
		all = Goal(0, 0)
		Dropped(16 * mb) // of 64 alive, for which no cycle is due
		n = Goal(0, 0)
	})
	if n > all-of(15*mb) {
		t.Errorf("the goal is %d, and was %d before 16 MB of Go's heap died", n, all)
	}
	runtime.GC()
	Dropped(0) // forgets that, a cycle having ended since
	if n := Goal(0, 0); n < of(64*mb) {
		t.Errorf("the goal is %d after a cycle that found 64 MB alive, want %d at least", n, of(64*mb))
	}
	runtime.KeepAlive(alive)
}

// TestCollectOneAtATime has a second cycle refused while one is under way.
func TestCollectOneAtATime(t *testing.T) {
	// Serial: the one cycle asked for is the process's
	quiet(t) // of what a test before this one had asked for,
	Dropped(0)
	quiet(t) // and of what was due after that
	hold, ended := make(chan bool), make(chan bool)
	if !Collect(func() { <-hold }, func() { ended <- true }) {
		t.Fatal("no cycle under way, and one refused")
	}
	if !Collecting() || Collect(func() { t.Error("a second cycle ran") }, nil) {
		t.Error("a second cycle was let run beside the first")
	}
	hold <- true
	<-ended
	for Collecting() {
		time.Sleep(time.Millisecond)
	}
	if !Collect(func() {}, func() { ended <- true }) {
		t.Error("a cycle refused, the one before it over")
	}
	<-ended
}

// TestNextWhileTheLastSweeps: the next cycle may be asked for once the one under way has
// marked, and no third before the first of the two is over.
func TestNextWhileTheLastSweeps(t *testing.T) {
	// Serial: Go's collections
	quiet(t)
	h := NewHeap()
	defer h.Close()
	mark, marked, swept := make(chan struct{}), make(chan struct{}), make(chan struct{})
	never := func() { t.Error("a cycle too many was run") }
	if !h.Next(func() { <-mark; runtime.GC(); close(marked); <-swept }, nil) {
		t.Fatal("none is begun though none is under way")
	}
	if h.Next(never, nil) {
		t.Error("a second is begun before the first has marked")
	}
	close(mark)
	<-marked
	marks.Store(true)
	if h.Next(never, nil) {
		t.Error("a second is begun while another of Go's marks")
	}
	marks.Store(false)
	release := Hold()
	if h.Next(never, nil) {
		t.Error("a second is begun while cycles are held off")
	}
	release()
	second, told := make(chan struct{}), make(chan struct{})
	for !h.Next(func() { runtime.GC(); <-second }, func() { close(told) }) {
		runtime.Gosched() // one of Go's own may mark
	}
	for Marking() {
		runtime.Gosched()
	}
	if h.Next(never, nil) {
		t.Error("a third is begun while the first two sweep")
	}
	close(second)
	<-told
	close(swept)
	quiet(t)
}

// TestHoldBeginsNone has no cycle begun that is asked for while one hold is left, one
// beside the last among them.
func TestHoldBeginsNone(t *testing.T) {
	// Serial: the cycles asked for are the process's
	h := NewHeap()
	defer h.Close()
	for Collecting() {
		time.Sleep(time.Millisecond)
	}
	ran := func() { t.Error("a cycle ran that was asked for while one was held off") }
	one, other := Hold(), Hold()
	one()
	one()
	if Collect(ran, nil) || second(ran, nil) != nil || h.Next(ran, nil) || Collecting() {
		t.Error("a cycle began while one was held off")
	}
	other()
	ended := make(chan bool)
	if !Collect(func() {}, func() { ended <- true }) {
		t.Fatal("a cycle refused that nothing holds off")
	}
	<-ended
}

// TestPacerOverflow guards addSat64, mulPercent64, and pacer.look against
// uint64 wrap for extreme GOGC values and near-MaxUint64 memory figures.
func TestPacerOverflow(t *testing.T) {
	t.Parallel()
	if got := addSat64(math.MaxUint64-5, 10); got != math.MaxUint64 {
		t.Fatalf("addSat64 wrapped to %d", got)
	}
	if got := mulPercent64(100*mb, math.MaxUint64-1); got != math.MaxUint64 {
		t.Fatalf("mulPercent64 wrapped to %d", got)
	}
	if got := mulPercent64(100*mb, 50); got != 50*mb {
		t.Fatalf("mulPercent64(100MB, 50) = %d, want %d", got, 50*mb)
	}
	// Extreme percent must not wrap the goal below live and trigger a cycle.
	for _, pct := range []uint64{math.MaxUint64 - 1, math.MaxUint64 / 2} {
		p := pacer{cycles: 1, goWhole: 10 * mb, dropped: 5 * mb, grown: 5 * mb}
		g := figuresOf(1, 10*mb, 10*mb, pct)
		if whole, due := p.look(g); whole || due {
			t.Fatalf("pct=%d: whole=%v due=%v, want both false", pct, whole, due)
		}
	}
	// Huge g.memory + p.all must saturate to near=true without wrapping below limit.
	p := pacer{cycles: 1, goWhole: 10 * mb, all: math.MaxUint64 - 10}
	g := limited(figuresOf(1, 10*mb, 10*mb, 100), 100)
	p.look(g)
	if !p.near {
		t.Fatal("saturated g.memory + p.all did not set p.near")
	}
}

// BenchmarkLook is what a look at Go's figures costs the script's thread.
func BenchmarkLook(b *testing.B) {
	h := NewHeap()
	defer h.Close()
	for b.Loop() {
		h.Look(0, 0, true)
	}
}

// Once the process is still, what is dead on Go's heap goes back to the system; while
// it allocates, and where Go's collector is off, no cycle is asked for.
func TestIdleProcessGivesBack(t *testing.T) {
	// Serial: forces collections, in its children.
	const child = "QUICKJS_TEST_IDLE_PROCESS"
	if percent := os.Getenv(child); percent != "" {
		idleProcess(t, percent)
		return
	}
	// Go makes no cycle for the 54 MB of the child: its goal is 160. At 1000 it was
	// 40, and the cycle for that was at times counted only once the child had begun.
	for _, percent := range []string{"4000", "off"} {
		t.Run("GOGC="+percent, func(t *testing.T) {
			t.Parallel()
			cmd := exec.Command(os.Args[0], "-test.run=^TestIdleProcessGivesBack$", "-test.count=1")
			cmd.Env = append(os.Environ(), child+"="+percent, "GOGC="+percent, "GOMEMLIMIT=off", "GODEBUG=")
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("%v\n%s", err, out)
			}
		})
	}
}

var idleSink []byte

// idleProcess is TestIdleProcessGivesBack in a process of its own.
func idleProcess(t *testing.T, percent string) {
	stats := func() (m runtime.MemStats) {
		runtime.ReadMemStats(&m)
		return m
	}
	garbage := func() {
		for range 48 {
			idleSink = make([]byte, mb)
		}
		idleSink = nil
	}
	runtime.GC()
	garbage()
	before := stats()
	Idle(0)
	for range 3 {
		time.Sleep(idleWait / 2)
		idleSink = make([]byte, 2*mb)
	}
	if n := stats().NumGC - before.NumGC; n != 0 {
		t.Errorf("%d cycles while the process allocates", n)
	}
	Idle(0)
	Idle(0)
	time.Sleep(idleWait / 2)
	if n := stats().NumGC - before.NumGC; n != 0 {
		t.Errorf("%d cycles before it is known that the process is still", n)
	}
	if percent == "off" {
		time.Sleep(idleWait)
		if n := stats().NumGC - before.NumGC; n != 0 {
			t.Errorf("%d cycles where the collector is off", n)
		}
		return
	}
	for end := time.Now().Add(20 * time.Second); stats().HeapReleased < before.HeapReleased+24*mb; time.Sleep(10 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatalf("%d MB given back, of 48 that are dead", (stats().HeapReleased-before.HeapReleased)/mb)
		}
	}
	before = stats()
	Idle(0)
	time.Sleep(idleWait * 3 / 2)
	if n := stats().NumGC - before.NumGC; n != 0 {
		t.Errorf("%d cycles for another heap in the same spell", n)
	}
}

func TestIdleDue(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name                                  string
		live, objects, scan, percent, dropped uint64
		want                                  bool
	}{
		{"half as much again", 40 * mb, 60 * mb, 40 * mb, 100, 0, true},
		{"a tenth", 40 * mb, 44 * mb, 40 * mb, 100, 0, false},
		{"a small heap", mb, 4 * mb, mb, 100, 0, false},
		{"much of a small heap", mb, 6 * mb, mb, 100, 0, true},
		{"the collector is off", 40 * mb, 80 * mb, 40 * mb, math.MaxUint64, 0, false},
		{"much to scan", 2048 * mb, 4000 * mb, 2000 * mb, 100, 0, false},
		{"much with no pointers", 2048 * mb, 4000 * mb, 100 * mb, 100, 0, true},
		{"values of a heap", 40 * mb, 41 * mb, 40 * mb, 100, 20 * mb, true},
		{"small values of a heap", 40 * mb, 41 * mb, 40 * mb, 100, 2 * mb, false},
		{"less than was alive", 40 * mb, 30 * mb, 40 * mb, 100, 0, false},
	} {
		if got := idleDue(c.live, c.objects, c.scan, c.percent, c.dropped); got != c.want {
			t.Errorf("%s: %v, want %v", c.name, got, c.want)
		}
	}
}

// A heap whose runtime Go's collector has found dropped ends as another looks first after
// that cycle, on the goroutine that does or one that it starts, and is asked no more:
// neither the cycle's sweep nor a cleanup is waited for. One that is kept is asked once a
// cycle.
func TestDroppedHeapEndsAtTheNextLook(t *testing.T) {
	// Serial: runs collections, and sets GOMAXPROCS.
	for _, procs := range []int{1, 4} {
		t.Run(fmt.Sprint(procs, " CPUs"), func(t *testing.T) {
			// Serial: as above.
			defer runtime.GOMAXPROCS(runtime.GOMAXPROCS(procs))
			var asked [2]int // under pace's lock
			var gone bool
			ended := make(chan int, 4)
			var heaps [2]*Heap
			for i := range heaps {
				h := NewHeapOf(func(*Heap) (func() bool, func() bool) {
					return func() bool { asked[i]++; return i == 0 && gone }, func() bool { ended <- i; return false }
				})
				defer h.Close()
				heaps[i] = h
			}
			look := looker(t)
			looks := func() (n [2]int, cycles uint32) {
				look()
				pace.mu.Lock()
				defer pace.mu.Unlock()
				var m runtime.MemStats
				runtime.ReadMemStats(&m)
				return asked, m.NumGC
			}
			runtime.GC()
			if n, _ := looks(); n[0] == 0 || n[1] == 0 || len(ended) != 0 {
				t.Errorf("after a cycle that found nothing, asked %v and %d ended", n, len(ended))
			}
			pace.mu.Lock()
			gone = true
			pace.mu.Unlock()
			runtime.GC()
			was, cycles := looks()
			if procs == 1 && len(ended) == 0 {
				t.Fatal("the dropped one has not ended with the look")
			}
			if i := <-ended; i != 0 {
				t.Fatal("the kept one ended")
			}
			// Another cycle may have run, of one asked for by an earlier test.
			if n, c := looks(); n != was && c == cycles {
				t.Errorf("asked %v by a look with no cycle since the last, %v before it", n, was)
			}
			runtime.GC()
			if n, _ := looks(); n[0] != was[0] || n[1] == was[1] || len(ended) != 0 {
				t.Errorf("asked %v after another cycle, %v before it, and %d ended: want the kept one asked alone", n, was, len(ended))
			}
		})
	}
}

// looker is a look of a heap that is alive.
func looker(t *testing.T) func() {
	h := NewHeap()
	t.Cleanup(h.Close)
	return func() { pace.mu.Lock(); h.settle() }
}

// On one CPU a look gives back what dropped runtimes have for a millisecond, and the next
// goes on, with no cycle between. They count for nothing from the first on.
func TestDroppedHeapsEndOverLooks(t *testing.T) {
	// Serial: runs collections, and sets GOMAXPROCS.
	defer runtime.GOMAXPROCS(runtime.GOMAXPROCS(1))
	const heaps, parts, part = 6, 5, endMost / 4
	var gone bool // under pace's lock
	calls, asked := 0, 0
	for range heaps {
		left := parts
		h := NewHeapOf(func(*Heap) (func() bool, func() bool) {
			return func() bool { asked++; return gone }, func() bool {
				for start := spanclock.Now(); spanclock.Now()-start < part; {
				}
				calls++
				left--
				return left > 0
			}
		})
		defer h.Close()
		h.holds.Store(64 << 20)
	}
	look := looker(t)
	look()
	if all := pace.all; all < heaps*64<<20 {
		t.Fatalf("the heaps hold %d MB", all>>20)
	}
	pace.mu.Lock()
	gone, asked = true, 0
	pace.mu.Unlock()
	runtime.GC()
	looks := 0
	for was := 0; calls < heaps*parts; was = calls {
		look()
		looks++
		if n := calls - was; n == 0 || n > int(endMost/part) {
			t.Fatalf("look %d gave back %d parts, each of %v", looks, n, part)
		}
		if all := pace.all; all >= 64<<20 {
			t.Fatalf("%d MB held at look %d by heaps that were dropped", all>>20, looks)
		}
	}
	if asked != heaps {
		t.Errorf("asked %d times, for %d heaps", asked, heaps)
	}
	look()
	if calls != heaps*parts {
		t.Errorf("%d parts given back, of %d", calls, heaps*parts)
	}
}

// A cycle asked for begins at once where there is no other CPU to take it up, and who
// asked goes on then: before others that want the CPU, each of which would have it for
// ten milliseconds.
func TestLetBeginOnOneCPU(t *testing.T) {
	// Serial: sets GOMAXPROCS.
	defer runtime.GOMAXPROCS(runtime.GOMAXPROCS(1))
	var others atomic.Uint64
	stop := make(chan struct{})
	defer close(stop)
	for range 2 {
		go func() {
			for {
				select {
				case <-stop:
					return
				default:
					others.Add(1)
				}
			}
		}()
	}
	const rounds = 20
	round := func() (first bool) {
		release := make(chan struct{})
		defer close(release)
		var ran atomic.Bool
		var began <-chan struct{}
		for began == nil {
			if began = begin(func() { ran.Store(true); <-release }, nil); began == nil {
				runtime.Gosched() // another's, or the last one's end
			}
		}
		was := others.Load()
		letBegin(began)
		return others.Load() == was && ran.Load()
	}
	// Go's scheduler looks to all that wait now and then, and stops who has had its ten
	// milliseconds. With the race detector it has the goroutine made or woken last go
	// behind the others half of the time, at random (runtime.randomizeScheduler).
	want := rounds * 3 / 4
	if raceDetector {
		want = rounds / 10
	}
	// The ten milliseconds are of the clock, and may go by while the system has another
	// process run: where it often does, most rounds say nothing. The best of some counts,
	// which are none of them any good where the others go first.
	var firsts []int
	for range 10 {
		first := 0
		for range rounds {
			if round() {
				first++
			}
		}
		if firsts = append(firsts, first); first >= want {
			return
		}
	}
	t.Errorf("the cycle began, and who asked went on, before the others ran, in %v of %d rounds, want %d", firsts, rounds, want)
}

// raceDetector is whether the test runs with it.
var raceDetector bool

// What is waited for is the goroutine of the cycle asked for, not of another that somebody
// asked for since, which on one CPU runs first.
func TestLetBeginWaitsForItsOwn(t *testing.T) {
	// Serial: sets GOMAXPROCS.
	defer runtime.GOMAXPROCS(runtime.GOMAXPROCS(1))
	for range 20 {
		var ran atomic.Bool
		var began <-chan struct{}
		for began == nil {
			if began = begin(func() { ran.Store(true) }, nil); began == nil {
				runtime.Gosched() // the last one's end
			}
		}
		other := another(func() {}, nil) // second asks that the first has marked
		letBegin(began)
		if !ran.Load() {
			t.Fatal("the cycle asked for had not begun")
		}
		<-other
	}
}

// TestRun: a cycle run where the caller stands is none of the host's, and there is none
// under a Hold, nor on a goroutine of Go's that runs cleanups or finalizers.
func TestRun(t *testing.T) {
	// Serial: runs cycles of Go's collector and counts them.
	quiet(t) // of what a test before this one had asked for, which may have one with it,
	Dropped(0)
	quiet(t) // and of what was due after that
	cycles := func() uint64 { all, _ := ran(); return all }
	host, was := HostCycles(), cycles()
	if !Run() || cycles() == was {
		t.Error("none was run")
	}
	if n := HostCycles() - host; n != 0 {
		t.Errorf("%d cycles are taken for the host's", n)
	}
	refused := func(where string) {
		t.Helper()
		was := cycles()
		if Run() || cycles() != was {
			t.Errorf("one was run %s", where)
		}
	}
	release := Hold()
	refused("under a hold")
	release()

	on := make(chan bool)
	runtime.AddCleanup(new([4]uint64), func(int) { on <- Run() }, 0)
	runtime.SetFinalizer(new([4]uint64), func(*[4]uint64) { on <- Run() })
	runtime.GC()
	for range 2 {
		select {
		case ran := <-on:
			if ran {
				t.Error("one was run on a goroutine that runs cleanups or finalizers")
			}
		case <-time.After(time.Minute):
			t.Fatal("neither a cleanup nor a finalizer was called")
		}
	}
	if OnCleanup() {
		t.Error("the test's goroutine is taken for one that runs cleanups")
	}
	if !Run() {
		t.Error("none was run once all that is over")
	}
}

// TestUnlocked: where the tests look, a lock that is let go of is waited for, and one that
// is not panics with its name.
func TestUnlocked(t *testing.T) {
	// Serial: how long is waited for a lock is the process's.
	defer CheckLocks(CheckLocks(time.Minute))
	var mu sync.Mutex
	mu.Lock()
	time.AfterFunc(5*time.Millisecond, mu.Unlock)
	Unlocked("the test's", &mu)
	if !mu.TryLock() {
		t.Fatal("the lock is left locked")
	}
	CheckLocks(time.Millisecond)
	panics := func(of string, f func()) {
		t.Helper()
		defer func() {
			if s, _ := recover().(string); !strings.Contains(s, of+" is locked") {
				t.Errorf("panicked with %q, want that %s is locked", s, of)
			}
		}()
		f()
	}
	panics("the test's", func() { Unlocked("the test's", &mu) })
	own.mu.Lock()
	panics("gopace's own", func() { Run() })
	own.mu.Unlock()
	pace.mu.Lock()
	panics("gopace's pace", func() { Run() })
	pace.mu.Unlock()
	CheckLocks(0)
	Unlocked("the test's", &mu)
}
