package vm

import (
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"runtime/metrics"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"unsafe"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
	"github.com/go-quickjs/go-quickjs/internal/gopace"
	"github.com/go-quickjs/go-quickjs/internal/heap"
	"github.com/go-quickjs/go-quickjs/internal/jit"
	"github.com/go-quickjs/go-quickjs/internal/memstat"
)

// TestRealmRoom has the tables made with a runtime hold what its realm
// makes, with room for a small script, and not twice that.
func TestRealmRoom(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{})
	shapes, externs := r.heap.RecordCount(heap.RecordShape), r.heap.ExternCount()
	if shapes+64 > realmShapes || shapes < realmShapes/2 {
		t.Errorf("a realm makes %d layouts, there is room for %d", shapes, realmShapes)
	}
	if externs+64 > realmExterns || externs < realmExterns/2 {
		t.Errorf("a realm makes %d payloads, there is room for %d", externs, realmExterns)
	}
}

// TestNewRuntimeAllocates holds what a runtime takes of Go's heap, and of its
// own, as it is made: hosts that make one for each request pay it each time. The most
// allowed has room for what newTestRuntime adds for its checks, about 4 KB,
// which no host pays.
func TestNewRuntimeAllocates(t *testing.T) {
	// Serial: counts allocations.
	defer holdCollectorNow(t)()
	// As a host's: a heap with checks has a function more of each built-in (watchHeld).
	cfg := Config{test: &testConfig{heapChecks: &heap.Checks{}}}
	newTestRuntime(t, cfg).ReleaseClosed()
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	const n = 20
	engine, taken := uint64(0), uint64(0) // taken: what Go's figures have of the heap's memory
	for range n {
		r := newTestRuntime(t, cfg)
		engine += r.heap.TotalAllocatedBytes() / n
		taken += r.heap.OfGos() / n
		r.ReleaseClosed()
	}
	runtime.ReadMemStats(&after)
	bytes, objects := (after.TotalAlloc-before.TotalAlloc)/n-taken, (after.Mallocs-before.Mallocs)/n
	t.Logf("a runtime allocates %d KB, %d objects, and %d KB of its own heap", bytes>>10, objects, engine>>10)
	if engine > 64<<10 {
		countErrorf(t, "a runtime allocates %d KB of its own heap, want at most %d", engine>>10, 64)
	}
	most := uint64(234 << 10)
	if jitBuilt {
		most += 6 << 10 // the JIT's own state
	}
	if runtime.GOARCH == "wasm" {
		most = 448 << 10 // 429 KB are measured there
	}
	if regNativeBuilt && !regNativeDefault {
		most += defaultCallDepthLimit * uint64(unsafe.Sizeof(regState{})) // makeStates, which no host pays
	}
	skipUnlessAllocsOrdinary(t)
	if bytes > most || objects > 2100 {
		countErrorf(t, "a runtime allocates %d KB, %d objects, want at most %d and 2100", bytes>>10, objects, most>>10)
	}
}

// TestMakingIsNotLeftAlone: what a runtime takes as it is made nobody may have dropped, and so
// it asks for no cycle of Go's. It may be dropped from then on, as one may that a call has left.
func TestMakingIsNotLeftAlone(t *testing.T) {
	// Serial: counts the process's heaps that nobody works in.
	before, made := gopace.LeftAlone(), false
	r := newTestRuntime(t, Config{test: &testConfig{making: func() {
		made = true
		if n := gopace.LeftAlone(); n > before {
			t.Errorf("%d heaps that nobody works in while a runtime is made, %d before", n, before)
		}
	}}})
	if !made {
		t.Fatal("the test has not seen the runtime made")
	}
	if n := gopace.LeftAlone(); n <= before {
		t.Errorf("%d heaps that nobody works in with a runtime that has been made, %d before", n, before)
	}
	if _, err := r.Run(compileForTest(t, smallScript)); err != nil {
		t.Fatal(err)
	}
	if n := gopace.LeftAlone(); n <= before {
		t.Errorf("%d heaps that nobody works in with a runtime that a call has left, %d before", n, before)
	}
}

// smallScript is what the runtimes of the tests below run.
const smallScript = `var o = {a: 1, b: [1, 2, 3]}; function f(p) { return p.a + p.b.length } f(o)`

