//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"context"
	"flag"
	"fmt"
	"math/rand/v2"
	"runtime"
	"runtime/metrics"
	"strings"
	"testing"
	"time"
)

// jitProgram writes a JavaScript program from a byte string, as a fuzzer
// mutates it: the bytes choose among the operations the JIT compiles, and
// the values at their edges. Every effect a callback has -- a getter, a
// setter, valueOf, a helper call -- goes into a log, and the program's value
// is that log with what each call returned and left behind, so two engines
// that differ in anything observable give different strings.
type jitProgram struct {
	data []byte
	pos  int
	b    strings.Builder
	// repeat, if not 0, is how many times the program makes its runs,
	// its log begun again each time, so that its functions warm as a
	// program's do (jitDifferentialWarm).
	repeat int
	// callbacks has the program's statements also call built-ins whose
	// loops optimized code makes of their calls (forEach, map, sort, ...),
	// each callback calling cbk, a native callee of its own that reads the
	// frames below it (names, Function.caller) through a call of Go: the
	// callback's level one that call puts off. Its choices are bytes of
	// their own, so that the programs the other bytes make -- the fuzzers'
	// corpus's -- stay as they were.
	callbacks bool
	// kept has f call kp in its loop, a small function that keeps its
	// arguments -- a rest parameter, a sloppy function's mapped arguments
	// object or a strict one's -- and pushes a closure of its local, which
	// it writes after a call that may throw and an operation whose operand
	// may change type; run reads the closures once f has returned or
	// thrown. Each program's call gives kp 0 to 16 arguments past its two,
	// so that some programs' calls give as many as its code has registers
	// past its parameters, where a frame Go expands at an exit had been taken for
	// one a native call entered with its parameters alone. Its choices,
	// too, are made only for it.
	kept bool
}

func (g *jitProgram) next() int {
	if g.pos >= len(g.data) {
		return 0
	}
	g.pos++
	return int(g.data[g.pos-1])
}

func (g *jitProgram) pick(n int) int { return g.next() % n }

var jitFuzzNumbers = []string{"0", "-0", "1", "-1", "0.5", "3", "7", "2147483647", "2147483648", "4294967297",
	"-2147483649", "NaN", "Infinity", "-Infinity", "1e300", "5e-324", "9007199254740993", "-1.5"}

// number is a numeric literal, parenthesized when negative so that it can
// follow any operator.
func (g *jitProgram) number() string {
	n := jitFuzzNumbers[g.pick(len(jitFuzzNumbers))]
	if strings.HasPrefix(n, "-") {
		return "(" + n + ")"
	}
	return n
}

// value is an element or property value: mostly numbers, sometimes not.
func (g *jitProgram) value() string {
	switch g.pick(16) {
	case 0:
		return "'3'"
	case 1:
		return "undefined"
	case 2:
		return "null"
	case 3:
		return "true"
	case 4:
		return "{valueOf(){log.push('v');return 2}}"
	case 5:
		return "5n"
	}
	return g.number()
}

func (g *jitProgram) index() string {
	return []string{"i", "i", "i+1", "i-1", "(i*3)&7", "n-i", "i>>1", "0"}[g.pick(8)]
}

func (g *jitProgram) expr(depth int) string {
	k := g.pick(10)
	if depth >= 2 && k > 5 {
		k %= 6
	}
	switch k {
	case 0:
		return "s"
	case 1:
		return "t"
	case 2:
		return "i"
	case 3:
		return g.number()
	case 4:
		return "a[" + g.index() + "]"
	case 5:
		return "o.x"
	case 6:
		ops := []string{"+", "-", "*", "/", "%", "&", "|", "^", "<<", ">>", ">>>"}
		return "(" + g.expr(depth+1) + " " + ops[g.pick(len(ops))] + " " + g.expr(depth+1) + ")"
	case 7:
		return []string{"-", "~", "+", "!"}[g.pick(4)] + "(" + g.expr(depth+1) + ")"
	case 8:
		cmp := []string{"<", "<=", ">", ">=", "==", "===", "!=", "!=="}
		return "(" + g.expr(depth+1) + " " + cmp[g.pick(len(cmp))] + " " + g.expr(depth+1) + " ? " + g.expr(depth+1) + " : " + g.expr(depth+1) + ")"
	default:
		return "a.length"
	}
}

