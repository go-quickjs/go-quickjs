package vm

import (
	"fmt"
	"math"
	"os"
	"runtime"
	"runtime/debug"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// heavySlots bounds how many of the package's memory-heavy parallel tests
// run at once: those whose peak is in the gigabytes -- TestStrAppendRandom's
// seeds, whose strings grow to 2.9 GB in a runtime, TestBigIntStringLimit,
// TestStrAppend. Run as many at once as -parallel let, the package's
// process under the JIT's stress peaked at 16 GB on a machine of 32 CPUs,
// and on a runner of 4 CPUs and 16 GB, beside the root package's tests, ran
// out of memory. Each holds a slot (heavy), or every slot (heavyOnly); the
// other parallel tests run beside them, as many at once as -parallel lets.
// The serial tests of gigabytes -- TestJITCompileLinear,
// TestJITCompileWork, TestJITSameWorkWhileMarking -- run alone already.
var heavySlots = newHeavyGate(heavyLimit())

// heavyLimit is how many heavy tests run at once: QUICKJS_VM_HEAVY's
// number; 1 on a 32-bit platform, whose process has 4 GB of address space
// at most, 2 GB on Windows (heavyMemoryLimit32), which the package's other
// tests share with them (TestStrAppend and those of heavyAlone run alone
// there); else what the machine has room for, by its CPUs and the memory it
// has available (heavySlotsFor).
func heavyLimit() int {
	var n int
	if _, err := fmt.Sscanf(os.Getenv("QUICKJS_VM_HEAVY"), "%d", &n); err == nil && n > 0 {
		return n
	}
	if strconv.IntSize == 32 {
		return 1
	}
	return heavySlotsFor(runtime.GOMAXPROCS(0), testMachineMemory())
}

// heavyEach is the memory a heavy test that does not take every slot may
// take: TestStrAppend's strings, 0.8 GB, the largest; most of
// TestStrAppendRandom's seeds take under 100 MB.
const heavyEach = 1 << 30

// heavyBeside is the memory the package's other tests take beside the
// heavy ones: up to 1.9 GB live in the parallel tests with no heavy test
// running, on 3 CPUs.
const heavyBeside = 2 << 30

// heavySlotsFor is how many heavy tests run at once on a machine of cpus
// CPUs (GOMAXPROCS) and memory m: one for each two CPUs, the heavy tests
// beside the others as -parallel lets them run, and no more than the
// memory available holds past what the other tests take, heavyEach each;
// at least one. Before it was sized so, two ran on every machine: on a
// macOS runner, of 3 CPUs and 7 GB, two seeds held two of -parallel's three
// slots and a seed waiting for a heavy slot the third, and the process's
// 12 to 15 GB had it swap.
func heavySlotsFor(cpus int, m machineMemory) int {
	n := max(1, cpus/2)
	if m.known {
		room := 0
		if m.available > heavyBeside {
			room = int((m.available - heavyBeside) / heavyEach)
		}
		n = min(n, max(1, room))
	}
	return n
}

// heavyMemoryLimit is the package's process's memory limit on a 64-bit
// platform where GOMEMLIMIT sets none, unless three quarters of the memory
// the machine has available are less (heavyMemoryLimitFor): the most the
// collector lets the heap and the memory it has kept take before it
// collects, whatever its percent, and gives back what it keeps past it.
//
// At the collector's percent of 100 a heap's goal is twice what is live,
// and the memory a peak took is given back at the scavenger's pace, a few
// tens of MB a second. Under the JIT's stress, on 4 CPUs, the serial long
// code tests (TestJITLongCode, TestJITLongCodeCompilesARM64) had 6.2 to
// 7.8 GB live, a goal of 12 to 15.6 GB and 12.2 GB committed, which the
// process kept for the rest of its run; on it the heavy tests' pairs --
// TestTypedArrayFromEndlessIterable's 2 GiB of values, seed 388's strings,
// with another seed -- had up to 8.2 GB live and a goal of 16.5 GB. The
// process's commit peaked at 13.3 to 17.2 GB, and a runner of 16 GB ran
// out of memory in the parallel tests' heavy part. Under the limit it
// collects, and gives back, where those goals passed it; with the largest
// heavy tests apart (heavyOnly) what is live stays well under it, so that
// the collector does not run back to back.
const heavyMemoryLimit = 10 << 30

// heavyMemoryLimitFor is the process's memory limit on a 64-bit machine
// of memory m: heavyMemoryLimit, or three quarters of what m has
// available where that is less, so that the heap's goal, twice what is
// live, does not take the machine past its memory -- the collector held
// off (holdCollector) lets the heap grow to the limit -- where the
// limit had a macOS runner of 7 GB swap.
func heavyMemoryLimitFor(m machineMemory) int64 {
	limit := int64(heavyMemoryLimit)
	if m.known {
		limit = min(limit, int64(m.available/4*3))
	}
	return limit
}

// machineMemory is a machine's physical memory and how much of it is
// available to a process (readMachineMemory), known where the OS said.
type machineMemory struct {
	total, available uint64
	known            bool
}

// testMachineMemory is the memory of the machine the tests run on, read
// once (readMachineMemory), or QUICKJS_VM_MEMORY's, a size in bytes or
// with a suffix (MiB, GiB), as both its total and its available: the
// gate's sizes for a machine of that memory, run on another.
var testMachineMemory = sync.OnceValue(func() machineMemory {
	if s := os.Getenv("QUICKJS_VM_MEMORY"); s != "" {
		if n, ok := parseMemorySize(s); ok {
			return machineMemory{total: n, available: n, known: true}
		}
	}
	return readMachineMemory()
})

// parseMemorySize is s, a count of bytes with an optional suffix KiB, MiB
// or GiB, as bytes.
func parseMemorySize(s string) (uint64, bool) {
	unit := uint64(1)
	for _, u := range []struct {
		suffix string
		size   uint64
	}{{"GiB", 1 << 30}, {"MiB", 1 << 20}, {"KiB", 1 << 10}} {
		if strings.HasSuffix(s, u.suffix) {
			s, unit = strings.TrimSuffix(s, u.suffix), u.size
			break
		}
	}
	n, err := strconv.ParseUint(strings.TrimSpace(s), 10, 64)
	return n * unit, err == nil && n > 0
}

// heavyMemoryLimit32 is the package's process's memory limit on a 32-bit
// platform where GOMEMLIMIT sets none, for the same reason, and the
// address space's: a 386 program has 2 GB of it on Windows, whose linker
// does not mark it as taking large addresses, and some 1.4 GB of that are
// free as it begins. A test that holds the collector off (holdCollector)
// runs beside the parallel tests that are not heavy, which allocate
// meanwhile with nothing collecting: under the limit the collector runs
// where Go's heap reaches it, held off or not -- as it does past
// heavyMemoryLimit on a 64-bit platform.
//
// The limit is of what Go's heap uses, not of the addresses it has: those
// it never gives back, and it takes new ones where what it gave back lies
// in pieces too small. It has come to between 1.7 and 3 times this limit in
// addresses, and keeps them, where as little as 0.1 GB is in use. What makes
// that peak is large alone: TestStringCutChains, whose one pattern of four
// million characters has 0.5 GB of Go's heap before a parallel test begins,
// and then the parallel tests that take 0.1 to 0.3 GB each, side by side.
//
// So what one test may ask for beside the others is what such a peak leaves
// (strFuzz.localFn): at least 480 MB were free in three runs of the whole
// package with 32 tests at once, and 207 MB in one piece, of which the
// largest asked for among the parallel tests is TestNormalizedTooLong's, 85
// MB. While a seed of TestStrAppendRandom could have strings of 0.6 GB, 189
// MB were the least that was free, and one run of three ended for want of 73
// MB in one piece. With a limit of 448 MB one run of six did, for the longest
// string of TestStrAppend, which ran beside the others then; at 640 MB one of
// three, and at 1 GB each, in whichever test asked next.
const heavyMemoryLimit32 = 384 << 20

func init() {
	if debug.SetMemoryLimit(-1) != math.MaxInt64 {
		return
	}
	if strconv.IntSize == 64 {
		debug.SetMemoryLimit(heavyMemoryLimitFor(testMachineMemory()))
	} else {
		debug.SetMemoryLimit(heavyMemoryLimit32)
	}
}

// heavyGate is slots for the heavy tests: each holds one, or every one.
type heavyGate struct {
	slots chan struct{}
	// taking is held by the test taking every slot, so that two such
	// tests, each with some of them, do not wait for each other.
	taking sync.Mutex
}

func newHeavyGate(n int) *heavyGate {
	return &heavyGate{slots: make(chan struct{}, n)}
}

// enter waits for a slot, or for every slot if only, and returns their
// leaving.
func (g *heavyGate) enter(only bool) (leave func()) {
	n := 1
	if only {
		n = cap(g.slots)
		g.taking.Lock()
		defer g.taking.Unlock()
	}
	for range n {
		g.slots <- struct{}{}
	}
	return func() {
		for range n {
			<-g.slots
		}
	}
}

// heavy has t, a memory-heavy test, wait for a slot of heavySlots and hold
// it until t and its cleanups are done. A test calls it after t.Parallel
// and holds the slot for its own work: its subtests, if any, run in its
// body, not in parallel, so that none waits for a -parallel slot that a
// test waiting for a heavy slot holds. It runs while no other test holds
// the collector off (collector), whose holds wait for it in turn.
func heavy(t *testing.T) {
	t.Helper()
	t.Cleanup(heavySlots.enter(false))
	t.Cleanup(collector.enterHeavy(t.Name()))
}

// heavyOnly is heavy for a test of several gigabytes on its own --
// TestTypedArrayFromEndlessIterable's 2 GiB of values and the 1.6 GiB they
// were grown from, TestStrAppendRandom's seeds 382 and 388 -- which holds
// every slot of heavySlots, so that no other heavy test runs beside it:
// two of them, or one with another seed, had 8.2 GB live under the JIT's
// stress (heavyMemoryLimit).
func heavyOnly(t *testing.T) {
	t.Helper()
	t.Cleanup(heavySlots.enter(true))
	t.Cleanup(collector.enterHeavy(t.Name()))
}

// A test holding every slot runs beside no other heavy test, and two such
// tests, each waiting while another holds a slot, do not wait for each
// other.
func TestHeavyOnlyRunsApart(t *testing.T) {
	t.Parallel()
	g := newHeavyGate(2)
	one := g.enter(false)
	only := make(chan func())
	go func() { only <- g.enter(true) }()
	go func() { only <- g.enter(true) }()
	select {
	case <-only:
		t.Fatal("a test holding every slot began beside a heavy test")
	case <-time.After(50 * time.Millisecond):
	}
	one()
	within(t, 5*time.Second, "the first test holding every slot", func() {
		leave := <-only
		select {
		case g.slots <- struct{}{}:
			t.Error("a slot was free beside a test holding every slot")
		default:
		}
		leave()
	})
	within(t, 5*time.Second, "the second test holding every slot", func() { (<-only)() })
	within(t, 5*time.Second, "two heavy tests after", func() { g.enter(false)(); g.enter(false)() })
}

// heavyAlone has t, a test whose blocks on a 32-bit platform take much of
// the 4 GB of address space a process has there, run in parallel as a
// heavy test beside no other (heavyOnly) on a 64-bit platform, and on a
// 32-bit one among the package's serial tests, beside which no parallel
// test runs. TestBigIntStringLimit's strings, 2.4 GB there, and
// TestTypedArrayFromEndlessIterable's slices, each a block larger than the
// last, beside the parallel tests -- each other kept apart by heavy -- had
// reached 3.6 to 4.1 GB in use, and the package ran out of memory in one
// run of three. A test calls it in place of t.Parallel, and nothing of it
// may assume it runs in parallel.
func heavyAlone(t *testing.T) {
	t.Helper()
	if strconv.IntSize == 32 {
		return
	}
	t.Parallel()
	heavyOnly(t)
}

// The heavy tests' gate is sized by the machine's CPUs and its available
// memory, whichever holds fewer: a macOS runner's 3 CPUs and 7 GB run one
// heavy test at a time, a Linux runner's 4 CPUs and 16 GB two, as before,
// and a large machine as many as its CPUs and memory hold. The memory limit
// keeps the heap within three quarters of what is available.
func TestHeavySlotsFor(t *testing.T) {
	t.Parallel()
	gib := uint64(1 << 30)
	for _, c := range []struct {
		cpus  int
		avail uint64
		known bool
		slots int
		limit int64
	}{
		{3, 5 * gib, true, 1, 3840 << 20},
		{3, 7 * gib, true, 1, 5376 << 20},
		{4, 14 * gib, true, 2, heavyMemoryLimit},
		{4, 3 * gib, true, 1, 2304 << 20},
		{1, 64 * gib, true, 1, heavyMemoryLimit},
		{18, 100 * gib, true, 9, heavyMemoryLimit},
		{128, 229 * gib, true, 64, heavyMemoryLimit},
		{128, 12 * gib, true, 10, 9 << 30},
		{8, 0, false, 4, heavyMemoryLimit},
	} {
		m := machineMemory{total: c.avail, available: c.avail, known: c.known}
		if got := heavySlotsFor(c.cpus, m); got != c.slots {
			t.Errorf("%d CPUs, %d GiB available: %d heavy slots, want %d", c.cpus, c.avail/gib, got, c.slots)
		}
		if got := heavyMemoryLimitFor(m); got != c.limit {
			t.Errorf("%d GiB available: memory limit %d, want %d", c.avail/gib, got, c.limit)
		}
	}
	for s, want := range map[string]uint64{"7GiB": 7 * gib, "512MiB": 512 << 20, "4096": 4096, "x": 0, "": 0} {
		if got, ok := parseMemorySize(s); got != want || ok != (want != 0) {
			t.Errorf("parseMemorySize(%q) = %d, %v, want %d", s, got, ok, want)
		}
	}
}

// The OS says what memory the machine has, and the gate's sizes are logged.
func TestMachineMemoryRead(t *testing.T) {
	t.Parallel()
	m := readMachineMemory()
	if !m.known {
		if runtime.GOOS == "linux" || runtime.GOOS == "darwin" || runtime.GOOS == "windows" {
			t.Fatalf("%s: the machine's memory unread", runtime.GOOS)
		}
		t.Skipf("%s: the machine's memory is not read", runtime.GOOS)
	}
	if m.total < 256<<20 || m.available == 0 || m.available > m.total {
		t.Errorf("memory %d bytes, %d available", m.total, m.available)
	}
	t.Logf("%d CPUs, %d MiB of %d available: %d heavy slots, memory limit %d MiB",
		runtime.GOMAXPROCS(0), m.available>>20, m.total>>20, cap(heavySlots.slots), debug.SetMemoryLimit(-1)>>20)
}