// TestSmallRuntimeCommits holds what a runtime that runs a small script asks
// of the system: the memory it commits, in how many calls, and that Close
// gives back every mapping. What frames and objects have not written of the
// memory committed takes no page (TestCommittedStackIsNotTouched,
// TestUnusedBlocksAreNotTouched, in package heap).
func TestSmallRuntimeCommits(t *testing.T) {
	t.Parallel()
	var commits, committed, released int
	r := newTestRuntime(t, Config{HeapHooks: &heap.ReserveHooks{
		Commit:    func(mem []byte) error { commits++; committed += len(mem); return nil },
		OnRelease: func(uintptr, uint64) { released++ },
	}})
	if _, err := r.Run(compileForTest(t, smallScript)); err != nil {
		t.Fatal(err)
	}
	st := r.heap.MemoryStats()
	r.ReleaseClosed()
	t.Logf("%d commits of %d KB, %d mappings released, %d minor and %d major collections", commits, committed>>10, released, st.MinorGCs, st.MajorGCs)
	// The immortal strings, the value stack's first slots in two steps and one chunk.
	if commits > 4 || committed > 2700<<10 {
		countErrorf(t, "a small runtime commits %d KB in %d calls, want at most 2700 in 4", committed>>10, commits)
	}
	mappings := 1 // the cage
	if chunkedHeap {
		mappings = 3 // a page that anchors addresses, the value stack, a chunk
	}
	if released != mappings {
		t.Errorf("Close released %d mappings, want %d", released, mappings)
	}
	// A cycle of Go's collector, which other tests start, asks for a major one.
	if st.MinorGCs != 0 || st.MajorGCs > 1 {
		countErrorf(t, "a small runtime ran %d minor and %d major collections, want none and at most 1", st.MinorGCs, st.MajorGCs)
	}
}

// TestDroppedRuntimesAreReleased makes runtimes a host drops without Close:
// Go's collector, which does not see their mapped memory, must find them
// while few are held, by what each takes of Go's heap alone.
//
// So must it where the host has a large heap of its own, over which Go's next
// cycle is far off, by what the dropped ones hold of mapped memory.
func TestDroppedRuntimesAreReleased(t *testing.T) {
	// Serial: counts what the collector has released.
	paceCollector(t, 100)
	runtime.GC()
	var before runtime.MemStats
	// Go's alone: it is what the runtimes dropped are found by.
	runtime.ReadMemStats(&before)
	var released atomic.Int64
	hooks := &heap.ReserveHooks{OnRelease: func(uintptr, uint64) { released.Add(1) }}
	fn := compileForTest(t, smallScript)
	const made = 1000
	most := int64(0)
	for i := range int64(made) {
		r := newTestRuntime(t, Config{HeapHooks: hooks})
		if _, err := r.Run(fn); err != nil {
			t.Fatal(err)
		}
		most = max(most, i+1-released.Load())
	}
	// A runtime takes some 400 KB of Go's heap, which starts a cycle when it
	// has grown by what was live, or 4 MB; those made while a cycle and the
	// cleanups run come on top.
	limit := 100 + 2*int64(before.HeapAlloc)/(300<<10)
	t.Logf("%d runtimes of %d are held at most, with %d MB live before", most, made, before.HeapAlloc>>20)
	if most > limit {
		t.Errorf("%d dropped runtimes of %d are held at once, want at most %d", most, made, limit)
		// What each release waits for: a cycle of Go's, and its cleanups' goroutines.
		var after runtime.MemStats
		runtime.ReadMemStats(&after)
		told := []metrics.Sample{{Name: "/gc/gogc:percent"}, {Name: "/gc/cleanups/queued:cleanups"}, {Name: "/gc/cleanups/executed:cleanups"}}
		metrics.Read(told)
		for _, s := range told {
			if s.Value.Kind() == metrics.KindUint64 {
				t.Logf("%s = %d", s.Name, int64(s.Value.Uint64()))
			}
		}
		collector.mu.Lock()
		t.Logf("%d cycles of Go's in the loop; its collector held off by %q, paced by %v", after.NumGC-before.NumGC, collector.holders, collector.paces)
		collector.mu.Unlock()
		stacks := make([]byte, 1<<20)
		t.Logf("%s", stacks[:runtime.Stack(stacks, true)])
	}
}

// droppedChild says a test below runs in a process of its own, and which case.
const droppedChild = "QJS_TEST_DROPPED_CHILD"