func (g *jitProgram) statement(depth int) string {
	if g.callbacks && g.pick(3) == 0 {
		return g.callback()
	}
	switch g.pick(9) {
	case 0:
		ops := []string{"+", "-", "*", "|", "^", "&", ">>>"}
		return "s=s " + ops[g.pick(len(ops))] + " " + g.expr(0) + ";"
	case 1:
		return "t=" + g.expr(0) + ";"
	case 2:
		return "a[" + g.index() + "]=" + g.expr(0) + ";"
	case 3:
		return "s+=a[" + g.index() + "];"
	case 4:
		return "o.x=" + g.expr(0) + ";"
	case 5:
		return "s=h(s,i);"
	case 6:
		if depth < 1 {
			return "if(" + g.expr(0) + "){" + g.statement(depth+1) + "}else{" + g.statement(depth+1) + "}"
		}
		return "t=-t;"
	case 7:
		return []string{"if(i===" + fmt.Sprint(g.pick(8)) + ")continue;", "if(s>" + g.number() + ")break;"}[g.pick(2)]
	default:
		return "s+=o.x;"
	}
}

// callback is a statement that calls a built-in whose loop optimized code
// makes of its call, its callback calling cbk (jitProgram's callbacks).
func (g *jitProgram) callback() string {
	switch g.pick(10) {
	case 0:
		return "a.forEach(function cbForEach(x){t=cbk(x,i)});"
	case 1:
		return "t=a.reduce(function cbReduce(p,x){return cbk(x,i)},t);"
	case 2:
		return "t=String(a.map(function cbMap(x){return cbk(x,i)}));"
	case 3:
		return "t=String(a.filter(function cbFilter(x){return cbk(x,i)}));"
	case 4:
		return "t=a.some(function cbSome(x){return cbk(x,i)});"
	case 5:
		return "t=a.every(function cbEvery(x){return cbk(x,i)});"
	case 6:
		return "t=a.find(function cbFind(x){return cbk(x,i)});"
	case 7:
		return "t=a.findIndex(function cbFindIndex(x){return cbk(x,i)});"
	case 8:
		// A comparator that orders nothing: sort's order is the same in
		// every engine.
		return "t=String(a.slice().sort(function cbSort(x,y){cbk(x,i);return 0}));"
	default:
		// A callback's callback.
		return "t=String(a.map(function cbOuter(x){return [x].filter(function cbInner(y){return cbk(y,i)})}));"
	}
}

