package heap

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
	"unsafe"

	"github.com/go-quickjs/go-quickjs/internal/addrwait"
	"github.com/go-quickjs/go-quickjs/internal/gopace"
)

// TestGivenMemoryIsTakenZero has memory that was written, whose pages were given back and
// whose addresses were kept, taken again: it holds zeros, on every system, and may be
// written.
func TestGivenMemoryIsTakenZero(t *testing.T) {
	t.Parallel()
	if goMemory {
		t.Skip("it goes back with the last pointer to it")
	}
	const size = 4 << 20
	mem, err := osMapChunk(size)
	if err != nil {
		t.Fatal(err)
	}
	base := sliceBase(mem)
	defer func() {
		if err := osRelease(base, size); err != nil {
			t.Errorf("not released: %v", err)
		}
	}()
	for round := range 3 {
		for i, b := range mem {
			if b != 0 {
				t.Fatalf("round %d: byte %d is %#x", round, i, b)
			}
		}
		for i := range mem {
			mem[i] = 0xa5
		}
		if err := osSystem.Empty(base, size); err != nil {
			t.Fatalf("the pages are not given back: %v", err)
		}
		if err := osCommit(mem); err != nil {
			t.Fatalf("they are not to be had again: %v", err)
		}
	}
}

// TestReleaseRefused: a mapping that the system refuses to take back is not lost. The heap
// is without it, and it is given back again, once, as one of Go's cycles has ended.
func TestReleaseRefused(t *testing.T) {
	// Serial: forces collections (runtime.GC).
	if goMemory {
		t.Skip("Go's collector frees it")
	}
	unfenced(t, "what is freed waits")
	var refuse atomic.Bool
	var mu sync.Mutex
	kept, twice := map[uintptr]uint64{}, 0 // the mappings that were refused and not taken since
	hooks := &ReserveHooks{Release: func(base uintptr, size uint64) error {
		mu.Lock()
		defer mu.Unlock()
		if refuse.Load() {
			kept[base] = size
			return errors.New("too many mappings")
		}
		if err := osRelease(base, size); err != nil {
			twice++
			return nil
		}
		delete(kept, base)
		return nil
	}}
	left := func() (n int) {
		mu.Lock()
		defer mu.Unlock()
		if twice != 0 {
			t.Fatalf("%d mappings were given back again after they had gone", twice)
		}
		return len(kept)
	}
	goes := func(what string) {
		t.Helper()
		if left() == 0 {
			t.Fatalf("%s: no mapping was refused", what)
		}
		refuse.Store(false)
		for end := time.Now().Add(10 * time.Second); left() != 0; time.Sleep(time.Millisecond) {
			if time.Now().After(end) {
				t.Fatalf("%s: %d mappings that were refused are not given back again", what, left())
			}
			runtime.GC()
		}
	}
	h, err := New(Config{Hooks: hooks})
	if err != nil {
		t.Fatal(err)
	}
	liveRoots(h)
	if is64Bit == 0 {
		before := h.cage.committedBytes
		if _, err := h.AllocRawArray(1 << 20); err != nil {
			t.Fatal(err)
		}
		refuse.Store(true)
		h.CollectAll()
		if at := h.cage.committedBytes; at > before {
			t.Errorf("%d bytes count as committed, %d before what was refused was made", at, before)
		}
		goes("a large object")
		h.VerifyHeap()
	}
	refuse.Store(true)
	h.Close()
	goes("a heap that is closed")
}

// TestGoHeapBesideWhatWaits has a heap give large objects back as fast as it makes them, in
// a process of few addresses and while Go's collector always marks, so that they wait for
// it; and Go's own heap asks for much of what is left all the while. Go ends the process
// where the system refuses that.
func TestGoHeapBesideWhatWaits(t *testing.T) {
	// Serial: forces collections (runtime.GC), if in a process of its own, and has four CPUs busy.
	const child = "HEAP_TEST_GO_BESIDE_WAITS"
	if os.Getenv(child) != "" {
		goHeapBesideWhatWaits(t)
		return
	}
	if runtime.GOOS != "linux" || is64Bit == 1 || testing.Short() && raceEnabled {
		t.Skip("limits the address space of a Linux process whose large objects are mappings of their own")
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("/bin/sh", "-c", `ulimit -v 819200 && exec "$0" -test.v -test.run='^TestGoHeapBesideWhatWaits$'`, exe)
	cmd.Env = append(os.Environ(), child+"=1", "GOMAXPROCS=4")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Errorf("in 800 MB: %v\n%.3000s", err, out)
	}
	t.Logf("%s", out)
}