// runAlone runs the test again in a process of its own, as case child, with
// env, the settings of Go's runtime, in its environment.
func runAlone(t *testing.T, test, child string, env ...string) {
	t.Helper()
	cmd := exec.Command(ownProgram(t), "-test.run=^"+strings.ReplaceAll(test, "/", "$/^")+"$", "-test.count=1", "-test.v")
	cmd.Env = append(append(os.Environ(), droppedChild+"="+child), env...)
	out, err := cmd.CombinedOutput()
	t.Logf("%s", out)
	if err != nil || !strings.Contains(string(out), "--- PASS: "+test) {
		t.Errorf("child: %v", err)
	}
}

// ownProgram is the test's program for a process whose peak is judged. Windows counts
// to a process that reads a page of its program those around it too, if they are in
// memory as other processes run the same file: beside six of the package's test processes
// one had up to 33 MB more of the program, and as much higher a peak, though it did the
// same. So it has a file there that nobody else runs.
func ownProgram(t *testing.T) string {
	t.Helper()
	if runtime.GOOS != "windows" {
		return os.Args[0]
	}
	from, err := os.Open(os.Args[0])
	if err != nil {
		t.Fatal(err)
	}
	defer from.Close()
	name := filepath.Join(t.TempDir(), "own.test.exe")
	to, err := os.Create(name)
	if err != nil {
		t.Fatal(err)
	}
	_, err = io.Copy(to, from)
	if err := errors.Join(err, to.Close()); err != nil {
		t.Fatal(err)
	}
	return name
}

// TestDroppedRuntimesOfALargeHost is TestDroppedRuntimesAreReleased in a
// process whose live heap would have Go's collector wait for hundreds of
// runtimes, each of which holds five times as much of mapped memory as of
// Go's heap, or a hundred times; and in one whose collector goes by a memory
// limit alone. It holds the most the process ever took. Each case is a
// process of its own, for its peak and for the collector's settings.
//
// The bounds are a tenth over what the process took when a script's objects
// lay on Go's heap: 641, 701 and 202 MB. More runtimes are held at once than
// were then, two to four times as many, each of which takes less memory.
// On darwin what is held is without the program's own pages, some 15 MB, and the
// bounds are as much wider there.
func TestDroppedRuntimesOfALargeHost(t *testing.T) {
	// Serial: measures what the collector has released.
	if testing.Short() || !countsJudged() || raceDetector {
		t.Skip("makes gigabytes, and judges how much is held, as the race detector's own memory has no part in")
	}
	for _, tc := range []struct {
		name          string
		ballast       int // MB of the host's own
		objects, made int
		most          uint64 // MB
		env           []string
	}{
		{"small", 300, 20000, 500, 705, []string{"GOGC=100", "GOMEMLIMIT=off"}},
		{"large", 300, 200000, 100, 771, []string{"GOGC=100", "GOMEMLIMIT=off"}},
		{"limit", 50, 20000, 500, 222, []string{"GOGC=off", "GOMEMLIMIT=200MiB"}},
		// The cycles are asked for on a goroutine, which has the one CPU only as
		// the script's lets go of it: the process took 560 MB where it did not.
		// A machine under load has it take 190 to 250.
		{"oneCPU", 50, 20000, 500, 300, []string{"GOGC=off", "GOMEMLIMIT=200MiB", "GOMAXPROCS=1"}},
		// With the JIT each has three chunks of machine code too, 0.8 MB, or 3 MB on
		// darwin, which neither Go nor the engine's heap counts: the process took
		// 275 MB where nobody did.
		{"code", 50, 20000, 300, 222, []string{"GOGC=off", "GOMEMLIMIT=200MiB"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Serial: measures what the collector has released.
			cfg := Config{JIT: tc.name == "code"}
			if cfg.JIT && !jit.Supported() {
				t.Skip("no JIT")
			}
			if os.Getenv(droppedChild) == tc.name {
				dropRuntimes(t, cfg, tc.ballast<<20, tc.objects, tc.made, tc.most, tc.name != "oneCPU")
				return
			}
			runAlone(t, "TestDroppedRuntimesOfALargeHost/"+tc.name, tc.name, tc.env...)
		})
	}
}