func (g *jitProgram) source() string {
	b := &g.b
	b.WriteString("var log=[];\n")
	// The frames below a call, by their functions' names, which a stack
	// trace and Function.caller read: what Go makes of the native levels
	// and inlined frames between, wherever it reads them from -- a call of
	// Go native code or the handlers make, a slow path's.
	b.WriteString("function names(){try{null.p}catch(e){return e.stack.split(String.fromCharCode(10)).slice(1,6).map(l=>l.trim().split(' ')[1]).join('/')}}\n")
	switch g.pick(4) {
	case 0:
		b.WriteString("function h(s,i){return (s+i)|0}\n")
	case 1:
		b.WriteString("function h(s,i){log.push('h'+i);return s*2-i}\n")
	case 2:
		b.WriteString("function h(s,i){if(i===" + fmt.Sprint(3+g.pick(9)) + ")throw new RangeError('h'+s);return s+1}\n")
	default:
		// A function the JIT does not take (with), whose calls from native
		// code the handlers make (jitIn): its frames read below it, a native
		// callee's level's (f's, run's callee) among them.
		b.WriteString("function h(s,i){with({}){if(i%" + fmt.Sprint(3+g.pick(9)) + "===1)log.push(names(),h.caller===f)}return s+1}\n")
	}
	if g.callbacks {
		// A callback's native callee, which reads the frames below it --
		// the callback's, the built-in's, f's -- through a call of Go
		// (names' throw) on some of its calls, and throws at one.
		fmt.Fprintf(b, "function cbk(x,i){if(i%%%d===1)log.push(names(),cbk.caller?cbk.caller.name:String(cbk.caller));if(i===%d)throw new RangeError('cbk'+i);return x}\n", 2+g.pick(5), 5+g.pick(40))
	}
	if g.kept {
		b.WriteString("var K=[];\n")
		body := "let v=s;K.push(()=>v);try{v=h(v,i)}catch(e){v=-1}v=v+r.length;return v}\n"
		switch g.pick(3) {
		case 0:
			b.WriteString("function kp(s,i,...r){" + body)
		case 1:
			b.WriteString("function kp(s,i){const r=arguments;" + body)
		default:
			b.WriteString("function kp(s,i){'use strict';const r=arguments;" + body)
		}
		call := "s=kp(s,i"
		for j := g.pick(17); j > 0; j-- {
			call += ",x[" + fmt.Sprint(j%4) + "]"
		}
		b.WriteString("function f(a,o,n,x){let s=" + g.number() + ",t=" + g.value() + ";for(let i=0;i<n;i++){" + call + ");")
	} else {
		b.WriteString("function f(a,o,n){let s=" + g.number() + ",t=" + g.value() + ";for(let i=0;i<n;i++){")
	}
	for k := 1 + g.pick(5); k > 0; k-- {
		b.WriteString(g.statement(0))
	}
	b.WriteString("}return [s,t]}\n")
	b.WriteString("function show(v){return typeof v==='number'&&Object.is(v,-0)?'-0':String(v)}\n")
	if g.kept {
		b.WriteString("function run(a,o,n,x){try{let r=f(a,o,n,x);log.push(show(r[0])+','+show(r[1]))}catch(e){log.push(e.name+':'+e.message)}" +
			"log.push(a.length+':'+Array.from(a,show).join(','),show(o.x),K.map(c=>show(c())).join(' '));K.length=0}\n")
	} else {
		b.WriteString("function run(a,o,n){try{let r=f(a,o,n);log.push(show(r[0])+','+show(r[1]))}catch(e){log.push(e.name+':'+e.message)}" +
			"log.push(a.length+':'+Array.from(a,show).join(','),show(o.x))}\n")
	}
	if g.repeat > 0 {
		fmt.Fprintf(b, "for(var rep=0;rep<%d;rep++){log=[];\n", g.repeat)
	}
	for k := 1 + g.pick(4); k > 0; k-- {
		n := 1 + g.pick(40)
		var elems []string
		for j := g.pick(9); j > 0; j-- {
			if g.pick(8) == 0 {
				elems = append(elems, "")
			} else {
				elems = append(elems, g.value())
			}
		}
		obj := "{x:" + g.value() + "}"
		if g.pick(4) == 0 {
			obj = "{_x:" + g.value() + ",get x(){log.push('g');return this._x},set x(v){log.push('s');this._x=v}}"
		}
		if g.kept {
			var extra []string
			for j := g.pick(5); j > 0; j-- {
				extra = append(extra, g.value())
			}
			fmt.Fprintf(b, "run([%s],%s,%d,[%s]);\n", strings.Join(elems, ","), obj, n, strings.Join(extra, ","))
			continue
		}
		fmt.Fprintf(b, "run([%s],%s,%d);\n", strings.Join(elems, ","), obj, n)
	}
	if g.repeat > 0 {
		b.WriteString("}\n")
	}
	b.WriteString("log.join('|')")
	return b.String()
}

// jitDifferential runs src, a test's own program, in the interpreter
// and with the JIT under several stress settings, and reports any
// difference. It returns the JIT's counters summed over the stress runs.
// Each run may take jitTestWindow: a test's program finishes, and one the
// interpreter takes longer over fails the test, where a generated one
// (jitDifferentialGenerated) is passed over.
func jitDifferential(t *testing.T, src string) JITStats {
	t.Helper()
	return jitDifferentialIn(t, src, false)
}

// jitDifferentialGenerated is jitDifferential of a generated program, its
// runs given the fuzzer's windows (jitFuzzWindows): one the interpreter
// does not finish in its window decides nothing, and is passed over.
func jitDifferentialGenerated(t *testing.T, src string) JITStats {
	t.Helper()
	return jitDifferentialIn(t, src, true)
}

// jitTestWindow is how long each of jitDifferential's runs of a test's own
// program may take: long past what any takes, even under checkptr on a
// CI runner, where the fuzzer's windows, split over more settings, had
// passed one over and the test found no native code.
const jitTestWindow = time.Minute

