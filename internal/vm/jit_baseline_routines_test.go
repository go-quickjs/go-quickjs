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
	"weak"

	"github.com/go-quickjs/go-quickjs/internal/jit"
	"github.com/go-quickjs/go-quickjs/internal/jit/baseline"
	"github.com/go-quickjs/go-quickjs/internal/vm/baselineroutines"
	"github.com/go-quickjs/go-quickjs/internal/vm/internal/baselinegen"
)

// blRoutinesSrc stores pointers by every routine of the process's that
// stores one (baseline.BuildRoutines): the barrier's store of a global's
// and an upvalue's value, a frame slot's pointer word, the clearing of
// one where a number replaces an object, the write-back's clearing at a
// miss, a property's addition and a polymorphic entry's write, the
// realm's additions and a megamorphic write, appends and a hole's fill,
// and a typed array's stores, which store no pointer.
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
			for i, on := range []bool{false, true} {
				nativeMarking(t, on)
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
			}
			nativeMarking(t, false)
			if exits[0] != exits[1] {
				t.Errorf("%d exits, %d while marking", exits[0], exits[1])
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

// TestBaselineRoutinesGenerated fails while internal/vm/baselineroutines'
// files for the host's architecture are not what baselinegen makes from
// package vm's layout in each of the JIT's tag sets (go generate
// ./internal/vm), as TestRegNativeGenerated fails for nativegen's. A host
// checks its own architecture's: the routines are the compiler's code,
// which only a build for the architecture has.
func TestBaselineRoutinesGenerated(t *testing.T) {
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

// TestBaselineCompileOffHeap compiles a large function's baseline code
// with a compiler made for it, and again: its buffers are a zone's,
// outside the collected heap, so that the compile allocates no more of the
// Go heap than its maps' few entries and the pc map it returns -- not the
// hundreds of kilobytes its buffers take, which had started a collection
// in a page's first render and had it pay the collector's assists.
func TestBaselineCompileOffHeap(t *testing.T) {
	if !blArch() {
		t.Skip("no baseline code on this architecture")
	}
	baselineTierForTest(t)
	defer holdCollectorNow(t)()
	const n = 300
	var b strings.Builder
	b.WriteString("function big(a, rounds) {\nvar s = 0, o = {p: 1, q: 2};\n")
	for i := range n {
		fmt.Fprintf(&b, "s = s + a.p * %d; o.q = s; s = s - o.p + %d;\n", i, i)
	}
	b.WriteString("return s;\n}\n")
	r := newTestRuntime(t, Config{JIT: true}.withNative(true))
	if _, err := r.Run(compileForTest(t, b.String())); err != nil {
		t.Fatal(err)
	}
	fn, _ := r.GetProp(Obj(r.Global()), r.Intern("big"))
	r.RegNativeCall(fn, []Value{Obj(r.Global()), Int32(2)}, false)
	cl := fn.Object().fn().closure
	in, ok := r.jitBLInput(cl.closureCode, cl.reg)
	if !ok {
		t.Fatal("no input")
	}
	insns := len(cl.reg.rc.Code)
	c := new(baseline.Compiler)
	defer c.Release()
	var ms runtime.MemStats
	for round := range 2 {
		runtime.ReadMemStats(&ms)
		before := ms.TotalAlloc
		code, offs, _, err := c.Compile(blLayout, &in.t)
		runtime.ReadMemStats(&ms)
		if err != nil {
			t.Fatal(err)
		}
		got := ms.TotalAlloc - before
		// The maps' entries and their growth, a few kilobytes: far below
		// the buffers', which the zone holds.
		if limit := uint64(32 << 10); got > limit {
			t.Errorf("round %d: %d instructions' compile allocated %d bytes of the Go heap, more than %d (%d bytes of code, the zone %d)", round, insns, got, limit, len(code), c.ZoneBytes())
		}
		if len(offs) != insns || c.ZoneBytes() < len(code) {
			t.Fatalf("round %d: %d offsets of %d instructions, a zone of %d bytes for %d of code", round, len(offs), insns, c.ZoneBytes(), len(code))
		}
		t.Logf("round %d: %d instructions, %d bytes of code, %d of the heap, a zone of %d", round, insns, len(code), got, c.ZoneBytes())
	}
}

// TestBaselineStampsSame runs the micro suite in baseline code with each
// compile made again with every stamped sequence emitted itself: the same
// code, byte for byte.
func TestBaselineStampsSame(t *testing.T) {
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
// process's code mappings are back where they were but for the spare
// chunks it keeps (jit's chunk pool, at most four), and an idle flush
// gives those back too.
func TestBaselineAbandonedRuntimesGiveBackCode(t *testing.T) {
	if !blArch() {
		t.Skip("no baseline code on this architecture")
	}
	baselineForTest(t, false)
	jit.DropIdleSpares()
	jit.DropIdleSpares()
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
		if after = jit.MappedBytes(); left == 0 && after <= before+jit.MaxSpareBytes {
			break
		}
	}
	t.Logf("code mappings: %d bytes before, %d at most with 20 runtimes, %d once they were collected", before, peak, after)
	if after > before+jit.MaxSpareBytes {
		t.Fatalf("%d bytes still mapped of abandoned runtimes' code, past the spares' %d", after-before, jit.MaxSpareBytes)
	}
	jit.DropIdleSpares()
	jit.DropIdleSpares()
	if now := jit.MappedBytes(); now > before {
		t.Fatalf("%d bytes mapped after idle flushes, %d before", now, before)
	}
}

// TestBaselineCodeMadeInBatch checks that on amd64 a batch's compiles
// make their code in the batch's buffer (baseline.Compiler's
// CompileInto), none copied there.
func TestBaselineCodeMadeInBatch(t *testing.T) {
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