// TestDroppedSmallRuntimes: a host with 100 MB of its own that makes one runtime
// after another for a small script, and closes none, has room for each, and the
// system sets no more aside for it than when a script's objects lay on Go's heap,
// 240 MB. Each takes 0.3 MB for what it uses, by which Go's collector was asked
// for so late that New was refused addresses on windows/386 after 236, and 0.9 GB
// were set aside on windows/amd64.
func TestDroppedSmallRuntimes(t *testing.T) {
	// Serial: a process of its own, whose peak it measures.
	if !countsJudged() || raceDetector || runtime.GOARCH == "wasm" {
		t.Skip("judges how much is held, as the race detector's own memory has no part in")
	}
	if os.Getenv(droppedChild) == "" {
		runAlone(t, "TestDroppedSmallRuntimes", "tiny", "GOGC=100", "GOMEMLIMIT=off")
		return
	}
	dropRuntimes(t, Config{}, 100<<20, 100, 700, 320, true)
	if peak := memstat.PeakCommit() >> 20; peak > 320 {
		t.Errorf("the system has set %d MB aside, want at most 320", peak)
	}
}

// TestRefusedRuntimeHasTheDroppedFound: where addresses have 32 bits and no cycle of
// Go's comes by itself, one is run for the mapping that the system refuses, and a host
// that drops its runtimes goes on.
func TestRefusedRuntimeHasTheDroppedFound(t *testing.T) {
	// Serial: a process of its own.
	if !chunkedHeap || runtime.GOARCH == "wasm" {
		t.Skip("takes all the addresses there are")
	}
	if os.Getenv(droppedChild) == "" {
		runAlone(t, "TestRefusedRuntimeHasTheDroppedFound", "refused", "GOGC=off", "GOMEMLIMIT=off")
		return
	}
	var before, after runtime.MemStats
	// Go's alone: its collector's cycles are counted.
	runtime.ReadMemStats(&before)
	fn := compileForTest(t, smallScript)
	const made = 3000 // of which 4 GB have room for half
	for range made {
		if _, err := newTestRuntime(t, Config{}).Run(fn); err != nil {
			t.Fatal(err)
		}
	}
	runtime.ReadMemStats(&after)
	// Some for each time that there was no room, as what the first finds goes with the next.
	n := after.NumGC - before.NumGC
	if t.Logf("%d cycles for %d runtimes", n, made); n == 0 || n > made/20 {
		t.Errorf("want one at the least, and %d at the most", made/20)
	}
}

// dropRuntimes makes runtimes by cfg of so many objects each and drops them, in a
// host with ballast bytes of its own, and holds the most that the process had at
// once, without what it had given back (memstat.PeakHeld). With wait
// the host waits for a cycle that is asked for before it makes the next, and
// until what the cycle found dropped has been given back: the peak then says
// when the cycles are asked for, and not how many runtimes a machine under load
// makes until it has run one, or until the goroutine that gives their memory
// back has a CPU. Without, four such processes that shared two CPUs took 825 to
// 1318 MB, not 642. That it is given back by a look alone is for
// TestDroppedHeapIsReleasedByALook, in package heap, and for the case of one CPU,
// which waits for neither.
func dropRuntimes(t *testing.T, cfg Config, ballast, objects, made int, most uint64, wait bool) {
	host := make([]byte, ballast)
	for i := 0; i < len(host); i += 4096 {
		host[i] = 1
	}
	runtime.GC()
	var before, after runtime.MemStats
	// Go's alone: its collector's cycles are counted; the peak is the process's.
	runtime.ReadMemStats(&before)
	fn := compileForTest(t, fmt.Sprintf(`var a = []; for (let i = 0; i < %d; i++) a.push({i: i, s: "x" + i}); a.length`, objects))
	for range made {
		if _, err := newTestRuntime(t, cfg).Run(fn); err != nil {
			t.Fatal(err)
		}
		for wait && gopace.Collecting() {
			time.Sleep(time.Millisecond)
		}
		if wait {
			gopace.EndDropped()
		}
	}
	runtime.ReadMemStats(&after)
	runtime.KeepAlive(host)
	peak := memstat.PeakHeld() >> 20
	if jitBuilt {
		most += 16 // the program itself and the JIT's own memory
	}
	t.Logf("%d runtimes of %d objects, %d MB of the host's: the process took %d MB, with %d cycles", made, objects, ballast>>20, peak, after.NumGC-before.NumGC)
	if peak > most {
		t.Errorf("%d dropped runtimes of %d objects took the process to %d MB, want at most %d", made, objects, peak, most)
	}
}