func jitDifferentialIn(t *testing.T, src string, generated bool) JITStats {
	t.Helper()
	run := func(jit bool, c jitStressConfig, within time.Duration) (string, time.Duration, JITStats) {
		// A generated program can grow a string without bound -- o.x=s;
		// s+=o.x doubles it -- which takes every run seconds and gigabytes
		// to reach the engine's length limit. The memory limit stops it
		// early and keeps the fuzzer's workers responsive. Where it stops
		// it is not the same in every run: the meter measures once the
		// process has allocated enough, the JIT's compiler included, and
		// a rope that shares itself is written out unmetered, so a run
		// over the limit may end either way (see outOfMemory).
		r := newTestRuntime(t, Config{JIT: jit, MemoryLimit: 16 << 20})
		defer func() { r.Close(); r.ReleaseClosed() }()
		r.jitCallThreshold, r.jitICThreshold = 1, 1
		r.jitStress = c
		// Each run compiles its own bytecode.
		got, took := jitRunWithin(t, r, src, within)
		return got, took, r.JITStats()
	}
	stress := []jitStressConfig{
		{threshold: true},
		{threshold: true, budget: 1},
		{threshold: true, budget: 5, deopt: 2},
		// CI's test262 setting under stress (QJS_JIT_STRESS's
		// threshold,budget=3,deopt=7).
		{threshold: true, budget: 3, deopt: 7},
		// Compiled in the background, each compile installed a check or
		// four after it was handed over (QJS_JIT_STRESS's background).
		{threshold: true, background: true, checks: 1},
		{threshold: true, background: true, checks: 4, budget: 3, deopt: 7},
		// Compiled in the background with no worker free, each compile
		// taken back at its function's second ask (QJS_JIT_STRESS's
		// takeback).
		{threshold: true, background: true, takeBack: true},
		{threshold: true, background: true, takeBack: true, budget: 3, deopt: 7},
	}
	// The interpreter's run and the JIT's.
	interp, within := jitTestWindow, jitTestWindow
	if generated {
		interp, within = jitFuzzWindows(len(stress))
	}
	want, took, _ := run(false, jitStressConfig{}, interp)
	if want == jitTimedOut && !generated {
		countSkipf(t, "the interpreter took past %v\n%s", interp, src)
	}
	if generated {
		within = jitJITWindow(took, within)
	}
	if outOfMemory(want) || want == jitTimedOut {
		return JITStats{}
	}
	var total JITStats
	for _, c := range stress {
		got, _, st := run(true, c, within)
		if got != want && !outOfMemory(got) && got != jitTimedOut {
			t.Fatalf("JIT %+v: %q\ninterpreter: %q, in %v\n%s", c, got, want, took, src)
		}
		if got == jitTimedOut {
			countFatalf(t, "JIT %+v: %q\ninterpreter: %q, in %v\n%s", c, got, want, took, src)
		}
		total.Entries += st.Entries
		total.Guards += st.Guards
		total.Interpreted += st.Interpreted
		total.SSAEntries += st.SSAEntries
	}
	return total
}

// jitFuzzBudget is what all of an input's runs may take together. Go's
// fuzz worker kills a worker whose input runs for 10 seconds
// ("deadlocked!") -- 60 from Go 1.27, but the module builds with 1.25 --
// which the fuzzer reports as a hang. A run can carry past its window by
// one long operation (jitRunWithin), so the windows add up to less.
const jitFuzzBudget = 6 * time.Second

// jitFuzzWindows gives, for an input run in the interpreter and then in
// tiers other runs, how long the interpreter may take before the program
// is passed over, and how long each other run may take, ten times that;
// together they are jitFuzzBudget.
//
// A program can do work that grows without bound -- o.x=-(o.x)*o.x squares
// a BigInt at each turn, millions of bits in two dozen -- which no tier
// finishes in a fuzzer's time, and which the memory limit, far from
// reached, does not stop. Such a program decides nothing, as one over the
// memory limit does not. The other runs' ten times is long enough that no
// tier is judged for being slower by a constant factor -- the JIT under
// stress, leaving native code at every back edge, or compiling a short
// program, included -- and short enough that one that does not finish --
// native code that loops where the interpreter does not -- is reported as
// different, its result jitTimedOut.
func jitFuzzWindows(tiers int) (interp, other time.Duration) {
	interp = jitFuzzBudget / time.Duration(1+10*tiers)
	return interp, 10 * interp
}

// jitSpinFloor and jitSpinFactor are a generated program's JIT run's window
// where Go's fuzzer runs no worker that would kill it (jitJITWindow): a
// floor, for the run's compiles, plus a factor of what the interpreter took
// on the same machine, in the same process. A JIT run as slow as a loaded
// runner makes it -- CI's macos-15 runner, three cores shared with test262
// and the WebAssembly spec, ran seed 7 of FuzzJITDifferentialWarm some 300
// times slower than the Ryzen 9 9950X3D2 does, its warm-24 run past the
// 1.935 s of the fuzzer's window for 15 compiles that take 5 ms there --
// passes; one that takes a hundred times the interpreter's time past the
// floor is native code that loops where the interpreter does not, and
// fails.
const (
	jitSpinFloor  = 3 * time.Second
	jitSpinFactor = 100
)

