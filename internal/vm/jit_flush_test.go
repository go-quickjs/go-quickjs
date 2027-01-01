//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"runtime"
	"slices"
	"testing"
	"time"

	"github.com/go-quickjs/go-quickjs/internal/spanclock"
)

// jitFlushForTest has the cache's clocks (jitEpochNow, jitFlushNow) stand
// at what the returned function sets, for the rest of the test.
func jitFlushForTest(t *testing.T) func(uint64) {
	t.Helper()
	epoch := uint64(1000)
	jitTestSwitch(t, func(jc *jitTestConfig) { jc.epochNow = func() uint64 { return epoch } })
	jitTestSwitch(t, func(jc *jitTestConfig) { jc.flushNow = func() uint64 { return epoch } })
	return func(e uint64) { epoch = e }
}

// jitNoFlushForTest has the cache flush no code for the rest of the test
// (jitFlushAge), for a test of the room it makes, whose clock runs fast
// enough that code would be flushed before there was none.
func jitNoFlushForTest(t *testing.T) {
	t.Helper()
	jitTestSwitch(t, func(jc *jitTestConfig) { jc.flushAge = 1 << 62 })
}

// jitGlobalClosure is the closure the global name holds.
func jitGlobalClosure(r *Runtime, name string) *closure {
	return r.objFn(r.objGetOwn(r.global, r.atoms.intern(name)).value().Object()).closure
}

// Code that has gone unused is flushed, whatever room the budget has, and
// what it was compiled for with it: f's code, which called g natively,
// had kept g -- the callee its call was seen to call -- and the array g
// read alive after the program let both go, as long as f's bytecode was,
// which f, a global function, keeps. Octane's zlib, once run, had kept its
// 128 MB heap so. Compiled again once hot again, f's answers are the same.
func TestJITFlushesUnusedCode(t *testing.T) {
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	setEpoch := jitFlushForTest(t)
	// g called natively, not inlined.
	jitNoInlineForTest(t, "g")
	r := jitRuntimeForTest(t, Config{JIT: true})
	if _, err := r.Run(compileForTest(t, `
		var probe;
		function make(k) {
			var bytes = new Uint8Array(1 << 20);
			for (var i = 0; i < 1024; i++) bytes[i] = (i * k) & 255;
			probe = bytes;
			return function g(i) { return bytes[i & 1023] + i };
		}
		function f(g, n) { var s = 0; for (var i = 0; i < n; i++) s = (s + g(i)) | 0; return s }
		var g = make(7);`)); err != nil {
		t.Fatal(err)
	}
	const want = 16816 // Node: f(make(7), 100)
	for i := 0; i < 300; i++ {
		v, err := r.Run(compileForTest(t, `f(g, 100)`))
		if err != nil || v.Number() != want {
			t.Fatalf("round %d: %v, %v", i, v, err)
		}
	}
	fl := jitGlobalClosure(r, "f")
	s := r.jit
	// The register code's calls are its life's (regLearned).
	if e := s.regCache[r.jitRegKeyOf(fl)]; e == nil || e.code == nil || len(e.life.nativeCalls) == 0 {
		t.Fatalf("f's code does not call g natively: %+v", e)
	}
	probe := watchObject(r, r.objGetOwn(r.global, r.atoms.intern("probe")).value().Object())
	if _, err := r.Run(compileForTest(t, `probe = null; g = null;`)); err != nil {
		t.Fatal(err)
	}
	flushed0 := r.JITCacheCounts()
	// Two looks, jitFlushAge epochs apart, f unused between them.
	setEpoch(1000 + jitFlushAge)
	s.flush()
	setEpoch(1000 + 2*jitFlushAge)
	s.flush()
	if e, _ := jitCachedForTest(r, "f"); e != nil {
		t.Fatalf("f's unused code was not flushed: %+v", e)
	}
	if err := regLinksHeldForTest(s); err != nil {
		t.Fatal(err)
	}
	if err := regEntriesFoundForTest(s); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 3; i++ {
		r.heap.CollectMajor()
	}
	if probe.alive() {
		t.Fatal("the array g read is alive, kept by f's flushed code")
	}
	for i := 0; i < 300; i++ {
		v, err := r.Run(compileForTest(t, `f(g || (g = make(7)), 100)`))
		if err != nil || v.Number() != want {
			t.Fatalf("after the flush, round %d: %v, %v", i, v, err)
		}
	}
	if e, code := jitCachedForTest(r, "f"); !code {
		t.Fatalf("f was not compiled again once hot again: %+v", e)
	}
	// What the report counts (JITCacheCounts): the code flushed -- f's,
	// g's and make's, each compiled at its first call.
	if flushed := r.JITCacheCounts(); flushed-flushed0 != 3 {
		t.Fatalf("%d flushed", flushed-flushed0)
	}
}