func goHeapBesideWhatWaits(t *testing.T) {
	h, err := New(Config{})
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()
	liveRoots(h)
	// What makes a mark long: 16 MB of pointers.
	type node struct{ next *node }
	var list *node
	for range 4 << 20 {
		list = &node{list}
	}
	stop := make(chan struct{})
	var ended sync.WaitGroup
	ended.Add(1)
	go func() {
		defer ended.Done()
		for {
			select {
			case <-stop:
				return
			default:
				runtime.GC()
			}
		}
	}()
	most, gave, next, asked, size := uint64(0), uint64(0), uint64(0), 0, 1e6
	for begun := time.Now(); asked < 10 && time.Since(begun) < time.Minute; {
		// Each is a seventh larger than the one before, so that none is made of what waits
		// until 700 MB would.
		if size *= 1.15; size > 90<<20 {
			size = 1 << 20
		}
		if _, err := h.AllocRawArray(uint32(size)); err != nil {
			t.Fatal(err)
		}
		gave += uint64(size)
		h.CollectMajor()
		most = max(most, h.cage.owner.set.sys.Waiting())
		// Go's own dead memory is no more than two of these: one is gone when two of its
		// cycles have ended.
		if n := gopace.Passed(); n >= next {
			next = n + 2
			b := make([]byte, 120<<20)
			b[len(b)-1] = 1
			runtime.KeepAlive(b)
			asked++
		}
	}
	close(stop)
	ended.Wait()
	runtime.KeepAlive(list)
	fmt.Printf("%d MB given back, %d MB the most that waited, Go's heap asked for 120 MB %d times\n", gave>>20, most>>20, asked)
	if most == 0 || asked < 10 {
		t.Error("nothing waited: the test shows nothing")
	}
	if most > 200<<20 {
		t.Error("more waited than an eighth of the addresses and the last object")
	}
}

// TestHeapsInTurnsWhileGoIsQuiet closes heaps in a process of few addresses whose collector
// runs for nothing that Go allocates, so that no mark comes for the addresses they had: one
// heap after another has those of the one before. And where what closed heaps left is all
// that waits, nothing of it is fit for a mapping and the system has no addresses, the cycle
// that is run for the refusal lets them go, and the mapping is made.
func TestHeapsInTurnsWhileGoIsQuiet(t *testing.T) {
	// Serial: maps most of what a process of its own may.
	const child = "HEAP_TEST_IN_TURNS"
	if os.Getenv(child) != "" {
		heapsInTurns(t)
		return
	}
	if runtime.GOOS != "linux" || is64Bit == 1 {
		t.Skip("limits the address space of a Linux process whose value stacks are mappings of their own")
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("/bin/sh", "-c", `ulimit -v 819200 && exec "$0" -test.v -test.run='^TestHeapsInTurnsWhileGoIsQuiet$'`, exe)
	cmd.Env = append(os.Environ(), child+"=1", "GOGC=off")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Errorf("in 800 MB: %v\n%.3000s", err, out)
	}
	t.Logf("%s", out)
}