// jitJITWindow is how long a JIT run of a generated program may take, the
// interpreter having taken took: jitSpinFloor plus jitSpinFactor times
// took, but, where the process is a fuzzer's, at most fuzzWindow, the
// fuzzer's split of jitFuzzBudget (jitFuzzWindows), which its worker's
// limit sets.
func jitJITWindow(took, fuzzWindow time.Duration) time.Duration {
	w := jitSpinFloor + jitSpinFactor*took
	if jitFuzzing() {
		w = min(w, fuzzWindow)
	}
	return w
}

// jitFuzzing reports whether the test process fuzzes (go test -fuzz), or
// is one of the fuzzer's workers: a run of the fuzz targets' seeds alone,
// as go test runs them, is neither.
func jitFuzzing() bool {
	for _, name := range []string{"test.fuzz", "test.fuzzworker"} {
		if f := flag.Lookup(name); f != nil && f.Value.String() != "" && f.Value.String() != "false" {
			return true
		}
	}
	return false
}

// jitTimedOut is a run's result once it ran past its time (jitRunWithin).
const jitTimedOut = "timed out"

// jitRunWithin runs src in r, stopped once within has passed, as a host's
// context deadline stops it -- at the next back edge or call, as the public
// Runtime's is (watchStopForTest) -- and gives its result and how long it
// took. A run that times out logs why it may have (jitRunWatched).
func jitRunWithin(t *testing.T, r *Runtime, src string, within time.Duration) (string, time.Duration) {
	t.Helper()
	got, took, why := jitRunWatched(t, r, src, within)
	if got == jitTimedOut {
		t.Logf("timed out after %v of %v: %s", took, within, why)
	}
	return got, took
}

// jitRunWatched is jitRunWithin's run, and, where it times out, an account
// of it: what the process did meanwhile, which tells the collector, a
// starved runner and a stall of the run's own apart (jitRunStats); what
// the JIT did (jitRunCounts) and when it compiled and invalidated
// (jitRunTier); and what a look from another goroutine at half the window
// saw (jitRunWatch).
func jitRunWatched(t *testing.T, r *Runtime, src string, within time.Duration) (got string, took time.Duration, why string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), within)
	defer cancel()
	r.SetContext(ctx)
	defer watchStopForTest(r, ctx)()
	tier := &jitRunTier{}
	if r.jitTest.tierHook == nil {
		r.jitTest.tierHook = tier.add
		defer func() { r.jitTest.tierHook = nil }()
	}
	before, counts := jitRunSample(), jitRunCountsOf(r)
	start := time.Now()
	tier.start = start
	watch := jitWatchRun(r, within/2)
	v, err := r.Run(compileForTest(t, src))
	var s String
	if err == nil {
		s, err = r.ToString(v)
	}
	took = time.Since(start)
	watch.end()
	// A run past its time is timed out, though it finished: what stops it
	// is checked at back edges and calls, not within one long operation
	// -- a BigInt's toString -- which can carry it far past.
	if ctx.Err() != nil {
		why = fmt.Sprintf("%s\n\tJIT: %s\n\t%s\n\twatch %s", jitRunSample().since(before, took), jitRunCountsOf(r).since(counts), tier.report(took), watch.report())
		return jitTimedOut, took, why
	}
	if err != nil {
		return "uncaught: " + err.Error(), took, ""
	}
	return r.strGo(s), took, ""
}

// jitRunStats is what the process did during a run (jitRunSample):
// collections, the collector's pauses and the scheduler's latencies, as
// runtime/metrics gives them, and the process's CPU time, as the system
// does (processCPU).
type jitRunStats struct {
	cycles      uint64
	pauses, lat *metrics.Float64Histogram
	user, sys   float64
}

// jitRunMetrics are the metrics jitRunSample reads.
var jitRunMetrics = []string{"/gc/cycles/total:gc-cycles", "/sched/pauses/total/gc:seconds", "/sched/latencies:seconds"}

// jitRunSample reads the process's jitRunStats now.
func jitRunSample() jitRunStats {
	ms := make([]metrics.Sample, len(jitRunMetrics))
	for i, n := range jitRunMetrics {
		ms[i].Name = n
	}
	metrics.Read(ms)
	var st jitRunStats
	if ms[0].Value.Kind() == metrics.KindUint64 {
		st.cycles = ms[0].Value.Uint64()
	}
	if ms[1].Value.Kind() == metrics.KindFloat64Histogram {
		st.pauses = ms[1].Value.Float64Histogram()
	}
	if ms[2].Value.Kind() == metrics.KindFloat64Histogram {
		st.lat = ms[2].Value.Float64Histogram()
	}
	st.user, st.sys = processCPU()
	return st
}