// What code names of the classes its functions met, the classes' prototypes
// and so what their methods captured, is alive as long as the code is, and
// goes with it (TestMemoryLimitRequestsLetGo): wherever a collection comes
// between the turns, code keeps no more than a class for each of the
// functions' two reads, and once flushed none.
func TestJITCodeLetsClassesGo(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	most := 0
	for collect := 2; collect < 60; collect += 3 {
		setEpoch := jitFlushForTest(t)
		r := newTestRuntime(t, Config{MemoryLimit: 32 << 20, JIT: true})
		jitDefaultsForTest(r)
		stressRun(t, r, requestsSource)
		majors, last, code := uint64(0), 0, 0
		for i := range 100 {
			stressRun(t, r, `turn(true), ""`)
			r.endTurn()
			if i == collect {
				r.heap.CollectMajor()
			}
			if e, made := jitCachedForTest(r, "f0"); code == 0 && e != nil && made {
				code = i
			}
			if n := r.heap.MemoryStats().MajorGCs; n != majors && code == 0 {
				majors, last = n, i
			}
		}
		stressRun(t, r, `for (let i = 0; i < 100; i++) turn(false); ""`)
		r.heap.CollectMajor()
		held := requestsLive(t, r)
		most = max(most, held)
		// A site knows the last four classes it met until a major collection finds
		// them dead. Marked at a stroke one comes every 14 turns or so. A mark in
		// steps may be open for longer than that where the machine is slow, and
		// the code made meanwhile names the four, of each function.
		want := 8
		if r.heap.Steps().Opened != 0 && code-last > 16 {
			want = 4 * (4 + 1)
		}
		if held > want {
			countErrorf(t, "a collection after turn %d: %d of 400 buffers live, want at most %d (f0 compiled after turn %d, the major collection before it after turn %d)", collect, held, want, code, last)
		}
		r.endTurn()
		setEpoch(1000 + jitFlushAge)
		r.jit.flush()
		setEpoch(1000 + 2*jitFlushAge)
		r.jit.flush()
		if e, _ := jitCachedForTest(r, "f0"); e != nil {
			t.Fatalf("f0's unused code was not flushed: %+v", e)
		}
		for range 3 {
			r.heap.CollectMajor()
		}
		if n := requestsLive(t, r); n != 0 {
			t.Errorf("a collection after turn %d: %d of 400 buffers live once the code is flushed", collect, n)
		}
		r.Close()
	}
	t.Logf("at most %d of 400 buffers live with the code", most)
}

// Code in use is never flushed: a function that ran between the cache's
// looks; nor an entry with no code -- a function the JIT refuses, w, whose
// uses are not counted, and which runs all the same.
func TestJITFlushKeepsCodeInUse(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	setEpoch := jitFlushForTest(t)
	r := jitRuntimeForTest(t, Config{JIT: true})
	if _, err := r.Run(compileForTest(t, `
		function f(n) { var s = 0; for (var i = 0; i < n; i++) s = (s + (i * 7) % 13) | 0; return s }
		function w(n) { var o = { x: 2 }, s = 0; for (var i = 0; i < n; i++) { with (o) { s = (s + x) | 0 } } return s }`)); err != nil {
		t.Fatal(err)
	}
	run := func() {
		for i := 0; i < 50; i++ {
			if v, err := r.Run(compileForTest(t, `f(1000) + w(100)`)); err != nil || v.Number() != 6200 {
				t.Fatalf("f(1000) + w(100): %v, %v", v, err)
			}
		}
	}
	run()
	s := r.jit
	e, code := jitCachedForTest(r, "f")
	if !code {
		t.Fatalf("f was not compiled: %+v", e)
	}
	ew, wCode := jitCachedForTest(r, "w")
	if ew == nil || wCode {
		t.Fatalf("w is not an entry with no code: %+v", ew)
	}
	for k := uint64(1); k <= 4; k++ {
		setEpoch(1000 + k*jitFlushAge)
		s.flush()
		run()
	}
	if now, _ := jitCachedForTest(r, "f"); now != e {
		t.Fatal("f's code, run between the looks, was flushed")
	}
	if now, _ := jitCachedForTest(r, "w"); now != ew {
		t.Fatal("w's entry, which has no code and ran between the looks, was flushed")
	}
}

