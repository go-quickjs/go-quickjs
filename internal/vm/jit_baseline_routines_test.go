//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"bytes"
	"fmt"
	"os"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unsafe"

	"github.com/go-quickjs/go-quickjs/internal/jit"
	"github.com/go-quickjs/go-quickjs/internal/jit/baseline"
	"github.com/go-quickjs/go-quickjs/internal/jit/zone"
	"github.com/go-quickjs/go-quickjs/internal/vm/baselineroutines"
	"github.com/go-quickjs/go-quickjs/internal/vm/internal/baselinegen"
	weak "github.com/go-quickjs/go-quickjs/internal/weakref"
)

// blRoutinesSrc stores references by every routine of the process's that
// stores one (baseline.BuildRoutines), and beside them: a global's and an
// upvalue's value, a frame slot's, a number over an object, the write-back
// at a miss, a property's addition and a polymorphic entry's write, the
// realm's additions and a megamorphic write, appends and a hole's fill,
// and a typed array's stores, which store no reference.
const blRoutinesSrc = `"use strict";
var g = null;
function run(n) {
	var keep = [], up = null, sum = 0;
	function setUp(v) { up = v }
	var shapes = [{}, {a: 1}, {b: 2, c: 3}, Object.create({p: 1}), {d: 4, e: 5, f: 6}];
	var ta = new Float64Array(8), ia = new Int32Array(8);
	for (var i = 0; i < n; i++) {
		var o = {k: i};
		g = o;
		setUp(o);
		var moved = o;
		var x = moved;
		x = i * 1.5;
		sum += x;
		var p = {};
		p.first = o;
		p.second = [o];
		var s = shapes[i % shapes.length];
		var q = Object.create(s);
		q.tag = o;
		q["m" + (i % 7)] = moved;
		var arr = [];
		for (var j = 0; j < 5; j++) arr[arr.length] = {j: j};
		var holes = [1, , 3, , 5];
		holes[1] = o;
		holes[3] = p;
		ta[i & 7] = x;
		ia[i & 7] = i;
		var y = i % 3 == 0 ? o : i;
		sum += typeof y == "number" ? y : y.k;
		keep.push(p, q, arr, holes);
		if (keep.length > 64) keep.length = 0;
	}
	return sum + " " + keep.length + " " + g.k + " " + up.k + " " + ta[3] + " " + ia[5];
}
run(400)`

// TestBaselineRoutinesMarking runs code whose pointer stores are the
// process's routines' (baseline.BuildRoutines, laid once and shared by
// every compile), with the collector idle and as while it marks, and
// with every owned instruction a miss at every run and every third (the
// misses' ways, the write-back's clearing): the interpreter's answers,
// and the same exits marking or not (the marking rule:
// internal/jit/README.md).
func TestBaselineRoutinesMarking(t *testing.T) {
	// Serial: counts native exits (nativeCounting), which holds the
	// collector off.
	if !blArch() {
		t.Skip("no baseline code on this architecture")
	}
	if blLayout.Routines[0] == 0 {
		t.Fatal("the routines were not placed: every compile lays its own")
	}
	want := nativeRunSrc(t, blRoutinesSrc, false)
	nativeCounting(t)
	baselineForTest(t, false)
	for _, stress := range []int32{0, 1, 3} {
		t.Run(fmt.Sprint(stress), func(t *testing.T) {
			setTestSwitch(t, func(c *testConfig) { c.jit.blStress = stress })
			var exits [2]int64
			nativePair(t, "the runs marking and not", func(i int, on bool) {
				before := atomic.LoadInt64(&nativeCountsOf(t).enters)
				got, r := baselineRunSrc(t, blRoutinesSrc)
				exits[i] = atomic.LoadInt64(&nativeCountsOf(t).enters) - before
				if got != want {
					t.Errorf("marking %v: %s, want %s", on, got, want)
				}
				if n, _, _, _, _ := r.jitBLStats(); n == 0 {
					t.Error("no baseline code made")
				}
				r.Close()
			})
			nativeMarking(t, false)
			if exits[0] != exits[1] {
				countErrorf(t, "%d exits, %d while marking", exits[0], exits[1])
			}
		})
	}
}