// since describes what happened from b to st over wall time wall: the
// collections, the collector's total pause (each pause at its bucket's
// upper bound) and longest, the scheduler latencies' 99th percentile and
// longest, GOMAXPROCS, and the process's CPU time against the wall time,
// with its user and system parts: a spin in native code or in Go is user
// time, a stall in the system's (faults, a write window's protection
// changed again and again) system time.
func (st jitRunStats) since(b jitRunStats, wall time.Duration) string {
	pauseTotal, pauseMax := jitHistDelta(st.pauses, b.pauses, -1)
	_, latMax := jitHistDelta(st.lat, b.lat, -1)
	lat99, _ := jitHistDelta(st.lat, b.lat, 0.99)
	user, sys := st.user-b.user, st.sys-b.sys
	cpu := user + sys
	return fmt.Sprintf("%d collections, pauses %.3gs in all, %.3gs longest; scheduler latency p99 %.3gs, longest %.3gs; GOMAXPROCS %d; process CPU %.3gs over %.3gs wall (%.1f CPUs), user %.3gs, system %.3gs",
		st.cycles-b.cycles, pauseTotal, pauseMax, lat99, latMax, runtime.GOMAXPROCS(0), cpu, wall.Seconds(), cpu/max(wall.Seconds(), 1e-9), user, sys)
}

// jitHistDelta is, of the samples histogram h has past b, the sum of each
// at its bucket's upper bound and the longest bucket's upper bound; given
// q in (0, 1], the bucket the q-quantile falls in for the first result
// instead.
func jitHistDelta(h, b *metrics.Float64Histogram, q float64) (float64, float64) {
	if h == nil || b == nil || len(h.Counts) != len(b.Counts) {
		return 0, 0
	}
	upper := func(i int) float64 {
		u := h.Buckets[i+1]
		if u > 1e300 {
			u = h.Buckets[i]
		}
		return u
	}
	var n uint64
	sum, longest := 0.0, 0.0
	for i := range h.Counts {
		d := h.Counts[i] - b.Counts[i]
		n += d
		if d != 0 {
			sum += float64(d) * upper(i)
			longest = upper(i)
		}
	}
	if q <= 0 || n == 0 {
		return sum, longest
	}
	want, seen := uint64(q*float64(n)+0.5), uint64(0)
	for i := range h.Counts {
		seen += h.Counts[i] - b.Counts[i]
		if seen >= max(want, 1) {
			return upper(i), longest
		}
	}
	return longest, longest
}

// jitDifferentialWarm runs src, a program that makes its runs again and
// again (jitProgram.repeat), in the interpreter and in the JIT at warm-up
// thresholds, not compiling at the first call: what the existing tiers
// count while a function warms -- its calls' frequencies, its caches'
// feedback -- decides what is compiled and inlined, and code is compiled
// again for what it learned, which jitDifferential's runs, compiling at
// once, never reach. It reports any difference.
func jitDifferentialWarm(t *testing.T, src string) JITStats {
	t.Helper()
	run := func(jit bool, warm int, c jitStressConfig, within time.Duration) (string, time.Duration, JITStats) {
		r := newTestRuntime(t, Config{JIT: jit, MemoryLimit: 16 << 20})
		defer func() { r.Close(); r.ReleaseClosed() }()
		r.jitStress = c
		r.jitCallThreshold, r.jitICThreshold = jitInvocationsForCompile, jitInvocationsAfterICUpdate
		if warm != 0 {
			r.SetJITWarmUp(warm, warm)
		}
		got, took := jitRunWithin(t, r, src, within)
		return got, took, r.JITStats()
	}
	warmed := []struct {
		warm int
		c    jitStressConfig
	}{
		{0, jitStressConfig{}},
		{24, jitStressConfig{}},
		{24, jitStressConfig{budget: 3, deopt: 7}},
	}
	interp, within := jitFuzzWindows(len(warmed))
	want, took, _ := run(false, 0, jitStressConfig{}, interp)
	if outOfMemory(want) || want == jitTimedOut {
		return JITStats{}
	}
	within = jitJITWindow(took, within)
	var total JITStats
	for _, w := range warmed {
		got, _, st := run(true, w.warm, w.c, within)
		if got != want && !outOfMemory(got) {
			t.Fatalf("JIT warmed at %d %+v: %q\ninterpreter: %q, in %v\n%s", w.warm, w.c, got, want, took, src)
		}
		total.Entries += st.Entries
		total.Guards += st.Guards
		total.Interpreted += st.Interpreted
		total.SSAEntries += st.SSAEntries
		total.Inlined += st.Inlined
	}
	return total
}