// An entry the cache drops is no longer among its callees' native callers:
// one kept there, its entry gone, kept what it had learned and compiled
// for alive with it, through a callee whose own code stayed in use.
func TestJITDroppedCallerLeavesCallees(t *testing.T) {
	t.Parallel()
	jitNoLoopInlineForTest(t)
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	setEpoch := jitFlushForTest(t)
	r := jitRuntimeForTest(t, Config{JIT: true})
	if _, err := r.Run(compileForTest(t, `
		function h(i) { var t = 0; for (var j = 0; j < 4; j++) t = (t + (i * j) % 7) | 0; return t }
		function a(n) { var s = 0; for (var i = 0; i < n; i++) s = (s + h(i)) | 0; return s }
		function b(n) { var s = 0; for (var i = 0; i < n; i++) s = (s + h(i + 1)) | 0; return s }`)); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 300; i++ {
		if _, err := r.Run(compileForTest(t, `a(100) + b(100)`)); err != nil {
			t.Fatal(err)
		}
	}
	s := r.jit
	// The register code's native callers are its life's, by key
	// (jitEntry's regCallers): a key holds nothing alive, and
	// what a caller learned outlives its code by design, so a
	// dropped caller among them keeps nothing; that it is dropped
	// is what is asked.
	keyA, keyH := r.jitRegKeyOf(jitGlobalClosure(r, "a")), r.jitRegKeyOf(jitGlobalClosure(r, "h"))
	ea, lh := s.regCache[keyA], s.regLearned[keyH]
	if ea == nil || ea.code == nil || lh == nil || !slices.Contains(lh.regCallers, keyA) {
		t.Fatalf("a's code does not call h's natively: %+v, %+v", ea, lh)
	}
	for k := uint64(1); k <= 2; k++ {
		setEpoch(1000 + k*jitFlushAge)
		s.flush()
		for i := 0; i < 20; i++ {
			if _, err := r.Run(compileForTest(t, `b(100)`)); err != nil {
				t.Fatal(err)
			}
		}
	}
	if s.regCache[keyA] != nil {
		t.Fatal("a's unused code was not flushed")
	}
}

// A callee whose code runs only inlined in its caller's, or called
// natively from it, is used while the caller is, though its own uses do
// not count those runs: it is not flushed, nor what it learned, which the
// caller's code compiled again learns from. g is recorded as inlined in
// f's code here, as a compile of f that inlines it records it.
func TestJITFlushKeepsInlinedCallees(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	setEpoch := jitFlushForTest(t)
	r := jitRuntimeForTest(t, Config{JIT: true})
	if _, err := r.Run(compileForTest(t, `
		function f(n) { var s = 0; for (var i = 0; i < n; i++) s = (s + (i * 7) % 13) | 0; return s }
		function g(n) { var s = 0; for (var i = 0; i < n; i++) s = (s + (i * 5) % 11) | 0; return s }
		for (var k = 0; k < 50; k++) f(1000) + g(1000);`)); err != nil {
		t.Fatal(err)
	}
	s := r.jit
	ef, fCode := jitCachedForTest(r, "f")
	eg, gCode := jitCachedForTest(r, "g")
	if !fCode || !gCode {
		t.Fatalf("f or g has no code: %+v, %+v", ef, eg)
	}
	// The register code's inlined callees are its keep's.
	e := ef.(*jitRegEntry)
	e.keep.inlined = append(e.keep.inlined, jitGlobalClosure(r, "g"))
	for k := uint64(1); k <= 4; k++ {
		setEpoch(1000 + k*jitFlushAge)
		s.flush()
		for i := 0; i < 20; i++ {
			if v, err := r.Run(compileForTest(t, `f(1000)`)); err != nil || v.Number() != 6000 {
				t.Fatalf("f(1000): %v, %v", v, err)
			}
		}
	}
	if now, _ := jitCachedForTest(r, "f"); now != ef {
		t.Fatal("f's code, run between the looks, was flushed")
	}
	if now, _ := jitCachedForTest(r, "g"); now != eg {
		t.Fatal("g, inlined in f's code, which ran, was flushed")
	}
}