// TestBaselineRoutinesConcurrent has several runtimes, each on a goroutine
// of its own, see their first templates at once -- the process's routines
// laid by whichever asks first (blRoutinesStart, blArch), the others
// waiting -- each giving its templates baseline code at their first run:
// the interpreter's answers. Run with the race detector, it checks the
// routines' laying against the compiles that read their addresses.
func TestBaselineRoutinesConcurrent(t *testing.T) {
	t.Parallel()
	// Not blArch, which would lay the routines before the runtimes ask.
	if nativeBaselineTable == 0 {
		t.Skip("no baseline code on this architecture")
	}
	want := nativeRunSrc(t, blRoutinesSrc, false)
	baselineForTest(t, false)
	const n = 4
	got := make([]string, n)
	fns := make([]*Runtime, n)
	var wg sync.WaitGroup
	for i := range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			got[i], fns[i] = baselineRunSrc(t, blRoutinesSrc)
		}()
	}
	wg.Wait()
	for i := range n {
		if got[i] != want {
			t.Errorf("runtime %d: %s, want %s", i, got[i], want)
		}
		if c, _, _, _, _ := fns[i].jitBLStats(); c == 0 {
			t.Errorf("runtime %d: no baseline code made", i)
		}
		fns[i].Close()
	}
}

// TestBaselineRoutinesLinked checks that the routines the binary holds
// (baselineroutines) are what baseline.BuildRoutines lays from this
// build's layout, byte for byte, and that the layout gives their addresses: the
// build's own variant of the generated files.
func TestBaselineRoutinesLinked(t *testing.T) {
	t.Parallel()
	if !blArch() {
		t.Skip("no baseline code on this architecture")
	}
	addr, n, off := baselineroutines.Code()
	if addr == 0 {
		t.Fatal("the binary holds no routines: go generate ./internal/vm")
	}
	l := *blLayout
	l.Routines = [baseline.NumRoutines]uint64{}
	r, err := baseline.BuildRoutines(&l)
	if err != nil {
		t.Fatal(err)
	}
	if got := unsafe.Slice((*byte)(nativePtr(&addr)), n); !bytes.Equal(got, r.Code) {
		t.Fatalf("the binary's routines (%d bytes) are not what BuildRoutines lays (%d bytes): go generate ./internal/vm", n, len(r.Code))
	}
	for i, o := range off {
		if o != r.Off[i] || blLayout.Routines[i] != uint64(addr)+uint64(o) {
			t.Fatalf("routine %d at %d (layout %#x), laid at %d", i, o, blLayout.Routines[i], r.Off[i])
		}
	}
}

// TestBaselineSumIsOfWhatRoutinesRead checks what the layout's sum, by which a
// build finds its routines made for an older one, leaves out and takes in: no
// routine is laid from an address, and a field that moved gives another sum.
func TestBaselineSumIsOfWhatRoutinesRead(t *testing.T) {
	t.Parallel()
	if !blArch() {
		t.Skip("no baseline code on this architecture")
	}
	code := func(l *baseline.Layout) []byte {
		r, err := baseline.BuildRoutines(l)
		if err != nil {
			t.Fatal(err)
		}
		return r.Code
	}
	l := *blLayout
	want, sum := code(&l), l.Sum()
	l.PlainTable++
	l.BLBigFn++
	l.BLCompareFn++
	l.BLPropFn++
	l.BLTable++
	l.OwnedCont++
	l.IterType++
	for _, a := range [][]uint64{l.Plain[:], l.MegaEntry[:], l.Owned[:], l.Routines[:]} {
		for i := range a {
			a[i]++
		}
	}
	if l.Sum() != sum {
		t.Error("the sum is of an address")
	}
	if !bytes.Equal(code(&l), want) {
		t.Error("a routine is laid from an address that the sum leaves out")
	}
	l.RtRealm += 8
	if l.Sum() == sum {
		t.Error("a field moved, and the sum is the same")
	}
}

