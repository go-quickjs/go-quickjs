package gopace

import (
	"math"
	"os"
	"os/exec"
	"runtime"
	"runtime/metrics"
	"sync/atomic"
	"testing"
	"time"
	"weak"
)

const mb = 1 << 20

// figuresOf are Go's figures where the host has set no limit.
func figuresOf(cycles, live, objects, percent uint64) figures {
	return figures{cycles: cycles, live: live, objects: objects, percent: percent, memory: objects, limit: math.MaxInt64}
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
		waiting    bool // due for heaps dropped, or the limit
	}{
		{name: "nothing allocated", p: pacer{objects: 50 * mb}, g: figuresOf(0, 50*mb, 50*mb, 100)},
		{name: "the engine has allocated less than is live on both", p: pacer{alloc: 139 * mb, objects: 50 * mb, inUse: 90 * mb}, g: figuresOf(0, 50*mb, 50*mb, 100)},
		{name: "the engine has allocated what is live on both", p: pacer{alloc: 140 * mb, objects: 50 * mb, inUse: 90 * mb}, g: figuresOf(0, 50*mb, 50*mb, 100), whole: true},
		{name: "both together have", p: pacer{alloc: 100 * mb, objects: 50 * mb, inUse: 90 * mb}, g: figuresOf(0, 50*mb, 90*mb, 100), whole: true},
		{name: "half of it at GOGC=50", p: pacer{alloc: 70 * mb, objects: 50 * mb, inUse: 90 * mb}, g: figuresOf(0, 50*mb, 50*mb, 50), whole: true},
		{name: "Go has run a cycle since", p: pacer{alloc: 500 * mb, objects: 50 * mb, dropped: 40 * mb}, g: figuresOf(1, 50*mb, 50*mb, 100)},
		{name: "however much the engine allocates, nothing being dropped", p: pacer{alloc: 9000 * mb, objects: 50 * mb}, g: figuresOf(0, 50*mb, 99*mb, 100), whole: true},
		{name: "a little of what was live dropped", p: pacer{objects: 100 * mb, dropped: 10 * mb}, g: figuresOf(0, 100*mb, 170*mb, 100)},
		{name: "past the goal without it", p: pacer{objects: 100 * mb, dropped: 10 * mb}, g: figuresOf(0, 100*mb, 180*mb, 100), whole: false, due: true},
		{name: "half of what was live dropped", p: pacer{objects: 100 * mb, dropped: 50 * mb}, g: figuresOf(0, 100*mb, 100*mb, 100), due: true},
		{name: "more dropped than was live", p: pacer{objects: 100 * mb, dropped: 500 * mb}, g: figuresOf(0, 100*mb, 100*mb, 100), due: true},
		{name: "half of what is live told dead, the first look after a cycle", p: pacer{objects: 100 * mb, told: 50 * mb}, g: figuresOf(1, 100*mb, 100*mb, 100), due: true},
		{name: "half of what is live told dead before the last cycle had marked", p: pacer{objects: 100 * mb, dropped: 90 * mb, late: 50 * mb}, g: figuresOf(1, 100*mb, 100*mb, 100), due: true},
		{name: "a little of it, more before the cycle began", p: pacer{objects: 100 * mb, dropped: 90 * mb, late: 10 * mb}, g: figuresOf(1, 100*mb, 100*mb, 100)},
		{name: "a small heap", p: pacer{objects: 3 * mb, dropped: 3 * mb}, g: figuresOf(0, 3*mb, 3*mb, 100)},
		{name: "heaps grown by less than is live on both", p: pacer{objects: 300 * mb, held: 100 * mb, grown: 389 * mb}, g: figuresOf(0, 300*mb, 310*mb, 100)},
		{name: "by what is live on both, Go's with them", p: pacer{objects: 300 * mb, held: 100 * mb, grown: 390 * mb}, g: figuresOf(0, 300*mb, 310*mb, 100), due: true, waiting: true},
		{name: "by half of it at GOGC=50", p: pacer{objects: 300 * mb, held: 100 * mb, grown: 190 * mb}, g: figuresOf(0, 300*mb, 310*mb, 50), due: true, waiting: true},
		{name: "heaps grown in a small process", p: pacer{objects: mb, grown: 2 * mb}, g: figuresOf(0, mb, mb, 100)},
		{name: "in a small process, past Go's least", p: pacer{objects: mb, grown: 4 * mb}, g: figuresOf(0, mb, mb, 100), due: true, waiting: true},
		{name: "GOGC=off, heaps grown", p: pacer{objects: 100 * mb, grown: 9000 * mb}, g: figuresOf(0, 100*mb, 100*mb, off)},
		{name: "GOGC=off", p: pacer{alloc: 9000 * mb, objects: 100 * mb, dropped: 100 * mb}, g: figuresOf(0, 100*mb, 100*mb, off)},
		{name: "near the limit, little allocated", p: pacer{objects: 20 * mb, grown: 5 * mb, all: 100 * mb}, g: limited(figuresOf(0, 20*mb, 24*mb, off), 50*mb)},
		{name: "near the limit, heaps grown", p: pacer{objects: 20 * mb, grown: 6 * mb, all: 100 * mb}, g: limited(figuresOf(0, 20*mb, 24*mb, off), 50*mb), due: true, waiting: true},
		{name: "near the limit, allocated on Go's heap", p: pacer{objects: 20 * mb, all: 100 * mb}, g: limited(figuresOf(0, 20*mb, 30*mb, off), 50*mb), due: true, waiting: true},
		{name: "near the limit, the last cycle just over", p: pacer{objects: 20 * mb, grown: 90 * mb, held: 81 * mb, all: 100 * mb}, g: tired(limited(figuresOf(0, 20*mb, 30*mb, off), 50*mb))},
		{name: "near the limit, the last cycle just over, as much grown as it found alive", p: pacer{objects: 20 * mb, grown: 90 * mb, held: 80 * mb, all: 100 * mb}, g: tired(limited(figuresOf(0, 20*mb, 30*mb, off), 50*mb)), due: true, waiting: true},
		{name: "as much, not a sixteenth of the limit", p: pacer{objects: 2 * mb, grown: 9 * mb, all: 160 * mb}, g: tired(limited(figuresOf(0, 2*mb, 2*mb, off), 50*mb))},
		{name: "not near the limit", p: pacer{objects: 20 * mb, grown: 90 * mb, all: 99 * mb}, g: limited(figuresOf(0, 20*mb, 30*mb, off), 50*mb)},
		{name: "near the limit at GOGC=100", p: pacer{objects: 100 * mb, grown: 10 * mb, all: 50 * mb}, g: limited(figuresOf(0, 100*mb, 100*mb, 100), 110*mb), due: true, waiting: true},
	} {
		if whole, due := tc.p.look(tc.g); whole != tc.whole || due != tc.due {
			t.Errorf("%s: a cycle of the whole %v, one of Go's asked for %v, want %v and %v", tc.name, whole, due, tc.whole, tc.due)
		}
		if tc.p.waiting != tc.waiting {
			t.Errorf("%s: scripts wait for the cycle's sweep %v, want %v", tc.name, tc.p.waiting, tc.waiting)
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

	told := 0
	OnCycle(func() { told++ })
	h := NewHeap()
	defer h.Close()
	before := figure("/gc/cycles/total:gc-cycles")
	for i := range uint64(100) {
		h.Look((i+1)*8*mb, 10*mb, false)
	}
	if told < 5 || told > 12 {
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
			h.Holds((n + 1) * enough / 16)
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
		last.Holds((n + 1) * step)
		if n == 0 {
			if n := cycles() - start; n != 1 {
				t.Fatalf("four heaps that nobody works in, of %d MB each, asked for %d cycles, want 1", enough>>20, n)
			}
		}
	}
	if n := cycles() - start; n != 1 {
		t.Errorf("heaps that are kept asked for %d cycles more", n-1)
	}

	// A closed one is gone.
	h := NewHeap()
	h.Holds(16 * enough)
	h.Close()
	h.Close()
	before := cycles()
	last.Holds(16 * step)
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
	h.Holds(enough)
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
		h.Holds(c.alive)
		h.Found(c.alive, c.alive, c.given)
		if n := cycles() - start; n != c.want {
			t.Errorf("%s: %d cycles by now, want %d", c.what, n, c.want)
		}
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
	runtime.GC()
	if n := Goal(0); n < of(64*mb) {
		t.Errorf("the goal is %d with 64 MB alive on Go's heap, want %d at least", n, of(64*mb))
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
	if n := Goal(0); n != of(goMinHeap) {
		t.Errorf("the goal is %d where all on Go's heap may have been dropped, want %d", n, of(goMinHeap))
	}
	if n := Goal(100 << 20); n != of(100<<20) {
		t.Errorf("the goal is %d with 100 MB known to be alive, want %d", n, of(100<<20))
	}
	a.Close()
	a.Close()
	if n := b.MayBeDropped(0); n != was {
		t.Errorf("%d may have been dropped of heaps that have nothing, want %d", n, was)
	}
	b.Close()
	all := Goal(0)
	Dropped(16 * mb) // of 64 alive, for which no cycle is due
	if n := Goal(0); n > all-of(15*mb) {
		t.Errorf("the goal is %d, and was %d before 16 MB of Go's heap died", n, all)
	}
	runtime.GC()
	Dropped(0) // forgets that, a cycle having ended since
	if n := Goal(0); n < of(64*mb) {
		t.Errorf("the goal is %d after a cycle that found 64 MB alive, want %d at least", n, of(64*mb))
	}
	runtime.KeepAlive(alive)
}

// TestCollectOneAtATime has a second cycle refused while one is under way.
func TestCollectOneAtATime(t *testing.T) {
	// Serial: the one cycle asked for is the process's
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

// TestSoon pins when Go's next cycle is near: five eighths of the way from what
// its last one found live to the goal.
func TestSoon(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		g    figures
		soon bool
	}{
		{"just after a cycle", figuresOf(1, 100*mb, 100*mb, 100), false},
		{"halfway", figuresOf(1, 100*mb, 150*mb, 100), false},
		{"short of near", figuresOf(1, 100*mb, 162*mb, 100), false},
		{"near", figuresOf(1, 100*mb, 163*mb, 100), true},
		{"near at GOGC=50", figuresOf(1, 100*mb, 132*mb, 50), true},
		{"halfway at GOGC=200", figuresOf(1, 100*mb, 200*mb, 200), false},
		{"a small heap's least goal", figuresOf(1, 1*mb, 2*mb, 100), false},
		{"near it", figuresOf(1, 1*mb, 4*mb, 100), true},
		{"GOGC=off", figuresOf(1, 100*mb, 900*mb, math.MaxUint64), false},
	} {
		p := pacer{cycles: 1, objects: tc.g.live}
		p.look(tc.g)
		if p.soon != tc.soon {
			t.Errorf("%s: %v, want %v", tc.name, p.soon, tc.soon)
		}
	}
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
		p := pacer{cycles: 1, objects: 10 * mb, dropped: 5 * mb, grown: 5 * mb}
		g := figuresOf(1, 10*mb, 10*mb, pct)
		if whole, due := p.look(g); whole || due || p.soon {
			t.Fatalf("pct=%d: whole=%v due=%v soon=%v, want all false", pct, whole, due, p.soon)
		}
	}
	// Huge g.memory + p.all must saturate to near=true without wrapping below limit.
	p := pacer{cycles: 1, objects: 10 * mb, all: math.MaxUint64 - 10}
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

// What was just made ready begins where there is no other CPU to take it up.
func TestLetBeginOnOneCPU(t *testing.T) {
	// Serial: sets GOMAXPROCS.
	defer runtime.GOMAXPROCS(runtime.GOMAXPROCS(1))
	begun := 0
	for range 100 {
		ran := atomic.Bool{}
		done := make(chan struct{})
		go func() { ran.Store(true); close(done) }()
		letBegin()
		if ran.Load() {
			begun++
		}
		<-done
	}
	if begun < 50 { // another may have been first
		t.Errorf("%d of 100 goroutines have run", begun)
	}
}