// The flush's clock is time, not the collector's cycles, which the cache's
// epochs count too: a program that collects all the while has those go by
// within a call. TestJITBigInt64, its collector running in a loop, had
// found squares, which all calls once a call, flushed between its calls.
func TestJITFlushByTimeNotCollections(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	setEpoch := jitFlushForTest(t)
	r := jitRuntimeForTest(t, Config{JIT: true})
	if _, err := r.Run(compileForTest(t, `
		function f(n) { var s = 0; for (var i = 0; i < n; i++) s = (s + (i * 7) % 13) | 0; return s }
		for (var k = 0; k < 50; k++) f(1000);`)); err != nil {
		t.Fatal(err)
	}
	s := r.jit
	e, code := jitCachedForTest(r, "f")
	if !code {
		t.Fatalf("f has no code: %+v", e)
	}
	// The epochs race, as the collector's cycles would; the flush's clock
	// stands.
	jitTestSwitch(t, func(jc *jitTestConfig) { jc.flushNow = func() uint64 { return 1000 } })
	for k := uint64(1); k <= 4; k++ {
		setEpoch(1000 + k*100*jitFlushAge)
		s.flush()
	}
	if now, _ := jitCachedForTest(r, "f"); now != e {
		t.Fatal("f's code was flushed by the collector's cycles alone")
	}
}

// The cache's clocks run on the program's time, which a compile's is not
// (running): the JIT's own work had aged its code, the more of it dropped,
// and compiled again, the more it compiled. Each compile made many times
// over (JITCompileRepeat), the compiles take most of the run, which the
// clocks leave out. How many times is the machine's: a fast one compiles
// 200 in less than the run's other work, so the count doubles, in a fresh
// runtime, until the compiles take most of the run -- the clocks' check
// holds at every count, and is made at one where it proves something.
func TestJITClocksLeaveOutCompiles(t *testing.T) {
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	for repeat := 200; ; repeat *= 2 {
		r := jitRuntimeForTest(t, Config{JIT: true})
		if _, err := r.Run(compileForTest(t, `function f(n) { var s = 0; for (var i = 0; i < n; i++) s += i; return s } f(10)`)); err != nil {
			t.Fatal(err)
		}
		s := r.jit
		if s == nil {
			t.Fatal("the JIT did not run")
		}
		jitTestSwitch(t, func(jc *jitTestConfig) { jc.compileRepeat = repeat })
		start, from, compiled := spanclock.Coarse(), s.running(), s.compileTime
		v, err := r.Run(compileForTest(t, `
			function g(n) { var s = 0; for (var i = 0; i < n; i++) s = (s + (i * 7) % 13) | 0; return s }
			for (var k = 0; k < 50; k++) g(1000);
			g(1000)`))
		if err != nil {
			t.Fatal(err)
		}
		// The clocks are read before the wall, which began before them:
		// what they ran is within it, to the nanosecond.
		ran := s.running() - from
		wall := spanclock.Coarse() - start
		if e, code := jitCachedForTest(r, "g"); !code {
			t.Fatalf("g has no code: %+v", e)
		}
		if got := v.Number(); got != 6000 {
			t.Fatalf("g(1000) = %v, want 6000 (Node's)", got)
		}
		if s.compiling != 0 {
			t.Fatalf("%d compiles still begun", s.compiling)
		}
		c := s.compileTime - compiled
		if ran > wall-c {
			t.Fatalf("the clocks ran %v of %v, %v of it compiling", ran, wall, c)
		}
		if c >= wall/2 {
			return
		}
		if repeat >= 1<<16 {
			t.Fatalf("compiled %d times over, the compiles took %v of %v", repeat, c, wall)
		}
	}
}