// TestBaselineRoutinesGenerated fails while internal/vm/baselineroutines'
// files for the host's architecture are not what baselinegen makes from
// package vm's layout in each of the JIT's tag sets (go generate
// ./internal/vm), as TestRegNativeGenerated fails for nativegen's. A host
// checks its own architecture's: the routines are the compiler's code,
// which only a build for the architecture has.
func TestBaselineRoutinesGenerated(t *testing.T) {
	t.Parallel()
	if testing.Short() {
		t.Skip("builds the package to read its routines")
	}
	files, err := baselinegen.Generate()
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range files {
		old, err := os.ReadFile(f.Name)
		if err != nil {
			t.Fatalf("%v: go generate ./internal/vm", err)
		}
		if !bytes.Equal(bytes.ReplaceAll(old, []byte("\r\n"), []byte("\n")), f.Data) {
			t.Errorf("%s is not what baselinegen makes: go generate ./internal/vm", f.Name)
		}
	}
}

// TestBaselineCompilersHoldNoRuntime checks that the compilers the process
// keeps between compiles (blCompilers) hold nothing of the templates they
// compiled -- whose functions and addresses are a runtime's -- once their
// compiles are done, so that a runtime made and closed for each request
// is collected while the process keeps its compilers.
func TestBaselineCompilersHoldNoRuntime(t *testing.T) {
	// Serial: empties and refills the process's pool of baseline compilers
	// (blCompilers).
	if !blArch() {
		t.Skip("no baseline code on this architecture")
	}
	baselineForTest(t, false)
	_, r := baselineRunSrc(t, blRoutinesSrc)
	if n, _, _, _, _ := r.jitBLStats(); n == 0 {
		t.Fatal("no baseline code made")
	}
	r.Close()
	var kept []*baseline.Compiler
	for {
		select {
		case c := <-blCompilers:
			kept = append(kept, c)
			continue
		default:
		}
		break
	}
	if len(kept) == 0 {
		t.Fatal("the process kept no compiler")
	}
	for i, c := range kept {
		if c.Holds() {
			t.Errorf("compiler %d holds its last compile's template", i)
		}
		blCompilers <- c
	}
}

// blStressCountForTest is the stress mode's count TestBaselineCompileOffHeap's
// compiles name, whose code never runs.
var blStressCountForTest int64