// TestRuntimeNearTheGoLimit has a script make garbage in a process most of
// whose memory limit is alive, the host's and the script's. Go's collector and
// the runtime's run more often than without the limit, but no more than about
// half the time for its sake: the script takes at most three times as long.
// While its objects lay on Go's heap such a script took five times as long, and
// on one CPU two hundred.
func TestRuntimeNearTheGoLimit(t *testing.T) {
	// Serial: times collections.
	if !countsJudged() {
		t.Skip("judges how long collections take")
	}
	if os.Getenv(droppedChild) == "" {
		runAlone(t, "TestRuntimeNearTheGoLimit", "near", "GOGC=off", "GOMEMLIMIT=off")
		return
	}
	host := make([]byte, 140<<20)
	for i := 0; i < len(host); i += 4096 {
		host[i] = 1
	}
	// Without the checks, whose lists of all objects are garbage that Go's
	// collector, off until the limit is set, leaves: 17 GB with marks in steps.
	r := newTestRuntime(t, Config{test: &testConfig{heapChecks: &heap.Checks{}}})
	defer r.Close()
	run := func(fn *bytecode.Function) {
		if _, err := r.Run(fn); err != nil {
			t.Fatal(err)
		}
	}
	run(compileForTest(t, `var keep = []; for (let i = 0; i < 400000; i++) keep.push({i: i, s: "x" + i})`))
	busy := compileForTest(t, `for (let n = 0; n < 2e6; n++) keep[n % 400000] = {i: n, s: "y" + n}`)
	var took [2]time.Duration
	for i, limit := range []int64{math.MaxInt64, 200 << 20} {
		debug.SetMemoryLimit(limit)
		for range 3 {
			var before, after runtime.MemStats
			runtime.ReadMemStats(&before)
			was, start := r.heap.MemoryStats(), time.Now()
			run(busy)
			d, st := time.Since(start), r.heap.MemoryStats()
			runtime.ReadMemStats(&after)
			t.Logf("limit %d MB: %v, %d minor and %d major collections, %d cycles of Go's",
				limit>>20, d, st.MinorGCs-was.MinorGCs, st.MajorGCs-was.MajorGCs, after.NumGC-before.NumGC)
			if took[i] == 0 || d < took[i] {
				took[i] = d
			}
		}
	}
	runtime.KeepAlive(host)
	if took[1] > 3*took[0] {
		t.Errorf("a script takes %v near the limit, %v without one", took[1], took[0])
	}
}

// TestRuntimeGCAfterAPeak: a host that calls GC once, its script having let go
// of 150 MB, has the runtime's memory back, but for about what a new one takes.
func TestRuntimeGCAfterAPeak(t *testing.T) {
	t.Parallel()
	if heapChecksDefault.Fences {
		t.Skip("in a heap that fences what it frees what it freed waits, and is not given back")
	}
	for name, src := range map[string]string{
		"objects":  `var keep = []; for (let i = 0; i < 900000; i++) keep.push({id: i, name: "n" + i, tags: [i, i + 1]})`,
		"closures": `var keep = []; for (let i = 0; i < 300000; i++) keep.push(() => i)`,
		"arrays":   `var keep = []; for (let i = 0; i < 150; i++) keep.push(new Array(131072).fill(i))`,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			heavy(t)
			r := newTestRuntime(t, Config{})
			defer r.Close()
			for _, s := range []string{src, `keep = null`} {
				if _, err := r.Run(compileForTest(t, s)); err != nil {
					t.Fatal(err)
				}
			}
			before, start := r.heap.MemoryStats(), time.Now()
			r.GC()
			took, st := time.Since(start), r.heap.MemoryStats()
			t.Logf("%d MB committed and %d of payloads, %d and %d after %v",
				before.CommittedHeapBytes>>20, before.GoExternalBytes>>20, st.CommittedHeapBytes>>20, st.GoExternalBytes>>20, took)
			// The first chunk, those of the few objects that live, and the stack.
			if st.CommittedHeapBytes > 14<<20 || st.GoExternalBytes > 1<<20 || st.CollectorMetaBytes > 1<<20 {
				t.Errorf("%d MB are committed after GC, with %d KB of payloads and %d of tables",
					st.CommittedHeapBytes>>20, st.GoExternalBytes>>10, st.CollectorMetaBytes>>10)
			}
			if _, err := r.Run(compileForTest(t, `keep = []; for (let i = 0; i < 100000; i++) keep.push({i: i}); if (keep[99999].i !== 99999) throw 1`)); err != nil {
				t.Fatal(err)
			}
		})
	}
}