// jitWarmRepeat is how many times a warm program makes its runs: past the
// 19 counted invocations a call's frequency needs (jitCountsEnough) at the
// warm-up of 24 jitDifferentialWarm gives, and its feedback's changes.
const jitWarmRepeat = 40

// FuzzJITDifferentialWarm is FuzzJITDifferential's programs, warmed
// (jitDifferentialWarm). Without -fuzz it runs its seeds:
//
//	go test -tags quickjs_jit ./internal/vm -run '^$' -fuzz '^FuzzJITDifferentialWarm$' -fuzztime=10m
func FuzzJITDifferentialWarm(f *testing.F) {
	for i := 0; i < 8; i++ {
		seed := make([]byte, 64)
		r := rand.New(rand.NewPCG(uint64(i), 11))
		for j := range seed {
			seed[j] = byte(r.Uint32())
		}
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, data []byte) {
		jitDifferentialWarm(t, (&jitProgram{data: data, repeat: jitWarmRepeat}).source())
	})
}

// TestJITDifferentialWarmRandom runs a fixed set of warm programs in every
// ordinary test run, and checks that they reach native code.
func TestJITDifferentialWarmRandom(t *testing.T) {
	var total JITStats
	native := 0
	const programs = 40
	for i := 0; i < programs; i++ {
		data := make([]byte, 96)
		r := rand.New(rand.NewPCG(uint64(i), 101))
		for j := range data {
			data[j] = byte(r.Uint32())
		}
		st := jitDifferentialWarm(t, (&jitProgram{data: data, repeat: jitWarmRepeat}).source())
		if st.SSAEntries != 0 {
			native++
		}
		total.Entries += st.Entries
		total.Guards += st.Guards
		total.Interpreted += st.Interpreted
		total.SSAEntries += st.SSAEntries
		total.Inlined += st.Inlined
	}
	t.Logf("%d of %d warm programs ran natively: %+v", native, programs, total)
	if jitSSABackend && (native < programs/2 || total.Inlined == 0) {
		countFatalf(t, "warm programs no longer reach native code: %d of %d, %+v", native, programs, total)
	}
}

// TestJITDifferentialCallbacksRandom runs generated programs whose
// statements also call built-ins' loops with callbacks (jitProgram's
// callbacks), and checks that they reach native code. The other generated
// programs call no built-in with a callback, so none compared the frames
// read from under a callback with the interpreter's.
func TestJITDifferentialCallbacksRandom(t *testing.T) {
	// Serial: each run is timed against the fuzzer's windows
	// (jitFuzzWindows), as TestJITDifferentialRandom's are.
	var total JITStats
	native := 0
	const programs = 60
	for i := 0; i < programs; i++ {
		data := make([]byte, 96)
		r := rand.New(rand.NewPCG(uint64(i), 103))
		for j := range data {
			data[j] = byte(r.Uint32())
		}
		st := jitDifferentialGenerated(t, (&jitProgram{data: data, callbacks: true}).source())
		if st.SSAEntries != 0 {
			native++
		}
		total.Entries += st.Entries
		total.SSAEntries += st.SSAEntries
	}
	t.Logf("%d of %d programs ran natively: %+v", native, programs, total)
	if jitSSABackend && native < programs/2 {
		t.Fatalf("callback programs no longer reach native code: %d of %d, %+v", native, programs, total)
	}
}

// outOfMemory reports whether a run stopped at its memory limit, which
// decides nothing: whether a program over the limit is stopped, and where,
// depends on when the meter measures.
func outOfMemory(result string) bool {
	return result == "uncaught: "+ErrMemoryLimit.Error()
}

// FuzzJITDifferential compares the JIT with the interpreter on generated
// programs. Without -fuzz it runs its seeds:
//
//	go test -tags quickjs_jit ./internal/vm -run '^$' -fuzz '^FuzzJITDifferential$' -fuzztime=10m
func FuzzJITDifferential(f *testing.F) {
	for i := 0; i < 16; i++ {
		seed := make([]byte, 64)
		r := rand.New(rand.NewPCG(uint64(i), 7))
		for j := range seed {
			seed[j] = byte(r.Uint32())
		}
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, data []byte) {
		jitDifferentialGenerated(t, (&jitProgram{data: data}).source())
	})
}