// The cache looks to flush as the runtime returns to its host: a runtime
// that has gone idle, which takes no back edge's check nor compiles,
// gives back code unused for the flush's age once the host's next call
// of it returns, not only once it runs a loop again. Its answers are the
// interpreter's, before and after.
func TestJITFlushesAtReturnToHost(t *testing.T) {
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	setEpoch := jitFlushForTest(t)
	r := jitRuntimeForTest(t, Config{JIT: true})
	if _, err := r.Run(compileForTest(t, `
		function f(n) { var s = 0; for (var i = 0; i < n; i++) s = (s + (i * 7) % 13) | 0; return s }`)); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 50; i++ {
		// Node: f(1000)
		if v, err := r.Run(compileForTest(t, `f(1000)`)); err != nil || v.Number() != 6000 {
			t.Fatalf("f(1000): %v, %v", v, err)
		}
	}
	if _, code := jitCachedForTest(r, "f"); !code {
		t.Fatal("f not compiled")
	}
	idle := compileForTest(t, `0`)
	// Two of the host's calls, jitFlushAge epochs apart, neither running
	// f nor any loop.
	for _, e := range []uint64{1000 + jitFlushAge, 1000 + 2*jitFlushAge} {
		setEpoch(e)
		if _, err := r.Run(idle); err != nil {
			t.Fatal(err)
		}
	}
	if e, _ := jitCachedForTest(r, "f"); e != nil {
		t.Fatalf("f's unused code was not flushed as the runtime returned to its host: %+v", e)
	}
	if err := regLinksHeldForTest(r.jit); err != nil {
		t.Fatal(err)
	}
	if v, err := r.Run(compileForTest(t, `f(1000)`)); err != nil || v.Number() != 6000 {
		t.Fatalf("after the flush, f(1000): %v, %v", v, err)
	}
}

// The entries, lives and programs of the functions the collector has
// taken, whose weak keys are empty, are let go of at the cache's next look
// (age, regAge), and what they held is counted out. Each function is a
// program's, run once and dropped, with code compiled for it. The cache's
// clocks are the test's own (jitFlushForTest), a look once an epoch, and
// flush none (jitNoFlushForTest), which would let the code go unused.
func TestJITCollectedFunctionsLetGo(t *testing.T) {
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	const once = `(function () {
		function f(n) { let s = %d; for (let j = 0; j < n; j++) s = (s * 31 + j + %d) | 0; return s }
		let t = 0
		for (let k = 0; k < 24; k++) t = (t + f(40)) | 0
		return t
	})()`
	setEpoch := jitFlushForTest(t)
	jitNoFlushForTest(t)
	holdCollector(t)
	// The 40 programs' code, each function's gone once its program has
	// run: a cycle among them, which the process's memory limit asks for
	// with the collector held, lets go of the code of those it collected
	// (regDropGone), and they are run again then, in a new runtime.
	var r *Runtime
	nativeStill(t, "the 40 programs", func() {
		if r != nil {
			r.Close()
		}
		r = jitRuntimeForTest(t, Config{JIT: true})
		r.jitCallThreshold, r.jitICThreshold = 8, 8
		r.jitStress = jitStressConfig{}
		for i := range 40 {
			if _, err := r.Run(compileForTest(t, fmt.Sprintf(once, i, i))); err != nil {
				t.Fatal(err)
			}
		}
	})
	s := r.jit
	gone := func() (code, lives, programs int) {
		for key := range s.regCache {
			if key.gone() {
				code++
			}
		}
		for key := range s.regLearned {
			if key.gone() {
				lives++
			}
		}
		for key := range s.regLowered {
			if key.gone() {
				programs++
			}
		}
		return
	}
	compiled := 0
	for _, e := range s.regCache {
		if e.code != nil {
			compiled++
		}
	}
	if compiled < 40 {
		t.Fatalf("%d functions with code, want the 40 programs'", compiled)
	}
	// A collection of the engine's heap is a look as well once Go's collector
	// has run (flush): where it takes a program's function a round after the
	// others', theirs are let go of by then. Those count as gone too.
	entries, all := len(s.regCache), len(s.regLearned)
	taken := func() (code, lives, programs int) {
		code, lives, programs = gone()
		return code + entries - len(s.regCache), lives + all - len(s.regLearned), programs
	}
	held := s.held()
	for i := 0; i < 200; i++ {
		if code, lives, _ := taken(); code >= 40 && lives >= 40 {
			break
		}
		if r.heap != nil {
			r.heap.CollectMajor()
		}
		runtime.GC()
		time.Sleep(time.Millisecond)
	}
	code, lives, programs := taken()
	if code < 40 || lives < 40 {
		t.Fatalf("after collections %d entries and %d lives of functions gone, want the 40 programs'", code, lives)
	}
	setEpoch(2000)
	s.age(s.epoch())
	if c, l, p := gone(); c+l+p != 0 {
		t.Errorf("after a look, %d entries, %d lives and %d programs of functions gone, from %d, %d and %d", c, l, p, code, lives, programs)
	}
	if s.held() >= held {
		t.Errorf("the JIT holds %d bytes after the look, %d before", s.held(), held)
	}
}