func heapsInTurns(t *testing.T) {
	cycles := func() uint32 {
		var m runtime.MemStats
		runtime.ReadMemStats(&m)
		return m.NumGC
	}
	const stack = 1 << 19 // the slots of 4 MB
	made := func(slots uint32) *Heap {
		h, err := New(Config{})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := h.NewValueStack(slots); err != nil {
			t.Fatalf("a value stack of %d MB: %v", slots>>17, err)
		}
		return h
	}
	const turns = 1000
	for range turns {
		made(stack).Close()
	}
	if n := cycles(); n != 0 {
		t.Errorf("%d cycles of Go's while heaps were made and closed in turns, want none", n)
	}
	fmt.Printf("%d MB of value stacks in turns\n", turns*stack>>17)

	var heaps []*Heap
	for range 48 {
		heaps = append(heaps, made(stack))
	}
	// More wait than may: no cycle is to run for that, but for a refusal alone.
	release := gopace.Hold()
	for _, h := range heaps {
		h.Close()
	}
	release()
	if n := osSystem.Waiting(); n < 48*stack*8 {
		t.Errorf("%d MB wait of 192 that were given back: the test shows nothing", n>>20)
	}
	// Each is twice what the last was, and all of them wait.
	slots := uint32(stack)
	for cycles() == 0 && !t.Failed() {
		slots *= 2
		h := made(slots)
		release := gopace.Hold()
		h.Close()
		release()
	}
	fmt.Printf("a cycle ran for a value stack of %d MB\n", slots>>17)
}

// TestCloseWaitsWhereAddressesAreFew closes 200 heaps one after another, in a process whose
// collector runs for nothing that Go allocates. Where addresses have 32 bits cycles are run
// for those that wait, and few wait once the last has closed, but where that has waited for
// them as long as it may: then no more than may at any time. Where they have 64 a Close
// asks for no cycle and waits for none, though more wait than would be waited for by one
// who makes a mapping.
func TestCloseWaitsWhereAddressesAreFew(t *testing.T) {
	// Serial: counts the cycles of the process, one of its own where it can have one.
	const child = "HEAP_TEST_CLOSE_WAITS"
	if goMemory {
		t.Skip("no address is given back")
	}
	if os.Getenv(child) == "" {
		exe, err := os.Executable()
		if err != nil {
			t.Fatal(err)
		}
		cmd := exec.Command(exe, "-test.v", "-test.run=^TestCloseWaitsWhereAddressesAreFew$")
		cmd.Env = append(os.Environ(), child+"=1", "GOGC=off", "GOMEMLIMIT=off")
		out, err := cmd.CombinedOutput()
		// An emulator of another architecture runs this program and starts no other of it.
		if !errors.Is(err, syscall.ENOEXEC) {
			if err != nil {
				t.Errorf("%v\n%.3000s", err, out)
			}
			t.Logf("%s", out)
			return
		}
		t.Logf("%v: in this process", err)
	}
	const tries = 10
	for try := 1; closeMany(t, os.Getenv(child) == ""); try++ {
		if try == tries {
			t.Fatalf("the last Close took %v or longer in each of %d tries", closeMost, tries)
		}
	}
}