// TestJITDifferentialRandom runs a fixed set of generated programs in every
// ordinary test run, and checks that they reach native code, guards and
// fallbacks, so the generator cannot drift out of the JIT's subset unnoticed.
func TestJITDifferentialRandom(t *testing.T) {
	var total JITStats
	native := 0
	const programs = 300
	for i := 0; i < programs; i++ {
		data := make([]byte, 96)
		r := rand.New(rand.NewPCG(uint64(i), 99))
		for j := range data {
			data[j] = byte(r.Uint32())
		}
		st := jitDifferentialGenerated(t, (&jitProgram{data: data}).source())
		if st.Entries != 0 {
			native++
		}
		total.Entries += st.Entries
		total.Guards += st.Guards
		total.Interpreted += st.Interpreted
		total.SSAEntries += st.SSAEntries
	}
	t.Logf("%d of %d programs ran natively: %+v", native, programs, total)
	if jitSSABackend && total.SSAEntries == 0 {
		t.Fatal("no generated program ran through the new pipeline")
	}
	if native < programs/3 || total.Guards == 0 || total.Interpreted == 0 {
		t.Fatalf("generated programs no longer exercise the JIT: %d of %d native, %+v", native, programs, total)
	}
}

// TestJITJITWindow checks the JIT runs' window outside a fuzzer: seed 7's
// on the loaded runner (an interpreter's 8.4 ms) gets the floor and 0.84
// s, and a run a hundred times the interpreter's past the floor is past
// it.
func TestJITJITWindow(t *testing.T) {
	t.Parallel()
	if jitFuzzing() {
		t.Skip("in a fuzzer's process the fuzzer's window applies")
	}
	took := 8400 * time.Microsecond
	if w := jitJITWindow(took, time.Second); w != jitSpinFloor+840*time.Millisecond {
		t.Errorf("window %v for an interpreter's %v, want %v", w, took, jitSpinFloor+840*time.Millisecond)
	}
	if spin := jitSpinFloor + 101*took; spin <= jitJITWindow(took, time.Second) {
		t.Errorf("a run of %v is within the window", spin)
	}
}

// TestJITRunWithinSaysWhy times a run out (jitRunWithin) and holds what
// the timed-out run's failure tells of the process meanwhile: its
// collections, the collector's pauses, the scheduler's latencies,
// GOMAXPROCS and the CPU time over the wall time (jitRunStats), which tell
// the collector, a starved runner and a stall of the run's own apart.
func TestJITRunWithinSaysWhy(t *testing.T) {
	// Serial: reads time against a deadline (the run's).
	r := newTestRuntime(t, Config{})
	defer r.Close()
	before := jitRunSample()
	got, took := jitRunWithin(t, r, `for (;;) {}`, 100*time.Millisecond)
	if got != jitTimedOut {
		t.Fatalf("an endless loop ended %q, want %q", got, jitTimedOut)
	}
	why := jitRunSample().since(before, took)
	for _, want := range []string{"collections", "pauses", "scheduler latency", "GOMAXPROCS", "process CPU"} {
		if !strings.Contains(why, want) {
			t.Errorf("a timed-out run's account %q says nothing of %s", why, want)
		}
	}
	if s := jitRunSample(); s.pauses == nil || s.lat == nil {
		t.Errorf("runtime/metrics gave no %s or %s histogram", jitRunMetrics[1], jitRunMetrics[2])
	}
}

// TestJITDifferentialKeptRandom runs a fixed set of programs whose f calls
// a function that keeps its arguments and lets a closure of its local
// escape (jitProgram's kept), in every ordinary test run, and checks that
// they reach native code.
func TestJITDifferentialKeptRandom(t *testing.T) {
	// Serial: each run is timed against the fuzzer's windows
	// (jitFuzzWindows), as TestJITDifferentialRandom's are.
	var total JITStats
	native := 0
	const programs = 60
	for i := 0; i < programs; i++ {
		data := make([]byte, 96)
		r := rand.New(rand.NewPCG(uint64(i), 107))
		for j := range data {
			data[j] = byte(r.Uint32())
		}
		st := jitDifferentialGenerated(t, (&jitProgram{data: data, kept: true}).source())
		if st.SSAEntries != 0 {
			native++
		}
		total.Entries += st.Entries
		total.SSAEntries += st.SSAEntries
	}
	t.Logf("%d of %d programs ran natively: %+v", native, programs, total)
	if jitSSABackend && native < programs/2 {
		countFatalf(t, "kept-arguments programs no longer reach native code: %d of %d, %+v", native, programs, total)
	}
}