// TestBaselineCompileOffHeap compiles the baseline code of every template
// the micro suite has compiled -- at each template's first run, at its
// budget, in the background's batches, typed code's -- in each of the
// stress mode's settings (none, 1, 3 and 7), and a large function's
// twice: each compile allocates nothing of the Go heap. Its buffers are a
// zone's, outside the collected heap, and a buffer that outgrows the room
// the compile reserved grows within the zone, as V8's ZoneVector does
// (zone.Grow) -- not in the Go heap, where an append past a zone slice's
// capacity had made it: 190,912 bytes for a function of 2,107
// instructions in the stress mode, whose misses took more stubs than
// reserved, which had started a collection in a page's first render and
// had it pay the collector's assists. A compile into a buffer of a fixed
// size (an arena's reservation) that has no room answers ErrNoRoom, the
// buffer as it was, rather than copying the code elsewhere.
func TestBaselineCompileOffHeap(t *testing.T) {
	// Serial: holds the collector off (holdCollectorNow) and counts the
	// process's allocations.
	if !blArch() {
		t.Skip("no baseline code on this architecture")
	}
	if !zone.Mapped() {
		t.Skip("a zone's memory is the Go heap's on this platform: nothing to keep off it")
	}
	defer holdCollectorNow(t)()
	type gathered struct {
		mode string
		in   blInput
	}
	var all []gathered
	var mode string
	setTestSwitch(t, func(c *testConfig) {
		c.jit.blInputs = func(in blInput) { all = append(all, gathered{mode, in}) }
	})
	src, _ := microSuiteSrc(t)
	var big strings.Builder
	big.WriteString("function big(a, rounds) {\nvar s = 0, o = {p: 1, q: 2};\n")
	for i := range 300 {
		fmt.Fprintf(&big, "s = s + a.p * %d; o.q = s; s = s - o.p + %d;\n", i, i)
	}
	big.WriteString("return s;\n}\nbig(globalThis, 2)\n")
	for _, m := range []struct {
		name string
		set  func(*testConfig)
		bg   bool
	}{
		{"first", func(c *testConfig) { c.jit.baselineFirst, c.jit.baselineOnly, c.jit.baselineTier = true, true, false }, false},
		{"budget", func(c *testConfig) { c.jit.baselineFirst, c.jit.baselineOnly, c.jit.baselineTier = false, true, true }, false},
		{"background", func(c *testConfig) { c.jit.baselineFirst, c.jit.baselineOnly, c.jit.baselineTier = false, true, true }, true},
	} {
		mode = m.name
		setTestSwitch(t, m.set)
		r := newTestRuntime(t, Config{JIT: true}.withNative(true))
		defer r.Close()
		if m.bg {
			r.SetJITBackground(true)
		}
		for _, s := range []string{src, big.String()} {
			if _, err := r.Run(compileForTest(t, s)); err != nil {
				t.Fatal(err)
			}
		}
		if m.bg {
			// The background's compiles done, which allocate as they
			// will while the compiles below are measured.
			jitParkPoolsSettle(t, r)
		}
		r.jitBLDrain()
	}
	counts := map[string]int{}
	typed := 0
	for _, g := range all {
		counts[g.mode]++
		if g.in.t.Typed {
			typed++
		}
	}
	t.Logf("%d inputs: %v, %d typed", len(all), counts, typed)
	if counts["first"] == 0 || counts["budget"] == 0 || counts["background"] == 0 {
		countFatalf(t, "no input in a mode: %v", counts)
	}
	skipUnlessAllocsOrdinary(t)
	c := new(baseline.Compiler)
	defer c.Release()
	out := blOutGet(1 << 12)
	defer blOutPut(out)
	var ms runtime.MemStats
	// What the runs left of the collector's and the runtime's own work
	// done before the first compile is measured.
	runtime.GC()
	// The process's count of allocations sees the runtime's own besides
	// a compile's -- a thread started for a goroutine while a compile's
	// mapping of memory blocks, under qemu -- so a compile's are told by
	// their stacks: every allocation sampled while the compiles run.
	rate := runtime.MemProfileRate
	runtime.MemProfileRate = 1
	defer func() { runtime.MemProfileRate = rate }()
	before := compileAllocs()
	compiles, grows, seen := 0, 0, 0
	for _, stress := range []int32{0, 1, 3, 7} {
		for _, g := range all {
			in := g.in
			in.t.Stress, in.t.StressAddr = stress, 0
			if stress > 0 {
				in.t.StressAddr = uintptr(unsafe.Pointer(&blStressCountForTest))
			}
			out.b = out.b[:0]
			// Go's alone: a compile makes nothing of the engine's.
			runtime.ReadMemStats(&ms)
			before, n := ms.TotalAlloc, ms.Mallocs
			code, _, st, err := c.CompileInto(blLayout, &in.t, &out.b, &out.z)
			runtime.ReadMemStats(&ms)
			if err != nil {
				continue
			}
			compiles++
			grows += st.ZoneGrows
			if st.Outgrown {
				t.Errorf("%s, stress %d: a compile of %d instructions outgrew the room made for a piece", g.mode, stress, len(in.t.Code))
			}
			if got := ms.TotalAlloc - before; got != 0 {
				if seen++; seen <= 3 {
					t.Logf("%s, stress %d: while a compile of %d instructions (%d bytes of code, typed %v) ran, the process allocated %d bytes in %d objects", g.mode, stress, len(in.t.Code), len(code), in.t.Typed, got, ms.Mallocs-n)
				}
			}
		}
	}
	t.Logf("%d compiles, %d zone growths, %d with an allocation of the process's meanwhile", compiles, grows, seen)
	if compiles == 0 {
		countFatalf(t, "nothing compiled")
	}
	for stack, n := range compileAllocs() {
		if n -= before[stack]; n > 0 {
			countErrorf(t, "the compiles allocated %d bytes of the Go heap at%s", n, stack)
		}
	}
	// Into a buffer of a fixed size with no room: no code, the buffer as
	// it was, nothing allocated.
	var largest *gathered
	for i := range all {
		if largest == nil || len(all[i].in.t.Code) > len(largest.in.t.Code) {
			largest = &all[i]
		}
	}
	fixed := make([]byte, 3, 64)
	was := compileAllocs()
	_, _, _, err := c.CompileInto(blLayout, &largest.in.t, &fixed, nil)
	if err != baseline.ErrNoRoom || len(fixed) != 3 {
		t.Errorf("a compile of %d instructions into 61 bytes of room: %v, %d bytes", len(largest.in.t.Code), err, len(fixed))
	}
	for stack, n := range compileAllocs() {
		if n -= was[stack]; n > 0 {
			countErrorf(t, "a compile into a buffer of no room allocated %d bytes of the Go heap at%s", n, stack)
		}
	}
}