// closeMany is a try of TestCloseWaitsWhereAddressesAreFew, and reports whether its last Close
// waited as long as it may. collects says that Go's collector is on.
//
// Where addresses have 32 bits it has all that waits go before the last of the heaps close.
// These give back less than may wait at any time, so that nobody has a cycle run for them but
// the last Close, for what has been given before.
func closeMany(t *testing.T, collects bool) (gaveUp bool) {
	var heaps []*Heap
	for range 200 {
		h, err := New(Config{})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := h.NewValueStack(1 << 18); err != nil { // 2 MB
			t.Fatal(err)
		}
		heaps = append(heaps, h)
	}
	var m runtime.MemStats
	if collects {
		// Go's collector is on here: the cycles that the heaps were due as they were made
		// are over before it is counted, and none is due for a while.
		for gopace.Collecting() {
			runtime.Gosched()
		}
		runtime.GC()
	}
	runtime.ReadMemStats(&m)
	cycles := m.NumGC
	longest, last := time.Duration(0), time.Duration(0)
	asked := gopace.Begun()
	for i, h := range heaps {
		if i == 160 && is64Bit == 0 {
			for end := time.Now().Add(10 * time.Second); osSystem.Waiting() != 0 || gopace.Collecting(); time.Sleep(time.Millisecond) {
				if time.Now().After(end) {
					t.Fatalf("%d MB wait still after cycles for them", osSystem.Waiting()>>20)
				}
				runtime.GC()
			}
			asked = gopace.Begun() - asked // not those of here
		}
		begun := time.Now()
		h.Close()
		last = time.Since(begun)
		longest = max(longest, last)
	}
	// What waits for no cycle any more goes with the next look, which the end of the last one
	// has made: on another goroutine, maybe after the last Close has returned. So does what is
	// more than may wait at any time, where that Close has waited for it as long as it may.
	all := addrWaits(osSystem)
	more := waitsForMark(all, 0)
	runtime.ReadMemStats(&m)
	cycles = m.NumGC - cycles
	may := uint64(16 << 20)
	if gaveUp = is64Bit == 0 && last >= closeMost; gaveUp {
		may = mayWait(all)
	}
	if is64Bit == 0 && (more <= may || gaveUp) {
		for end := time.Now().Add(5 * time.Second); osSystem.Waiting() > may && time.Now().Before(end); {
			time.Sleep(time.Millisecond)
		}
	}
	waiting := osSystem.Waiting()
	t.Logf("%d cycles, %d asked for before the last heaps, %d MB wait for one more, and %d MB wait still; the longest Close took %v, the last %v", cycles, asked, more>>20, waiting>>20, longest, last)
	switch {
	case is64Bit == 1 && cycles != 0:
		t.Error("a Close asked for a cycle")
	case is64Bit == 1 && waiting < 1<<37:
		t.Errorf("%d GB wait, want 128: the test shows nothing", waiting>>30)
	case is64Bit == 0 && (asked == 0 || more > may && !gaveUp || waiting > may):
		t.Errorf("want a cycle asked for before the last heaps, no more than %d MB that wait in the end, and no more for a mark unless the last Close took %v", may>>20, closeMost)
	}
	return gaveUp && !t.Failed()
}

// addrWaits are the ranges of s that wait, with those of all others. waitsForMark is how many
// bytes of them wait for a mark to end, or 0 where no more than least wait at all, and mayWait
// how many may before a cycle is asked for.
//
//go:linkname addrWaits github.com/go-quickjs/go-quickjs/internal/addrwait.(*System).waits
func addrWaits(s *addrwait.System) unsafe.Pointer

//go:linkname waitsForMark github.com/go-quickjs/go-quickjs/internal/addrwait.(*waits).pending
func waitsForMark(l unsafe.Pointer, least uint64) uint64

//go:linkname mayWait github.com/go-quickjs/go-quickjs/internal/addrwait.(*waits).limit
func mayWait(l unsafe.Pointer) uint64

// TestDroppedHeapsGoThoughFoundLate drops 250 heaps with a value stack of 2 MB each, has one
// cycle run, and nothing more happens: the stacks go back all the same, though that cycle
// may still sweep as its cleanups give them, on one processor for one. Where addresses have
// 32 bits no more than may wait are left.
func TestDroppedHeapsGoThoughFoundLate(t *testing.T) {
	// Serial: counts the cycles of a process of its own.
	const child = "HEAP_TEST_FOUND_LATE"
	if goMemory || is64Bit == 1 {
		t.Skip("addresses are not short")
	}
	if os.Getenv(child) == "" {
		exe, err := os.Executable()
		if err != nil {
			t.Fatal(err)
		}
		for _, procs := range []string{"1", "2", "4", "16"} {
			cmd := exec.Command(exe, "-test.v", "-test.run=^TestDroppedHeapsGoThoughFoundLate$")
			cmd.Env = append(os.Environ(), child+"=1", "GOGC=off", "GOMEMLIMIT=off", "GOMAXPROCS="+procs)
			out, err := cmd.CombinedOutput()
			if err != nil {
				t.Errorf("%s processors: %v\n%.3000s", procs, err, out)
			}
			t.Logf("%s", out)
		}
		return
	}
	drop := func() {
		var heaps [250]*Heap // all alive until the last is made
		for i := range heaps {
			h, err := New(Config{})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := h.NewValueStack(1 << 18); err != nil {
				t.Fatal(err)
			}
			heaps[i] = h
		}
		runtime.KeepAlive(&heaps)
	}
	const may = 128 << 20 // addrwait's most
	for round := range 3 {
		drop()
		begun := gopace.Begun()
		for !gopace.Collect(runtime.GC, nil) {
			time.Sleep(time.Millisecond)
		}
		// Every heap is found, and then nothing gives anything any more.
		for end := time.Now().Add(5 * time.Second); (liveRuntimes.Load() > 5 || gopace.Collecting() || osSystem.Waiting() > may) && time.Now().Before(end); {
			time.Sleep(time.Millisecond)
		}
		n, alive := osSystem.Waiting(), liveRuntimes.Load()
		t.Logf("round %d: %d MB wait, %d heaps are alive, %d cycles", round, n>>20, alive, gopace.Begun()-begun)
		if n > may || alive > 5 {
			t.Errorf("round %d: %d MB wait and %d heaps are alive, want %d and 5 at the most", round, n>>20, alive, may>>20)
		}
	}
}