// compileAllocs is the bytes the process's memory profile has seen
// allocated under baseline.Compiler's CompileInto, by stack, as of a
// collection it runs.
func compileAllocs() map[string]int64 {
	runtime.GC()
	runtime.GC()
	var recs []runtime.MemProfileRecord
	n, _ := runtime.MemProfile(nil, true)
	for {
		recs = make([]runtime.MemProfileRecord, n+64)
		var ok bool
		if n, ok = runtime.MemProfile(recs, true); ok {
			break
		}
	}
	m := map[string]int64{}
	for _, rc := range recs[:n] {
		var stack strings.Builder
		under := false
		frames := runtime.CallersFrames(rc.Stack())
		for {
			f, more := frames.Next()
			fmt.Fprintf(&stack, "\n\t%s", f.Function)
			if strings.HasSuffix(f.Function, "baseline.(*Compiler).CompileInto") {
				under = true
			}
			if !more {
				break
			}
		}
		if under {
			m[stack.String()] += rc.AllocBytes
		}
	}
	return m
}

// TestBaselineStampsSame runs the micro suite in baseline code with each
// compile made again with every stamped sequence emitted itself: the same
// code, byte for byte.
func TestBaselineStampsSame(t *testing.T) {
	t.Parallel()
	if !blArch() {
		t.Skip("no baseline code on this architecture")
	}
	setTestSwitch(t, func(c *testConfig) { c.jit.blCheckStamps = true })
	checks, bad := baseline.StampChecks.Load(), baseline.StampMismatches.Load()
	baselineMicroSuite(t)
	if n := baseline.StampChecks.Load() - checks; n == 0 {
		t.Fatal("no compile checked")
	}
	if n := baseline.StampMismatches.Load() - bad; n != 0 {
		t.Fatalf("%d compiles' code differs from the code made without stamps", n)
	}
}