// TestCycleForARefusal: where the system refuses a mapping while addresses wait, a cycle is
// run for them, once; and none within a collection of the heap, where the refusal stands. A
// mapping made under one of the heap's locks panics in a test, refused or not.
func TestCycleForARefusal(t *testing.T) {
	// Serial: runs cycles of Go's collector.
	if goMemory {
		t.Skip("no address is given back")
	}
	h, err := New(Config{})
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()
	liveRoots(h)
	system := h.cage.owner.set.sys
	// refused asks for a mapping that is refused as long as what is given here waits, or,
	// always, each time. It returns how often the system was asked.
	refused := func(always bool) (asked int, err error) {
		mem, err := osReserve(osReserveAlign)
		if err != nil {
			t.Fatal(err)
		}
		base := sliceBase(mem)
		mem = nil
		system.GiveLate(base, osReserveAlign)
		waits := system.Waiting()
		_, _, _, err = h.cage.newMapping(1<<40, func(uint64) ([]byte, error) {
			if asked++; always || system.Waiting() >= waits {
				return nil, errors.New("refused")
			}
			return make([]byte, 1), nil
		})
		return asked, err
	}
	// asks has the system asked want times, and fails where that is not so in five tries: a
	// cycle that Go begins by itself, and a range of a heap dropped before that is just going
	// back as this one is refused, have it asked once more.
	asks := func(where string, always bool, want int) {
		var said []string
		for range 5 {
			n, err := refused(always)
			if err != nil && n == want {
				return
			}
			said = append(said, fmt.Sprintf("%d times (%v)", n, err))
		}
		t.Errorf("%s the system was asked %s, want %d and its refusal", where, strings.Join(said, ", "), want)
	}
	asks("for what it never has", true, 2)
	within := func(where string, do func(f func())) {
		do(func() { asks(where, false, 1) })
	}
	within("within a collection", func(f func()) {
		trace := h.TraceRoots
		defer func() { h.TraceRoots = trace }()
		done := false
		h.TraceRoots = func(v *Visitor) {
			if !done {
				done = true
				f()
			}
			trace(v)
		}
		h.CollectMajor()
		if !done {
			t.Error("no collection was made")
		}
	})
	defer gopace.CheckLocks(gopace.CheckLocks(time.Millisecond)) // the test has the process alone
	set, also := h.cage.owner.set, new(sync.Mutex)
	h.AlsoUnlocked(func() { gopace.Unlocked("the runtime's", also) })
	for name, l := range map[string]sync.Locker{
		"the mappings' list": &set.mu, "the mappings' giving back": &set.releasing, "the cage's warm spans": &h.cage.warm.mu,
		"the list of cages with warm spans": &warmCages, "the list of kept cages": &keptCages, "the runtime's": also,
	} {
		func() {
			defer l.Unlock()
			defer func() {
				if s, _ := recover().(string); !strings.Contains(s, name+" is locked") {
					t.Errorf("a mapping made under %s: %q", name, s)
				}
			}()
			l.Lock()
			h.cage.newMapping(1<<20, func(uint64) ([]byte, error) { return make([]byte, 1), nil })
		}()
	}
}