// TestBaselineAbandonedRuntimesGiveBackCode makes runtimes that place
// baseline code, closes and drops them: once they are collected, the
// process's committed code is back where it was, each runtime's code
// range given back with its arena, spare chunks and all.
func TestBaselineAbandonedRuntimesGiveBackCode(t *testing.T) {
	// Serial: compares the process's mapped code (jit.MappedBytes) before
	// and after.
	if !blArch() {
		t.Skip("no baseline code on this architecture")
	}
	baselineForTest(t, false)
	before := jit.MappedBytes()
	peak := before
	var gone []weak.Pointer[Runtime]
	for range 20 {
		_, r := baselineRunSrc(t, blRoutinesSrc)
		if n, _, _, _, _ := r.jitBLStats(); n == 0 {
			t.Fatal("no baseline code made")
		}
		peak = max(peak, jit.MappedBytes())
		r.Close()
		r.ReleaseClosed()
		gone = append(gone, weak.Make(r))
	}
	var after int64
	for range 50 {
		runtime.GC()
		time.Sleep(2 * time.Millisecond)
		left := 0
		for _, w := range gone {
			if w.Value() != nil {
				left++
			}
		}
		if after = jit.MappedBytes(); left == 0 && after <= before {
			break
		}
	}
	t.Logf("committed code: %d bytes before, %d at most with 20 runtimes, %d once they were collected", before, peak, after)
	if after > before {
		t.Fatalf("%d bytes still committed of abandoned runtimes' code", after-before)
	}
}

// TestBaselineCodeMadeInBatch checks that on amd64 a batch's compiles
// make their code in the batch's buffer (baseline.Compiler's
// CompileInto), none copied there.
func TestBaselineCodeMadeInBatch(t *testing.T) {
	// Serial: reads a count of the process's (baseline.IntoCopies) that
	// other tests' compiles raise.
	if !blArch() || runtime.GOARCH != "amd64" {
		t.Skip("code made in the batch's buffer on amd64 alone")
	}
	baselineTierForTest(t)
	before := baseline.IntoCopies.Load()
	_, r := baselineRunSrc(t, blRoutinesSrc)
	if n, _, _, _, _ := r.jitBLStats(); n == 0 {
		t.Fatal("no baseline code made")
	}
	if got := baseline.IntoCopies.Load() - before; got != 0 {
		t.Errorf("%d compiles' code copied to the batch's buffer, want none", got)
	}
}

// A batch's baseline code is made where it runs, in a reservation of the
// arena's, and placed there with no copy -- but on darwin, where code is
// written in a thread's window.
func TestBaselineCodeMadeInPlace(t *testing.T) {
	// Serial: reads a count of the process's (blSpilled) that other tests'
	// compiles raise.
	if !blArch() || runtime.GOOS == "darwin" {
		t.Skip("no baseline code made in the arena here")
	}
	baselineTierForTest(t)
	placed, spilled := blPlacedInPlace.Load(), blSpilled.Load()
	_, r := baselineRunSrc(t, blRoutinesSrc)
	if n, _, _, _, _ := r.jitBLStats(); n == 0 {
		t.Fatal("no baseline code made")
	}
	if got := blPlacedInPlace.Load() - placed; got == 0 {
		t.Error("no batch placed in its reservation")
	}
	if got := blSpilled.Load() - spilled; got != 0 {
		t.Errorf("%d batches copied out of their reservations, want none", got)
	}
}

// A batch whose code outgrows its reservation is copied out of it and
// placed as code made elsewhere is, and runs the same.
func TestBaselineReservationOutgrown(t *testing.T) {
	t.Parallel()
	if !blArch() || runtime.GOOS == "darwin" {
		t.Skip("no baseline code made in the arena here")
	}
	baselineTierForTest(t)
	setTestSwitch(t, func(c *testConfig) { c.jit.blRoom = 512 })
	want := nativeRunSrc(t, blRoutinesSrc, false)
	spilled := blSpilled.Load()
	got, r := baselineRunSrc(t, blRoutinesSrc)
	if n, _, _, _, _ := r.jitBLStats(); n == 0 {
		t.Fatal("no baseline code made")
	}
	if blSpilled.Load() == spilled {
		t.Error("no batch copied out of a reservation of 512 bytes")
	}
	if got != want {
		t.Errorf("got %q, want %q", got, want)
	}
}
